package auth

import (
	"context"
	"strconv"
	"strings"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// SoonestResetSelector picks the credential whose usage window resets soonest, so quota that
// would expire unused at its reset is spent before quota that lasts longer. A credential with
// no known future reset (never used since startup, window already rolled over, or a provider
// without reset signals) goes first, because one response reveals its window. Priority tiers
// and cooldowns apply as for the other strategies; ties keep the ID order. A credential whose usage
// is spent goes last: it would be served on paid credits, or refused.
type SoonestResetSelector struct{}

// Pick selects the available auth with the earliest quota reset.
func (s *SoonestResetSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	_ = opts
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	best, bestReset, bestSpent := available[0], usageResetAt(available[0], now), usageSpent(available[0], now)
	for _, candidate := range available[1:] {
		reset, spent := usageResetAt(candidate, now), usageSpent(candidate, now)
		if (bestSpent && !spent) || (spent == bestSpent && resetsSooner(reset, bestReset)) {
			best, bestReset, bestSpent = candidate, reset, spent
		}
	}
	return best, nil
}

func usageResetAt(auth *Auth, now time.Time) time.Time {
	window, _ := LongestUsageWindow(auth, now)
	return window.ResetAt
}

// resetsSooner orders an unknown (zero) reset before every known one.
func resetsSooner(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return a.IsZero() && !b.IsZero()
	}
	return a.Before(b)
}

// UsageWindow is the usage window soonest-reset routing ranks a credential by.
type UsageWindow struct {
	ResetAt time.Time
	// UsedPercent is 0-100, or -1 when the provider did not report it.
	UsedPercent float64
}

// LongestUsageWindow returns the credential's longest observed usage window that resets in the
// future. The longest window is the one that matters: a five-hour window refills by itself within
// the day, weekly quota left at its reset is lost. Without a live one, the window remembered from
// before a restart is used (SetSoonestResetStateDir). ok is false when no future reset is known.
func LongestUsageWindow(auth *Auth, now time.Time) (window UsageWindow, ok bool) {
	if auth == nil {
		return UsageWindow{}, false
	}
	signals := auth.Quota.Signals
	window.UsedPercent = -1
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "claude":
		if window.ResetAt = unixSignal(signals, "Anthropic-Ratelimit-Unified-7d-Reset"); !window.ResetAt.IsZero() {
			if used, ok := floatSignal(signals, "Anthropic-Ratelimit-Unified-7d-Utilization"); ok {
				window.UsedPercent = used * 100
			}
		} else {
			window.ResetAt = unixSignal(signals, "Anthropic-Ratelimit-Unified-Reset")
		}
	case "codex":
		window = codexLongestWindow(signals, auth.Quota.ObservedAt)
	}
	if !window.ResetAt.After(now) {
		return recalledUsageWindow(auth.ID, now)
	}
	rememberUsageWindow(auth.ID, window, now)
	return window, true
}

func codexLongestWindow(signals map[string]string, observedAt time.Time) UsageWindow {
	longest := UsageWindow{UsedPercent: -1}
	longestMinutes := int64(0)
	for minutes, window := range codexWindows(signals, observedAt) {
		if minutes > longestMinutes {
			longest, longestMinutes = window, minutes
		}
	}
	return longest
}

// codexWindows returns the reported usage windows by length in minutes.
func codexWindows(signals map[string]string, observedAt time.Time) map[int64]UsageWindow {
	windows := map[int64]UsageWindow{}
	for _, name := range []string{"Primary", "Secondary"} {
		minutes, ok := intSignal(signals, "X-Codex-"+name+"-Window-Minutes")
		if !ok || minutes <= 0 {
			continue
		}
		if _, known := windows[minutes]; known {
			continue
		}
		at := unixSignal(signals, "X-Codex-"+name+"-Reset-At")
		if seconds, ok := intSignal(signals, "X-Codex-"+name+"-Reset-After-Seconds"); at.IsZero() && ok && seconds > 0 && !observedAt.IsZero() {
			at = observedAt.Add(time.Duration(seconds) * time.Second)
		}
		if at.IsZero() {
			continue
		}
		window := UsageWindow{ResetAt: at, UsedPercent: -1}
		if used, ok := floatSignal(signals, "X-Codex-"+name+"-Used-Percent"); ok {
			window.UsedPercent = used
		}
		windows[minutes] = window
	}
	return windows
}

func intSignal(signals map[string]string, name string) (int64, bool) {
	value, ok := signals[name]
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return parsed, err == nil
}

func floatSignal(signals map[string]string, name string) (float64, bool) {
	value, ok := signals[name]
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return parsed, err == nil
}

func unixSignal(signals map[string]string, name string) time.Time {
	if seconds, ok := intSignal(signals, name); ok && seconds > 0 {
		return time.Unix(seconds, 0)
	}
	return time.Time{}
}
