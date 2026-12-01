package envai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/planinference"
)

type inferenceDriver struct {
	mu       sync.Mutex
	requests []*agent.TurnRequest
	handler  func(ctx context.Context, req *agent.TurnRequest, onText func(string), call int) (*agent.AssistantMessage, error)
}

func (d *inferenceDriver) StreamTurn(ctx context.Context, req *agent.TurnRequest, onText func(string), _ func(string)) (*agent.AssistantMessage, error) {
	d.mu.Lock()
	d.requests = append(d.requests, req)
	call := len(d.requests)
	handler := d.handler
	d.mu.Unlock()
	if handler != nil {
		return handler(ctx, req, onText, call)
	}
	return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "ok"}}, StopReason: "stop", Usage: agent.Usage{Input: 1, Output: 1}}, nil
}

func (d *inferenceDriver) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.requests)
}

func (d *inferenceDriver) request(i int) *agent.TurnRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.requests[i]
}

func inferenceAdapter(t *testing.T, driver *inferenceDriver) *planinference.Adapter {
	t.Helper()
	adapter, err := planinference.New(driver, []planinference.CatalogEntry{{Model: "gpt-5"}}, planinference.WithSessionProvider(func(context.Context) (planinference.Session, error) {
		return planinference.Session{Present: true, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}))
	if err != nil {
		t.Fatalf("New adapter: %v", err)
	}
	return adapter
}

func inferenceFixture(t *testing.T, wsHandler func(conn *websocket.Conn)) (*Client, *int) {
	t.Helper()
	dials := 0
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}})
			return
		}
		if r.URL.Path != "/api/v1/atp/v3/chats/chat/client-inference" {
			t.Error("unexpected path", r.URL.Path)
			return
		}
		dials++
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error("upgrade", err)
			return
		}
		defer conn.Close()
		wsHandler(conn)
	})
	return client, &dials
}

func wsReadRaw(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetReadDeadline(time.Time{})
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("server read: %v", err)
	}
	return raw
}

func wsWrite(t *testing.T, conn *websocket.Conn, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal server frame: %v", err)
	}
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetWriteDeadline(time.Time{})
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatalf("server write: %v", err)
	}
}

func wsReadJSON(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	raw := wsReadRaw(t, conn)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("server frame is not JSON: %v (%s)", err, string(raw))
	}
	return out
}

func TestStartClientInferenceTextTurnAndExactBegin(t *testing.T) {
	driver := &inferenceDriver{handler: func(_ context.Context, _ *agent.TurnRequest, onText func(string), _ int) (*agent.AssistantMessage, error) {
		if onText != nil {
			onText("plan ")
		}
		return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "plan ready"}}, StopReason: "stop", Usage: agent.Usage{Input: 3, Output: 2}}, nil
	}}
	adapter := inferenceAdapter(t, driver)
	resultSeen := make(chan struct{})
	serverDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		begin := wsReadRaw(t, conn)
		if string(begin) != `{"type":"begin","mode":"simulation","message":"hello","root_source":"project"}` {
			t.Error("begin binary identity mismatch", string(begin))
		}
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		parameters := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-1", "model": "gpt-5",
			"messages": []map[string]any{
				{"role": "system", "content": "sys1"},
				{"role": "system", "content": "sys2"},
				{"role": "user", "content": "hello"},
			},
			"tools": []map[string]any{{"name": "read", "description": "read a file", "parameters": parameters}},
		})
		delta := wsReadJSON(t, conn)
		if delta["type"] != "delta" || delta["id"] != "infer-1" || delta["delta"] != "plan " {
			t.Error("delta mismatch", delta)
		}
		if len(delta) != 3 {
			t.Error("delta has extra fields", delta)
		}
		rawResult := wsReadRaw(t, conn)
		var result map[string]any
		if err := json.Unmarshal(rawResult, &result); err != nil {
			t.Error(err)
			return
		}
		if result["type"] != "result" || result["id"] != "infer-1" || result["text"] != "plan ready" || result["input_tokens"] != float64(3) || result["output_tokens"] != float64(2) {
			t.Error("result mismatch", result)
		}
		if len(result) != 6 {
			t.Error("result has extra fields", result)
		}
		for _, leaked := range []string{"test-key", "session", "account", "responseId", "requestedModel"} {
			if strings.Contains(string(rawResult), leaked) {
				t.Error("result leaks", leaked, string(rawResult))
			}
		}
		close(resultSeen)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, err := conn.ReadMessage()
		if err == nil {
			t.Error("expected connection close after context cancel")
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
	if err != nil || turn.TurnID != "turn-1" {
		t.Fatal(turn, err)
	}
	select {
	case <-resultSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for result")
	}
	if driver.callCount() != 1 {
		t.Fatal("driver calls", driver.callCount())
	}
	req := driver.request(0)
	if req.System != "sys1\n\nsys2" {
		t.Error("system composition", req.System)
	}
	if len(req.Messages) != 1 || req.Messages[0].User == nil || string(req.Messages[0].User.Content) != `"hello"` {
		t.Error("user message conversion", req.Messages)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name() != "read" || string(req.Tools[0].Schema()) != `{"type":"object","properties":{"path":{"type":"string"}}}` {
		t.Error("tool conversion", req.Tools)
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server close")
	}
}

func TestStartClientInferenceExactBeginWithRootModel(t *testing.T) {
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	client, dials := inferenceFixture(t, func(conn *websocket.Conn) {
		begin := wsReadRaw(t, conn)
		if string(begin) != `{"type":"begin","mode":"simulation","message":"hi","root_source":"chatgpt_plan","root_model":"gpt-5"}` {
			t.Error("begin with root model mismatch", string(begin))
		}
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-2"})
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hi", RootSource: "chatgpt_plan", RootModel: "gpt-5"}, adapter)
	if err != nil || turn.TurnID != "turn-2" {
		t.Fatal(turn, err)
	}
	if *dials != 1 {
		t.Fatal("dials", *dials)
	}
}

func TestStartClientInferenceAdmissionErrorNoRetry(t *testing.T) {
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	client, dials := inferenceFixture(t, func(conn *websocket.Conn) {
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "error", "code": "session_unavailable"})
	})
	_, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
	if err == nil || !strings.Contains(err.Error(), "session_unavailable") {
		t.Fatal(err)
	}
	if strings.Contains(err.Error(), "test-key") {
		t.Fatal("error leaked key", err)
	}
	if *dials != 1 {
		t.Fatal("retry dials", *dials)
	}
	if driver.callCount() != 0 {
		t.Fatal("driver called on admission error")
	}
}

func TestStartClientInferenceHandshakeRejectsRedirectAndNon101(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusOK, http.StatusUnauthorized} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			dials := 0
			driver := &inferenceDriver{}
			adapter := inferenceAdapter(t, driver)
			client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/capabilities") {
					json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{clientInferenceSimulationFeature}})
					return
				}
				dials++
				w.Header().Set("X-Envai-Contract-Version", "3")
				w.WriteHeader(status)
				fmt.Fprint(w, `{"code":"rejected","message":"no"}`)
			})
			_, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
			if err == nil {
				t.Fatal("expected handshake rejection")
			}
			if strings.Contains(err.Error(), "test-key") {
				t.Fatal("error leaked key", err)
			}
			if dials != 1 {
				t.Fatal("dials", dials)
			}
		})
	}
}

func TestStartClientInferenceRejectsContractMismatch(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{clientInferenceSimulationFeature}})
			return
		}
		w.Header().Set("X-Envai-Contract-Version", "2")
		conn, err := upgrader.Upgrade(w, r, http.Header{"X-Envai-Contract-Version": []string{"2"}})
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	if _, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); !errors.Is(err, ErrContractMismatch) {
		t.Fatal(err)
	}
}

func TestStartClientInferenceRequiresFeatureAndValidInput(t *testing.T) {
	dials := 0
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model"}})
			return
		}
		dials++
		t.Error("unexpected WS dial", r.URL.Path)
	})
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	if _, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); !errors.Is(err, ErrUnsupportedFeature) {
		t.Fatal(err)
	}
	if dials != 0 {
		t.Fatal("dials after missing feature", dials)
	}
	good := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{clientInferenceSimulationFeature}})
			return
		}
		dials++
	})
	goodAdapter := inferenceAdapter(t, driver)
	for _, input := range []ClientInferenceInput{
		{Message: "", RootSource: "project"},
		{Message: "hello", RootSource: "unknown"},
		{Message: "hello", RootSource: "project", RootModel: " bad"},
	} {
		if _, err := good.StartClientInference(context.Background(), "chat", input, goodAdapter); err == nil {
			t.Fatal(input)
		}
	}
	if _, err := good.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, nil); err == nil {
		t.Fatal("nil adapter accepted")
	}
	if dials != 0 {
		t.Fatal("dials after invalid input", dials)
	}
}

func TestStartClientInferencePerConnectionCancel(t *testing.T) {
	driver := &inferenceDriver{handler: func(ctx context.Context, req *agent.TurnRequest, _ func(string), _ int) (*agent.AssistantMessage, error) {
		var text string
		if len(req.Messages) > 0 && req.Messages[0].User != nil {
			text = string(req.Messages[0].User.Content)
		}
		if strings.Contains(text, "block") {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "second done"}}, StopReason: "stop", Usage: agent.Usage{Input: 1, Output: 1}}, nil
	}}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	workDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-cancel"})
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-1", "model": "gpt-5",
			"messages": []map[string]any{{"role": "user", "content": "block please"}},
			"tools":    []map[string]any{},
		})
		time.Sleep(100 * time.Millisecond)
		wsWrite(t, conn, map[string]any{"type": "cancel", "id": "infer-1"})
		frame := wsReadJSON(t, conn)
		if frame["type"] != "error" || frame["id"] != "infer-1" || frame["code"] != "cancelled" {
			t.Error("cancelled frame mismatch", frame)
		}
		if len(frame) != 3 {
			t.Error("cancelled frame has extra fields", frame)
		}
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-2", "model": "gpt-5",
			"messages": []map[string]any{{"role": "user", "content": "second"}},
			"tools":    []map[string]any{},
		})
		result := wsReadJSON(t, conn)
		if result["type"] != "result" || result["id"] != "infer-2" || result["text"] != "second done" {
			t.Error("second result mismatch", result)
		}
		close(workDone)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, err := conn.ReadMessage()
		if err == nil {
			t.Error("expected close after parent cancel")
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
	if err != nil || turn.TurnID != "turn-cancel" {
		t.Fatal(turn, err)
	}
	select {
	case <-workDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancel work")
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out; cancel the parent context to close the connection")
	}
}

func TestStartClientInferenceToolFollowupPayload(t *testing.T) {
	driver := &inferenceDriver{handler: func(_ context.Context, _ *agent.TurnRequest, _ func(string), call int) (*agent.AssistantMessage, error) {
		if call == 1 {
			return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_123|fc_1", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)}}, StopReason: "toolUse", Usage: agent.Usage{Input: 2, Output: 1}}, nil
		}
		return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "done"}}, StopReason: "stop", Usage: agent.Usage{Input: 2, Output: 1}}, nil
	}}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	workDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-tool"})
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-1", "model": "gpt-5",
			"messages": []map[string]any{{"role": "user", "content": "read it"}},
			"tools":    []map[string]any{{"name": "read", "description": "read", "parameters": json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
		})
		raw := wsReadRaw(t, conn)
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Error(err)
			return
		}
		if result["type"] != "result" || result["id"] != "infer-1" {
			t.Error("tool result header", result)
		}
		calls, ok := result["tool_calls"].([]any)
		if !ok || len(calls) != 1 {
			t.Error("tool_calls", result)
			return
		}
		call, _ := calls[0].(map[string]any)
		if call["id"] != "call_123|fc_1" || call["name"] != "read" {
			t.Error("tool call identity", call)
		}
		args, _ := call["arguments"].(map[string]any)
		if args["path"] != "a.go" {
			t.Error("tool arguments", call)
		}
		if strings.Contains(string(raw), "test-key") {
			t.Error("tool result leaked key")
		}
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-2", "model": "gpt-5",
			"messages": []any{
				map[string]any{"role": "user", "content": "read it"},
				map[string]any{"role": "assistant", "content": "", "tool_calls": []map[string]any{{"id": "call_123|fc_1", "name": "read", "arguments": `{"path":"a.go"}`}}},
				map[string]any{"role": "tool", "content": "file contents", "tool_call_id": "call_123|fc_1"},
			},
			"tools": []map[string]any{{"name": "read", "description": "read", "parameters": json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
		})
		result2 := wsReadJSON(t, conn)
		if result2["type"] != "result" || result2["id"] != "infer-2" || result2["text"] != "done" {
			t.Error("followup result", result2)
		}
		close(workDone)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
	if err != nil || turn.TurnID != "turn-tool" {
		t.Fatal(turn, err)
	}
	select {
	case <-workDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tool work")
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tool followup")
	}
	if driver.callCount() != 2 {
		t.Fatal("driver calls", driver.callCount())
	}
	second := driver.request(1)
	if len(second.Messages) != 3 {
		t.Fatal("followup messages", second.Messages)
	}
	if second.Messages[1].Assistant == nil || len(second.Messages[1].Assistant.Content) != 1 || second.Messages[1].Assistant.Content[0].ID != "call_123|fc_1" || string(second.Messages[1].Assistant.Content[0].Arguments) != `{"path":"a.go"}` {
		t.Error("previous tool conversion", second.Messages[1])
	}
	if second.Messages[2].ToolResult == nil || second.Messages[2].ToolResult.ToolCallID != "call_123|fc_1" || len(second.Messages[2].ToolResult.Content) != 1 || second.Messages[2].ToolResult.Content[0].Text != "file contents" {
		t.Error("tool result conversion", second.Messages[2])
	}
}

func TestStartClientInferenceRejectsMalformedHistory(t *testing.T) {
	cases := []struct {
		name     string
		messages json.RawMessage
	}{
		{"unknownRole", json.RawMessage(`[{"role":"developer","content":"x"}]`)},
		{"imageContent", json.RawMessage(`[{"role":"user","content":[{"type":"image_url","image_url":"x"}]}]`)},
		{"fileContent", json.RawMessage(`[{"role":"user","content":[{"type":"file","file":"x"}]}]`)},
		{"malformedArgs", json.RawMessage(`[{"role":"assistant","content":"","tool_calls":[{"id":"call_1","name":"read","arguments":"not-json"}]}]`)},
		{"malformedArgsNumber", json.RawMessage(`[{"role":"assistant","content":"","tool_calls":[{"id":"call_1","name":"read","arguments":42}]}]`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			driver := &inferenceDriver{}
			adapter := inferenceAdapter(t, driver)
			serverDone := make(chan struct{})
			workDone := make(chan struct{})
			client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
				defer close(serverDone)
				_ = wsReadRaw(t, conn)
				wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-bad"})
				wsWrite(t, conn, map[string]any{
					"type": "infer", "id": "infer-bad", "model": "gpt-5",
					"messages": tc.messages,
					"tools":    []any{map[string]any{"name": "read", "description": "read", "parameters": json.RawMessage(`{"type":"object"}`)}},
				})
				frame := wsReadJSON(t, conn)
				if frame["type"] != "error" || frame["id"] != "infer-bad" || frame["code"] != "invalid_request" {
					t.Error("expected invalid_request error", frame)
				}
				close(workDone)
				conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, _, _ = conn.ReadMessage()
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
				t.Fatal(err)
			}
			select {
			case <-workDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for malformed work")
			}
			cancel()
			select {
			case <-serverDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for malformed history handling")
			}
			if driver.callCount() != 0 {
				t.Fatal("driver called for malformed history")
			}
		})
	}
}

func TestStartClientInferenceAdapterErrorCodeMapping(t *testing.T) {
	driver := &inferenceDriver{handler: func(_ context.Context, _ *agent.TurnRequest, _ func(string), _ int) (*agent.AssistantMessage, error) {
		return nil, planinference.ErrModelUnavailable
	}}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	workDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-err"})
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-err", "model": "gpt-5",
			"messages": []any{map[string]any{"role": "user", "content": "hello"}},
			"tools":    []any{},
		})
		frame := wsReadJSON(t, conn)
		if frame["type"] != "error" || frame["id"] != "infer-err" || frame["code"] != "model_unavailable" {
			t.Error("error mapping", frame)
		}
		if len(frame) != 3 {
			t.Error("error frame has extra fields", frame)
		}
		close(workDone)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
		t.Fatal(err)
	}
	select {
	case <-workDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for adapter error")
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for adapter error close")
	}
}

func TestStartClientInferenceRejectsOversizedFrame(t *testing.T) {
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-big"})
		big := strings.Repeat("x", maximumResponseBytes+1024)
		payload, _ := json.Marshal(map[string]any{
			"type": "infer", "id": "infer-big", "model": "gpt-5",
			"messages": []any{map[string]any{"role": "user", "content": big}},
			"tools":    []any{},
		})
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_ = conn.WriteMessage(websocket.TextMessage, payload)
		conn.SetWriteDeadline(time.Time{})
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, err := conn.ReadMessage()
		if err == nil {
			t.Error("expected oversized frame to close the connection")
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for oversized rejection")
	}
	if driver.callCount() != 0 {
		t.Fatal("driver called for oversized frame")
	}
}

func TestStartClientInferenceConcurrentRequests(t *testing.T) {
	driver := &inferenceDriver{handler: func(_ context.Context, req *agent.TurnRequest, _ func(string), _ int) (*agent.AssistantMessage, error) {
		time.Sleep(50 * time.Millisecond)
		var text string
		if len(req.Messages) > 0 && req.Messages[0].User != nil {
			text = string(req.Messages[0].User.Content)
		}
		return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "reply" + text}}, StopReason: "stop", Usage: agent.Usage{Input: 1, Output: 1}}, nil
	}}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	workDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-concurrent"})
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-a", "model": "gpt-5",
			"messages": []any{map[string]any{"role": "user", "content": "a"}},
			"tools":    []any{},
		})
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-b", "model": "gpt-5",
			"messages": []any{map[string]any{"role": "user", "content": "b"}},
			"tools":    []any{},
		})
		seen := map[string]bool{}
		for i := 0; i < 2; i++ {
			frame := wsReadJSON(t, conn)
			if frame["type"] != "result" {
				t.Error("expected result", frame)
			}
			id, _ := frame["id"].(string)
			seen[id] = true
		}
		if !seen["infer-a"] || !seen["infer-b"] {
			t.Error("concurrent results", seen)
		}
		close(workDone)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
		t.Fatal(err)
	}
	select {
	case <-workDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent work")
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent requests")
	}
}

func TestClientInferenceHelpers(t *testing.T) {
	if err := verifyHandshakeProtocol(nil); err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{Header: http.Header{"X-Envai-Protocol-Version": []string{"2"}}}
	if !errors.Is(verifyHandshakeProtocol(resp), ErrContractMismatch) {
		t.Fatal("protocol version mismatch")
	}
	resp = &http.Response{Header: http.Header{"X-Envai-Contract-Version": []string{"3", "3"}}}
	if !errors.Is(verifyHandshakeProtocol(resp), ErrContractMismatch) {
		t.Fatal("duplicate contract header")
	}
	resp = &http.Response{Header: http.Header{"X-Envai-Contract-Version": []string{"3"}}}
	if err := verifyHandshakeProtocol(resp); err != nil {
		t.Fatal(err)
	}
	if code, message := handshakeErrorPayload(nil); code != "" || message != "" {
		t.Fatal(code, message)
	}
	resp = &http.Response{Header: http.Header{}, Body: http.NoBody}
	if code, message := handshakeErrorPayload(resp); code != "" || message != "" {
		t.Fatal(code, message)
	}
	empty := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
	if code, message := handshakeErrorPayload(empty); code != "" || message != "" {
		t.Fatal(code, message)
	}
	malformed := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader("not-json"))}
	if code, message := handshakeErrorPayload(malformed); code != "" || message != "" {
		t.Fatal(code, message)
	}
	nested := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"nested_code","message":"nested"}}`))}
	if code, message := handshakeErrorPayload(nested); code != "nested_code" || message != "nested" {
		t.Fatal(code, message)
	}
	client := &Client{baseURL: "https://example.com"}
	url, err := client.clientInferenceURL("chat%20x")
	if err != nil || url != "wss://example.com/api/v1/atp/v3/chats/chat%20x/client-inference" {
		t.Fatal(url, err)
	}
	client.baseURL = "http://127.0.0.1:1234"
	url, err = client.clientInferenceURL("chat")
	if err != nil || url != "ws://127.0.0.1:1234/api/v1/atp/v3/chats/chat/client-inference" {
		t.Fatal(url, err)
	}
	client.baseURL = "ftp://example.com"
	if _, err := client.clientInferenceURL("chat"); err == nil {
		t.Fatal("expected invalid scheme")
	}
	client.baseURL = "%"
	if _, err := client.clientInferenceURL("chat"); err == nil {
		t.Fatal("expected invalid base URL")
	}
	for _, tc := range []struct {
		raw  string
		want string
		ok   bool
	}{
		{`"hello"`, "hello", true},
		{`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, "ab", true},
		{`[{"type":"image_url","image_url":"x"}]`, "", false},
		{`42`, "", false},
		{``, "", false},
		{`[]`, "", false},
		{`null`, "", false},
		{`[{"type":"text"}]`, "", false},
		{`[{"type":"text","text":"x"}`, "", false},
	} {
		got, err := clientInferenceContentText(json.RawMessage(tc.raw))
		if tc.ok && (err != nil || got != tc.want) {
			t.Fatal(tc.raw, got, err)
		}
		if !tc.ok && err == nil {
			t.Fatal(tc.raw, "expected error")
		}
	}
	for _, tc := range []struct {
		raw string
		ok  bool
	}{
		{`{"path":"a"}`, true},
		{`"{\"path\":\"a\"}"`, true},
		{`42`, false},
		{`"not-json"`, false},
		{`[]`, false},
		{``, false},
		{`{"path":}`, false},
	} {
		if _, err := clientInferenceArguments(json.RawMessage(tc.raw)); tc.ok != (err == nil) {
			t.Fatal(tc.raw, err)
		}
	}
}

func TestClientInferenceConvertRejects(t *testing.T) {
	for _, frame := range []clientInferenceServerFrame{
		{ID: "1", Model: "gpt-5", Messages: []clientInferenceMessage{{Role: "system", Content: json.RawMessage(`"x"`), ToolCalls: []clientInferenceToolCallIn{{ID: "c", Name: "read", Arguments: json.RawMessage(`{}`)}}}}},
		{ID: "1", Model: "gpt-5", Messages: []clientInferenceMessage{{Role: "user", Content: json.RawMessage(`"x"`), ToolCallID: "c"}}},
		{ID: "1", Model: "gpt-5", Messages: []clientInferenceMessage{{Role: "assistant", Content: json.RawMessage(`"x"`), ToolCallID: "c"}}},
		{ID: "1", Model: "gpt-5", Messages: []clientInferenceMessage{{Role: "tool", Content: json.RawMessage(`"x"`)}}},
		{ID: "1", Model: "gpt-5", Messages: []clientInferenceMessage{{Role: "user", Content: json.RawMessage(`"x"`)}, {Role: "assistant", Content: json.RawMessage(`""`), ToolCalls: []clientInferenceToolCallIn{{ID: "", Name: "read", Arguments: json.RawMessage(`{}`)}}}}},
		{ID: "1", Model: "gpt-5", Messages: []clientInferenceMessage{{Role: "user", Content: json.RawMessage(`"x"`)}}, Tools: []clientInferenceTool{{Name: ""}}},
	} {
		if _, err := convertClientInferenceRequest(frame); err == nil {
			t.Fatal(frame)
		}
	}
	request, err := convertClientInferenceRequest(clientInferenceServerFrame{ID: "1", Model: "gpt-5", Messages: []clientInferenceMessage{{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)}}})
	if err != nil || len(request.Messages) != 1 || request.Messages[0].User == nil || string(request.Messages[0].User.Content) != `"hi"` {
		t.Fatal(request, err)
	}
}

func TestStartClientInferenceHandshakeEdgeCases(t *testing.T) {
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {})
	if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := client.StartClientInference(context.Background(), "a/b", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err == nil {
		t.Fatal("expected invalid chat ID")
	}
	if _, err := client.StartClientInference(nil, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err == nil {
		t.Fatal("expected nil context error")
	}
	noTurn := inferenceAdapter(t, driver)
	clientNoTurn, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted"})
	})
	if _, err := clientNoTurn.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, noTurn); err == nil {
		t.Fatal("expected missing turn ID error")
	}
	unexpected := inferenceAdapter(t, driver)
	clientUnexpected, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "infer", "id": "x", "model": "gpt-5"})
	})
	if _, err := clientUnexpected.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, unexpected); err == nil {
		t.Fatal("expected unexpected frame error")
	}
	closed := inferenceAdapter(t, driver)
	clientClosed, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		_ = wsReadRaw(t, conn)
	})
	if _, err := clientClosed.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, closed); err == nil {
		t.Fatal("expected read error after close")
	}
	noCode := inferenceAdapter(t, driver)
	clientNoCode, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "error"})
	})
	if _, err := clientNoCode.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, noCode); err == nil {
		t.Fatal("expected missing code error")
	}
}

func TestStartClientInferenceRejectsBinaryAndInvalidJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(conn *websocket.Conn)
	}{
		{"binary", func(conn *websocket.Conn) { _ = conn.WriteMessage(websocket.BinaryMessage, []byte(`{"type":"infer"}`)) }},
		{"invalidJSON", func(conn *websocket.Conn) { _ = conn.WriteMessage(websocket.TextMessage, []byte(`not-json`)) }},
		{"emptyType", func(conn *websocket.Conn) { _ = conn.WriteMessage(websocket.TextMessage, []byte(`{}`)) }},
		{"unknownType", func(conn *websocket.Conn) { _ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"mystery"}`)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := &inferenceDriver{}
			adapter := inferenceAdapter(t, driver)
			serverDone := make(chan struct{})
			client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
				defer close(serverDone)
				_ = wsReadRaw(t, conn)
				wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-frame"})
				tc.send(conn)
				conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, _, err := conn.ReadMessage()
				if err == nil {
					t.Error("expected connection close after invalid frame")
				}
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
				t.Fatal(err)
			}
			select {
			case <-serverDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for invalid frame rejection")
			}
			if driver.callCount() != 0 {
				t.Fatal("driver called for invalid frame")
			}
		})
	}
}

func TestStartClientInferenceGlobalErrorCancelsInflight(t *testing.T) {
	driver := &inferenceDriver{handler: func(ctx context.Context, _ *agent.TurnRequest, _ func(string), _ int) (*agent.AssistantMessage, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	workDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-global"})
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-global", "model": "gpt-5",
			"messages": []any{map[string]any{"role": "user", "content": "block"}},
			"tools":    []any{},
		})
		time.Sleep(100 * time.Millisecond)
		wsWrite(t, conn, map[string]any{"type": "error", "code": "boom"})
		frame := wsReadJSON(t, conn)
		if frame["type"] != "error" || frame["id"] != "infer-global" || frame["code"] != "cancelled" {
			t.Error("global error cancellation frame", frame)
		}
		close(workDone)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
		t.Fatal(err)
	}
	select {
	case <-workDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for global error cancellation")
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for close after global error")
	}
}
func writeInferFrame(t *testing.T, conn *websocket.Conn, id string) {
	t.Helper()
	wsWrite(t, conn, map[string]any{
		"type": "infer", "id": id, "model": "gpt-5",
		"messages": []map[string]any{{"role": "user", "content": "hello"}},
		"tools":    []map[string]any{},
	})
}
func TestStartClientInferenceBoundsPendingWorkersAndClosesOnOverrun(t *testing.T) {
	cancelled := make(chan struct{}, maxClientInferenceWorkers)
	driver := &inferenceDriver{handler: func(ctx context.Context, _ *agent.TurnRequest, _ func(string), _ int) (*agent.AssistantMessage, error) {
		<-ctx.Done()
		cancelled <- struct{}{}
		return nil, ctx.Err()
	}}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-bound"})
		for i := 0; i < maxClientInferenceWorkers; i++ {
			writeInferFrame(t, conn, fmt.Sprintf("infer-%d", i))
		}
		deadline := time.Now().Add(5 * time.Second)
		for driver.callCount() < maxClientInferenceWorkers {
			if time.Now().After(deadline) {
				t.Error("timed out waiting for bounded workers to start")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		writeInferFrame(t, conn, "infer-overflow")
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
	if err != nil || turn.TurnID != "turn-bound" {
		t.Fatal(turn, err)
	}
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for close on overrun")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(cancelled) < maxClientInferenceWorkers {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for workers to be cancelled on close")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if driver.callCount() != maxClientInferenceWorkers {
		t.Fatal("driver calls exceeded bound", driver.callCount())
	}
	if len(cancelled) != maxClientInferenceWorkers {
		t.Fatal("cancelled workers", len(cancelled))
	}
}
func TestStartClientInferenceCloseCancelsBlockedWorkers(t *testing.T) {
	cancelled := make(chan struct{}, 1)
	driver := &inferenceDriver{handler: func(ctx context.Context, _ *agent.TurnRequest, _ func(string), _ int) (*agent.AssistantMessage, error) {
		<-ctx.Done()
		cancelled <- struct{}{}
		return nil, ctx.Err()
	}}
	adapter := inferenceAdapter(t, driver)
	serverDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-close"})
		writeInferFrame(t, conn, "infer-blocked")
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for driver.callCount() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for blocked worker")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for close after parent cancel")
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked worker was not cancelled on close")
	}
	if driver.callCount() != 1 {
		t.Fatal("driver calls", driver.callCount())
	}
}
