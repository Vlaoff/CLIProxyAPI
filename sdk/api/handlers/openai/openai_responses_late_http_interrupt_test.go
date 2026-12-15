package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The HTTP counterpart of TestResponsesLateInterruptDoesNotPoisonNextCreate: a
// credential without upstream websockets has no session socket that remembers
// ended responses, so the downstream session has to.
func TestResponsesLateInterruptAfterHTTPTurnIsIgnored(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var turns atomic.Int32
	r2Canceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := fmt.Sprintf("r%d", turns.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":%q}}\n\n", id)
		w.(http.Flusher).Flush()
		if id == "r2" {
			<-r.Context().Done()
			close(r2Canceled)
			return
		}
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"status\":\"completed\",\"output\":[]}}\n\n", id)
	}))
	defer upstream.Close()
	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	const authID = "late-http-interrupt"
	const model = "late-http-interrupt-model"
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID: authID, Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "synthetic-key", "base_url": upstream.URL},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	defer registry.GetGlobalRegistry().UnregisterClient(authID)
	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	defer downstream.Close()
	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	send := func(payload string) {
		t.Helper()
		if errWrite := client.WriteMessage(websocket.TextMessage, []byte(payload)); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	expect := func(event, id string) {
		t.Helper()
		_, payload, errRead := client.ReadMessage()
		if errRead != nil {
			t.Fatal(errRead)
		}
		if ojson.GetBytesNoCopy(payload, "type").String() != event || ojson.GetBytesNoCopy(payload, "response.id").String() != id {
			t.Fatalf("expected %s for %q, got %s", event, id, payload)
		}
	}
	create := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model)
	send(create)
	expect("response.created", "r1")
	expect("response.completed", "r1")
	send(`{"type":"response.interrupt","response_id":"unknown"}`)
	expect("error", "")
	// r1 is over: its interrupt is a no-op between turns and while r2 runs.
	send(`{"type":"response.interrupt","response_id":"r1"}`)
	send(create)
	expect("response.created", "r2")
	send(`{"type":"response.interrupt","response_id":"r1"}`)
	send(`{"type":"response.interrupt","response_id":"r2"}`)
	expect("response.incomplete", "r2")
	select {
	case <-r2Canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("active HTTP response was not canceled by its own interrupt")
	}
	// A repeated interrupt for the response just cut short is late too.
	send(`{"type":"response.interrupt","response_id":"r2"}`)
	send(create)
	expect("response.created", "r3")
	expect("response.completed", "r3")
}
