package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestStartsConversation(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		starts bool
	}{
		"codex first turn":       {`{"instructions":"a","input":[{"type":"message","role":"developer","content":[]},{"type":"message","role":"user","content":[]}]}`, true},
		"plain text input":       {`{"input":"hello"}`, true},
		"chat first turn":        {`{"messages":[{"role":"system","content":"a"},{"role":"user","content":"b"}]}`, true},
		"follows a response":     {`{"previous_response_id":"resp_1","input":[{"type":"message","role":"user","content":[]}]}`, false},
		"has an earlier answer":  {`{"input":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`, false},
		"has a tool result":      {`{"input":[{"role":"user","content":"a"},{"type":"function_call_output","output":"b"}]}`, false},
		"has a custom tool call": {`{"input":[{"role":"user","content":"a"},{"type":"custom_tool_call","name":"b"}]}`, false},
		"has earlier reasoning":  {`{"input":[{"type":"reasoning"},{"role":"user","content":"a"}]}`, false},
		"starts compacted":       {`{"input":[{"type":"compaction"},{"role":"user","content":"a"}]}`, false},
		"another shape":          {`{"contents":[]}`, false},
	} {
		if _, starts := startsConversation([]byte(tc.body)); starts != tc.starts {
			t.Errorf("%s: starts = %v, want %v", name, starts, tc.starts)
		}
	}
}

// Codex 0.179 has no instructions field: they are its first developer message, after the tools and before
// messages that differ in every session.
func TestStartsConversationReadsCodexInstructions(t *testing.T) {
	first := func(folder string) string {
		instructions, _ := startsConversation([]byte(`{"input":[{"type":"additional_tools","role":"developer","tools":[]},` +
			`{"type":"message","role":"developer","content":[{"type":"input_text","text":"You are Codex"}]},` +
			`{"type":"message","role":"developer","content":[{"type":"input_text","text":"Skills in ` + folder + `"}]},` +
			`{"type":"message","role":"user","content":[]}]}`))
		return instructions
	}
	if a, b := first("/a"), first("/b"); a == "" || a != b {
		t.Fatalf("two sessions of one job read as %q and %q", a, b)
	}
}

func withCodexPace(t *testing.T) {
	PaceNewCodexConversations = true
	codexPace.due = map[string]time.Time{}
	t.Cleanup(func() { PaceNewCodexConversations = false })
}

func sendNew(ctx context.Context, provider, instructions string) (time.Duration, error) {
	start := time.Now()
	err := paceNewCodexConversation(ctx, []string{provider}, cliproxyexecutor.Request{Model: "m"}, cliproxyexecutor.Options{
		Headers:         http.Header{"User-Agent": {"codex_exec/1"}, "X-Forwarded-For": {"100.64.0.1"}},
		OriginalRequest: []byte(`{"instructions":"` + instructions + `","input":"hello"}`),
	})
	return time.Since(start), err
}

func TestCodexPaceHoldsABurstAndLeavesOtherWorkAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withCodexPace(t)
		ctx := context.Background()
		for i := range codexPaceBurst {
			if held, _ := sendNew(ctx, "codex", "replay"); held != 0 {
				t.Fatalf("request %d of an ordinary burst was held %s", i+1, held)
			}
		}
		if held, _ := sendNew(ctx, "codex", "replay"); held != codexPaceInterval {
			t.Fatalf("the request after the burst was held %s, want %s", held, codexPaceInterval)
		}
		if held, _ := sendNew(ctx, "codex", "live assistant"); held != 0 {
			t.Fatalf("another job was held %s", held)
		}
		if held, _ := sendNew(ctx, "claude", "replay"); held != 0 {
			t.Fatalf("another provider was held %s", held)
		}
		time.Sleep(codexPaceBurst * codexPaceInterval)
		if held, _ := sendNew(ctx, "codex", "replay"); held != 0 {
			t.Fatalf("held %s after a quiet time", held)
		}
	})
}

func TestCodexPaceNeverHoldsLongerThanItsLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withCodexPace(t)
		const atOnce = 100
		held := make(chan time.Duration, atOnce)
		for range atOnce {
			go func() { d, _ := sendNew(context.Background(), "codex", "replay"); held <- d }()
		}
		for range atOnce {
			if d := <-held; d > codexPaceMaxWait {
				t.Fatalf("held %s, limit %s", d, codexPaceMaxWait)
			}
		}
	})
}

func TestCodexPaceGivesBackThePlaceOfACallerThatLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withCodexPace(t)
		for range codexPaceBurst {
			_, _ = sendNew(context.Background(), "codex", "replay")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := sendNew(ctx, "codex", "replay"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the caller's deadline", err)
		}
		if held, _ := sendNew(context.Background(), "codex", "replay"); held != codexPaceInterval-time.Second {
			t.Fatalf("held %s, want the place that was given back", held)
		}
	})
}
