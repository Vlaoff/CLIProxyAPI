package auth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// usageReportExecutor answers usage requests with a report and records who served the others.
type usageReportExecutor struct {
	schedulerTestExecutor
	status  int
	report  string
	asked   atomic.Int32
	lastURL atomic.Value
	served  string
}

func (e *usageReportExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.served = auth.ID
	return cliproxyexecutor.Response{}, nil
}

func (e *usageReportExecutor) HttpRequest(_ context.Context, auth *Auth, req *http.Request) (*http.Response, error) {
	e.lastURL.Store(auth.ID + " " + req.URL.String())
	e.asked.Add(1)
	return &http.Response{StatusCode: e.status, Body: io.NopCloser(strings.NewReader(e.report))}, nil
}

func TestSpentCredentialReturnsOnceItsProviderResetItEarly(t *testing.T) {
	const model = "gpt-early-reset-test"
	now := time.Now()
	codexReport := func(used int) string {
		return fmt.Sprintf(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_at":%d},"secondary_window":null}}`, used, now.Add(90*time.Minute).Unix())
	}
	for name, tc := range map[string]struct {
		status     int
		report     string
		coolingOff bool
		wantServed string
	}{
		"reset early":                      {http.StatusOK, codexReport(0), false, "a-spent"},
		"reset early while refused before": {http.StatusOK, codexReport(0), true, "a-spent"},
		"still spent":                      {http.StatusOK, codexReport(100), false, "b-left"},
		"report unavailable":               {http.StatusUnauthorized, "", false, "b-left"},
		"report without windows":           {http.StatusOK, "{}", false, "b-left"},
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewManager(nil, &SoonestResetSelector{}, nil)
			manager.SetRetryConfig(4, 2*time.Second, 0)
			executor := &usageReportExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, status: tc.status, report: tc.report}
			manager.RegisterExecutor(executor)
			spent, left := codexAuthUsed("a-spent", 100, now.Add(time.Hour)), codexAuthUsed("b-left", 28, now.Add(2*time.Hour))
			// The user's own order: the spent one is preferred, the other is the fallback tier.
			left.Attributes = map[string]string{"priority": "-10"}
			if tc.coolingOff {
				spent.ModelStates = map[string]*ModelState{model: {Status: StatusError, Unavailable: true, NextRetryAfter: now.Add(time.Hour), Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)}}}
			}
			for _, auth := range []*Auth{spent, left} {
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatalf("Register(%s) error = %v", auth.ID, err)
				}
			}
			serve := func() string {
				if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
				return executor.served
			}
			if got := serve(); got != "b-left" {
				t.Fatalf("first request served by %q, want b-left", got)
			}
			served := ""
			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && (executor.asked.Load() == 0 || served != tc.wantServed); time.Sleep(5 * time.Millisecond) {
				served = serve()
			}
			time.Sleep(20 * time.Millisecond)
			if served = serve(); served != tc.wantServed {
				t.Fatalf("served by %q after the usage report, want %q", served, tc.wantServed)
			}
			if asked := executor.asked.Load(); asked != 1 {
				t.Fatalf("usage asked %d times, want once per interval", asked)
			}
			if got := executor.lastURL.Load(); got != "a-spent "+codexUsageURL {
				t.Fatalf("usage request = %v", got)
			}
		})
	}
}

func TestClaudeUsageSignals(t *testing.T) {
	signals, err := claudeUsageSignals([]byte(`{"five_hour":null,"seven_day":{"utilization":15.0,"resets_at":"2026-12-25T05:00:00+00:00"}}`))
	if err != nil {
		t.Fatal(err)
	}
	auth := &Auth{ID: "claude-usage", Provider: "claude"}
	auth.Quota.ObserveResponseHeadersForProvider("claude", signals, time.Now())
	window, ok := LongestUsageWindow(auth, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	if !ok || window.UsedPercent != 15 || window.ResetAt.Unix() != 1798174800 {
		t.Fatalf("window = %+v, ok = %v", window, ok)
	}
}
