package envai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const turnProofSentinel = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type turnProofCapture struct {
	mu           sync.Mutex
	toolProof    string
	toolProofSet bool
	teamProof    string
	teamProofSet bool
	toolHits     int
	begin        map[string]any
	handshake    http.Header
	wsURL        string
}

func (c *turnProofCapture) snapshot() (string, bool, string, bool, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.toolProof, c.toolProofSet, c.teamProof, c.teamProofSet, c.toolHits
}

func newTurnProofServer(t *testing.T, capture *turnProofCapture) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/atp/") {
			w.Header().Set("X-Envai-Contract-Version", "3")
		}
		switch {
		case r.URL.Path == "/api/v1/atp/v3/capabilities":
			json.NewEncoder(w).Encode(localDelegationCaps())
		case r.URL.Path == "/api/v1/atp/v3/chats/chat/local-delegations":
			capture.mu.Lock()
			capture.handshake = r.Header.Clone()
			capture.mu.Unlock()
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error("upgrade", err)
				return
			}
			defer conn.Close()
			frame := readLocalDelegationFrame(t, conn)
			capture.mu.Lock()
			capture.begin = frame
			capture.mu.Unlock()
			wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-proof"})
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		case strings.HasSuffix(r.URL.Path, "/tool-output"):
			capture.mu.Lock()
			capture.toolHits++
			values := r.Header.Values(TurnProofHeader)
			capture.toolProofSet = len(values) > 0
			if len(values) > 0 {
				capture.toolProof = values[0]
			} else {
				capture.toolProof = ""
			}
			capture.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{}`))
		case r.URL.Path == "/api/v1/teams":
			capture.mu.Lock()
			values := r.Header.Values(TurnProofHeader)
			capture.teamProofSet = len(values) > 0
			if len(values) > 0 {
				capture.teamProof = values[0]
			} else {
				capture.teamProof = ""
			}
			capture.mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		default:
			t.Error("unexpected path", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestTurnProofBeginSocketLifetimeAndHeaderScoping(t *testing.T) {
	capture := &turnProofCapture{}
	server := newTurnProofServer(t, capture)
	client, err := New(Config{BaseURL: server.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	var closeOnce sync.Once
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	begin := localDelegationTestBegin()
	begin.TurnProof = turnProofSentinel
	begin.OnClose = func() { closeOnce.Do(func() { close(closed) }) }
	turn, err := client.StartLocalDelegations(ctx, "chat", begin, func(context.Context, LocalDelegationAssign) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if turn.TurnID != "turn-proof" {
		t.Fatalf("turn %+v", turn)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		capture.mu.Lock()
		frame := capture.begin
		capture.mu.Unlock()
		if frame != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("begin frame never arrived")
		}
		time.Sleep(10 * time.Millisecond)
	}
	capture.mu.Lock()
	beginFrame := capture.begin
	handshake := capture.handshake
	capture.mu.Unlock()
	if beginFrame["turn_proof"] != turnProofSentinel {
		t.Fatalf("begin frame = %v", beginFrame)
	}
	for key, values := range handshake {
		for _, value := range values {
			if strings.Contains(value, turnProofSentinel) {
				t.Fatalf("proof leaked into handshake header %s", key)
			}
		}
	}
	select {
	case <-closed:
		t.Fatal("close callback fired while socket still open")
	case <-time.After(150 * time.Millisecond):
	}
	proofCtx := WithTurnProof(context.Background(), turnProofSentinel)
	if err := client.SubmitToolOutput(proofCtx, "chat", "call-1", "result", false); err != nil {
		t.Fatal(err)
	}
	proof, proofSet, _, _, hits := capture.snapshot()
	if !proofSet || proof != turnProofSentinel || hits != 1 {
		t.Fatalf("tool output proof set=%v proof=%q hits=%d", proofSet, proof, hits)
	}
	if err := client.SubmitToolOutput(context.Background(), "chat", "call-2", "result", false); err != nil {
		t.Fatal(err)
	}
	proof, proofSet, _, _, _ = capture.snapshot()
	if proofSet || proof != "" {
		t.Fatalf("unproofed tool output carried a proof: %q", proof)
	}
	if _, err := client.ListTeams(proofCtx); err != nil {
		t.Fatal(err)
	}
	_, _, teamProof, teamProofSet, _ := capture.snapshot()
	if teamProofSet || teamProof != "" {
		t.Fatalf("proof leaked into unrelated HTTP: %q", teamProof)
	}
	cancel()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("close callback never fired after disconnect")
	}
}

func TestTurnProofValidationRejectsBeforeHTTP(t *testing.T) {
	capture := &turnProofCapture{}
	server := newTurnProofServer(t, capture)
	client, err := New(Config{BaseURL: server.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	for _, proof := range []string{"short", strings.Repeat("a", 31), strings.Repeat("a", 20) + " " + strings.Repeat("b", 20), strings.Repeat("a", 300)} {
		begin := localDelegationTestBegin()
		begin.TurnProof = proof
		if err := validateLocalDelegationBegin(begin); err == nil {
			t.Errorf("proof %q accepted", proof)
		}
		ctx := WithTurnProof(context.Background(), proof)
		if err := client.SubmitToolOutput(ctx, "chat", "call-x", "result", false); err == nil {
			t.Errorf("invalid proof %q reached tool output", proof)
		}
	}
	_, _, _, _, hits := capture.snapshot()
	if hits != 0 {
		t.Fatalf("invalid proofs reached HTTP: %d", hits)
	}
	begin := localDelegationTestBegin()
	begin.TurnProof = turnProofSentinel
	if err := validateLocalDelegationBegin(begin); err != nil {
		t.Fatalf("valid proof rejected: %v", err)
	}
	if TurnProofFromContext(nil) != "" || TurnProofFromContext(context.Background()) != "" {
		t.Fatal("missing proof must resolve empty")
	}
	if TurnProofFromContext(WithTurnProof(nil, turnProofSentinel)) != turnProofSentinel {
		t.Fatal("nil context must still carry the proof for validation")
	}
}

func TestLocalOperationTurnProofHeaderScopingAndValidation(t *testing.T) {
	var operationValues [][]string
	var toolValues [][]string
	var teamValues [][]string
	client := localOperationsFixture(t, `"local_first_operations"`, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Envai-Contract-Version", "3")
		switch {
		case strings.HasSuffix(r.URL.Path, "/local-operations"):
			values := r.Header.Values(TurnProofHeader)
			operationValues = append(operationValues, append([]string(nil), values...))
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"accepted","turn_id":"turn-1"}`))
		case strings.HasSuffix(r.URL.Path, "/tool-output"):
			values := r.Header.Values(TurnProofHeader)
			toolValues = append(toolValues, append([]string(nil), values...))
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/api/v1/teams":
			values := r.Header.Values(TurnProofHeader)
			teamValues = append(teamValues, append([]string(nil), values...))
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			t.Error("unexpected path", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	proofCtx := WithTurnProof(context.Background(), turnProofSentinel)
	input := LocalOperationInput{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"}`)}
	result, status, err := client.LocalOperation(proofCtx, "chat", input)
	if err != nil || status != http.StatusAccepted || result.TurnID != "turn-1" {
		t.Fatalf("proofed local operation %+v %d %v", result, status, err)
	}
	if _, _, err := client.LocalOperation(context.Background(), "chat", input); err != nil {
		t.Fatal(err)
	}
	if err := client.SubmitToolOutput(proofCtx, "chat", "call-1", "result", false); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListTeams(proofCtx); err != nil {
		t.Fatal(err)
	}
	if len(operationValues) != 2 || len(operationValues[0]) != 1 || operationValues[0][0] != turnProofSentinel {
		t.Fatalf("initial operation proof values = %v", operationValues)
	}
	if len(operationValues[1]) != 0 {
		t.Fatalf("unproofed operation carried a proof: %v", operationValues[1])
	}
	if len(toolValues) != 1 || len(toolValues[0]) != 1 || toolValues[0][0] != operationValues[0][0] {
		t.Fatalf("tool output proof must exactly match the operation proof: %v", toolValues)
	}
	if len(teamValues) != 1 || len(teamValues[0]) != 0 {
		t.Fatalf("proof leaked into an unrelated request: %v", teamValues)
	}
	operationsBefore := len(operationValues)
	for _, proof := range []string{"short", strings.Repeat("a", 31), strings.Repeat("a", 300)} {
		if _, _, err := client.LocalOperation(WithTurnProof(context.Background(), proof), "chat", input); err == nil {
			t.Errorf("invalid proof %q reached a local operation", proof)
		}
	}
	if len(operationValues) != operationsBefore {
		t.Fatalf("invalid proofs reached HTTP: %v", operationValues)
	}
}
