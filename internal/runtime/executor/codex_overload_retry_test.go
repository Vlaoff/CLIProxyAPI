package executor

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestShortenCodexOverloadRetry(t *testing.T) {
	ShortenCodexOverloadWaits = true
	t.Cleanup(func() { ShortenCodexOverloadWaits = false })
	overload := `{"type":"error","error":{"message":"Our servers are currently overloaded.","type":"service_unavailable_error","code":"server_is_overloaded","headers":{"retry-after":"370","retry-after-ms":"370000"}},"sequence_number":3}`
	short := shortenCodexOverloadRetry([]byte(overload))
	if strings.Contains(string(short), "370") {
		t.Fatalf("long wait kept: %s", short)
	}
	err, ok := parseCodexWebsocketErrorWithCooling(short, false)
	var withRetry interface{ RetryAfter() *time.Duration }
	if !ok || !errors.As(err, &withRetry) || withRetry.RetryAfter() == nil {
		t.Fatalf("no retry hint: ok=%v err=%v", ok, err)
	}
	if wait := *withRetry.RetryAfter(); wait < 3*time.Second || wait > 6*time.Second {
		t.Fatalf("websocket wait = %v", wait)
	}
	streamErr := newCodexBootstrapOverloadErr(short)
	if streamErr.RetryAfter() == nil || *streamErr.RetryAfter() > 6*time.Second {
		t.Fatalf("stream wait = %v", streamErr.RetryAfter())
	}

	for _, kept := range []string{
		`{"type":"error","error":{"type":"usage_limit_reached","headers":{"retry-after":"370"}}}`,
		`{"type":"response.output_text.delta","delta":"{\"code\":\"server_is_overloaded\",\"retry-after\":\"370\"}"}`,
	} {
		if got := string(shortenCodexOverloadRetry([]byte(kept))); got != kept {
			t.Fatalf("changed %s to %s", kept, got)
		}
	}
}
