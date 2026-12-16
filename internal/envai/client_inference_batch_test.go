package envai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/gorilla/websocket"
)

func TestLiveInferenceCompletesWithIdenticalTextAcrossChunkings(t *testing.T) {
	const wireFrameLimit = 1024
	answer := strings.Repeat("x", wireFrameLimit+2*clientInferenceDeltaBatchBytes)
	for _, fragmented := range []bool{false, true} {
		name := "single"
		if fragmented {
			name = "fragmented"
		}
		t.Run(name, func(t *testing.T) {
			driver := &inferenceDriver{handler: func(_ context.Context, _ *agent.TurnRequest, onText func(string), _ int) (*agent.AssistantMessage, error) {
				if fragmented {
					for _, char := range answer {
						onText(string(char))
					}
				} else {
					onText(answer)
				}
				return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: answer}}, StopReason: "stop", Usage: agent.Usage{Input: 1, Output: 1}}, nil
			}}
			done := make(chan struct{})
			client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/capabilities") {
					_ = json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{ClientInferenceRelayFeature}})
					return
				}
				defer close(done)
				if r.URL.Path != "/api/v1/atp/v3/chats/chat/client-inference-live" {
					t.Errorf("unexpected path %s", r.URL.Path)
					return
				}
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, r, w.Header().Clone())
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer conn.Close()
				begin := wsReadJSON(t, conn)
				if begin["mode"] != "live" {
					t.Errorf("expected live handshake, got %v", begin)
					return
				}
				wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
				wsWrite(t, conn, map[string]any{"type": "infer", "id": "i", "model": "gpt-5", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
				var visible strings.Builder
				for count := 0; count < wireFrameLimit; count++ {
					frame := wsReadJSON(t, conn)
					if frame["id"] != "i" {
						t.Errorf("unexpected frame ID: %v", frame["id"])
						return
					}
					switch frame["type"] {
					case "delta":
						delta, _ := frame["delta"].(string)
						visible.WriteString(delta)
					case "result":
						if frame["text"] != answer || visible.String() != answer {
							t.Errorf("stream or terminal text differs for %s", name)
						}
						return
					default:
						t.Errorf("expected delta or result, got %v", frame)
						return
					}
				}
				t.Error("exhausted frame limit before terminal result")
			})
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hi", RootSource: "chatgpt_plan", RootModel: "gpt-5", Live: true, TurnProof: strings.Repeat("a", 48)}, inferenceAdapter(t, driver)); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("live inference did not complete")
			}
		})
	}
}

func TestClientInferenceBatcherRetainsSizeFlushAfterTimedBudget(t *testing.T) {
	var sent []string
	b := clientInferenceDeltaBatcher{
		send: func(delta string) { sent = append(sent, delta) },
		sent: clientInferenceTimedDeltaLimit - 1,
	}
	b.add("")
	b.add("first")
	b.lastFlush = time.Now().Add(-time.Hour)
	b.add("second")
	if len(sent) != 1 || sent[0] != "first" {
		t.Fatalf("timed flush after budget: %v", sent)
	}
	sizeDelta := strings.Repeat("x", clientInferenceDeltaBatchBytes)
	b.add(sizeDelta)
	b.add("last")
	b.flush()
	b.flush()
	if len(sent) != 3 || sent[1] != "second"+sizeDelta || sent[2] != "last" {
		t.Fatal("size and terminal flush did not preserve ordered content")
	}
}
