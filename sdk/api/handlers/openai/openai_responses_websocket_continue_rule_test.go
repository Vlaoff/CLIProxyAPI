package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	ojson "github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// audioRefusingExecutor refuses audio on auth-a every time, as an account without audio input does.
type audioRefusingExecutor struct {
	*websocketPinnedFailoverExecutor
}

func (e audioRefusingExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	if auth.ID != "auth-a" || !bytes.Contains(req.Payload, []byte("input_audio")) {
		return e.websocketPinnedFailoverExecutor.ExecuteStream(ctx, auth, req, opts)
	}
	e.mu.Lock()
	e.authIDs = append(e.authIDs, auth.ID)
	e.mu.Unlock()
	return nil, websocketPinnedFailoverStatusError{status: http.StatusBadRequest, msg: `{"error":{"code":"invalid_value","message":"Audio input is not supported by this model."}}`}
}

// A thread tied to one account must move to another when a "continue" rule matches its refusal, and
// must get the refusal itself, not an endless replay, when there is no other account.
func TestResponsesWebsocketPinnedContinueRuleSwitchesCredential(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name        string
		auths       []string
		incremental bool
		want        []string
	}{
		{name: "continuation is replayed on another account", auths: []string{"auth-a", "auth-b"}, incremental: true, want: []string{"auth-a", "auth-a", "auth-a", "auth-b"}},
		{name: "full request moves in place", auths: []string{"auth-a", "auth-b"}, want: []string{"auth-a", "auth-a", "auth-b"}},
		{name: "no other account", auths: []string{"auth-a"}, incremental: true, want: []string{"auth-a", "auth-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "continue-rule-" + strings.ReplaceAll(tc.name, " ", "-")
			executor := audioRefusingExecutor{&websocketPinnedFailoverExecutor{}}
			manager := coreauth.NewManager(nil, &orderedWebsocketSelector{order: tc.auths}, nil)
			manager.SetConfig(&config.Config{OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
				executor.Identifier(): {{Status: http.StatusBadRequest, Match: []string{"Audio input is not supported by this model"}, Action: coreauth.RequestScopedActionContinue}},
			}})
			manager.RegisterExecutor(executor)
			for _, id := range tc.auths {
				if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: executor.Identifier(), Status: coreauth.StatusActive, Attributes: map[string]string{"websockets": "true", coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(id, executor.Identifier(), []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			router := gin.New()
			router.GET("/ws", NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)).ResponsesWebsocket)
			server := httptest.NewServer(router)
			defer server.Close()

			dial := func() *websocket.Conn {
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				return conn
			}
			send := func(conn *websocket.Conn, request string) (string, error) {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
					t.Fatal(err)
				}
				_, payload, err := conn.ReadMessage()
				return ojson.GetBytesNoCopy(payload, "type").String(), err
			}

			full := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1"}]}`, model)
			conn := dial()
			if got, err := send(conn, full); err != nil || got != wsEventTypeCompleted {
				t.Fatalf("first turn = %q, %v", got, err)
			}
			audio := `{"type":"message","id":"msg-2","role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,AA=="}]}`
			fullWithAudio := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[%s]}`, model, audio)
			second := fullWithAudio
			if tc.incremental {
				second = fmt.Sprintf(`{"type":"response.create","previous_response_id":"resp-auth-a-1","input":[%s]}`, audio)
			}
			got, err := send(conn, second)
			switch {
			case len(tc.auths) == 1:
				if err != nil || got != wsEventTypeError {
					t.Fatalf("second turn = %q, %v, want the refusal", got, err)
				}
			case tc.incremental:
				var closed *websocket.CloseError
				if !errors.As(err, &closed) || closed.Text != wsHTTPReplayRequiredCloseReason {
					t.Fatalf("second turn = %q, %v, want a replay close", got, err)
				}
				if got, err = send(dial(), fullWithAudio); err != nil || got != wsEventTypeCompleted {
					t.Fatalf("replay = %q, %v", got, err)
				}
			default:
				if err != nil || got != wsEventTypeCompleted {
					t.Fatalf("second turn = %q, %v", got, err)
				}
			}
			if ids := executor.AuthIDs(); !slices.Equal(ids, tc.want) {
				t.Fatalf("accounts = %v, want %v", ids, tc.want)
			}
		})
	}
}
