package envai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/digitalygo/smidja/internal/agent"
)

func TestStartClientInferenceHandshakeSanitizedNoRetry(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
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
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"code":"SENTINEL-CODE","message":"%s"}`, sentinel)
	})
	_, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
	if !errors.Is(err, ErrClientInferenceHandshake) {
		t.Fatalf("expected handshake sentinel got %v", err)
	}
	if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "attacker.example") {
		t.Fatal("handshake error leaked upstream", err)
	}
	if strings.Contains(err.Error(), "test-key") {
		t.Fatal("leaked key")
	}
	if dials != 1 {
		t.Fatal("handshake retried", dials)
	}
	if driver.callCount() != 0 {
		t.Fatal("driver called on handshake failure")
	}
}

func TestStartClientInferenceAdmissionSanitizedNoRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     string
		isStable bool
	}{
		{"stable", "session_unavailable", true},
		{"unstable", "SENTINEL-CODE", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := &inferenceDriver{}
			adapter := inferenceAdapter(t, driver)
			client, dials := inferenceFixture(t, func(conn *websocket.Conn) {
				_ = wsReadRaw(t, conn)
				wsWrite(t, conn, map[string]any{"type": "error", "code": tc.code})
			})
			_, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter)
			if err == nil {
				t.Fatal("expected rejection")
			}
			if strings.Contains(err.Error(), "test-key") {
				t.Fatal("leaked key")
			}
			if *dials != 1 {
				t.Fatal("retried", *dials)
			}
			if driver.callCount() != 0 {
				t.Fatal("driver called on admission error")
			}
			if tc.isStable {
				var api *APIError
				if !errors.As(err, &api) || api.Code != "session_unavailable" {
					t.Fatalf("stable code not typed %v", err)
				}
				if !strings.Contains(err.Error(), "session_unavailable") {
					t.Fatal(err)
				}
			} else {
				if !errors.Is(err, ErrClientInferenceRejected) {
					t.Fatalf("unstable code must map to rejected sentinel %v", err)
				}
				if strings.Contains(err.Error(), "SENTINEL") {
					t.Fatal("unstable code leaked", err)
				}
				var api *APIError
				if errors.As(err, &api) {
					t.Fatalf("unstable code must not be typed api error %v", api)
				}
			}
		})
	}
}

func TestStartClientInferenceDelegateRosterRewrite(t *testing.T) {
	driver := &inferenceDriver{handler: func(_ context.Context, _ *agent.TurnRequest, _ func(string), _ int) (*agent.AssistantMessage, error) {
		return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_delegate", Name: "delegate_task", Arguments: json.RawMessage(`{"subagent_type":"coder","description":"code","prompt":"do it"}`)}}, StopReason: "toolUse", Usage: agent.Usage{Input: 1, Output: 1}}, nil
	}}
	adapter := inferenceAdapter(t, driver)
	system := "instructions\n\nSmidja Lid routing metadata: delegate_task resolves subagent_type by the exact agent_name, not the role label. Use this mapping for delegation: [{\"role\":\"coder\",\"agent_name\":\"smidja_ns_a1\"},{\"role\":\"reviewer\",\"agent_name\":\"smidja_ns_a2\"}]"
	serverDone := make(chan struct{})
	workDone := make(chan struct{})
	client, _ := inferenceFixture(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-roster"})
		wsWrite(t, conn, map[string]any{
			"type": "infer", "id": "infer-roster", "model": "gpt-5",
			"messages": []map[string]any{
				{"role": "system", "content": system},
				{"role": "user", "content": "hello"},
			},
			"tools": []map[string]any{
				{"name": "delegate_task", "description": "delegate", "parameters": json.RawMessage(`{"type":"object"}`)},
				{"name": "calculator", "description": "calc", "parameters": json.RawMessage(`{"type":"object"}`)},
			},
		})
		raw := wsReadRaw(t, conn)
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Error(err)
			return
		}
		calls, ok := result["tool_calls"].([]any)
		if !ok || len(calls) != 1 {
			t.Error("tool_calls", result)
			return
		}
		call, _ := calls[0].(map[string]any)
		if call["name"] != "delegate_task" {
			t.Error("name", call)
		}
		args, _ := call["arguments"].(map[string]any)
		if args["subagent_type"] != "smidja_ns_a1" {
			t.Error("rewrite", call)
		}
		if strings.Contains(string(raw), `"subagent_type":"coder"`) {
			t.Error("original role leaked", string(raw))
		}
		if strings.Contains(string(raw), "test-key") {
			t.Error("leaked key")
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
		t.Fatal("timed out")
	}
	cancel()
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out close")
	}
	if driver.callCount() != 1 {
		t.Fatal(driver.callCount())
	}
	req := driver.request(0)
	if !strings.Contains(req.System, "Use this mapping for delegation:") {
		t.Fatal(req.System)
	}
}

func TestIsStableClientInferenceCode(t *testing.T) {
	for _, code := range []string{"session_unavailable", "model_unavailable", "plan_exhausted", "incomplete_response", "client_unavailable", "malformed_response", "cancelled", "invalid_request"} {
		if !isStableClientInferenceCode(code) {
			t.Fatal(code)
		}
	}
	for _, code := range []string{"", "SENTINEL-CODE", "invalid_model", "session-unavailable"} {
		if isStableClientInferenceCode(code) {
			t.Fatal(code)
		}
	}
}
