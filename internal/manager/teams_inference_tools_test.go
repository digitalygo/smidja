package manager

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/privateconfig"
	"github.com/gorilla/websocket"
)

func (r *teamsRelayHTTPRemote) VerifyToolRequest(ctx context.Context, e envai.Event) (envai.ToolRequest, error) {
	return r.client.VerifyToolRequest(ctx, e)
}
func (r *teamsRelayHTTPRemote) VerifyScopedToolRequest(ctx context.Context, e envai.Event) (envai.ToolRequest, error) {
	return r.client.VerifyScopedToolRequest(ctx, e)
}
func (r *teamsRelayHTTPRemote) SubmitToolOutput(ctx context.Context, chat, call, output string, isError bool) error {
	return r.client.SubmitToolOutput(ctx, chat, call, output, isError)
}

func TestTeamsRelaySignedWriteAndModelContinuation(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(nil)
	encode := base64.RawURLEncoding.EncodeToString
	writable := runtime.GOOS == "linux"
	const args = `{"content":"package relay","path":"relay.go"}`
	const name = "write_workspace"
	const call = "relay-tool-1"
	const turn = "relay-turn"
	const model = "local-model"
	const prefix = "envai-teams:client-tool:scope:v1\nchat\n" + turn + "\n" + call + "\n" + name + "\n"
	legacy := encode(ed25519.Sign(private, []byte(call+"\n"+name+"\n"+args)))
	scoped := encode(ed25519.Sign(private, []byte(prefix+args)))
	proofReceived := make(chan string, 1)
	relayOutput := make(chan string, 1)
	toolReady := make(chan struct{})
	finalReady := make(chan struct{})
	base := &planHTTPUpstream{features: []string{envai.ClientInferenceRelayFeature}}
	writeEvents := func(w http.ResponseWriter, format string, values ...any) {
		fmt.Fprintf(w, "data: "+format+"\n\n", values...)
		if flush, ok := w.(http.Flusher); ok {
			flush.Flush()
		}
	}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Envai-Contract-Version", "3")
		switch {
		case r.URL.Path == "/.well-known/jwks.json":
			fmt.Fprintf(w, `{"keys":[{"kid":"test","kty":"OKP","crv":"Ed25519","alg":"EdDSA","x":%q}]}`, encode(public))
		case strings.HasSuffix(r.URL.Path, "/client-inference-live"):
			upgrader := websocket.Upgrader{}
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.Close()
			_ = ws.SetReadDeadline(time.Now().Add(6 * time.Second))
			var begin struct {
				Mode  string   `json:"mode"`
				Proof string   `json:"turn_proof"`
				Tools []string `json:"client_tools"`
			}
			if err = ws.ReadJSON(&begin); err != nil || begin.Mode != "live" || len(begin.Proof) != 64 || len(begin.Tools) != 1 || begin.Tools[0] != name {
				t.Errorf("wrong live begin: %+v %v", begin, err)
				return
			}
			proofReceived <- begin.Proof
			if err = ws.WriteJSON(map[string]any{"type": "accepted", "turn_id": turn}); err != nil {
				t.Error(err)
				return
			}
			infer := func(id string, messages []any) map[string]any {
				if e := ws.WriteJSON(map[string]any{"type": "infer", "id": id, "model": model, "messages": messages, "tools": []any{map[string]any{"name": name, "parameters": map[string]any{"type": "object"}}}}); e != nil {
					t.Error(e)
					return nil
				}
				for {
					var frame map[string]any
					if e := ws.ReadJSON(&frame); e != nil {
						t.Error(e)
						return nil
					}
					if frame["type"] != "delta" {
						return frame
					}
				}
			}
			messages := []any{map[string]any{"role": "user", "content": "Write a file"}}
			initial := infer("first", messages)
			calls, _ := initial["tool_calls"].([]any)
			if initial["type"] != "result" || len(calls) != 1 {
				t.Errorf("first inference did not request tool: %+v", initial)
				return
			}
			tool, ok := calls[0].(map[string]any)
			arguments, valid := tool["arguments"].(string)
			if !ok || !valid || arguments != args {
				t.Errorf("Teams expects a JSON-encoded argument string, got %+v", calls[0])
				return
			}
			close(toolReady)
			var output string
			select {
			case output = <-relayOutput:
			case <-r.Context().Done():
				return
			case <-time.After(4 * time.Second):
				t.Error("tool output did not arrive")
				return
			}
			messages = append(messages, map[string]any{"role": "assistant", "content": "", "tool_calls": calls}, map[string]any{"role": "tool", "content": output, "tool_call_id": "call_local|fc_local"})
			result := infer("second", messages)
			if result["type"] != "result" || result["text"] != "model reply after tool" {
				t.Errorf("continuation failed: %+v", result)
				return
			}
			close(finalReady)
			_, _, _ = ws.ReadMessage()
		case strings.HasSuffix(r.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			select {
			case <-toolReady:
			case <-r.Context().Done():
				return
			}
			writeEvents(w, `{"v":3,"id":"unrelated","seq":1,"ts":"2026-01-01T00:00:00Z","chat_id":"chat","turn_id":"another-turn","agent":{"instance_id":"root","role":"orchestrator"},"type":"agent.tool.request","data":{}}`)
			writeEvents(w, `{"v":3,"id":"e1","seq":2,"ts":"2026-01-01T00:00:00Z","chat_id":"chat","turn_id":%q,"agent":{"instance_id":"root","role":"orchestrator"},"type":"agent.tool.request","data":{"call_id":%q,"tool_name":%q,"kind":"client","args":%s,"signature":{"alg":"EdDSA","kid":"test","sig":%q,"scoped":{"version":1,"kid":"test","sig":%q}}}}`, turn, call, name, args, legacy, scoped)
			select {
			case <-finalReady:
			case <-r.Context().Done():
				return
			}
			writeEvents(w, `{"v":3,"id":"e2","seq":3,"ts":"2026-01-01T00:00:00Z","chat_id":"chat","turn_id":%q,"agent":{"instance_id":"root","role":"orchestrator"},"type":"agent.text.done","data":{"text":"Teams canonical reply"}}`, turn)
			writeEvents(w, `{"v":3,"id":"e3","seq":4,"ts":"2026-01-01T00:00:00Z","chat_id":"chat","turn_id":%q,"type":"turn.completed","data":{}}`, turn)
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/tool-output"):
			var output struct {
				Call    string `json:"call_id"`
				Output  string `json:"output"`
				IsError bool   `json:"is_error"`
			}
			if err := json.NewDecoder(r.Body).Decode(&output); err != nil || output.IsError == writable || output.Call != call || writable && !strings.Contains(output.Output, "package relay") || !writable && !strings.Contains(output.Output, "unsupported_platform") {
				t.Errorf("wrong tool result: %+v %v", output, err)
				w.WriteHeader(400)
				return
			}
			select {
			case proof := <-proofReceived:
				if r.Header.Get(envai.TurnProofHeader) != proof {
					t.Error("tool output was not bound to the live proof")
					w.WriteHeader(403)
					return
				}
			default:
				t.Error("live proof was never issued")
				w.WriteHeader(403)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			relayOutput <- output.Output
		default:
			base.handler(w, r)
		}
	}))
	t.Cleanup(httpServer.Close)
	client, err := envai.New(envai.Config{BaseURL: httpServer.URL, APIKey: "teams-key"})
	if err != nil {
		t.Fatal(err)
	}
	live := newFakeLivePlan(model)
	live.handler = func(index int, request *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error) {
		if len(request.Tools) != 1 || request.Tools[0].Name() != name {
			t.Errorf("tool descriptor missing: %d", len(request.Tools))
		}
		if index == 1 {
			return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Model: model, Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_local|fc_local", Name: name, Arguments: json.RawMessage(args)}}}, nil
		}
		if len(request.Messages) != 3 || request.Messages[2].ToolResult == nil || request.Messages[2].ToolResult.ToolCallID != "call_local|fc_local" {
			t.Errorf("model did not receive tool result: %+v", request.Messages)
		}
		return liveAssistantMessage("model reply after tool"), nil
	}
	workspace := t.TempDir()
	s := testServer(t, func(c *Config) {
		c.Remote = &teamsRelayHTTPRemote{&turnModelHTTPRemote{client: client}}
		c.WorkspaceID, c.CEOTeamID = "workspace", "ceo"
		c.LocalWorkspace, c.LocalFirstTeam = workspace, "local-team"
		c.ManagedTeams = map[string]privateconfig.Team{"local-team": {Name: "Local", Agents: []privateconfig.Agent{{Name: "Smidr", Instructions: "Work", Model: "original-project-model", ModelSource: "project", Tools: []string{"write"}}}}}
		c.ToolBindings = map[string]ToolBinding{name: {Name: "write"}}
		c.LivePlan, c.ChatGPTPlanRelay = live, true
	})
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"Write a file","source":"chatgpt_plan","model":"local-model","teams_relay":true,"teams_relay_write":true}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	saved := waitForSessionTurnStatus(t, s, session.ID, managerstate.Completed)
	if saved.Turn.PlanMode != planModeRelayWrite || saved.Turn.Output != "Teams canonical reply" {
		t.Fatalf("wrong turn: %+v", saved.Turn)
	}
	if content, err := os.ReadFile(filepath.Join(workspace, "relay.go")); writable && (err != nil || string(content) != "package relay") || !writable && !os.IsNotExist(err) {
		t.Fatalf("authorized workspace write failed: %q %v", content, err)
	}
}
