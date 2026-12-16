package envai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type localDelegationServer struct {
	server  *httptest.Server
	dials   atomic.Int32
	header  atomic.Value
	capsHit atomic.Int32
}

func newLocalDelegationServer(t *testing.T, caps Capabilities, wsHandler func(conn *websocket.Conn)) *localDelegationServer {
	t.Helper()
	state := &localDelegationServer{}
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	state.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing bearer")
		}
		if strings.Contains(r.URL.Path, "/atp/") {
			if len(r.Header.Values("X-Envai-Extensions")) != 1 || r.Header.Get("X-Envai-Extensions") != "native-tasks-v1" {
				t.Error("missing native task extension opt-in")
			}
			if r.Header.Get("X-Envai-Contract-Version") != "3" {
				t.Error("missing contract")
			}
			w.Header().Set("X-Envai-Contract-Version", "3")
		}
		switch {
		case r.URL.Path == "/api/v1/atp/v3/capabilities":
			state.capsHit.Add(1)
			json.NewEncoder(w).Encode(caps)
		case r.URL.Path == "/api/v1/atp/v3/chats/chat/local-delegations":
			state.dials.Add(1)
			state.header.Store(r.Header.Clone())
			if r.URL.RawQuery != "" {
				t.Error("websocket handshake must not carry a query string")
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error("upgrade", err)
				return
			}
			defer conn.Close()
			wsHandler(conn)
		default:
			t.Error("unexpected path", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(state.server.Close)
	return state
}

func (s *localDelegationServer) client(t *testing.T, simulatorToken string) *Client {
	t.Helper()
	config := Config{BaseURL: s.server.URL, APIKey: "test-key"}
	if simulatorToken != "" {
		config.SimulatorDeviceToken = simulatorToken
	}
	client, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func localDelegationCaps() Capabilities {
	return Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{LocalFirstDelegationsFeature, "strict_model"}}
}

func localDelegationTestBegin() LocalDelegationBegin {
	return LocalDelegationBegin{
		Message: "Build it",
		Model:   "vendor/root-model",
		Members: []LocalDelegationMember{{Agent: "wrapped-coder", Model: "local/coder-model"}},
	}
}

func readLocalDelegationFrame(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetReadDeadline(time.Time{})
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatal("read frame", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("frame %q: %v", raw, err)
	}
	return frame
}

func expectNoLocalDelegationFrame(t *testing.T, conn *websocket.Conn, within time.Duration) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(within))
	defer conn.SetReadDeadline(time.Time{})
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected no further frame")
	}
}

func TestStartLocalDelegationsHappyPathContentFreeDone(t *testing.T) {
	var mu sync.Mutex
	var beginFrame map[string]any
	var assigns []LocalDelegationAssign
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		beginFrame = readLocalDelegationFrame(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		wsWrite(t, conn, map[string]any{"type": "assign", "id": "a1", "agent": "wrapped-coder", "model": "local/coder-model", "task": "do it"})
		done := readLocalDelegationFrame(t, conn)
		if len(done) != 3 || done["type"] != "done" || done["id"] != "a1" || done["status"] != "completed" {
			t.Errorf("done frame = %v", done)
		}
		wsWrite(t, conn, map[string]any{"type": "assign", "id": "a2", "agent": "wrapped-coder", "model": "local/coder-model", "task": "fail it"})
		done = readLocalDelegationFrame(t, conn)
		if len(done) != 3 || done["id"] != "a2" || done["status"] != "failed" {
			t.Errorf("done frame = %v", done)
		}
		expectNoLocalDelegationFrame(t, conn, 400*time.Millisecond)
	})
	client := server.client(t, simulatorDeviceTokenFixture)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	turn, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(_ context.Context, assign LocalDelegationAssign) bool {
		mu.Lock()
		defer mu.Unlock()
		assigns = append(assigns, assign)
		return assign.ID == "a1"
	})
	if err != nil {
		t.Fatal(err)
	}
	if turn.TurnID != "turn-1" || turn.Status != "accepted" {
		t.Fatalf("turn %+v", turn)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		count := len(assigns)
		mu.Unlock()
		if count == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("assigns = %d", count)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if assigns[0].Task != "do it" || assigns[0].Agent != "wrapped-coder" || assigns[0].Model != "local/coder-model" {
		t.Fatalf("assign %+v", assigns[0])
	}
	mu.Unlock()
	if beginFrame["type"] != "begin" || beginFrame["message"] != "Build it" || beginFrame["model"] != "vendor/root-model" {
		t.Fatalf("begin = %v", beginFrame)
	}
	members, ok := beginFrame["members"].([]any)
	if !ok || len(members) != 1 {
		t.Fatalf("members = %v", beginFrame["members"])
	}
	member, ok := members[0].(map[string]any)
	if !ok || len(member) != 2 || member["agent"] != "wrapped-coder" || member["model"] != "local/coder-model" {
		t.Fatalf("member = %v", members[0])
	}
	header, _ := server.header.Load().(http.Header)
	if header == nil {
		t.Fatal("no handshake captured")
	}
	if got := header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer test-key" {
		t.Fatalf("authorization = %v", got)
	}
	if got := header.Values("X-Envai-Simulator-Device"); len(got) != 0 {
		t.Fatalf("simulator device header must not be sent on local delegation socket: %v", got)
	}
	if server.dials.Load() != 1 {
		t.Fatalf("dials = %d", server.dials.Load())
	}
}

func TestStartLocalDelegationsAdmissionFailuresFailClosed(t *testing.T) {
	cases := []struct {
		name string
		send func(conn *websocket.Conn)
	}{
		{"error frame", func(conn *websocket.Conn) {
			wsWrite(t, conn, map[string]any{"type": "error", "code": "overloaded"})
		}},
		{"assign before accepted", func(conn *websocket.Conn) {
			wsWrite(t, conn, map[string]any{"type": "assign", "id": "a1", "agent": "wrapped-coder", "model": "local/coder-model", "task": "do it"})
		}},
		{"accepted without turn id", func(conn *websocket.Conn) {
			wsWrite(t, conn, map[string]any{"type": "accepted"})
		}},
		{"close before accepted", func(conn *websocket.Conn) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var handlerCalls atomic.Int32
			server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
				_ = readLocalDelegationFrame(t, conn)
				tc.send(conn)
				expectNoLocalDelegationFrame(t, conn, 300*time.Millisecond)
			})
			client := server.client(t, "")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool {
				handlerCalls.Add(1)
				return true
			})
			if err == nil {
				t.Fatal("expected admission error")
			}
			if tc.name == "error frame" {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Code != "overloaded" {
					t.Fatalf("err = %v", err)
				}
			}
			if handlerCalls.Load() != 0 {
				t.Fatalf("handler calls = %d", handlerCalls.Load())
			}
			if server.dials.Load() != 1 {
				t.Fatalf("dials = %d, want exactly one attempt with no retry", server.dials.Load())
			}
		})
	}
}

func TestStartLocalDelegationsOldGatewayNoDial(t *testing.T) {
	features := []struct {
		name string
		caps Capabilities
	}{
		{"missing feature", Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model"}}},
		{"old contract", Capabilities{ProtocolVersion: 3, ContractVersion: 2, Features: []string{LocalFirstDelegationsFeature}}},
		{"old protocol", Capabilities{ProtocolVersion: 2, ContractVersion: 3, Features: []string{LocalFirstDelegationsFeature}}},
	}
	for _, tc := range features {
		t.Run(tc.name, func(t *testing.T) {
			server := newLocalDelegationServer(t, tc.caps, func(conn *websocket.Conn) {
				t.Error("must not dial old gateway")
			})
			client := server.client(t, "")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool { return true })
			if err == nil {
				t.Fatal("expected gateway rejection")
			}
			if server.dials.Load() != 0 {
				t.Fatalf("dials = %d", server.dials.Load())
			}
		})
	}
}

func TestStartLocalDelegationsRedirectNotFollowed(t *testing.T) {
	var attempts atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			w.Header().Set("X-Envai-Contract-Version", "3")
			json.NewEncoder(w).Encode(localDelegationCaps())
			return
		}
		attempts.Add(1)
		if strings.HasSuffix(r.URL.Path, "/local-delegations") {
			http.Redirect(w, r, "/api/v1/atp/v3/chats/chat/local-delegations", http.StatusFound)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	t.Cleanup(server.Close)
	client, err := New(Config{BaseURL: server.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var handlerCalls atomic.Int32
	_, err = client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool {
		handlerCalls.Add(1)
		return true
	})
	if !errors.Is(err, ErrLocalDelegationHandshake) {
		t.Fatalf("err = %v", err)
	}
	if attempts.Load() != 1 || handlerCalls.Load() != 0 {
		t.Fatalf("attempts=%d handler=%d", attempts.Load(), handlerCalls.Load())
	}
}

func TestStartLocalDelegationsValidationPreventsDial(t *testing.T) {
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		t.Error("must not dial for invalid begin")
	})
	client := server.client(t, "")
	cases := []LocalDelegationBegin{
		{Message: "", Members: []LocalDelegationMember{{Agent: "a", Model: "m/m"}}},
		{Message: "x", Model: " bad", Members: []LocalDelegationMember{{Agent: "a", Model: "m/m"}}},
		{Message: "x"},
		{Message: "x", Members: []LocalDelegationMember{{Agent: "bad name", Model: "m/m"}}},
		{Message: "x", Members: []LocalDelegationMember{{Agent: "a", Model: " bad"}}},
		{Message: "x", Members: []LocalDelegationMember{{Agent: "a", Model: "m/m"}, {Agent: "a", Model: "m/m"}}},
	}
	for i, begin := range cases {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := client.StartLocalDelegations(ctx, "chat", begin, func(_ context.Context, _ LocalDelegationAssign) bool { return true })
		cancel()
		if err == nil {
			t.Errorf("case %d expected validation error", i)
		}
	}
	if server.dials.Load() != 0 {
		t.Fatalf("dials = %d", server.dials.Load())
	}
}

func TestLocalDelegationDuplicateAssignNeverReplays(t *testing.T) {
	var handlerCalls atomic.Int32
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		_ = readLocalDelegationFrame(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		assign := map[string]any{"type": "assign", "id": "dup-1", "agent": "wrapped-coder", "model": "local/coder-model", "task": "do it"}
		wsWrite(t, conn, assign)
		done := readLocalDelegationFrame(t, conn)
		if done["status"] != "completed" {
			t.Errorf("done = %v", done)
		}
		wsWrite(t, conn, assign)
		expectNoLocalDelegationFrame(t, conn, 2*time.Second)
	})
	client := server.client(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool {
		handlerCalls.Add(1)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for handlerCalls.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("handler never ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if handlerCalls.Load() != 1 {
		t.Fatalf("handler calls = %d, replayed assign must never re-run", handlerCalls.Load())
	}
}

func TestLocalDelegationInvalidAssignFailsOnceAndStaysOpen(t *testing.T) {
	var handlerCalls atomic.Int32
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		_ = readLocalDelegationFrame(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		wsWrite(t, conn, map[string]any{"type": "assign", "id": "bad-1", "agent": "wrapped-coder", "model": "bad model", "task": "do it"})
		done := readLocalDelegationFrame(t, conn)
		if len(done) != 3 || done["id"] != "bad-1" || done["status"] != "failed" {
			t.Errorf("done = %v", done)
		}
		wsWrite(t, conn, map[string]any{"type": "assign", "id": "good-1", "agent": "wrapped-coder", "model": "local/coder-model", "task": "do it"})
		done = readLocalDelegationFrame(t, conn)
		if done["id"] != "good-1" || done["status"] != "completed" {
			t.Errorf("done = %v", done)
		}
	})
	client := server.client(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(_ context.Context, assign LocalDelegationAssign) bool {
		handlerCalls.Add(1)
		if assign.ID != "good-1" {
			t.Errorf("handler must not run for invalid assign %+v", assign)
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for handlerCalls.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("valid assign never ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLocalDelegationConcurrencyBoundAndOverloadFailsWithoutRunning(t *testing.T) {
	var handlerCalls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	openRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer openRelease()
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		_ = readLocalDelegationFrame(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		for i := 1; i <= 6; i++ {
			wsWrite(t, conn, map[string]any{"type": "assign", "id": string(rune('0' + i)), "agent": "wrapped-coder", "model": "local/coder-model", "task": "work"})
		}
		statuses := map[string]any{}
		for len(statuses) < 6 {
			done := readLocalDelegationFrame(t, conn)
			statuses[done["id"].(string)] = done["status"]
		}
		failed := 0
		completed := 0
		for _, status := range statuses {
			switch status {
			case "failed":
				failed++
			case "completed":
				completed++
			}
		}
		if failed != 2 || completed != 4 {
			t.Errorf("statuses = %v", statuses)
		}
	})
	client := server.client(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(ctx context.Context, _ LocalDelegationAssign) bool {
		handlerCalls.Add(1)
		select {
		case <-release:
			return true
		case <-ctx.Done():
			return false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for handlerCalls.Load() != 4 {
		if time.Now().After(deadline) {
			t.Fatalf("handler calls = %d", handlerCalls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	openRelease()
	time.Sleep(300 * time.Millisecond)
	if handlerCalls.Load() != 4 {
		t.Fatalf("handler calls = %d, overload assigns must not run", handlerCalls.Load())
	}
}

func TestLocalDelegationContextCancelCancelsHandlers(t *testing.T) {
	cancelled := make(chan struct{}, 1)
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		_ = readLocalDelegationFrame(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		wsWrite(t, conn, map[string]any{"type": "assign", "id": "a1", "agent": "wrapped-coder", "model": "local/coder-model", "task": "work"})
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	client := server.client(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	_, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(ctx context.Context, _ LocalDelegationAssign) bool {
		<-ctx.Done()
		select {
		case cancelled <- struct{}{}:
		default:
		}
		return false
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("handler context was not cancelled")
	}
}

func TestStartLocalDelegationsPreconditionsAndURL(t *testing.T) {
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		t.Error("must not dial")
	})
	client := server.client(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.StartLocalDelegations(nil, "chat", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool { return true }); err == nil {
		t.Error("nil context must fail")
	}
	if _, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), nil); err == nil {
		t.Error("nil handler must fail")
	}
	if _, err := client.StartLocalDelegations(ctx, "bad/id", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool { return true }); err == nil {
		t.Error("invalid chat id must fail")
	}
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := client.StartLocalDelegations(cancelled, "chat", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool { return true }); err == nil {
		t.Error("cancelled context must fail")
	}
	urlCases := []struct {
		base string
		want string
	}{
		{"https://envai.example", "wss://envai.example/api/v1/atp/v3/chats/chat/local-delegations"},
		{"http://127.0.0.1:8080", "ws://127.0.0.1:8080/api/v1/atp/v3/chats/chat/local-delegations"},
		{"http://localhost:8080", "ws://localhost:8080/api/v1/atp/v3/chats/chat/local-delegations"},
	}
	for _, tc := range urlCases {
		candidate := &Client{baseURL: tc.base}
		got, err := candidate.localDelegationURL("chat")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q err=%v", tc.base, got, err)
		}
	}
	for _, base := range []string{"http://envai.example", "ftp://envai.example", "https://user@envai.example", "https://envai.example?x=1"} {
		candidate := &Client{baseURL: base}
		if _, err := candidate.localDelegationURL("chat"); err == nil {
			t.Errorf("%s must be rejected", base)
		}
	}
	if server.dials.Load() != 0 {
		t.Fatalf("dials = %d", server.dials.Load())
	}
}

func TestLocalDelegationProtocolViolationClosesSession(t *testing.T) {
	var handlerCalls atomic.Int32
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		_ = readLocalDelegationFrame(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		wsWrite(t, conn, map[string]any{"type": "mystery", "id": "a1"})
		expectNoLocalDelegationFrame(t, conn, 2*time.Second)
	})
	client := server.client(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := client.StartLocalDelegations(ctx, "chat", localDelegationTestBegin(), func(_ context.Context, _ LocalDelegationAssign) bool {
		handlerCalls.Add(1)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if handlerCalls.Load() != 0 {
		t.Fatalf("handler calls = %d", handlerCalls.Load())
	}
}

func TestStartLocalDelegationsFinalResult(t *testing.T) {
	const answer = "Risposta finale: è pronto."
	serverDone := make(chan struct{})
	server := newLocalDelegationServer(t, localDelegationCaps(), func(conn *websocket.Conn) {
		defer close(serverDone)
		begin := readLocalDelegationFrame(t, conn)
		if begin["share_final_result"] != true || begin["turn_proof"] == "" {
			t.Errorf("missing final-result opt-in or turn proof")
		}
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-1"})
		for _, tc := range []struct {
			id, status string
		}{{"valid", "completed"}, {"failed", "failed"}, {"large", "failed"}, {"blank", "failed"}, {"invalid-utf8", "failed"}} {
			wsWrite(t, conn, map[string]any{"type": "assign", "id": tc.id, "agent": "wrapped-coder", "model": "local/coder-model", "task": "do it"})
			got := readLocalDelegationFrame(t, conn)
			result, reported := got["result"]
			if got["type"] != "done" || got["id"] != tc.id || got["status"] != tc.status {
				t.Errorf("unexpected receipt for %s", tc.id)
			}
			if tc.id == "valid" && (len(got) != 4 || result != answer) {
				t.Error("completed frame did not carry exactly the final answer")
			}
			if tc.id != "valid" && (len(got) != 3 || reported) {
				t.Errorf("failed frame %s carried content", tc.id)
			}
		}
	})
	begin := localDelegationTestBegin()
	begin.TurnProof = strings.Repeat("X", 43)
	begin.FinalResult = func(_ context.Context, assign LocalDelegationAssign) (string, bool) {
		switch assign.ID {
		case "valid":
			return answer, true
		case "large":
			return strings.Repeat("x", maxLocalDelegationResultBytes+1), true
		case "blank":
			return "  ", true
		case "invalid-utf8":
			return "\xff", true
		default:
			return "must stay local", false
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := server.client(t, "").StartLocalDelegations(ctx, "chat", begin, func(context.Context, LocalDelegationAssign) bool {
		t.Error("legacy receipt-only handler ran on opt-in turn")
		return false
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("no final-result frames")
	}
}

func TestStartLocalDelegationsFinalResultRequiresProof(t *testing.T) {
	server := newLocalDelegationServer(t, localDelegationCaps(), func(_ *websocket.Conn) { t.Error("dialed despite missing proof") })
	begin := localDelegationTestBegin()
	begin.FinalResult = func(_ context.Context, _ LocalDelegationAssign) (string, bool) { return "private", true }
	if _, err := server.client(t, "").StartLocalDelegations(context.Background(), "chat", begin, func(context.Context, LocalDelegationAssign) bool { return false }); err == nil {
		t.Fatal("missing proof accepted")
	}
	if server.dials.Load() != 0 || server.capsHit.Load() != 0 {
		t.Fatal("made a network request despite missing proof")
	}
}
