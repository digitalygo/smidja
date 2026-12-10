package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
)

type liveSpyRemote struct {
	mu           sync.Mutex
	calls        []string
	features     []string
	models       []envai.ChatModel
	capsErr      error
	modelsErr    error
	followOutput string
}

func (r *liveSpyRemote) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}
func (r *liveSpyRemote) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}
func (r *liveSpyRemote) countPrefix(prefix string) int {
	count := 0
	for _, call := range r.snapshot() {
		if strings.HasPrefix(call, prefix) {
			count++
		}
	}
	return count
}
func (r *liveSpyRemote) anyContains(text string) bool {
	for _, call := range r.snapshot() {
		if strings.Contains(call, text) {
			return true
		}
	}
	return false
}
func (r *liveSpyRemote) Capabilities(context.Context) (envai.Capabilities, error) {
	r.record("Capabilities")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.capsErr != nil {
		return envai.Capabilities{}, r.capsErr
	}
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: append([]string(nil), r.features...)}, nil
}
func (r *liveSpyRemote) ListTeams(context.Context) ([]envai.Team, error) {
	r.record("ListTeams")
	return []envai.Team{}, nil
}
func (r *liveSpyRemote) CreateChat(_ context.Context, workspace, team string) (envai.Chat, error) {
	r.record("CreateChat " + workspace + " " + team)
	return envai.Chat{ID: "chat"}, nil
}
func (r *liveSpyRemote) StartTurn(_ context.Context, chatID, message string) (envai.Turn, error) {
	r.record("StartTurn " + chatID + " " + message)
	return envai.Turn{TurnID: "turn"}, nil
}
func (r *liveSpyRemote) StartTurnWithModel(_ context.Context, chatID, message, model string) (envai.Turn, error) {
	r.record("StartTurnWithModel " + chatID + " " + message + " " + model)
	return envai.Turn{TurnID: "turn"}, nil
}
func (r *liveSpyRemote) ListModels(context.Context) ([]envai.ChatModel, error) {
	r.record("ListModels")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.modelsErr != nil {
		return nil, r.modelsErr
	}
	return append([]envai.ChatModel(nil), r.models...), nil
}
func (r *liveSpyRemote) FollowTurn(context.Context, string, string, int64, envai.EventHandler) (envai.TurnResult, error) {
	r.record("FollowTurn")
	r.mu.Lock()
	output := r.followOutput
	r.mu.Unlock()
	if output == "" {
		output = "project reply"
	}
	return envai.TurnResult{Terminal: envai.Event{Type: "turn.completed"}, Output: output}, nil
}
func (r *liveSpyRemote) CancelTurn(_ context.Context, chatID string) error {
	r.record("CancelTurn " + chatID)
	return nil
}

type liveRequestSnapshot struct {
	model     string
	system    string
	toolNames []string
	texts     []string
}

type fakeLivePlan struct {
	mu           sync.Mutex
	catalog      []planinference.CatalogEntry
	catalogHook  func(call int) ([]planinference.CatalogEntry, error)
	catalogCalls int
	streamCalls  int
	requests     []liveRequestSnapshot
	handler      func(call int, req *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error)
	started      chan int
	block        atomic.Bool
}

func newFakeLivePlan(models ...string) *fakeLivePlan {
	entries := []planinference.CatalogEntry{}
	for _, model := range models {
		entries = append(entries, planinference.CatalogEntry{Model: model})
	}
	return &fakeLivePlan{catalog: entries, started: make(chan int, 16)}
}
func (f *fakeLivePlan) Catalog(ctx context.Context) ([]planinference.CatalogEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.catalogCalls++
	if f.catalogHook != nil {
		return f.catalogHook(f.catalogCalls)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]planinference.CatalogEntry(nil), f.catalog...), nil
}
func flattenLiveMessage(message *agent.Message) string {
	if message == nil {
		return ""
	}
	if message.User != nil {
		var text string
		_ = json.Unmarshal(message.User.Content, &text)
		return "user:" + text
	}
	if message.Assistant != nil {
		var text strings.Builder
		for _, block := range message.Assistant.Content {
			if block.Type == agent.BlockTypeText {
				text.WriteString(block.Text)
			}
		}
		return "assistant:" + text.String()
	}
	if message.ToolResult != nil {
		var text strings.Builder
		for _, block := range message.ToolResult.Content {
			if block.Type == agent.BlockTypeText {
				text.WriteString(block.Text)
			}
		}
		return "toolResult:" + text.String()
	}
	return ""
}
func (f *fakeLivePlan) StreamTurn(ctx context.Context, req *agent.TurnRequest, onText func(string), _ func(string)) (*agent.AssistantMessage, error) {
	f.mu.Lock()
	f.streamCalls++
	call := f.streamCalls
	snapshot := liveRequestSnapshot{model: req.Model, system: req.System}
	for _, tool := range req.Tools {
		if tool != nil {
			snapshot.toolNames = append(snapshot.toolNames, tool.Name())
		}
	}
	for _, message := range req.Messages {
		snapshot.texts = append(snapshot.texts, flattenLiveMessage(message))
	}
	f.requests = append(f.requests, snapshot)
	handler := f.handler
	f.mu.Unlock()
	select {
	case f.started <- call:
	default:
	}
	if f.block.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if handler != nil {
		return handler(call, req, onText)
	}
	if onText != nil {
		onText("live reply")
	}
	return liveAssistantMessage("live reply"), nil
}
func (f *fakeLivePlan) counts() (catalog, stream int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.catalogCalls, f.streamCalls
}
func (f *fakeLivePlan) requestAt(index int) liveRequestSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[index]
}
func liveAssistantMessage(text string) *agent.AssistantMessage {
	return &agent.AssistantMessage{Role: "assistant", StopReason: "stop", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: text}}}
}

func livePlanTestServer(t *testing.T, live *fakeLivePlan, remote *liveSpyRemote) *Server {
	t.Helper()
	return testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.LivePlan = live
	})
}

func postLiveMessage(t *testing.T, s *Server, sessionID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return request(s, "POST", "/api/sessions/"+sessionID+"/messages", body, ownerHeaders())
}

type liveEchoTool struct {
	mu    sync.Mutex
	calls []string
}

func (tool *liveEchoTool) Name() string        { return "echo" }
func (tool *liveEchoTool) Description() string { return "echo text" }
func (tool *liveEchoTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`)
}
func (tool *liveEchoTool) Exec(_ context.Context, args json.RawMessage) agent.Result {
	tool.mu.Lock()
	defer tool.mu.Unlock()
	tool.calls = append(tool.calls, string(args))
	return agent.TextResult("echo-output")
}

func TestLivePlanChatModelsWireAndRefresh(t *testing.T) {
	fake := newFakeLivePlan("gpt-live-1", "gpt-live-2")
	remote := &liveSpyRemote{features: []string{"strict_model", "turn_model_override"}, models: []envai.ChatModel{{ID: "vendor/alpha", DisplayName: "Alpha"}}}
	s := livePlanTestServer(t, fake, remote)
	if w := request(s, "GET", "/api/chat-models", "", nil); w.Code != 401 {
		t.Fatal(w.Code, w.Body)
	}
	if catalog, _ := fake.counts(); catalog != 0 {
		t.Fatalf("unauthenticated catalog calls = %d", catalog)
	}
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var body struct {
		Models        []envai.ChatModel `json:"models"`
		PlanModels    []envai.ChatModel `json:"plan_models"`
		PlanMode      string            `json:"plan_mode"`
		DefaultSource string            `json:"default_source"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.PlanMode != "live" || len(body.PlanModels) != 2 || body.PlanModels[0].ID != "gpt-live-1" || body.PlanModels[0].DisplayName != "gpt-live-1" || body.PlanModels[1].ID != "gpt-live-2" || len(body.Models) != 1 || body.DefaultSource != "project" {
		t.Fatalf("body = %+v raw=%s", body, w.Body)
	}
	if strings.Contains(w.Body.String(), "test-manager-token") {
		t.Fatal("secret in response")
	}
	fake.mu.Lock()
	fake.catalog = []planinference.CatalogEntry{{Model: "gpt-live-3"}}
	fake.mu.Unlock()
	w = request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"plan_mode":"live"`) || !strings.Contains(w.Body.String(), `"id":"gpt-live-3"`) || strings.Contains(w.Body.String(), "gpt-live-1") {
		t.Fatal(w.Code, w.Body)
	}
	explicitFake := newFakeLivePlan("gpt-live-1")
	explicit := testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.LivePlan = explicitFake
		c.CEOPlanModel = "gpt-live-1"
	})
	w = request(explicit, "GET", "/api/chat-models", "", ownerHeaders())
	if !strings.Contains(w.Body.String(), `"default_source":"chatgpt_plan"`) || !strings.Contains(w.Body.String(), `"default_plan_model":"gpt-live-1"`) {
		t.Fatal(w.Body)
	}
	missingFake := newFakeLivePlan("gpt-live-1")
	missing := testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.LivePlan = missingFake
		c.CEOPlanModel = "absent-model"
	})
	w = request(missing, "GET", "/api/chat-models", "", ownerHeaders())
	if !strings.Contains(w.Body.String(), `"default_source":"project"`) || strings.Contains(w.Body.String(), "default_plan_model") {
		t.Fatal(w.Body)
	}
}

func TestLivePlanChatModelsTeamsUnreachableDegrades(t *testing.T) {
	fake := newFakeLivePlan("gpt-live-1")
	remote := &liveSpyRemote{capsErr: errors.New("teams SENTINEL down"), features: []string{}}
	s := livePlanTestServer(t, fake, remote)
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"plan_mode":"live"`) || !strings.Contains(w.Body.String(), `"id":"gpt-live-1"`) || !strings.Contains(w.Body.String(), `"models":[]`) || strings.Contains(w.Body.String(), "SENTINEL") {
		t.Fatal(w.Code, w.Body)
	}
	remote2 := &liveSpyRemote{features: []string{"strict_model", "turn_model_override"}, modelsErr: errors.New("models down SENTINEL")}
	s2 := livePlanTestServer(t, fake, remote2)
	w = request(s2, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"plan_mode":"live"`) || !strings.Contains(w.Body.String(), `"id":"gpt-live-1"`) || strings.Contains(w.Body.String(), "SENTINEL") {
		t.Fatal(w.Code, w.Body)
	}
}

func TestSimulationChatModelsPlanModeWire(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"plan_mode":"simulation"`) {
		t.Fatal(w.Code, w.Body)
	}
}

func TestLivePlanTurnExecutesLocallyWithoutTeamsTraffic(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	remote := &liveSpyRemote{features: []string{"strict_model", "turn_model_override"}}
	s := livePlanTestServer(t, fake, remote)
	session := newChatSession(t, s)
	w := postLiveMessage(t, s, session.ID, `{"message":"SENTINEL-PRIVATE-123","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	var posted managerstate.Session
	if err := json.Unmarshal(w.Body.Bytes(), &posted); err != nil || posted.Turn == nil || posted.Turn.PlanMode != "live" || posted.Turn.Source != "chatgpt_plan" || posted.Turn.Model != "live-model" || posted.Turn.Relay || posted.Turn.TurnID != "" {
		t.Fatal(posted, err, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Output != "live reply" || saved.Turn.TurnID != "" || saved.ChatID != "" || len(saved.Messages) != 2 || saved.Messages[0].Content != "SENTINEL-PRIVATE-123" || saved.Messages[1].Content != "live reply" || saved.Messages[1].TurnID != "" {
		t.Fatalf("saved = %+v messages=%+v", saved.Turn, saved.Messages)
	}
	if _, stream := fake.counts(); stream != 1 {
		t.Fatal(stream)
	}
	captured := fake.requestAt(0)
	if captured.model != "live-model" || len(captured.texts) != 1 || captured.texts[0] != "user:SENTINEL-PRIVATE-123" || captured.system == "" {
		t.Fatalf("captured = %+v", captured)
	}
	if remote.anyContains("SENTINEL") || remote.countPrefix("CreateChat") != 0 || remote.countPrefix("StartTurn") != 0 || remote.countPrefix("FollowTurn") != 0 || remote.countPrefix("CancelTurn") != 0 || remote.countPrefix("Capabilities") != 0 || remote.countPrefix("ListModels") != 0 {
		t.Fatalf("teams calls = %v", remote.snapshot())
	}
	established := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(established.ID, "ceo-chat", "ceo", "ceo"); err != nil {
		t.Fatal(err)
	}
	w = postLiveMessage(t, s, established.ID, `{"message":"established SENTINEL-2","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved = getChat(t, s, established.ID)
	if saved.Turn.Status != managerstate.Completed || saved.ChatID != "ceo-chat" || saved.Turn.TurnID != "" {
		t.Fatalf("established = %+v chat=%q", saved.Turn, saved.ChatID)
	}
	if remote.anyContains("SENTINEL") || remote.countPrefix("CreateChat") != 0 || remote.countPrefix("StartTurn") != 0 {
		t.Fatalf("teams calls = %v", remote.snapshot())
	}
}

func TestLivePlanValidationNoFallback(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	remote := &liveSpyRemote{}
	s := livePlanTestServer(t, fake, remote)
	session := newChatSession(t, s)
	cases := []struct {
		body string
		code int
	}{
		{`{"message":"hi","source":"chatgpt_plan","model":"unknown-model"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":" live-model"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":123}`, 400},
		{`{"message":"hi","source":"unknown","model":"live-model"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":"live-model","plan_mode":"live"}`, 400},
	}
	for _, tc := range cases {
		probe := newChatSession(t, s)
		w := postLiveMessage(t, s, probe.ID, tc.body)
		if w.Code != tc.code {
			t.Fatalf("%s => %d %s", tc.body, w.Code, w.Body)
		}
		saved, _ := s.cfg.Store.GetSession(probe.ID)
		if saved.Turn != nil || len(saved.Messages) != 0 {
			t.Fatalf("%s persisted %+v", tc.body, saved)
		}
	}
	remoteWithoutCaps := &liveSpyRemote{}
	sProject := livePlanTestServer(t, fake, remoteWithoutCaps)
	projectSession := newChatSession(t, sProject)
	w := postLiveMessage(t, sProject, projectSession.ID, `{"message":"hi","source":"project","model":"live-model"}`)
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	if saved, _ := sProject.cfg.Store.GetSession(projectSession.ID); saved.Turn != nil {
		t.Fatal(saved)
	}
	delegated := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(delegated.ID, "delegated-chat", "reviewers", "team-x"); err != nil {
		t.Fatal(err)
	}
	if w := postLiveMessage(t, s, delegated.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	ambiguous := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionRemote(ambiguous.ID, "ambiguous-chat"); err != nil {
		t.Fatal(err)
	}
	if w := postLiveMessage(t, s, ambiguous.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	if _, stream := fake.counts(); stream != 0 {
		t.Fatal(stream)
	}
	if remote.countPrefix("StartTurn") != 0 || remote.countPrefix("CreateChat") != 0 {
		t.Fatal(remote.snapshot())
	}
	failingCatalog := newFakeLivePlan("live-model")
	failingCatalog.catalogHook = func(int) ([]planinference.CatalogEntry, error) {
		return nil, errors.New("catalog SENTINEL down")
	}
	sFailing := livePlanTestServer(t, failingCatalog, remote)
	failSession := newChatSession(t, sFailing)
	w = postLiveMessage(t, sFailing, failSession.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "chat_models_unavailable") || strings.Contains(w.Body.String(), "SENTINEL") {
		t.Fatal(w.Code, w.Body)
	}
	if saved, _ := sFailing.cfg.Store.GetSession(failSession.ID); saved.Turn != nil || len(saved.Messages) != 0 {
		t.Fatal(saved)
	}
	_ = session
}

func TestLivePlanSourceSwitchLocalProjectLocal(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	remote := &liveSpyRemote{features: []string{"strict_model", "turn_model_override"}, followOutput: "project reply"}
	s := livePlanTestServer(t, fake, remote)
	session := newChatSession(t, s)
	w := postLiveMessage(t, s, session.ID, `{"message":"SENTINEL-LOCAL-1","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	if remote.anyContains("SENTINEL") || remote.countPrefix("StartTurn") != 0 {
		t.Fatal(remote.snapshot())
	}
	w = postLiveMessage(t, s, session.ID, `{"message":"project please","source":"project"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Source != "project" || saved.Turn.PlanMode != "" || saved.Turn.Output != "project reply" {
		t.Fatalf("project turn = %+v", saved.Turn)
	}
	if !remote.anyContains("StartTurn chat project please") || remote.anyContains("SENTINEL-LOCAL-1") {
		t.Fatalf("project payload leaked local history: %v", remote.snapshot())
	}
	callsBefore := len(remote.snapshot())
	w = postLiveMessage(t, s, session.ID, `{"message":"back local","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved = getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.PlanMode != "live" || len(saved.Messages) != 6 {
		t.Fatalf("local again = %+v messages=%d", saved.Turn, len(saved.Messages))
	}
	if len(remote.snapshot()) != callsBefore || remote.anyContains("SENTINEL") {
		t.Fatalf("local turn called teams: %v", remote.snapshot())
	}
	second := fake.requestAt(1)
	joined := strings.Join(second.texts, "|")
	if !strings.Contains(joined, "SENTINEL-LOCAL-1") || !strings.Contains(joined, "project reply") || !strings.Contains(joined, "project please") || !strings.HasSuffix(joined, "user:back local") {
		t.Fatalf("second local request = %v", second.texts)
	}
	legacy := newChatSession(t, s)
	w = postLiveMessage(t, s, legacy.ID, `{"message":"legacy ordinary"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved = getChat(t, s, legacy.ID)
	if saved.Turn.Source != "project" || saved.Turn.PlanMode != "" || saved.Turn.Output != "project reply" {
		t.Fatalf("legacy = %+v", saved.Turn)
	}
	if _, stream := fake.counts(); stream != 2 {
		t.Fatal(stream)
	}
}

func TestLivePlanCancelStopsStreamNoRemoteCancel(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	fake.block.Store(true)
	remote := &liveSpyRemote{}
	s := livePlanTestServer(t, fake, remote)
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(session.ID, "ceo-chat", "ceo", "ceo"); err != nil {
		t.Fatal(err)
	}
	w := postLiveMessage(t, s, session.ID, `{"message":"SENTINEL-CANCEL","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	select {
	case <-fake.started:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not start")
	}
	w = request(s, "POST", "/api/sessions/"+session.ID+"/cancel", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Cancelled || len(saved.Messages) != 1 {
		t.Fatalf("saved = %+v messages=%+v", saved.Turn, saved.Messages)
	}
	if remote.anyContains("SENTINEL") || remote.countPrefix("CancelTurn") != 0 || remote.countPrefix("StartTurn") != 0 || remote.countPrefix("CreateChat") != 0 {
		t.Fatalf("remote = %v", remote.snapshot())
	}
	if _, stream := fake.counts(); stream != 1 {
		t.Fatal(stream)
	}
	fake.block.Store(false)
	w = postLiveMessage(t, s, session.ID, `{"message":"after cancel","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	if saved := getChat(t, s, session.ID); saved.Turn.Status != managerstate.Completed || saved.Messages[len(saved.Messages)-1].Content != "live reply" {
		t.Fatalf("after cancel = %+v", saved)
	}
}

func TestLivePlanFailureSanitizedPausedBlocksAndNoRetry(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	var fail atomic.Bool
	fail.Store(true)
	fake.handler = func(int, *agent.TurnRequest, func(string)) (*agent.AssistantMessage, error) {
		if fail.Load() {
			return nil, errors.New("provider SENTINEL-SECRET https://attacker.example/leak")
		}
		return liveAssistantMessage("recovered locally"), nil
	}
	remote := &liveSpyRemote{}
	s := livePlanTestServer(t, fake, remote)
	session := newChatSession(t, s)
	w := postLiveMessage(t, s, session.ID, `{"message":"SENTINEL-FAIL","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "local plan turn failed" || len(saved.Messages) != 1 {
		t.Fatalf("saved = %+v messages=%+v", saved.Turn, saved.Messages)
	}
	if strings.Contains(saved.Turn.Reason, "SENTINEL") {
		t.Fatal(saved.Turn.Reason)
	}
	if _, stream := fake.counts(); stream != 1 {
		t.Fatal(stream)
	}
	if remote.countPrefix("StartTurn") != 0 || remote.anyContains("SENTINEL") {
		t.Fatal(remote.snapshot())
	}
	w = postLiveMessage(t, s, session.ID, `{"message":"while paused","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	w = request(s, "POST", "/api/sessions/"+session.ID+"/recover", `{}`, ownerHeaders())
	if w.Code != 409 || !strings.Contains(w.Body.String(), "cannot be recovered") {
		t.Fatal(w.Code, w.Body)
	}
	if _, stream := fake.counts(); stream != 1 {
		t.Fatal("recover resubmitted")
	}
	fail.Store(false)
	w = request(s, "POST", "/api/sessions/"+session.ID+"/cancel", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	w = postLiveMessage(t, s, session.ID, `{"message":"again","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved = getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Output != "recovered locally" {
		t.Fatalf("saved = %+v", saved.Turn)
	}
	if _, stream := fake.counts(); stream != 2 {
		t.Fatal(stream)
	}
}

func TestLivePlanTypedFailureAndEmptyReplyPause(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	fake.handler = func(int, *agent.TurnRequest, func(string)) (*agent.AssistantMessage, error) {
		return nil, planinference.ErrPlanExhausted
	}
	s := livePlanTestServer(t, fake, &liveSpyRemote{})
	session := newChatSession(t, s)
	if w := postLiveMessage(t, s, session.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	if saved := getChat(t, s, session.ID); saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "plan_exhausted" {
		t.Fatal(saved.Turn)
	}
	emptyFake := newFakeLivePlan("live-model")
	emptyFake.handler = func(int, *agent.TurnRequest, func(string)) (*agent.AssistantMessage, error) {
		return liveAssistantMessage(""), nil
	}
	s2 := livePlanTestServer(t, emptyFake, &liveSpyRemote{})
	session2 := newChatSession(t, s2)
	if w := postLiveMessage(t, s2, session2.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s2.wg.Wait()
	if saved := getChat(t, s2, session2.ID); saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "malformed_response" || len(saved.Messages) != 1 {
		t.Fatal(saved)
	}
}

func TestLivePlanRevocationBetweenAdmissionAndExecution(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	fake.catalogHook = func(call int) ([]planinference.CatalogEntry, error) {
		if call == 1 {
			return []planinference.CatalogEntry{{Model: "live-model"}}, nil
		}
		return []planinference.CatalogEntry{}, nil
	}
	remote := &liveSpyRemote{}
	s := livePlanTestServer(t, fake, remote)
	session := newChatSession(t, s)
	w := postLiveMessage(t, s, session.ID, `{"message":"SENTINEL-REVOKE","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "model_unavailable" {
		t.Fatalf("saved = %+v", saved.Turn)
	}
	if _, stream := fake.counts(); stream != 0 {
		t.Fatal("stream called after revocation")
	}
	if remote.anyContains("SENTINEL") || remote.countPrefix("StartTurn") != 0 {
		t.Fatal(remote.snapshot())
	}
	revoked := newFakeLivePlan("live-model")
	revoked.catalogHook = func(call int) ([]planinference.CatalogEntry, error) {
		if call == 1 {
			return []planinference.CatalogEntry{{Model: "live-model"}}, nil
		}
		return nil, planinference.ErrSessionUnavailable
	}
	s2 := livePlanTestServer(t, revoked, &liveSpyRemote{})
	session2 := newChatSession(t, s2)
	if w := postLiveMessage(t, s2, session2.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s2.wg.Wait()
	if saved := getChat(t, s2, session2.ID); saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "session_unavailable" {
		t.Fatal(saved.Turn)
	}
	if _, stream := revoked.counts(); stream != 0 {
		t.Fatal(stream)
	}
}

func TestLivePlanToolLoopRootMemberEmpty(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	fake.handler = func(call int, req *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error) {
		if call == 1 {
			onText("checking")
			return &agent.AssistantMessage{Role: "assistant", StopReason: "toolUse", Content: []agent.ContentBlock{
				{Type: agent.BlockTypeText, Text: "checking"},
				{Type: agent.BlockTypeToolCall, ID: "call-1", Name: "echo", Arguments: json.RawMessage(`{"text":"hello-tool"}`)},
			}}, nil
		}
		last := flattenLiveMessage(req.Messages[len(req.Messages)-1])
		if !strings.Contains(last, "echo-output") {
			return liveAssistantMessage("missing tool result"), nil
		}
		return liveAssistantMessage("tool final"), nil
	}
	remote := &liveSpyRemote{}
	s := livePlanTestServer(t, fake, remote)
	tool := &liveEchoTool{}
	var gotMember string
	var gotSession string
	s.localFirstToolsFn = func(_ context.Context, session managerstate.Session, member string) ([]agent.Tool, error) {
		gotMember = member
		gotSession = session.ID
		return []agent.Tool{tool}, nil
	}
	session := newChatSession(t, s)
	w := postLiveMessage(t, s, session.ID, `{"message":"use tool SENTINEL-TOOL","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Output != "tool final" {
		t.Fatalf("saved = %+v", saved.Turn)
	}
	if gotMember != "" || gotSession != session.ID {
		t.Fatalf("member=%q session=%q", gotMember, gotSession)
	}
	tool.mu.Lock()
	calls := append([]string(nil), tool.calls...)
	tool.mu.Unlock()
	if len(calls) != 1 || !strings.Contains(calls[0], "hello-tool") {
		t.Fatalf("tool calls = %v", calls)
	}
	captured := fake.requestAt(0)
	if len(captured.toolNames) != 1 || captured.toolNames[0] != "echo" {
		t.Fatalf("tools = %v", captured.toolNames)
	}
	if _, stream := fake.counts(); stream != 2 {
		t.Fatal(stream)
	}
	if remote.anyContains("SENTINEL") || remote.countPrefix("StartTurn") != 0 {
		t.Fatal(remote.snapshot())
	}
}

func TestRunLocalFirstChildFreshTaskOnly(t *testing.T) {
	fake := newFakeLivePlan("live-model", "child-model")
	fake.handler = func(_ int, _ *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error) {
		onText("child reply")
		return liveAssistantMessage("child reply"), nil
	}
	s := livePlanTestServer(t, fake, &liveSpyRemote{})
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AppendMessage(session.ID, managerstate.Message{ID: "seed", Role: "user", Content: "HISTORY-SENTINEL"}); err != nil {
		t.Fatal(err)
	}
	var gotMember string
	s.localFirstToolsFn = func(_ context.Context, _ managerstate.Session, member string) ([]agent.Tool, error) {
		gotMember = member
		return []agent.Tool{&liveEchoTool{}}, nil
	}
	text, err := s.runLocalFirstChild(context.Background(), session, "coder", "child-model", "Be brief.", "fresh task")
	if err != nil || text != "child reply" {
		t.Fatal(text, err)
	}
	captured := fake.requestAt(0)
	if captured.model != "child-model" || captured.system != "Be brief." || len(captured.texts) != 1 || captured.texts[0] != "user:fresh task" || gotMember != "coder" {
		t.Fatalf("captured = %+v member=%q", captured, gotMember)
	}
	if saved, _ := s.cfg.Store.GetSession(session.ID); len(saved.Messages) != 1 || saved.Turn != nil {
		t.Fatalf("child mutated session %+v", saved)
	}
	if _, err := s.runLocalFirstChild(context.Background(), session, "coder", "unknown-model", "Be brief.", "task"); err == nil || !strings.Contains(err.Error(), "model_unavailable") {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.runLocalFirstChild(cancelled, session, "coder", "child-model", "Be brief.", "task"); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatal(err)
	}
	if _, stream := fake.counts(); stream != 1 {
		t.Fatal(stream)
	}
	plain := testServer(t, nil)
	if _, err := plain.runLocalFirstChild(context.Background(), session, "coder", "child-model", "Be brief.", "task"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatal(err)
	}
}

func TestLivePlanConfigGuards(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	open := func(configure func(*Config)) (*Server, error) {
		store, err := managerstate.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg := Config{Token: testToken, Store: store}
		configure(&cfg)
		server, err := New(cfg)
		if err != nil {
			store.Close()
			return nil, err
		}
		t.Cleanup(func() { server.Close(); store.Close() })
		return server, nil
	}
	if _, err := open(func(c *Config) { c.LivePlan = fake; c.ChatGPTPlanSimulation = true }); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatal(err)
	}
	if _, err := open(func(c *Config) { c.LivePlan = fake; c.SecureCookies = true }); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatal(err)
	}
	server, err := open(func(c *Config) { c.LivePlan = fake; c.LocalFirstTeam = "company"; c.LocalWorkspace = "/tmp/ws" })
	if err != nil {
		t.Fatal(err)
	}
	if server.cfg.LocalFirstTeam != "company" || server.cfg.LocalWorkspace != "/tmp/ws" || server.cfg.LivePlan == nil {
		t.Fatal(server.cfg.LocalFirstTeam, server.cfg.LocalWorkspace)
	}
}

func TestLivePlanRestartNeverResubmits(t *testing.T) {
	dir := t.TempDir()
	store1, err := managerstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	fake1 := newFakeLivePlan("live-model")
	fake1.block.Store(true)
	spy1 := &liveSpyRemote{}
	s1, err := New(Config{Token: testToken, Store: store1, Remote: spy1, WorkspaceID: "workspace", CEOTeamID: "ceo", LivePlan: fake1})
	if err != nil {
		t.Fatal(err)
	}
	session, err := store1.CreateSession("restart")
	if err != nil {
		t.Fatal(err)
	}
	w := postLiveMessage(t, s1, session.ID, `{"message":"SENTINEL-RESTART","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	select {
	case <-fake1.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first stream did not start")
	}
	s1.Close()
	if err := store1.Close(); err != nil {
		t.Fatal(err)
	}
	if _, stream := fake1.counts(); stream != 1 {
		t.Fatal(stream)
	}
	store2, err := managerstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	fake2 := newFakeLivePlan("live-model")
	spy2 := &liveSpyRemote{}
	s2, err := New(Config{Token: testToken, Store: store2, Remote: spy2, WorkspaceID: "workspace", CEOTeamID: "ceo", LivePlan: fake2})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	time.Sleep(30 * time.Millisecond)
	if _, stream := fake2.counts(); stream != 0 {
		t.Fatal("startup resubmitted live turn")
	}
	if len(spy2.snapshot()) != 0 {
		t.Fatalf("startup teams calls = %v", spy2.snapshot())
	}
	saved, err := store2.GetSession(session.ID)
	if err != nil || saved.Turn == nil || saved.Turn.PlanMode != "live" || saved.Turn.Status != managerstate.Paused || len(saved.Messages) != 1 || saved.Messages[0].Content != "SENTINEL-RESTART" {
		t.Fatalf("restored = %+v err=%v", saved, err)
	}
	if w := request(s2, "POST", "/api/sessions/"+session.ID+"/recover", `{}`, ownerHeaders()); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	if _, stream := fake2.counts(); stream != 0 {
		t.Fatal("recover resubmitted")
	}
	if w := request(s2, "POST", "/api/sessions/"+session.ID+"/cancel", `{}`, ownerHeaders()); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	if spy2.countPrefix("CancelTurn") != 0 {
		t.Fatal(spy2.snapshot())
	}
	w = postLiveMessage(t, s2, session.ID, `{"message":"new after restart","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s2.wg.Wait()
	saved, err = store2.GetSession(session.ID)
	if err != nil || saved.Turn.Status != managerstate.Completed || saved.Messages[len(saved.Messages)-1].Content != "live reply" {
		t.Fatalf("after restart = %+v err=%v", saved, err)
	}
	if _, stream := fake2.counts(); stream != 1 {
		t.Fatal(stream)
	}
	if spy2.anyContains("SENTINEL") || spy2.countPrefix("StartTurn") != 0 || spy2.countPrefix("CreateChat") != 0 {
		t.Fatal(spy2.snapshot())
	}
	if _, stream := fake1.counts(); stream != 1 {
		t.Fatal(stream)
	}
}

func TestLivePlanCatalogRefreshOnNextTurn(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	s := livePlanTestServer(t, fake, &liveSpyRemote{})
	session := newChatSession(t, s)
	w := postLiveMessage(t, s, session.ID, `{"message":"first","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	fake.mu.Lock()
	fake.catalog = []planinference.CatalogEntry{{Model: "live-model-2"}}
	fake.mu.Unlock()
	w = postLiveMessage(t, s, session.ID, `{"message":"second old","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 400 {
		t.Fatal(w.Code, w.Body)
	}
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || len(saved.Messages) != 2 {
		t.Fatalf("rejected refresh turn changed session %+v", saved)
	}
	w = postLiveMessage(t, s, session.ID, `{"message":"second","source":"chatgpt_plan","model":"live-model-2"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	if saved := getChat(t, s, session.ID); saved.Turn.Model != "live-model-2" || saved.Turn.Status != managerstate.Completed {
		t.Fatal(saved.Turn)
	}
}

func TestLivePlanHelpersAndDirectBranches(t *testing.T) {
	if got := sanitizeLivePlanReason(nil); got != "local plan turn failed" {
		t.Fatal(got)
	}
	if got := sanitizeLivePlanReason(canceledSentinel()); got != "cancelled" {
		t.Fatal(got)
	}
	if got := sanitizeLivePlanReason(planinference.ErrSessionUnavailable); got != "session_unavailable" {
		t.Fatal(got)
	}
	cleaned := cleanLiveCatalog([]planinference.CatalogEntry{{Model: "a-model"}, {Model: "a-model"}, {Model: " bad"}, {Model: ""}, {Model: "b-model"}})
	if len(cleaned) != 2 || cleaned[1].Model != "b-model" {
		t.Fatal(cleaned)
	}
	if liveCatalogContains(cleaned, "bad model") || !liveCatalogContains(cleaned, "a-model") {
		t.Fatal("contains")
	}
	history, prompt, err := localHistory(managerstate.Session{Messages: []managerstate.Message{
		{ID: "m1", Role: "user", Content: "before", LocalInitiated: true},
		{ID: "m2", Role: "system", Content: "notice", LocalInitiated: true},
		{ID: "m3", Role: "assistant", Content: "answer", LocalInitiated: true},
		{ID: "m4", Role: "assistant", Content: "foreign answer"},
		{ID: "m5", Role: "user", Content: "foreign prompt"},
		{ID: "req-user", Role: "user", Content: "now", LocalInitiated: true},
	}}, "req")
	if err != nil || prompt != "now" || len(history) != 2 {
		t.Fatal(history, prompt, err)
	}
	if _, _, err := localHistory(managerstate.Session{}, "missing"); err == nil {
		t.Fatal("missing prompt accepted")
	}
	if text := finalAssistantText([]*agent.Message{nil, {User: &agent.UserMessage{}}}); text != "" {
		t.Fatal(text)
	}
	fake := newFakeLivePlan("live-model")
	s := livePlanTestServer(t, fake, &liveSpyRemote{})
	if err := s.authorizeLocalModel(context.Background(), " bad"); !errors.Is(err, planinference.ErrModelUnavailable) {
		t.Fatal(err)
	}
	plain := testServer(t, nil)
	if err := plain.authorizeLocalModel(context.Background(), "live-model"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatal(err)
	}
	simRemote := newPlanFakeRemote()
	sim := planServer(t, simRemote)
	if err := sim.authorizeLocalModel(context.Background(), planinference.SimulatorSmidrModel); err != nil {
		t.Fatal(err)
	}
	if err := sim.authorizeLocalModel(context.Background(), "unknown-model"); !errors.Is(err, planinference.ErrModelUnavailable) {
		t.Fatal(err)
	}
	childText, err := sim.runLocalFirstChild(context.Background(), managerstate.Session{}, "", planinference.SimulatorSmidrModel, "sys", "hello")
	if err != nil || childText != "Simulated Smidr response." {
		t.Fatal(childText, err)
	}
}

func canceledSentinel() error { return context.Canceled }

func TestRunLocalFirstChildPinnedNeverFallsBackToSimulator(t *testing.T) {
	simRemote := newPlanFakeRemote()
	sim := planServer(t, simRemote)
	pinned := localDelegationMemberSnapshot{logicalName: "coder", wireName: "wrapped-coder", agentID: "agent-1", source: planSourceChatGPTPlan, model: planinference.SimulatorCoderModel, instructions: "Code", tools: []string{"read"}}
	if _, err := sim.runLocalFirstChildPinned(context.Background(), managerstate.Session{ID: "sim-session"}, pinned, "task"); err == nil || !strings.Contains(err.Error(), "model_unavailable") {
		t.Fatalf("pinned live flow must refuse simulator model: %v", err)
	}
	pinned.model = "gpt-live-model"
	if _, err := sim.runLocalFirstChildPinned(context.Background(), managerstate.Session{ID: "sim-session"}, pinned, "task"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("pinned live flow without a live client must fail instead of using the simulator: %v", err)
	}
	text, err := sim.runLocalFirstChild(context.Background(), managerstate.Session{}, "", planinference.SimulatorSmidrModel, "sys", "hello")
	if err != nil || text != "Simulated Smidr response." {
		t.Fatalf("unpinned simulation child must keep working: %q %v", text, err)
	}
}

func TestRunLocalFirstChildErrorBranches(t *testing.T) {
	fake := newFakeLivePlan("child-model")
	s := livePlanTestServer(t, fake, &liveSpyRemote{})
	session := managerstate.Session{ID: "child-session"}
	if _, err := s.runLocalFirstChild(nil, session, "coder", "child-model", "sys", "task"); err == nil {
		t.Fatal("nil context accepted")
	}
	if _, err := s.runLocalFirstChild(context.Background(), session, "coder", "child-model", "sys", "  "); err == nil || !strings.Contains(err.Error(), "invalid_request") {
		t.Fatal(err)
	}
	s.localFirstToolsFn = func(context.Context, managerstate.Session, string) ([]agent.Tool, error) {
		return nil, errors.New("tools SENTINEL failed")
	}
	if _, err := s.runLocalFirstChild(context.Background(), session, "coder", "child-model", "sys", "task"); err == nil || !strings.Contains(err.Error(), "local plan child: local plan turn failed") || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal(err)
	}
	s.localFirstToolsFn = nil
	fake.handler = func(int, *agent.TurnRequest, func(string)) (*agent.AssistantMessage, error) {
		return nil, errors.New("stream SENTINEL failed")
	}
	if _, err := s.runLocalFirstChild(context.Background(), session, "coder", "child-model", "sys", "task"); err == nil || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal(err)
	}
	fake.handler = func(int, *agent.TurnRequest, func(string)) (*agent.AssistantMessage, error) {
		return liveAssistantMessage(""), nil
	}
	if _, err := s.runLocalFirstChild(context.Background(), session, "coder", "child-model", "sys", "task"); err == nil || !strings.Contains(err.Error(), "malformed_response") {
		t.Fatal(err)
	}
}

func TestLivePlanDirectScheduleRecoverAndToolsError(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	s := livePlanTestServer(t, fake, &liveSpyRemote{})
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "req-live", "hello", "live-model", "chatgpt_plan", false, planModeLive); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.PauseSessionTurn(session.ID, "req-live", "paused"); err != nil {
		t.Fatal(err)
	}
	s.scheduleSession(session.ID, true)
	s.wg.Wait()
	if saved := getChat(t, s, session.ID); saved.Turn.Status != managerstate.Paused {
		t.Fatal(saved.Turn)
	}
	if _, stream := fake.counts(); stream != 0 {
		t.Fatal("recover scheduled live stream")
	}
	s.runLivePlanTurn(session.ID, "wrong-request")
	toolsFake := newFakeLivePlan("live-model")
	s2 := livePlanTestServer(t, toolsFake, &liveSpyRemote{})
	s2.localFirstToolsFn = func(context.Context, managerstate.Session, string) ([]agent.Tool, error) {
		return nil, errors.New("tools SENTINEL unavailable")
	}
	session2 := newChatSession(t, s2)
	w := postLiveMessage(t, s2, session2.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s2.wg.Wait()
	saved := getChat(t, s2, session2.ID)
	if saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "local plan turn failed" || strings.Contains(saved.Turn.Reason, "SENTINEL") {
		t.Fatalf("saved = %+v", saved.Turn)
	}
	if _, stream := toolsFake.counts(); stream != 0 {
		t.Fatal(stream)
	}
}

func TestLivePlanCancelDuringStreamPreventsCompletion(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	s := livePlanTestServer(t, fake, &liveSpyRemote{})
	session := newChatSession(t, s)
	var requestID atomic.Value
	requestID.Store("")
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	fake.handler = func(int, *agent.TurnRequest, func(string)) (*agent.AssistantMessage, error) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		if id, _ := requestID.Load().(string); id != "" {
			_, _ = s.cfg.Store.CancelSessionTurn(session.ID, id)
		}
		return liveAssistantMessage("too late"), nil
	}
	w := postLiveMessage(t, s, session.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	var posted managerstate.Session
	if err := json.Unmarshal(w.Body.Bytes(), &posted); err != nil || posted.Turn == nil {
		t.Fatal(err, w.Body)
	}
	requestID.Store(posted.Turn.RequestID)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not enter")
	}
	close(release)
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Cancelled || len(saved.Messages) != 1 {
		t.Fatalf("saved = %+v messages=%+v", saved.Turn, saved.Messages)
	}
}

func TestLivePlanWithoutRemoteConfig(t *testing.T) {
	fake := newFakeLivePlan("live-model")
	s := testServer(t, func(c *Config) { c.LivePlan = fake })
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"plan_mode":"live"`) || !strings.Contains(w.Body.String(), `"models":[]`) {
		t.Fatal(w.Code, w.Body)
	}
	session := newChatSession(t, s)
	w = postLiveMessage(t, s, session.ID, `{"message":"hi","source":"chatgpt_plan","model":"live-model"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	if saved := getChat(t, s, session.ID); saved.Turn.Status != managerstate.Completed {
		t.Fatal(saved.Turn)
	}
	w = postLiveMessage(t, s, session.ID, `{"message":"project","source":"project"}`)
	if w.Code != 503 {
		t.Fatal(w.Code, w.Body)
	}
	if _, err := s.cfg.Store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "req-nil", "hello", "live-model", "chatgpt_plan", false, planModeLive); err != nil {
		t.Fatal(err)
	}
	w = request(s, "POST", "/api/sessions/"+session.ID+"/cancel", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	failingCatalog := newFakeLivePlan()
	failingCatalog.catalogHook = func(int) ([]planinference.CatalogEntry, error) { return nil, errors.New("down SENTINEL") }
	s2 := testServer(t, func(c *Config) { c.LivePlan = failingCatalog })
	w = request(s2, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"plan_models":[]`) || strings.Contains(w.Body.String(), "SENTINEL") {
		t.Fatal(w.Code, w.Body)
	}
}
