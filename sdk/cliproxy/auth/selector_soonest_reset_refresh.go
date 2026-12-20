package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// Usage is otherwise only learnt from responses, and a spent credential gets no requests. When its
// provider resets it early (OpenAI resets everyone's limits now and then, a manual reset does it on
// purpose) nothing would tell the hub before the old reset date. So while a spent credential is left
// out, its usage is asked for, which costs no quota.

const (
	spentUsageRefreshInterval = 5 * time.Minute
	spentUsageRefreshTimeout  = 30 * time.Second
	codexUsageURL             = "https://chatgpt.com/backend-api/wham/usage"
	claudeUsageURL            = "https://api.anthropic.com/api/oauth/usage"
)

type spentUsageRefresher struct {
	sync.Mutex
	askedAt map[string]time.Time
}

// due reports whether the credential's usage may be asked for again, and counts it as asked.
func (r *spentUsageRefresher) due(id string, now time.Time) bool {
	r.Lock()
	defer r.Unlock()
	if asked, ok := r.askedAt[id]; ok && now.Sub(asked) < spentUsageRefreshInterval {
		return false
	}
	if r.askedAt == nil {
		r.askedAt = map[string]time.Time{}
	}
	r.askedAt[id] = now
	return true
}

// refreshSpentUsageLocked asks for a spent credential's usage in the background. The caller holds m.mu.
func (m *Manager) refreshSpentUsageLocked(auth *Auth, now time.Time) {
	// An API key has no subscription usage, and may belong to another host than the provider's.
	if auth.AuthKind() == AuthKindAPIKey || !m.spentUsage.due(auth.ID, now) {
		return
	}
	go m.refreshSpentUsage(auth.Clone())
}

func (m *Manager) refreshSpentUsage(auth *Auth) {
	ctx, cancel := context.WithTimeout(context.Background(), spentUsageRefreshTimeout)
	defer cancel()
	askedAt := time.Now()
	signals, err := m.fetchUsageSignals(ctx, auth)
	if err != nil {
		log.Warnf("soonest-reset: could not check the usage of %s: %v", auth.ID, err)
		return
	}

	m.mu.Lock()
	current := m.auths[auth.ID]
	if current == nil || current.Quota.ObservedAt.After(askedAt) ||
		!current.Quota.ObserveResponseHeadersForProvider(current.Provider, signals, askedAt) {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	stillSpent := usageSpent(current, now)
	window, _ := LongestUsageWindow(current, now)
	snapshot := current.Clone()
	m.mu.Unlock()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if stillSpent {
		return
	}
	log.Infof("soonest-reset: %s has quota again (%.0f%% used), using it", auth.ID, window.UsedPercent)
	// A refusal from before the reset would keep it in cooldown until the old reset date.
	if _, _, errReset := m.ResetQuota(ctx, auth.ID); errReset != nil {
		log.Warnf("soonest-reset: could not end the cooldown of %s: %v", auth.ID, errReset)
	}
}

// fetchUsageSignals returns the provider's usage report as the headers its responses carry.
func (m *Manager) fetchUsageSignals(ctx context.Context, auth *Auth) (http.Header, error) {
	headers, url := http.Header{}, ""
	headers.Set("Accept", "application/json")
	switch executorKeyFromAuth(auth) {
	case "codex":
		url = codexUsageURL
		headers.Set("User-Agent", "codex-tui/0.149.1 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.149.1)")
		if account, _ := auth.Metadata["account_id"].(string); account != "" {
			headers.Set("Chatgpt-Account-Id", account)
		}
	case "claude":
		url = claudeUsageURL
		headers.Set("User-Agent", "claude-cli/2.1.280 (external, cli)")
		headers.Set("Anthropic-Beta", "oauth-2025-04-20")
	default:
		return nil, fmt.Errorf("no usage report for provider %q", auth.Provider)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header = headers
	response, err := m.HttpRequest(ctx, auth, request)
	if err != nil {
		return nil, err
	}
	if response == nil || response.Body == nil {
		return nil, fmt.Errorf("empty response")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if url == claudeUsageURL {
		return claudeUsageSignals(body)
	}
	return codexUsageSignals(body)
}

func codexUsageSignals(body []byte) (http.Header, error) {
	type usageWindow struct {
		UsedPercent        float64 `json:"used_percent"`
		LimitWindowSeconds int64   `json:"limit_window_seconds"`
		ResetAt            int64   `json:"reset_at"`
	}
	var report struct {
		PlanType  string `json:"plan_type"`
		RateLimit struct {
			Primary   *usageWindow `json:"primary_window"`
			Secondary *usageWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := json.Unmarshal(body, &report); err != nil {
		return nil, err
	}
	signals := http.Header{}
	for name, window := range map[string]*usageWindow{"Primary": report.RateLimit.Primary, "Secondary": report.RateLimit.Secondary} {
		if window == nil {
			continue
		}
		signals.Set("X-Codex-"+name+"-Window-Minutes", strconv.FormatInt(window.LimitWindowSeconds/60, 10))
		signals.Set("X-Codex-"+name+"-Reset-At", strconv.FormatInt(window.ResetAt, 10))
		signals.Set("X-Codex-"+name+"-Used-Percent", strconv.FormatFloat(window.UsedPercent, 'f', -1, 64))
	}
	if len(signals) == 0 {
		return nil, fmt.Errorf("no usage window in the report")
	}
	if report.PlanType != "" {
		signals.Set("X-Codex-Plan-Type", report.PlanType)
	}
	return signals, nil
}

func claudeUsageSignals(body []byte) (http.Header, error) {
	var report struct {
		SevenDay *struct {
			Utilization float64   `json:"utilization"`
			ResetsAt    time.Time `json:"resets_at"`
		} `json:"seven_day"`
	}
	if err := json.Unmarshal(body, &report); err != nil {
		return nil, err
	}
	if report.SevenDay == nil || report.SevenDay.ResetsAt.IsZero() {
		return nil, fmt.Errorf("no weekly window in the report")
	}
	signals := http.Header{}
	signals.Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(report.SevenDay.ResetsAt.Unix(), 10))
	signals.Set("Anthropic-Ratelimit-Unified-7d-Utilization", strconv.FormatFloat(report.SevenDay.Utilization/100, 'f', -1, 64))
	return signals, nil
}
