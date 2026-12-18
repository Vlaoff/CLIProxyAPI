package executor

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"regexp"
)

// The upstream rejects requests at random with server_is_overloaded and asks for a 5-6 minute wait,
// while the same request often succeeds seconds later. Obeying it parks the credential here and the
// thread in Codex. The hint is shortened where the rejection is read, so the conductor's cooldown
// between retry rounds and the client both use the short one.
//
// ShortenCodexOverloadWaits is switched on once by cmd/server: upstream's own tests assert the long wait.
var ShortenCodexOverloadWaits bool

var (
	codexOverloadCode       = []byte(`"server_is_overloaded"`) // unescaped quotes: never text inside a model answer
	codexOverloadRetryAfter = regexp.MustCompile(`(?i)"(retry-after(?:-ms)?)"\s*:\s*(?:"[^"\\]*"|[0-9.]+)`)
)

func shortenCodexOverloadRetry(payload []byte) []byte {
	if !ShortenCodexOverloadWaits || !bytes.Contains(payload, codexOverloadCode) {
		return payload
	}
	seconds := 3 + rand.IntN(4) // spread out, so waiting threads do not all return at once
	return codexOverloadRetryAfter.ReplaceAllFunc(payload, func(match []byte) []byte {
		if bytes.Contains(bytes.ToLower(match), []byte("-ms")) {
			return fmt.Appendf(nil, `"retry-after-ms":"%d"`, seconds*1000)
		}
		return fmt.Appendf(nil, `"retry-after":"%d"`, seconds)
	})
}
