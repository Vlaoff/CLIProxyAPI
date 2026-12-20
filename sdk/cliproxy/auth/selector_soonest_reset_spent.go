package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// A subscription whose usage window is full does not always answer 429: with extra credits on the
// account the provider keeps serving it and charges them. Nothing then puts it in cooldown, so
// soonest-reset has to keep it out of the way itself while another subscription still has quota.

// usageSpent reports whether one of the credential's usage windows is full and has not reset yet.
func usageSpent(auth *Auth, now time.Time) bool {
	if window, ok := LongestUsageWindow(auth, now); ok && window.UsedPercent >= 100 {
		return true
	}
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	// The five-hour window can be full while the weekly one is not.
	for _, window := range codexWindows(auth.Quota.Signals, auth.Quota.ObservedAt) {
		if window.UsedPercent >= 100 && window.ResetAt.After(now) {
			return true
		}
	}
	return false
}

type retryRoundContextKey struct{}

type retryRoundInfo struct{ round, limit int }

func withRetryRound(ctx context.Context, round, limit int) context.Context {
	return context.WithValue(ctx, retryRoundContextKey{}, retryRoundInfo{round: round, limit: limit})
}

// holdsBackSpent reports whether a spent credential stays out of this retry round. A brief overload
// of the credential with quota left is waited out for the first half of the rounds; after that,
// spending credits beats failing the request.
func holdsBackSpent(round, limit int) bool {
	return round*2 <= max(limit, 0)
}

func usesSoonestReset(selector Selector) bool {
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		selector = affinity.fallback
	}
	_, ok := selector.(*SoonestResetSelector)
	return ok
}

// spentHeldBackLocked returns the spent credentials to leave out of a request, or nil when no other
// credential can serve it: usable now, or after a brief overload the hub is willing to wait out. One
// refused for its own quota is no alternative.
// The caller holds m.mu.
func (m *Manager) spentHeldBackLocked(ctx context.Context, providers map[string]struct{}, model string, eligibility authSelectionEligibility, now time.Time, headers ...http.Header) map[string]struct{} {
	if !usesSoonestReset(m.selector) {
		return nil
	}
	maxWait := time.Duration(m.maxRetryInterval.Load())
	registryRef := registry.GetGlobalRegistry()
	spent, alternative := map[string]struct{}{}, false
	for _, auth := range m.auths {
		if isAuthDisabled(auth) || isAuthRefusedForRequestRetry(ctx, auth.ID) || !eligibility.allows(auth, model) {
			continue
		}
		if _, ok := providers[canonicalSchedulingProvider(executorKeyFromAuth(auth))]; !ok {
			continue
		}
		if strings.TrimSpace(model) != "" && !m.authSupportsRouteModel(registryRef, auth, model) {
			continue
		}
		if usageSpent(auth, now) {
			spent[auth.ID] = struct{}{}
			m.refreshSpentUsageLocked(auth, now)
			continue
		}
		checkModel := model
		if strings.TrimSpace(model) != "" {
			checkModel = m.selectionModelForAuth(auth, model)
		}
		if usable, next := retryRoundAvailabilityForAuthForRequest(ctx, auth, checkModel, now, headers...); usable && (next.IsZero() || next.Sub(now) <= maxWait) && !hasLiveQuotaCooldown(auth, checkModel, now) {
			alternative = true
		}
	}
	if !alternative {
		return nil
	}
	return spent
}
