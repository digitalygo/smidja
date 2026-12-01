package envai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const simulatorDeviceTokenFixture = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

func simulatorClient(t *testing.T, token string, fn http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/jwks.json" && r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing bearer", r.URL.Path)
		}
		if strings.Contains(r.URL.Path, "/atp/") {
			w.Header().Set("X-Envai-Contract-Version", "3")
		}
		fn(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := New(Config{BaseURL: server.URL, APIKey: "test-key", SimulatorDeviceToken: token})
	if err != nil {
		t.Fatalf("New simulator client: %v", err)
	}
	return client
}

func TestValidateSimulatorDeviceToken(t *testing.T) {
	if err := ValidateSimulatorDeviceToken(simulatorDeviceTokenFixture); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(255 - i)
	}
	if err := ValidateSimulatorDeviceToken(base64.RawURLEncoding.EncodeToString(raw)); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"empty":        "",
		"padded":       simulatorDeviceTokenFixture + "=",
		"standard":     "++ECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
		"short31":      base64.RawURLEncoding.EncodeToString(make([]byte, 31)),
		"long33":       base64.RawURLEncoding.EncodeToString(make([]byte, 33)),
		"noncanonical": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh9",
		"space":        " " + simulatorDeviceTokenFixture,
		"newline":      simulatorDeviceTokenFixture + "\n",
		"apikey":       "test-key",
	} {
		if err := ValidateSimulatorDeviceToken(value); err == nil {
			t.Fatalf("%s accepted", name)
		} else if value != "" && strings.Contains(err.Error(), value) {
			t.Fatalf("%s error leaked token", name)
		}
	}
	if _, err := New(Config{BaseURL: "http://127.0.0.1:1234", APIKey: "test-key", SimulatorDeviceToken: simulatorDeviceTokenFixture}); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{BaseURL: "http://127.0.0.1:1234", APIKey: "test-key"}); err != nil {
		t.Fatal("ordinary client without simulator rejected", err)
	}
	for _, value := range []string{"bad", simulatorDeviceTokenFixture + "=", "test-key"} {
		if _, err := New(Config{BaseURL: "http://127.0.0.1:1234", APIKey: "test-key", SimulatorDeviceToken: value}); err == nil {
			t.Fatalf("New accepted invalid simulator token %q", value)
		}
	}
	if _, err := New(Config{BaseURL: "http://127.0.0.1:1234", APIKey: simulatorDeviceTokenFixture, SimulatorDeviceToken: simulatorDeviceTokenFixture}); err == nil {
		t.Fatal("New accepted simulator token equal to API key")
	}
}

func TestStartClientInferenceSimulatorDeviceHeaderOnlyOnWebSocket(t *testing.T) {
	var mu sync.Mutex
	var httpSimulator []int
	var wsSimulator [][]string
	var wsAuth [][]string
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	client := simulatorClient(t, simulatorDeviceTokenFixture, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/atp/v3/chats/chat/client-inference" {
			mu.Lock()
			httpSimulator = append(httpSimulator, len(r.Header.Values("X-Envai-Simulator-Device")))
			mu.Unlock()
		}
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{clientInferenceSimulationFeature}})
			return
		}
		if r.URL.Path == "/api/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"gpt-5","display_name":"GPT","type":"llm","selectable":true}]}`)
			return
		}
		if r.URL.Path != "/api/v1/atp/v3/chats/chat/client-inference" {
			if strings.HasPrefix(r.URL.Path, "/api/v1/workspaces/") {
				fmt.Fprint(w, `{"data":{"id":"chat"}}`)
				return
			}
			t.Error("unexpected path", r.URL.Path)
			return
		}
		mu.Lock()
		wsSimulator = append(wsSimulator, append([]string(nil), r.Header.Values("X-Envai-Simulator-Device")...))
		wsAuth = append(wsAuth, append([]string(nil), r.Header.Values("Authorization")...))
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error("upgrade", err)
			return
		}
		defer conn.Close()
		raw := wsReadRaw(t, conn)
		if strings.Contains(string(raw), simulatorDeviceTokenFixture) {
			t.Error("begin frame leaked simulator token")
		}
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-sim"})
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "chatgpt_plan", RootModel: "gpt-5"}, adapter)
	if err != nil || turn.TurnID != "turn-sim" {
		t.Fatal(turn, err)
	}
	cancel()
	if _, err := client.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateChat(context.Background(), "ws", "team"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(wsSimulator) != 1 || len(wsSimulator[0]) != 1 || wsSimulator[0][0] != simulatorDeviceTokenFixture {
		t.Fatalf("websocket simulator header = %v", wsSimulator)
	}
	if len(wsAuth) != 1 || len(wsAuth[0]) != 1 || wsAuth[0][0] != "Bearer test-key" {
		t.Fatalf("websocket auth = %v", wsAuth)
	}
	for i, count := range httpSimulator {
		if count != 0 {
			t.Fatalf("http request %d carried simulator header", i)
		}
	}
}

func TestStartClientInferenceWithoutSimulatorTokenSendsNoHeader(t *testing.T) {
	var mu sync.Mutex
	var wsSimulator [][]string
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	client := simulatorClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{clientInferenceSimulationFeature}})
			return
		}
		mu.Lock()
		wsSimulator = append(wsSimulator, append([]string(nil), r.Header.Values("X-Envai-Simulator-Device")...))
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = wsReadRaw(t, conn)
		wsWrite(t, conn, map[string]any{"type": "accepted", "turn_id": "turn-plain"})
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, _ = conn.ReadMessage()
	})
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.StartClientInference(ctx, "chat", ClientInferenceInput{Message: "hello", RootSource: "project"}, adapter); err != nil {
		t.Fatal(err)
	}
	cancel()
	mu.Lock()
	defer mu.Unlock()
	if len(wsSimulator) != 1 || len(wsSimulator[0]) != 0 {
		t.Fatalf("ordinary websocket simulator header = %v", wsSimulator)
	}
}

func TestStartClientInferenceSimulatorRedirectFailsClosed(t *testing.T) {
	var mu sync.Mutex
	attackerHits := 0
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attackerHits++
		mu.Unlock()
		if len(r.Header.Values("X-Envai-Simulator-Device")) != 0 {
			t.Error("redirect target received simulator token")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer attacker.Close()
	client := simulatorClient(t, simulatorDeviceTokenFixture, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{clientInferenceSimulationFeature}})
			return
		}
		w.Header().Set("Location", attacker.URL+"/stolen")
		w.Header().Set("X-Envai-Contract-Version", "3")
		w.WriteHeader(http.StatusFound)
		fmt.Fprint(w, `{"code":"rejected","message":"no"}`)
	})
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	_, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "chatgpt_plan"}, adapter)
	if err == nil {
		t.Fatal("redirect handshake accepted")
	}
	if strings.Contains(err.Error(), simulatorDeviceTokenFixture) {
		t.Fatal("error leaked simulator token", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if attackerHits != 0 {
		t.Fatalf("redirect was followed to another origin: %d hits", attackerHits)
	}
}

func TestStartClientInferenceSimulatorRequiresSecureOrigin(t *testing.T) {
	driver := &inferenceDriver{}
	adapter := inferenceAdapter(t, driver)
	for _, base := range []string{"http://example.com", "ws://127.0.0.1:1234", "ftp://127.0.0.1:1234", "%"} {
		client := &Client{baseURL: base, apiKey: "test-key", simulatorDeviceToken: simulatorDeviceTokenFixture}
		if _, err := client.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "chatgpt_plan"}, adapter); err == nil {
			t.Fatalf("insecure simulator origin %s accepted", base)
		} else if strings.Contains(err.Error(), simulatorDeviceTokenFixture) {
			t.Fatalf("error leaked simulator token for %s", base)
		}
	}
	invalid := &Client{baseURL: "http://127.0.0.1:1234", apiKey: "test-key", simulatorDeviceToken: "not-valid"}
	if _, err := invalid.StartClientInference(context.Background(), "chat", ClientInferenceInput{Message: "hello", RootSource: "chatgpt_plan"}, adapter); err == nil {
		t.Fatal("invalid manually configured simulator token accepted")
	}
}

func TestValidateSimulatorDeviceOrigin(t *testing.T) {
	for _, tc := range []struct {
		base string
		ws   string
		ok   bool
	}{
		{"https://example.com", "wss://example.com/api", true},
		{"https://example.com", "wss://other.example/api", false},
		{"https://example.com", "ws://example.com/api", false},
		{"http://127.0.0.1:1234", "ws://127.0.0.1:1234/api", true},
		{"http://[::1]:1234", "ws://[::1]:1234/api", true},
		{"http://localhost:1234", "ws://localhost:1234/api", true},
		{"http://example.com", "ws://example.com/api", false},
		{"http://192.168.1.1:1234", "ws://192.168.1.1:1234/api", false},
		{"https://user@example.com", "wss://example.com/api", false},
		{"%", "wss://example.com/api", false},
	} {
		client := &Client{baseURL: tc.base}
		err := client.validateSimulatorDeviceOrigin(tc.ws)
		if tc.ok && err != nil {
			t.Fatalf("%s -> %s rejected: %v", tc.base, tc.ws, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("%s -> %s accepted", tc.base, tc.ws)
		}
	}
}
