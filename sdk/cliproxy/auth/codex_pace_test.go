package auth

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func withCodexPace(t *testing.T) {
	PaceNewCodexConversations = true
	codexPace = codexPacer{served: map[string]time.Time{}}
	codexKnown = codexConversations{last: map[string]time.Time{}}
	t.Cleanup(func() { PaceNewCodexConversations, CodexPaceKeeper = false, "" })
}

type codexCall struct{ provider, program, thread, body string }

func (c codexCall) send(ctx context.Context) (held time.Duration, err error) {
	headers := http.Header{"User-Agent": {c.program + "/1 (x)"}}
	if c.thread != "" {
		headers.Set("Thread-Id", c.thread)
	}
	start := time.Now()
	err = paceNewCodexConversation(ctx, []string{cmp.Or(c.provider, "codex")}, cliproxyexecutor.Request{Model: "m"},
		cliproxyexecutor.Options{Headers: headers, OriginalRequest: []byte(cmp.Or(c.body, `{"input":"hello"}`))})
	return time.Since(start), err
}

func mustHold(t *testing.T, what string, call codexCall, want time.Duration) {
	t.Helper()
	if held, err := call.send(context.Background()); err != nil || held != want {
		t.Errorf("%s: held %s (%v), want %s", what, held, err, want)
	}
}

func spendCodexBurst(t *testing.T) {
	t.Helper()
	for i := range codexPaceBurst {
		mustHold(t, "within the burst", codexCall{program: "someone", body: fmt.Sprintf(`{"input":"%d"}`, i)}, 0)
	}
}

func TestCodexPaceHasOneCountForEverything(t *testing.T) {
	for name, call := range map[string]codexCall{
		"same job":                    {program: "someone"},
		"another program":             {program: "another"},
		"instructions of its own":     {body: `{"instructions":"case 31","input":"hello"}`},
		"a thread of its own":         {thread: "t31"},
		"a chat replayed from a file": {body: `{"input":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`},
		"a replay with a thread":      {thread: "t31", body: `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`},
		"an answer nobody gave":       {body: `{"previous_response_id":"resp_1","input":"hello"}`},
		"another shape":               {body: `{"contents":[]}`},
		"not json":                    {body: `hello`},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withCodexPace(t)
				spendCodexBurst(t)
				mustHold(t, name, call, codexPaceInterval)
			})
		})
	}
}

func TestCodexPaceLeavesOngoingConversationsAlone(t *testing.T) {
	first := `{"role":"user","content":"a"}`
	second := first + `,{"type":"reasoning"},{"type":"function_call","name":"b"},{"type":"function_call_output","output":"c"}`
	third := second + `,{"role":"assistant","content":"d"},{"role":"user","content":"e"}`
	for name, thread := range map[string]string{"named by its agent": "t1", "without a name": ""} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withCodexPace(t)
				spendCodexBurst(t)
				mustHold(t, "first turn", codexCall{thread: thread, body: `{"input":[` + first + `]}`}, codexPaceInterval)
				mustHold(t, "second turn", codexCall{thread: thread, body: `{"input":[` + second + `]}`}, 0)
				mustHold(t, "third turn", codexCall{thread: thread, body: `{"input":[` + third + `]}`}, 0)
				mustHold(t, "the same turn again", codexCall{thread: thread, body: `{"input":[` + third + `]}`}, 0)
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		withCodexPace(t)
		spendCodexBurst(t)
		mustHold(t, "first turn", codexCall{thread: "t1"}, codexPaceInterval)
		mustHold(t, "a turn over a websocket", codexCall{thread: "t1", body: `{"previous_response_id":"r","input":[]}`}, 0)
		mustHold(t, "claude", codexCall{provider: "claude"}, 0)
		time.Sleep(2 * codexPaceMemory)
		for range codexPaceBurst {
			mustHold(t, "after a quiet time", codexCall{}, 0)
		}
	})
}

func TestCodexPaceLetsNothingThroughEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withCodexPace(t)
		const atOnce = 200
		all := make(chan time.Duration, atOnce)
		for i := range atOnce {
			go func() {
				held, _ := codexCall{program: fmt.Sprint("job", i%7)}.send(context.Background())
				all <- held
			}()
		}
		var held []time.Duration
		for range atOnce {
			held = append(held, <-all)
		}
		slices.Sort(held)
		for i, got := range held {
			if want := max(0, time.Duration(i+1-codexPaceBurst)) * codexPaceInterval; got != want {
				t.Fatalf("number %d was held %s, want %s", i+1, got, want)
			}
		}
	})
}

func TestCodexPaceTakesTurnsBetweenJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withCodexPace(t)
		for range codexPaceBurst + 50 {
			go func() { _, _ = codexCall{program: "replay"}.send(t.Context()) }()
		}
		time.Sleep(time.Second)
		mustHold(t, "someone else during a big run", codexCall{program: "agent"}, codexPaceInterval-time.Second)
	})
}

func TestCodexPaceForgetsACallerThatLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withCodexPace(t)
		spendCodexBurst(t)
		replayed := codexCall{thread: "t1", body: `{"input":[{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := replayed.send(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the caller's deadline", err)
		}
		mustHold(t, "its second try", replayed, codexPaceInterval-time.Second)
	})
}

func TestCodexPaceKeeper(t *testing.T) {
	withCodexPace(t)
	asked, left := make(chan string, 1), make(chan struct{})
	keeper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if job := r.URL.Query().Get("job"); job != "waits" {
			asked <- r.URL.Path + " " + job
			w.WriteHeader(http.StatusNoContent)
			return
		}
		<-r.Context().Done()
		close(left)
	}))
	CodexPaceKeeper = keeper.URL

	if _, err := (codexCall{program: "some job"}).send(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := <-asked; got != "/v1/codex-pace some job" {
		t.Errorf("asked %q", got)
	}
	if !codexPace.due.IsZero() {
		t.Error("counted here as well")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := (codexCall{program: "waits"}).send(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the caller's deadline", err)
	}
	<-left

	keeper.Close()
	if _, err := (codexCall{}).send(context.Background()); err != nil {
		t.Fatal(err)
	}
	if codexPace.due.IsZero() {
		t.Error("nobody counted while the keeper was down")
	}
}
