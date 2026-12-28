package auth

import (
	"context"
	"hash/fnv"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// OpenAI silently serves a subscription a much weaker model for about a day after a job has sent it hundreds of
// short unrelated conversations (18, 20 and 27 December 2026). Agents at full speed never look like that: they
// continue the conversations they have. So only requests that start a conversation are paced here, and they are
// held rather than refused, so that no caller has to know.
//
// Each job has its own pace, a job being one program on one machine with one set of instructions: a replay of
// thousands of test cases must not delay the live assistant that shares its access key.
const (
	codexPaceBurst    = 30               // three weeks of ordinary work never needed more at once
	codexPaceInterval = 10 * time.Second // then one every so often
	// Callers give up after two minutes and need some of that for the answer. A request that would wait longer
	// goes through after this wait: a job that waits for its answers is still slowed by it.
	codexPaceMaxWait = time.Minute
)

// PaceNewCodexConversations is switched on once by cmd/server: upstream's own tests send bursts.
var PaceNewCodexConversations bool

var codexPace = codexPacer{due: map[string]time.Time{}}

// codexPacer remembers, per job, when its next conversation is due at an even pace. Being up to
// codexPaceBurst-1 intervals early is free.
type codexPacer struct {
	mu  sync.Mutex
	due map[string]time.Time
}

const codexPaceAllowance = (codexPaceBurst - 1) * codexPaceInterval

// reserve returns how long to wait, and gives the place back when the caller leaves before its turn.
func (p *codexPacer) reserve(job string, now time.Time) (wait time.Duration, giveBack func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := now.Add(-codexPaceAllowance)
	due, known := p.due[job]
	if !known {
		for other, at := range p.due {
			if at.Before(idle) {
				delete(p.due, other)
			}
		}
	}
	if due.Before(idle) {
		due = idle
	}
	wait = max(0, due.Sub(now))
	if wait > codexPaceMaxWait {
		return codexPaceMaxWait, func() {}
	}
	p.due[job] = due.Add(codexPaceInterval)
	return wait, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.due[job] = p.due[job].Add(-codexPaceInterval)
	}
}

func paceNewCodexConversation(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
	if !PaceNewCodexConversations || !slices.Contains(providers, "codex") || isOpenAIImageExecutionOptions(opts) {
		return nil
	}
	body := opts.OriginalRequest
	if len(body) == 0 {
		body = req.Payload
	}
	instructions, starts := startsConversation(body)
	if !starts {
		return nil
	}
	job := codexPaceJob(opts.Headers, instructions)
	wait, giveBack := codexPace.reserve(job, time.Now())
	if wait == 0 {
		return nil
	}
	log.Infof("codex pace: holding a new %s conversation for %s (%s)", req.Model, wait.Round(time.Second), job)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		giveBack()
		return ctx.Err()
	}
}

// startsConversation reports whether the request holds nothing the model said or did before, and returns its
// instructions. It reads the Responses and the Chat Completions shape; anything else is left alone.
func startsConversation(body []byte) (instructions string, starts bool) {
	root := ojson.ParseBytes(body)
	if root.Get("previous_response_id").String() != "" {
		return "", false
	}
	instructions = root.Get("instructions").String()
	items := root.Get("input")
	if !items.Exists() {
		items = root.Get("messages")
	}
	if !items.IsArray() {
		return instructions, items.String() != ""
	}
	starts = true
	items.ForEach(func(_, item ojson.Result) bool {
		role, kind := item.Get("role").String(), item.Get("type").String()
		if instructions == "" && (role == "system" || role == "developer") {
			instructions = item.Get("content").Raw
		}
		starts = role != "assistant" && role != "tool" && kind != "reasoning" && kind != "compaction" &&
			!strings.HasSuffix(kind, "_call") && !strings.HasSuffix(kind, "_output")
		return starts
	})
	return instructions, starts
}

func codexPaceJob(headers http.Header, instructions string) string {
	program, _, _ := strings.Cut(headers.Get("User-Agent"), "/")
	machine, _, _ := strings.Cut(headers.Get("X-Forwarded-For"), ",")
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(instructions))
	return strings.TrimSpace(program) + " " + strings.TrimSpace(machine) + " " + strconv.FormatUint(uint64(hash.Sum32()), 16)
}
