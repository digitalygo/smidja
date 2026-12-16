package manager

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type teamsRelayHTTPRemote struct{ *turnModelHTTPRemote }

func (r *teamsRelayHTTPRemote) StreamEvents(ctx context.Context, chatID string, after int64, handler envai.EventHandler) error {
	return r.client.StreamEvents(ctx, chatID, after, handler)
}

func TestTeamsInferenceRelayUsesLiveProviderAndCanonicalSSE(t *testing.T) {
	upstream := &planHTTPUpstream{features: []string{envai.ClientInferenceRelayFeature}, wsDone: make(chan struct{}), inferDone: make(chan struct{})}
	httpServer := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(httpServer.Close)
	client, err := envai.New(envai.Config{BaseURL: httpServer.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	live := newFakeLivePlan("local-model")
	s := testServer(t, func(c *Config) {
		c.Remote = &teamsRelayHTTPRemote{&turnModelHTTPRemote{client: client}}
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.LocalWorkspace = t.TempDir()
		c.LocalFirstTeam = "local-team"
		c.ManagedTeams = map[string]privateconfig.Team{"local-team": {Name: "Local", Agents: []privateconfig.Agent{{Name: "Smidr", Instructions: "Work", Model: "local-model", ModelSource: "chatgpt_plan", Tools: []string{"read"}}}}}
		c.ToolBindings = map[string]ToolBinding{"read_workspace": {Name: "read"}, "shell": {Name: "bash"}, "foreign_read": {Name: "read", ClientID: "external"}}
		c.LivePlan = live
		c.ChatGPTPlanRelay = true
	})
	catalog := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if catalog.Code != 200 || !strings.Contains(catalog.Body.String(), `"teams_relay_available":true`) {
		t.Fatal(catalog.Code, catalog.Body)
	}
	session := newChatSession(t, s)
	url := "/api/sessions/" + session.ID + "/messages"
	for _, malformed := range []string{
		`{"message":"invalid","source":"project","teams_relay":true}`,
		`{"message":"invalid","source":"chatgpt_plan","model":"different","teams_relay":true}`,
	} {
		if w := request(s, "POST", url, malformed, ownerHeaders()); w.Code != 400 {
			t.Fatal(w.Code, w.Body)
		}
	}
	w := request(s, "POST", url, `{"message":"hello plan","source":"chatgpt_plan","model":"local-model","teams_relay":true}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	saved := waitForSessionTurnStatus(t, s, session.ID, managerstate.Completed)
	if saved.Turn.PlanMode != planModeRelay || saved.Turn.Output != "http done" {
		t.Fatalf("unexpected turn: %+v", saved.Turn)
	}
	select {
	case <-upstream.wsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("live WebSocket did not close at terminal")
	}
	if _, calls := live.counts(); calls != 1 {
		t.Fatalf("live provider calls: %d", calls)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.begins) != 1 || upstream.admissions != 0 {
		t.Fatalf("unexpected begins or fallback admissions: %+v, %d", upstream.begins, upstream.admissions)
	}
	begin := upstream.begins[0]
	if begin["mode"] != "live" || begin["root_model"] != "local-model" || len(begin["turn_proof"].(string)) != 64 {
		t.Fatalf("unexpected live begin fields: %+v", begin)
	}
	tools, ok := begin["client_tools"].([]any)
	if !ok || len(tools) != 1 || tools[0] != "read_workspace" {
		t.Fatalf("unsafe or missing tools: %+v", tools)
	}
	sawDelta, sawResult := false, false
	for _, frame := range upstream.results {
		sawDelta = sawDelta || frame["type"] == "delta" && frame["delta"] == "live reply"
		sawResult = sawResult || frame["type"] == "result" && frame["text"] == "live reply"
	}
	if !sawDelta || !sawResult {
		t.Fatalf("generation not relayed: %+v", upstream.results)
	}
}

func TestTeamsInferenceRelayNeverFallsBackWhenUnavailable(t *testing.T) {
	upstream := &planHTTPUpstream{}
	httpServer := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(httpServer.Close)
	client, err := envai.New(envai.Config{BaseURL: httpServer.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	live := newFakeLivePlan("local-model")
	s := testServer(t, func(c *Config) {
		c.Remote = &teamsRelayHTTPRemote{&turnModelHTTPRemote{client: client}}
		c.WorkspaceID, c.CEOTeamID = "workspace", "ceo"
		c.LocalWorkspace, c.LocalFirstTeam = t.TempDir(), "local-team"
		c.LivePlan, c.ChatGPTPlanRelay = live, true
	})
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"no fallback","source":"chatgpt_plan","model":"local-model","teams_relay":true}`, ownerHeaders())
	if w.Code != 409 || !strings.Contains(w.Body.String(), envai.ClientInferenceRelayFeature) {
		t.Fatal(w.Code, w.Body)
	}
	if saved := getChat(t, s, session.ID); saved.Turn != nil || saved.ChatID != "" {
		t.Fatalf("relay silently admitted: %+v", saved)
	}
	if _, calls := live.counts(); calls != 0 {
		t.Fatalf("relay fell back to private inference: %d calls", calls)
	}
}

func TestTeamsInferenceRelayRequiresApprovedWorkspaceAndEventStream(t *testing.T) {
	live := newFakeLivePlan("local-model")
	s := testServer(t, func(c *Config) {
		c.Remote = &turnModelHTTPRemote{}
		c.LivePlan, c.ChatGPTPlanRelay = live, true
	})
	if err := s.requireTeamsRelay(context.Background()); err == nil || !strings.Contains(err.Error(), "approved workspace") {
		t.Fatalf("unapproved workspace accepted: %v", err)
	}
	s.cfg.LocalWorkspace, s.cfg.LocalFirstTeam = t.TempDir(), "local-team"
	if err := s.requireTeamsRelay(context.Background()); err == nil || !strings.Contains(err.Error(), "event stream") {
		t.Fatalf("remote without SSE accepted: %v", err)
	}
}

func TestTeamsInferenceRelayNeverAdvertisesWriteWithoutTurnConsent(t *testing.T) {
	s := testServer(t, func(c *Config) {
		c.ToolBindings = map[string]ToolBinding{"read_workspace": {Name: "read"}, "edit_workspace": {Name: "edit"}, "write_workspace": {Name: "write"}, "shell": {Name: "bash"}}
	})
	approved := []string{"read", "edit", "write", "bash"}
	if got := strings.Join(s.teamsRelayToolNames(approved, false), ","); got != "read_workspace" {
		t.Fatal(got)
	}
	if got := strings.Join(s.teamsRelayToolNames(approved, true), ","); got != "edit_workspace,read_workspace,write_workspace" {
		t.Fatal(got)
	}
	if got := strings.Join(s.teamsRelayToolNames([]string{"read"}, true), ","); got != "read_workspace" {
		t.Fatal(got)
	}
}
