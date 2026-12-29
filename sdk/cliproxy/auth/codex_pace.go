package auth

import (
	"context"
	"fmt"
	"hash/maphash"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// OpenAI silently serves a subscription a much weaker model for about a day after a job has sent it hundreds of
// short unrelated conversations (18, 20 and 27 December 2026). Agents at full speed never look like that: they
// continue the conversations they have. So requests that start a conversation wait for their turn here.
//
// There is one count for every program, machine and hub, because the accounts behind it are the same. Nothing is
// let through early, whatever it says about itself: a count per job was passed on its first day by a test run that
// put each case in its instructions. Nothing is refused either, so that no caller has to know.
const (
	codexPaceBurst    = 30               // in six weeks ordinary work went over it once, by a minute
	codexPaceInterval = 10 * time.Second // then one every so often
	codexPaceMemory   = 24 * time.Hour   // how long a conversation stays known after its last request
)

// PaceNewCodexConversations is switched on once by cmd/server: upstream's own tests send bursts.
var PaceNewCodexConversations bool

// CodexPaceKeeper is the address of the hub that counts for this one. Empty: this hub counts by itself.
var CodexPaceKeeper string

var (
	codexPace  = codexPacer{served: map[string]time.Time{}}
	codexKnown = codexConversations{last: map[string]time.Time{}}
)

func paceNewCodexConversation(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
	if !PaceNewCodexConversations || !slices.Contains(providers, "codex") || isOpenAIImageExecutionOptions(opts) {
		return nil
	}
	body := opts.OriginalRequest
	if len(body) == 0 {
		body = req.Payload
	}
	current, continued := codexConversation(opts.Headers, body)
	if continued == "" || !codexKnown.has(continued) {
		job, start := codexPaceJob(opts.Headers), time.Now()
		if err := startCodexConversation(ctx, job); err != nil {
			log.Infof("codex pace: a new %s conversation left after %s (%s)", req.Model, time.Since(start).Round(time.Second), job)
			return err
		}
		if held := time.Since(start); held >= time.Second {
			log.Infof("codex pace: held a new %s conversation for %s (%s)", req.Model, held.Round(time.Second), job)
		}
	}
	codexKnown.add(current)
	return nil
}

// codexConversation names the conversation this request leaves behind, and the one it says it continues, if any.
// Agents name their thread. Without that name, a request continues a conversation only when everything before the
// model's last answer is a request that was already sent: a chat replayed from a file has earlier answers too.
func codexConversation(headers http.Header, body []byte) (current, continued string) {
	root := ojson.ParseBytes(body)
	items := root.Get("input")
	if !items.Exists() {
		items = root.Get("messages")
	}
	var sent maphash.Hash
	sent.SetSeed(codexConversationSeed)
	_, _ = sent.WriteString(root.Get("instructions").Raw + root.Get("system").Raw)
	answered, answering := root.Get("previous_response_id").String() != "", false
	if items.IsArray() {
		items.ForEach(func(_, item ojson.Result) bool {
			role, kind := item.Get("role").String(), item.Get("type").String()
			byModel := role == "assistant" || kind == "reasoning" || kind == "compaction" || strings.HasSuffix(kind, "_call")
			if byModel && !answering {
				continued = fmt.Sprint(sent.Sum64())
			}
			answering = byModel
			answered = answered || byModel || role == "tool" || strings.HasSuffix(kind, "_output")
			_, _ = sent.WriteString(item.Raw)
			return true
		})
	} else {
		_, _ = sent.WriteString(items.Raw)
	}
	for _, name := range []string{"Thread-Id", "Session-Id", "Session_id", "X-Claude-Code-Session-Id"} {
		if thread := headers.Get(name); thread != "" {
			if !answered {
				return "thread " + thread, ""
			}
			return "thread " + thread, "thread " + thread
		}
	}
	return fmt.Sprint(sent.Sum64()), continued
}

var codexConversationSeed = maphash.MakeSeed()

// codexConversations remembers which conversations have been let through.
type codexConversations struct {
	mu    sync.Mutex
	last  map[string]time.Time
	swept time.Time
}

func (c *codexConversations) has(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.last[name]) < codexPaceMemory
}

func (c *codexConversations) add(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	c.last[name] = now
	if now.Sub(c.swept) > time.Hour {
		c.swept = now
		for other, at := range c.last {
			if now.Sub(at) >= codexPaceMemory {
				delete(c.last, other)
			}
		}
	}
}

// codexPaceJob is one program on one machine. It only decides whose turn is next.
func codexPaceJob(headers http.Header) string {
	program, _, _ := strings.Cut(headers.Get("User-Agent"), "/")
	machine, _, _ := strings.Cut(headers.Get("X-Forwarded-For"), ",")
	return strings.TrimSpace(strings.TrimSpace(program) + " " + strings.TrimSpace(machine))
}

// The keeper may take minutes to answer. A dead one is noticed within half a minute, and no connection is left
// open: hub-update.sh takes an open connection for a request in progress.
var codexPaceClient = &http.Client{Transport: &http.Transport{
	DisableKeepAlives: true,
	DialContext: (&net.Dialer{
		Timeout:         2 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3},
	}).DialContext,
}}

func startCodexConversation(ctx context.Context, job string) error {
	if CodexPaceKeeper != "" {
		err := askCodexPaceKeeper(ctx, job)
		if err == nil || ctx.Err() != nil {
			return ctx.Err()
		}
		log.Warnf("codex pace: counting on this hub alone, the shared count does not answer: %v", err)
	}
	return WaitForCodexPace(ctx, job)
}

func askCodexPaceKeeper(ctx context.Context, job string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, CodexPaceKeeper+"/v1/codex-pace?job="+url.QueryEscape(job), nil)
	if err != nil {
		return err
	}
	response, err := codexPaceClient.Do(request)
	if err != nil {
		return err
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("it answered %s", response.Status)
	}
	return nil
}

// WaitForCodexPace returns when a new conversation may start, or when the caller has left.
func WaitForCodexPace(ctx context.Context, job string) error {
	return codexPace.wait(ctx, job)
}

// codexPacer lets conversations start at an even pace; being up to codexPaceBurst-1 intervals early is free.
type codexPacer struct {
	mu      sync.Mutex
	due     time.Time // of the next conversation, at an even pace
	waiting []*codexPaceTurn
	served  map[string]time.Time // when each job last had a turn
	alarm   *time.Timer
}

type codexPaceTurn struct {
	job  string
	come chan struct{}
}

func (p *codexPacer) wait(ctx context.Context, job string) error {
	turn := &codexPaceTurn{job: job, come: make(chan struct{})}
	p.mu.Lock()
	p.waiting = append(p.waiting, turn)
	p.next()
	p.mu.Unlock()
	select {
	case <-turn.come:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		defer p.mu.Unlock()
		p.waiting = slices.DeleteFunc(p.waiting, func(other *codexPaceTurn) bool { return other == turn })
		return ctx.Err()
	}
}

// next lets everyone start whose turn it is, and comes back when the next turn is due. The caller holds mu.
func (p *codexPacer) next() {
	const early = (codexPaceBurst - 1) * codexPaceInterval
	for now := time.Now(); len(p.waiting) > 0; {
		if idle := now.Add(-early); p.due.Before(idle) {
			p.due = idle
			clear(p.served)
		}
		if p.due.After(now) {
			if p.alarm == nil {
				p.alarm = time.AfterFunc(p.due.Sub(now), func() {
					p.mu.Lock()
					defer p.mu.Unlock()
					p.alarm = nil
					p.next()
				})
			}
			return
		}
		// The job that has waited longest for a turn goes first, so that a big run does not delay everyone else.
		turn := slices.MinFunc(p.waiting, func(a, b *codexPaceTurn) int { return p.served[a.job].Compare(p.served[b.job]) })
		p.waiting = slices.DeleteFunc(p.waiting, func(other *codexPaceTurn) bool { return other == turn })
		p.served[turn.job] = now
		p.due = p.due.Add(codexPaceInterval)
		close(turn.come)
	}
}
