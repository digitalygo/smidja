package manager

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
)

const managerSimulatorDeviceToken = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

func TestManagerSimulatorDeviceTokenOnlyOnClientInferenceWebSocket(t *testing.T) {
	upstream := &planHTTPUpstream{features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}, modelsBody: `{"data":[{"id":"vendor/alpha","display_name":"Alpha","type":"llm","selectable":true}]}`, wsDone: make(chan struct{}), inferDone: make(chan struct{})}
	httpServer := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(httpServer.Close)
	client, err := envai.New(envai.Config{BaseURL: httpServer.URL, APIKey: "test-key", SimulatorDeviceToken: managerSimulatorDeviceToken})
	if err != nil {
		t.Fatal(err)
	}
	remote := &turnModelHTTPRemote{client: client}
	s := testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ChatGPTPlanSimulation = true
	})
	for _, path := range []string{"/api/chat-models", "/api/capabilities", "/api/status"} {
		w := request(s, "GET", path, "", ownerHeaders())
		if w.Code != 200 {
			t.Fatalf("%s = %d %s", path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), managerSimulatorDeviceToken) {
			t.Fatalf("%s leaked simulator token", path)
		}
	}
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello plan","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), managerSimulatorDeviceToken) {
		t.Fatal("session response leaked simulator token")
	}
	awaitPlanCondition(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Completed })
	saved := getChat(t, s, session.ID)
	if saved.Turn.Output != "http done" {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	if strings.Contains(saved.Turn.Output, managerSimulatorDeviceToken) {
		t.Fatal("persisted turn leaked simulator token")
	}
	select {
	case <-upstream.wsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("client inference socket did not close")
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.simulatorWS) != 1 || len(upstream.simulatorWS[0]) != 1 || upstream.simulatorWS[0][0] != managerSimulatorDeviceToken {
		t.Fatalf("websocket simulator header = %v", upstream.simulatorWS)
	}
	for _, entry := range upstream.simulatorHTTP {
		if !strings.HasSuffix(entry, " 0") {
			t.Fatalf("http request carried simulator header: %s", entry)
		}
	}
	for _, begin := range upstream.begins {
		data, _ := json.Marshal(begin)
		if strings.Contains(string(data), managerSimulatorDeviceToken) {
			t.Fatalf("begin leaked simulator token: %s", data)
		}
	}
	for _, result := range upstream.results {
		data, _ := json.Marshal(result)
		if strings.Contains(string(data), managerSimulatorDeviceToken) {
			t.Fatalf("result leaked simulator token: %s", data)
		}
	}
}
