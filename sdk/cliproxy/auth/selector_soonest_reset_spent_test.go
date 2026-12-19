package auth

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func codexAuthUsed(id string, usedPercent int, weeklyReset time.Time) *Auth {
	return &Auth{ID: id, Provider: "codex", Quota: QuotaState{ObservedAt: time.Now(), Signals: map[string]string{
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       strconv.FormatInt(weeklyReset.Unix(), 10),
		"X-Codex-Primary-Used-Percent":   strconv.Itoa(usedPercent),
	}}}
}

func TestSoonestResetSelectorPutsSpentCredentialsLast(t *testing.T) {
	now := time.Now()
	fiveHoursFull := codexAuthUsed("a-five-hours-full", 40, now.Add(time.Hour))
	fiveHoursFull.Quota.Signals["X-Codex-Secondary-Window-Minutes"] = "300"
	fiveHoursFull.Quota.Signals["X-Codex-Secondary-Reset-At"] = strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	fiveHoursFull.Quota.Signals["X-Codex-Secondary-Used-Percent"] = "100"
	for name, tc := range map[string]struct {
		auths []*Auth
		want  string
	}{
		"weekly quota spent":    {[]*Auth{codexAuthUsed("a-spent", 100, now.Add(time.Hour)), codexAuthUsed("b-left", 28, now.Add(2*time.Hour))}, "b-left"},
		"five-hour quota spent": {[]*Auth{fiveHoursFull, codexAuthUsed("b-left", 28, now.Add(2*time.Hour))}, "b-left"},
		"all spent":             {[]*Auth{codexAuthUsed("a-late", 100, now.Add(2*time.Hour)), codexAuthUsed("b-soon", 100, now.Add(time.Hour))}, "b-soon"},
		"spent window is over":  {[]*Auth{codexAuthUsed("a-left", 28, now.Add(time.Hour)), codexAuthUsed("b-renewed", 100, now.Add(-time.Minute))}, "b-renewed"},
	} {
		if got := pickSoonestReset(t, "codex", tc.auths...); got != tc.want {
			t.Errorf("%s: picked %q, want %q", name, got, tc.want)
		}
	}
}

// failingExecutor fails the credential "b-left" the first `failures` times, always for a negative count.
type failingExecutor struct {
	schedulerTestExecutor
	status   int
	failures int
	calls    []string
}

func (e *failingExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.calls = append(e.calls, auth.ID)
	if auth.ID == "b-left" && e.failures != 0 {
		e.failures--
		return cliproxyexecutor.Response{}, &Error{HTTPStatus: e.status, Message: "upstream failure"}
	}
	return cliproxyexecutor.Response{}, nil
}

func TestSpentCredentialIsHeldBackWhileAnotherHasQuota(t *testing.T) {
	const model = "gpt-spent-test"
	previousCooldown := transientErrorCooldownSeconds.Load()
	transientErrorCooldownSeconds.Store(1)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(previousCooldown) })
	now := time.Now()
	for name, tc := range map[string]struct {
		status, failures int
		wantLeft         int
		wantSpent        bool
	}{
		"no failure":                       {0, 0, 1, false},
		"brief overload is waited out":     {http.StatusServiceUnavailable, 2, 3, false},
		"long overload falls back":         {http.StatusServiceUnavailable, -1, 3, true},
		"login refused falls back at once": {http.StatusUnauthorized, -1, 1, true},
		"own quota spent falls back":       {http.StatusTooManyRequests, -1, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewManager(nil, &SoonestResetSelector{}, nil)
			manager.SetRetryConfig(4, 2*time.Second, 0)
			executor := &failingExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, status: tc.status, failures: tc.failures}
			manager.RegisterExecutor(executor)
			for _, auth := range []*Auth{codexAuthUsed("a-spent", 100, now.Add(time.Hour)), codexAuthUsed("b-left", 28, now.Add(2*time.Hour))} {
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatalf("Register(%s) error = %v", auth.ID, err)
				}
			}
			if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
				t.Fatalf("Execute() error = %v, calls %v", err, executor.calls)
			}
			left, spent := 0, false
			for _, id := range executor.calls {
				if id == "b-left" {
					left++
				} else {
					spent = true
				}
			}
			if left != tc.wantLeft || spent != tc.wantSpent {
				t.Fatalf("calls = %v, want %d on b-left and spent used = %v", executor.calls, tc.wantLeft, tc.wantSpent)
			}
		})
	}
}
