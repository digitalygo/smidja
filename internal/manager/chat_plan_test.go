package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type planFakeBase struct {
	mu            sync.Mutex
	features      []string
	models        []envai.ChatModel
	creates       int
	starts        int
	modelStarts   int
	clientStarts  int
	follows       int
	cancels       int
	clientInputs  []envai.ClientInferenceInput
	clientCtxs    []context.Context
	clientChats   []string
	clientAdapter *planinference.Adapter
	followEvents  []envai.Event
	followResult  envai.TurnResult
	followErr     error
}

func (f *planFakeBase) Capabilities(context.Context) (envai.Capabilities, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: append([]string(nil), f.features...)}, nil
}
func (f *planFakeBase) ListTeams(context.Context) ([]envai.Team, error) { return []envai.Team{}, nil }
func (f *planFakeBase) CreateChat(context.Context, string, string) (envai.Chat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	return envai.Chat{ID: "chat"}, nil
}
func (f *planFakeBase) StartTurn(context.Context, string, string) (envai.Turn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	return envai.Turn{TurnID: "turn"}, nil
}
func (f *planFakeBase) StartTurnWithModel(_ context.Context, _ string, _ string, _ string) (envai.Turn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modelStarts++
	return envai.Turn{TurnID: "turn"}, nil
}
func (f *planFakeBase) StartClientInference(ctx context.Context, chatID string, input envai.ClientInferenceInput, adapter *planinference.Adapter) (envai.Turn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clientStarts++
	f.clientInputs = append(f.clientInputs, input)
	f.clientCtxs = append(f.clientCtxs, ctx)
	f.clientChats = append(f.clientChats, chatID)
	f.clientAdapter = adapter
	return envai.Turn{TurnID: "turn-plan"}, nil
}
func (f *planFakeBase) FollowTurn(_ context.Context, _ string, _ string, after int64, handler envai.EventHandler) (envai.TurnResult, error) {
	f.mu.Lock()
	f.follows++
	events := append([]envai.Event(nil), f.followEvents...)
	result := f.followResult
	followErr := f.followErr
	f.followErr = nil
	f.mu.Unlock()
	if followErr != nil {
		return envai.TurnResult{}, followErr
	}
	for _, event := range events {
		if event.Sequence > after {
			if err := handler(event); err != nil {
				return envai.TurnResult{}, err
			}
		}
	}
	return result, nil
}
func (f *planFakeBase) CancelTurn(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
	return nil
}
func (f *planFakeBase) ListModels(context.Context) ([]envai.ChatModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]envai.ChatModel(nil), f.models...), nil
}
func (f *planFakeBase) snapshot() (starts, modelStarts, clientStarts, follows, creates int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.modelStarts, f.clientStarts, f.follows, f.creates
}

type planFakeRemote struct {
	*planFakeBase
	streamCalls    chan int64
	streamEvents   chan envai.Event
	streamFailures chan error
}

func newPlanFakeRemote() *planFakeRemote {
	return &planFakeRemote{planFakeBase: &planFakeBase{features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}, models: []envai.ChatModel{{ID: "vendor/alpha", DisplayName: "Alpha"}}}, streamCalls: make(chan int64, 8), streamEvents: make(chan envai.Event, 8), streamFailures: make(chan error, 8)}
}
func (f *planFakeRemote) StreamEvents(ctx context.Context, _ string, after int64, handler envai.EventHandler) error {
	select {
	case f.streamCalls <- after:
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-f.streamFailures:
			return err
		case event := <-f.streamEvents:
			if err := handler(event); err != nil {
				return err
			}
		}
	}
}

type planFakeNoStreamRemote struct {
	*planFakeBase
}

func planServer(t *testing.T, remote any) *Server {
	t.Helper()
	return testServer(t, func(c *Config) {
		c.Remote = remote.(Remote)
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ChatGPTPlanSimulation = true
	})
}

func awaitPlanCondition(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestChatPlanSimulatedTurnAndPerTurnContext(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello plan","source":"chatgpt_plan","model":"simulated-smidr"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, _, clientStarts, _, _ := remote.snapshot()
		return clientStarts == 1
	})
	select {
	case <-remote.streamCalls:
	case <-time.After(time.Second):
		t.Fatal("observer not started")
	}
	saved := getChat(t, s, session.ID)
	if saved.Turn.Source != "chatgpt_plan" || saved.Turn.Model != "simulated-smidr" || saved.Turn.TurnID != "turn-plan" || saved.Turn.Status != managerstate.Running {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	remote.mu.Lock()
	input := remote.clientInputs[0]
	ctx := remote.clientCtxs[0]
	adapter := remote.clientAdapter
	chatID := remote.clientChats[0]
	remote.mu.Unlock()
	if input.Message != "hello plan" || input.RootSource != "chatgpt_plan" || input.RootModel != "simulated-smidr" || chatID != "chat" || adapter == nil {
		t.Fatalf("input = %+v chat = %s adapter = %v", input, chatID, adapter)
	}
	if ctx.Err() != nil {
		t.Fatal("plan context cancelled after scheduleSession observer early return")
	}
	starts, modelStarts, clientStarts, _, creates := remote.snapshot()
	if starts != 0 || modelStarts != 0 || clientStarts != 1 || creates != 1 {
		t.Fatalf("starts=%d model=%d client=%d creates=%d", starts, modelStarts, clientStarts, creates)
	}
	remote.streamEvents <- rootOutput(1, "turn-plan", "simulated done")
	remote.streamEvents <- watchEvent(2, "turn-plan", "turn.completed")
	awaitPlanCondition(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Completed })
	saved = getChat(t, s, session.ID)
	if saved.Turn.Output != "simulated done" || saved.Turn.Source != "chatgpt_plan" {
		t.Fatalf("saved = %+v", saved.Turn)
	}
	if ctx.Err() == nil {
		t.Fatal("plan context not cancelled after terminal")
	}
	_, _, clientStarts, _, _ = remote.snapshot()
	if clientStarts != 1 {
		t.Fatal("client inference replayed")
	}
}

func TestChatPlanDefaultModelAndCustomCEOPlanModel(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, _, clientStarts, _, _ := remote.snapshot()
		return clientStarts == 1
	})
	saved := getChat(t, s, session.ID)
	if saved.Turn.Model != "simulated-smidr" || saved.Turn.Source != "chatgpt_plan" {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	remote2 := newPlanFakeRemote()
	s2 := testServer(t, func(c *Config) {
		c.Remote = remote2
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ChatGPTPlanSimulation = true
		c.CEOPlanModel = "custom-plan"
	})
	session2 := newChatSession(t, s2)
	w = request(s2, "POST", "/api/sessions/"+session2.ID+"/messages", `{"message":"hi","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, _, clientStarts, _, _ := remote2.snapshot()
		return clientStarts == 1
	})
	saved2 := getChat(t, s2, session2.ID)
	if saved2.Turn.Model != "custom-plan" {
		t.Fatalf("turn = %+v", saved2.Turn)
	}
	remote2.mu.Lock()
	input := remote2.clientInputs[0]
	remote2.mu.Unlock()
	if input.RootModel != "custom-plan" {
		t.Fatalf("input = %+v", input)
	}
}

func TestChatPlanPerTurnCancellation(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, _, clientStarts, _, _ := remote.snapshot()
		return clientStarts == 1
	})
	select {
	case <-remote.streamCalls:
	case <-time.After(time.Second):
		t.Fatal("observer not started")
	}
	remote.mu.Lock()
	ctx := remote.clientCtxs[0]
	remote.mu.Unlock()
	if ctx.Err() != nil {
		t.Fatal("cancelled early")
	}
	w = request(s, "POST", "/api/sessions/"+session.ID+"/cancel", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	if ctx.Err() == nil {
		t.Fatal("plan context not cancelled by cancel endpoint")
	}
	if getChat(t, s, session.ID).Turn.Status != managerstate.Cancelled {
		t.Fatal(getChat(t, s, session.ID).Turn)
	}
	remote.mu.Lock()
	cancels := remote.cancels
	remote.mu.Unlock()
	if cancels != 1 {
		t.Fatal(cancels)
	}
}

func TestChatPlanFollowTurnPathCancelsContext(t *testing.T) {
	base := &planFakeBase{features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}, models: []envai.ChatModel{{ID: "vendor/alpha", DisplayName: "Alpha"}}, followEvents: []envai.Event{{ChatID: "chat", TurnID: "turn-plan", Sequence: 1, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"follow done"}`)}, {ChatID: "chat", TurnID: "turn-plan", Sequence: 2, Type: "turn.completed"}}, followResult: envai.TurnResult{Terminal: envai.Event{Type: "turn.completed"}, Output: "follow done"}}
	remote := &planFakeNoStreamRemote{planFakeBase: base}
	s := planServer(t, remote)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Output != "follow done" {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	_, _, clientStarts, follows, _ := base.snapshot()
	if clientStarts != 1 || follows != 1 {
		t.Fatalf("client=%d follows=%d", clientStarts, follows)
	}
	base.mu.Lock()
	ctx := base.clientCtxs[0]
	base.mu.Unlock()
	if ctx.Err() == nil {
		t.Fatal("plan context not cancelled after FollowTurn completion")
	}
}

func TestChatPlanValidationNoFallback(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	cases := []struct {
		body string
		code int
	}{
		{`{"message":"hi","source":"unknown"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":"vendor/model"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":"simulated-unknown"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":" bad"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":123}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","client_id":"laptop"}`, 400},
		{`{"message":"hi","source":"project","device":"laptop"}`, 400},
	}
	for _, tc := range cases {
		w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", tc.body, ownerHeaders())
		if w.Code != tc.code {
			t.Fatalf("%s => %d %s", tc.body, w.Code, w.Body)
		}
		saved, _ := s.cfg.Store.GetSession(session.ID)
		if saved.Turn != nil || len(saved.Messages) != 0 {
			t.Fatalf("%s persisted turn %+v", tc.body, saved)
		}
	}
	starts, modelStarts, clientStarts, _, _ := remote.snapshot()
	if starts != 0 || modelStarts != 0 || clientStarts != 0 {
		t.Fatalf("fallback started starts=%d model=%d client=%d", starts, modelStarts, clientStarts)
	}
	delegated := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(delegated.ID, "delegated-chat", "reviewers", "team-x"); err != nil {
		t.Fatal(err)
	}
	w := request(s, "POST", "/api/sessions/"+delegated.ID+"/messages", `{"message":"hi","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	disabledRemote := newPlanFakeRemote()
	disabled := testServer(t, func(c *Config) { c.Remote = disabledRemote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	disabledSession := newChatSession(t, disabled)
	w = request(disabled, "POST", "/api/sessions/"+disabledSession.ID+"/messages", `{"message":"hi","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 409 || !strings.Contains(w.Body.String(), "not configured") {
		t.Fatal(w.Code, w.Body)
	}
	if saved, _ := disabled.cfg.Store.GetSession(disabledSession.ID); saved.Turn != nil {
		t.Fatal(saved)
	}
	noFeatureRemote := newPlanFakeRemote()
	noFeatureRemote.features = []string{"strict_model", "turn_model_override"}
	noFeature := planServer(t, noFeatureRemote)
	noFeatureSession := newChatSession(t, noFeature)
	w = request(noFeature, "POST", "/api/sessions/"+noFeatureSession.ID+"/messages", `{"message":"hi","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 409 || !strings.Contains(w.Body.String(), clientInferenceSimulationFeature) {
		t.Fatal(w.Code, w.Body)
	}
}

func TestChatPlanRecoverDoesNotResubmit(t *testing.T) {
	base := &planFakeBase{features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}, models: []envai.ChatModel{{ID: "vendor/alpha", DisplayName: "Alpha"}}, followErr: fmt.Errorf("stream interrupted")}
	remote := &planFakeNoStreamRemote{planFakeBase: base}
	s := planServer(t, remote)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	_, _, clientStarts, follows, _ := base.snapshot()
	if clientStarts != 1 || follows != 1 {
		t.Fatalf("client=%d follows=%d", clientStarts, follows)
	}
	base.mu.Lock()
	base.followEvents = []envai.Event{{ChatID: "chat", TurnID: "turn-plan", Sequence: 1, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"recovered"}`)}, {ChatID: "chat", TurnID: "turn-plan", Sequence: 2, Type: "turn.completed"}}
	base.followResult = envai.TurnResult{Terminal: envai.Event{Type: "turn.completed"}, Output: "recovered"}
	base.mu.Unlock()
	w = request(s, "POST", "/api/sessions/"+session.ID+"/recover", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved = getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Output != "recovered" {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	_, _, clientStarts, follows, _ = base.snapshot()
	if clientStarts != 1 || follows != 2 {
		t.Fatalf("recover resubmitted client=%d follows=%d", clientStarts, follows)
	}
}

func TestSchedulePlanFailsClosedWithoutClientInference(t *testing.T) {
	remote := &chatRemote{}
	s := testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ChatGPTPlanSimulation = true
	})
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.StartSessionTurnWithModelAndSource(session.ID, "request", "hi", "simulated-smidr", "chatgpt_plan"); err != nil {
		t.Fatal(err)
	}
	s.scheduleSession(session.ID, false)
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	if remote.starts != 0 || remote.creates != 1 {
		t.Fatalf("fallback starts=%d creates=%d", remote.starts, remote.creates)
	}
	noAdapterRemote := newPlanFakeRemote()
	noAdapter := testServer(t, func(c *Config) { c.Remote = noAdapterRemote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	noAdapterSession := newChatSession(t, noAdapter)
	if _, err := noAdapter.cfg.Store.StartSessionTurnWithModelAndSource(noAdapterSession.ID, "request", "hi", "simulated-smidr", "chatgpt_plan"); err != nil {
		t.Fatal(err)
	}
	noAdapter.scheduleSession(noAdapterSession.ID, false)
	noAdapter.wg.Wait()
	saved = getChat(t, noAdapter, noAdapterSession.ID)
	if saved.Turn.Status != managerstate.Paused {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	_, _, clientStarts, _, _ := noAdapterRemote.snapshot()
	if clientStarts != 0 {
		t.Fatal("client inference called without adapter")
	}
}

func TestChatProjectSourceAndLegacyOrdinary(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"ordinary","source":"project"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, _, clientStarts, _, _ := remote.snapshot()
		return clientStarts == 1
	})
	saved := getChat(t, s, session.ID)
	if saved.Turn.Source != "project" || saved.Turn.Model != "" || !saved.Turn.Relay {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	remote.mu.Lock()
	relayInput := remote.clientInputs[0]
	remote.mu.Unlock()
	if relayInput.RootSource != "project" || relayInput.RootModel != "" {
		t.Fatalf("relay input = %+v", relayInput)
	}
	starts, modelStarts, clientStarts, _, _ := remote.snapshot()
	if starts != 0 || modelStarts != 0 || clientStarts != 1 {
		t.Fatalf("starts=%d model=%d client=%d", starts, modelStarts, clientStarts)
	}
	legacy := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+legacy.ID+"/messages", `{"message":"legacy"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		starts, _, _, _, _ := remote.snapshot()
		return starts == 1
	})
	saved = getChat(t, s, legacy.ID)
	if saved.Turn.Source != "project" || saved.Turn.Relay {
		t.Fatalf("legacy turn = %+v", saved.Turn)
	}
	withModel := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+withModel.ID+"/messages", `{"message":"with model","source":"project","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, _, clientStarts, _, _ := remote.snapshot()
		return clientStarts == 2
	})
	saved = getChat(t, s, withModel.ID)
	if saved.Turn.Source != "project" || saved.Turn.Model != "vendor/model" || !saved.Turn.Relay {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	remote.mu.Lock()
	modelRelay := remote.clientInputs[1]
	remote.mu.Unlock()
	if modelRelay.RootSource != "project" || modelRelay.RootModel != "vendor/model" {
		t.Fatalf("model relay = %+v", modelRelay)
	}
	omittedModel := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+omittedModel.ID+"/messages", `{"message":"omitted model","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, modelStarts, _, _, _ := remote.snapshot()
		return modelStarts == 1
	})
	saved = getChat(t, s, omittedModel.ID)
	if saved.Turn.Source != "project" || saved.Turn.Model != "vendor/model" || saved.Turn.Relay {
		t.Fatalf("omitted model turn = %+v", saved.Turn)
	}
}

func TestChatModelsPlanModelsNegotiation(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var body struct {
		Models     []envai.ChatModel `json:"models"`
		PlanModels []envai.ChatModel `json:"plan_models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Models) != 1 || body.Models[0].ID != "vendor/alpha" {
		t.Fatalf("models = %+v", body.Models)
	}
	if len(body.PlanModels) != 2 || body.PlanModels[0].ID != "simulated-smidr" || body.PlanModels[1].ID != "simulated-coder" {
		t.Fatalf("plan_models = %+v", body.PlanModels)
	}
	disabledRemote := newPlanFakeRemote()
	disabled := testServer(t, func(c *Config) { c.Remote = disabledRemote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	w = request(disabled, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || strings.Contains(w.Body.String(), "plan_models") {
		t.Fatal(w.Code, w.Body)
	}
	noFeatureRemote := newPlanFakeRemote()
	noFeatureRemote.features = []string{"strict_model", "turn_model_override"}
	noFeature := planServer(t, noFeatureRemote)
	w = request(noFeature, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || strings.Contains(w.Body.String(), "plan_models") {
		t.Fatal(w.Code, w.Body)
	}
	if len(noFeatureRemote.models) != 1 {
		t.Fatal("models changed")
	}
}

func TestValidateManagedTeams(t *testing.T) {
	valid := map[string]privateconfig.Team{"company": {Name: "Company", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Work", Model: "vendor/root"}}}}
	if err := validateManagedTeams(valid); err != nil {
		t.Fatal(err)
	}
	if err := validateManagedTeams(nil); err != nil {
		t.Fatal(err)
	}
	cases := []map[string]privateconfig.Team{
		{"": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model"}}}},
		{"bad/id": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model"}}}},
		{"private:team": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model"}}}},
		{"client:team": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model"}}}},
		{"ok": {Name: "", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model"}}}},
		{"ok": {Name: "X"}},
		{"ok": {Name: "X", Agents: []privateconfig.Agent{{Name: "", Instructions: "Work", Model: "vendor/model"}}}},
		{"ok": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model"}, {Name: "a", Instructions: "Work", Model: "vendor/model"}}}},
		{"ok": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: "vendor/model", ModelSource: "unknown"}}}},
		{"ok": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "", Model: "vendor/model"}}}},
		{"ok": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: ""}}}},
		{"ok": {Name: "X", Agents: []privateconfig.Agent{{Name: "a", Instructions: "Work", Model: " bad", ModelSource: "chatgpt_plan"}}}},
	}
	for _, tc := range cases {
		if err := validateManagedTeams(tc); err == nil {
			t.Fatalf("accepted %+v", tc)
		}
	}
}

func TestMaterializeTeamPlanOmitsProviderModel(t *testing.T) {
	fake := &teamRemote{}
	team := privateconfig.Team{Name: "Mixed", Agents: []privateconfig.Agent{
		{Name: "manager", Instructions: "Coordinate", Model: "vendor/root", ModelSource: "project"},
		{Name: "coder", Instructions: "Code", Model: "simulated-coder", ModelSource: "chatgpt_plan"},
	}}
	result, err := MaterializeTeam(context.Background(), fake, "instance", "1", team, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if result.TeamID != "team" || len(fake.agents) != 2 {
		t.Fatalf("result = %+v agents = %+v", result, fake.agents)
	}
	if fake.agents[0].Model != "vendor/root" {
		t.Fatalf("project model = %+v", fake.agents[0])
	}
	if fake.agents[1].Model != "" {
		t.Fatalf("plan model not omitted = %+v", fake.agents[1])
	}
	bad := privateconfig.Team{Name: "Bad", Agents: []privateconfig.Agent{{Name: "x", Instructions: "Work", Model: "simulated-smidr", ModelSource: "unknown"}}}
	if _, err := MaterializeTeam(context.Background(), &teamRemote{}, "instance", "1", bad, map[string]string{}); err == nil {
		t.Fatal("bad source accepted")
	}
	badModel := privateconfig.Team{Name: "Bad", Agents: []privateconfig.Agent{{Name: "x", Instructions: "Work", Model: " bad", ModelSource: "chatgpt_plan"}}}
	if _, err := MaterializeTeam(context.Background(), &teamRemote{}, "instance", "1", badModel, map[string]string{}); err == nil {
		t.Fatal("bad plan model accepted")
	}
}

func TestManagedTeamsMaterializeAndCatalog(t *testing.T) {
	remote := &teamRemote{}
	managed := privateconfig.Team{Name: "Company", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Coordinate", Model: "vendor/root"}}}
	s := testServer(t, func(c *Config) {
		c.Remote = &managedRemote{teamRemote: remote}
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ManagedTeams = map[string]privateconfig.Team{"company": managed}
	})
	teamID, err := s.ensureTeam(context.Background(), "company")
	if err != nil || teamID != "team" {
		t.Fatalf("teamID = %s err = %v", teamID, err)
	}
	if len(remote.agents) != 1 || remote.agents[0].Model != "vendor/root" {
		t.Fatalf("agents = %+v", remote.agents)
	}
	entries, err := s.teamCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if entry["id"] == "company" && entry["origin"] == "managed" {
			found = true
			agents := entry["agents"].([]map[string]any)
			if len(agents) != 1 || agents[0]["model_source"] != "project" {
				t.Fatalf("catalog agents = %+v", agents)
			}
		}
	}
	if !found {
		t.Fatalf("managed not in catalog %+v", entries)
	}
}

type managedRemote struct {
	*teamRemote
}

func (m *managedRemote) Capabilities(context.Context) (envai.Capabilities, error) {
	return envai.Capabilities{Features: []string{}}, nil
}
func (m *managedRemote) ListTeams(context.Context) ([]envai.Team, error) { return []envai.Team{}, nil }
func (m *managedRemote) CreateChat(context.Context, string, string) (envai.Chat, error) {
	return envai.Chat{ID: "chat"}, nil
}
func (m *managedRemote) StartTurn(context.Context, string, string) (envai.Turn, error) {
	return envai.Turn{TurnID: "turn"}, nil
}
func (m *managedRemote) FollowTurn(context.Context, string, string, int64, envai.EventHandler) (envai.TurnResult, error) {
	return envai.TurnResult{}, nil
}
func (m *managedRemote) CancelTurn(context.Context, string) error { return nil }

func TestVerkDeniesPlanSources(t *testing.T) {
	remote := &teamRemote{}
	s := testServer(t, func(c *Config) {
		c.Remote = &managedRemote{teamRemote: remote}
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ManagedTeams = map[string]privateconfig.Team{"plan-team": {Name: "Plan", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Work", Model: "simulated-smidr", ModelSource: "chatgpt_plan"}}}}
	})
	workflow := managerstate.Workflow{Version: "1", TeamDefinitions: map[string]json.RawMessage{"verk-team": json.RawMessage(`{"name":"Verk","agents":[{"name":"manager","instructions":"Work","model":"simulated-smidr","model_source":"chatgpt_plan"}]}`)}}
	if _, err := s.ensureWorkflowTeam(context.Background(), workflow, "verk-team"); err == nil || !strings.Contains(err.Error(), "Verk") {
		t.Fatalf("verk team plan not denied %v", err)
	}
	if _, err := s.ensureWorkflowTeam(context.Background(), managerstate.Workflow{Version: "1"}, "plan-team"); err == nil || !strings.Contains(err.Error(), "Verk") {
		t.Fatalf("managed plan in verk not denied %v", err)
	}
	if remote.calls != 0 {
		t.Fatalf("verk plan materialized calls=%d", remote.calls)
	}
	teamID, err := s.ensureTeam(context.Background(), "plan-team")
	if err != nil || teamID != "team" {
		t.Fatalf("non-verk managed plan ensure = %s %v", teamID, err)
	}
	if len(remote.agents) != 1 || remote.agents[0].Model != "" {
		t.Fatalf("plan agents = %+v", remote.agents)
	}
}

type planHTTPUpstream struct {
	mu            sync.Mutex
	features      []string
	modelsBody    string
	admissions    int
	creates       int
	lastTurnID    string
	begins        []map[string]any
	results       []map[string]any
	simulatorHTTP []string
	simulatorWS   [][]string
	wsDone        chan struct{}
	inferDone     chan struct{}
}

func (u *planHTTPUpstream) handler(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/client-inference") {
		u.mu.Lock()
		u.simulatorHTTP = append(u.simulatorHTTP, r.Method+" "+r.URL.Path+" "+fmt.Sprint(len(r.Header.Values("X-Envai-Simulator-Device"))))
		u.mu.Unlock()
	}
	if strings.Contains(r.URL.Path, "/atp/") {
		w.Header().Set("X-Envai-Contract-Version", "3")
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/atp/v3/capabilities":
		json.NewEncoder(w).Encode(envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: u.features})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models":
		fmt.Fprint(w, u.modelsBody)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/teams":
		fmt.Fprint(w, `{"data":[]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/workspaces/workspace/chats":
		u.mu.Lock()
		u.creates++
		u.mu.Unlock()
		fmt.Fprint(w, `{"data":{"id":"chat","team_id":"ceo","workspace_id":"workspace"}}`)
	case strings.HasPrefix(r.URL.Path, "/api/v1/atp/v3/chats/") && (strings.HasSuffix(r.URL.Path, "/client-inference") || strings.HasSuffix(r.URL.Path, "/client-inference-live")):
		u.serveClientInference(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/atp/v3/chats/") && (strings.HasSuffix(r.URL.Path, "/messages") || strings.HasSuffix(r.URL.Path, "/messages-with-model")):
		data, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.admissions++
		u.lastTurnID = fmt.Sprintf("turn-%d", u.admissions)
		turnID := u.lastTurnID
		u.mu.Unlock()
		_ = data
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"status":"accepted","turn_id":"%s"}`, turnID)
	case strings.HasPrefix(r.URL.Path, "/api/v1/atp/v3/chats/") && strings.HasSuffix(r.URL.Path, "/events"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/atp/v3/chats/"), "/")
		chatID := parts[0]
		u.mu.Lock()
		turnID := u.lastTurnID
		u.mu.Unlock()
		if u.inferDone != nil {
			select {
			case <-u.inferDone:
			case <-r.Context().Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		events := []string{
			fmt.Sprintf(`{"v":3,"id":"e1","seq":1,"ts":"2026-01-01T00:00:00Z","chat_id":"%s","turn_id":"%s","agent":{"instance_id":"root","role":"orchestrator"},"type":"agent.text.done","data":{"text":"http done"}}`, chatID, turnID),
			fmt.Sprintf(`{"v":3,"id":"e2","seq":2,"ts":"2026-01-01T00:00:00Z","chat_id":"%s","turn_id":"%s","type":"turn.completed","data":{}}`, chatID, turnID),
		}
		for _, event := range events {
			fmt.Fprintf(w, "data: %s\n\n", event)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		<-r.Context().Done()
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"code":"not_found","message":"missing"}}`)
	}
}

func (u *planHTTPUpstream) serveClientInference(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.simulatorWS = append(u.simulatorWS, append([]string(nil), r.Header.Values("X-Envai-Simulator-Device")...))
	u.mu.Unlock()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	defer close(u.wsDone)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		return
	}
	var begin map[string]any
	if err := json.Unmarshal(raw, &begin); err != nil {
		return
	}
	u.mu.Lock()
	u.begins = append(u.begins, begin)
	u.lastTurnID = "turn-plan-1"
	u.mu.Unlock()
	writeWS := func(value any) bool {
		data, err := json.Marshal(value)
		if err != nil {
			return false
		}
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return conn.WriteMessage(websocket.TextMessage, data) == nil
	}
	readWS := func() (map[string]any, bool) {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, data, err := conn.ReadMessage()
		if err != nil {
			return nil, false
		}
		var frame map[string]any
		if err := json.Unmarshal(data, &frame); err != nil {
			return nil, false
		}
		return frame, true
	}
	if !writeWS(map[string]any{"type": "accepted", "turn_id": "turn-plan-1"}) {
		return
	}
	rootModel, _ := begin["root_model"].(string)
	if rootModel == "" {
		rootModel = "simulated-smidr"
	}
	if !writeWS(map[string]any{"type": "infer", "id": "infer-1", "model": rootModel, "messages": []map[string]any{{"role": "user", "content": "hello plan"}}, "tools": []map[string]any{}}) {
		return
	}
	for {
		frame, ok := readWS()
		if !ok {
			break
		}
		u.mu.Lock()
		u.results = append(u.results, frame)
		u.mu.Unlock()
		if frame["type"] == "result" {
			if u.inferDone != nil {
				close(u.inferDone)
			}
			break
		}
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, _ = conn.ReadMessage()
}

func TestChatPlanHTTPFixture(t *testing.T) {
	upstream := &planHTTPUpstream{features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}, modelsBody: `{"data":[{"id":"vendor/alpha","display_name":"Alpha","type":"llm","selectable":true}]}`, wsDone: make(chan struct{}), inferDone: make(chan struct{})}
	httpServer := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(httpServer.Close)
	client, err := envai.New(envai.Config{BaseURL: httpServer.URL, APIKey: "test-key"})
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
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), "plan_models") || !strings.Contains(w.Body.String(), "simulated-smidr") {
		t.Fatal(w.Code, w.Body)
	}
	session := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello plan","source":"chatgpt_plan"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Completed })
	saved := getChat(t, s, session.ID)
	if saved.Turn.Output != "http done" || saved.Turn.Source != "chatgpt_plan" || saved.Turn.Model != "simulated-smidr" {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	select {
	case <-upstream.wsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("client inference socket did not close after terminal")
	}
	upstream.mu.Lock()
	begins := append([]map[string]any(nil), upstream.begins...)
	results := append([]map[string]any(nil), upstream.results...)
	admissions := upstream.admissions
	creates := upstream.creates
	upstream.mu.Unlock()
	if len(begins) != 1 || begins[0]["mode"] != "simulation" || begins[0]["root_source"] != "chatgpt_plan" || begins[0]["root_model"] != "simulated-smidr" || begins[0]["message"] != "hello plan" {
		t.Fatalf("begins = %+v", begins)
	}
	foundResult := false
	foundText := false
	for _, result := range results {
		if result["type"] == "result" {
			foundResult = true
		}
		if result["text"] == "Simulated Smidr response." {
			foundText = true
		}
	}
	if !foundResult {
		t.Fatalf("results = %+v", results)
	}
	if !foundText {
		t.Fatalf("simulator result missing %+v", results)
	}
	if admissions != 0 || creates != 1 {
		t.Fatalf("admissions=%d creates=%d want no project admission", admissions, creates)
	}
	legacy := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+legacy.ID+"/messages", `{"message":"legacy"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool { return getChat(t, s, legacy.ID).Turn.Status == managerstate.Completed })
	upstream.mu.Lock()
	admissions = upstream.admissions
	upstream.mu.Unlock()
	if admissions != 1 {
		t.Fatalf("legacy admissions = %d want 1 no paid retry", admissions)
	}
	withModel := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+withModel.ID+"/messages", `{"message":"with model","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool { return getChat(t, s, withModel.ID).Turn.Status == managerstate.Completed })
	upstream.mu.Lock()
	admissions = upstream.admissions
	upstream.mu.Unlock()
	if admissions != 2 {
		t.Fatalf("with-model admissions = %d want 2", admissions)
	}
}

func TestChatPlanHTTPProjectRelay(t *testing.T) {
	upstream := &planHTTPUpstream{features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}, modelsBody: `{"data":[{"id":"vendor/alpha","display_name":"Alpha","type":"llm","selectable":true}]}`, wsDone: make(chan struct{}), inferDone: make(chan struct{})}
	httpServer := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(httpServer.Close)
	client, err := envai.New(envai.Config{BaseURL: httpServer.URL, APIKey: "test-key"})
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
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello relay","source":"project"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Completed })
	saved := getChat(t, s, session.ID)
	if saved.Turn.Output != "http done" || saved.Turn.Source != "project" || !saved.Turn.Relay {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	select {
	case <-upstream.wsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("relay socket did not close")
	}
	upstream.mu.Lock()
	begins := append([]map[string]any(nil), upstream.begins...)
	admissions := upstream.admissions
	upstream.mu.Unlock()
	if len(begins) != 1 || begins[0]["root_source"] != "project" || begins[0]["message"] != "hello relay" {
		t.Fatalf("begins = %+v", begins)
	}
	if _, present := begins[0]["root_model"]; present {
		t.Fatalf("relay without model must omit root_model %+v", begins[0])
	}
	if admissions != 0 {
		t.Fatalf("admissions=%d want relay without project admission", admissions)
	}
}
