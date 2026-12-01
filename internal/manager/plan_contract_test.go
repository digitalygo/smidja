package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
)

func TestChatModelsDefaultSource(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["default_source"] != "project" {
		t.Fatalf("implicit default must stay project %+v", body)
	}
	if _, ok := body["default_plan_model"]; ok {
		t.Fatalf("implicit must not advertise default plan %+v", body)
	}
	if body["plan_models"] == nil {
		t.Fatal(body)
	}
	explicitRemote := newPlanFakeRemote()
	explicit := testServer(t, func(c *Config) {
		c.Remote = explicitRemote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ChatGPTPlanSimulation = true
		c.CEOPlanModel = "custom-plan"
	})
	w = request(explicit, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var explicitBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &explicitBody); err != nil {
		t.Fatal(err)
	}
	if explicitBody["default_source"] != "chatgpt_plan" || explicitBody["default_plan_model"] != "custom-plan" {
		t.Fatalf("explicit default %+v", explicitBody)
	}
	models, ok := explicitBody["plan_models"].([]any)
	if !ok || len(models) != 3 {
		t.Fatalf("plan list %+v", explicitBody)
	}
	disabledRemote := newPlanFakeRemote()
	disabled := testServer(t, func(c *Config) { c.Remote = disabledRemote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	w = request(disabled, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "plan_models") || strings.Contains(w.Body.String(), "default_source") {
		t.Fatalf("disabled must not advertise plan %+v", w.Body)
	}
}

func TestChatPlanModelRequiresExplicitSource(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	cases := []struct {
		body string
		code int
	}{
		{`{"message":"hi","model":"simulated-smidr"}`, 400},
		{`{"message":"hi","source":"project","model":"simulated-coder"}`, 400},
		{`{"message":"hi","source":"project","model":"simulated-smidr"}`, 400},
		{`{"message":"hi","source":"chatgpt_plan","model":"simulated-smidr"}`, 202},
	}
	for _, tc := range cases {
		probe := newChatSession(t, s)
		w := request(s, "POST", "/api/sessions/"+probe.ID+"/messages", tc.body, ownerHeaders())
		if w.Code != tc.code {
			t.Fatalf("%s => %d %s want %d", tc.body, w.Code, w.Body, tc.code)
		}
		if tc.code != 202 {
			saved, _ := s.cfg.Store.GetSession(probe.ID)
			if saved.Turn != nil {
				t.Fatalf("%s persisted %+v", tc.body, saved)
			}
		} else {
			awaitPlanCondition(t, func() bool {
				_, _, clientStarts, _, _ := remote.snapshot()
				return clientStarts == 1
			})
		}
	}
	starts, modelStarts, clientStarts, _, _ := remote.snapshot()
	if starts != 0 || modelStarts != 0 || clientStarts != 1 {
		t.Fatalf("starts=%d model=%d client=%d", starts, modelStarts, clientStarts)
	}
	saved, _ := s.cfg.Store.GetSession(session.ID)
	if saved.Turn != nil {
		t.Fatal(saved)
	}
}

func TestChatBrowserCannotSwitchViaOtherKeys(t *testing.T) {
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	cases := []string{
		`{"message":"hi","team_id":"other","source":"chatgpt_plan","model":"simulated-smidr"}`,
		`{"message":"hi","chat_id":"other","source":"chatgpt_plan","model":"simulated-smidr"}`,
		`{"message":"hi","workspace_id":"other","source":"chatgpt_plan","model":"simulated-smidr"}`,
		`{"message":"hi","model_source":"chatgpt_plan","model":"simulated-smidr"}`,
		`{"message":"hi","root_source":"chatgpt_plan","model":"simulated-smidr"}`,
		`{"message":"hi","provider":"chatgpt","model":"simulated-smidr"}`,
		`{"message":"hi","relay":true,"source":"project"}`,
		`{"message":"hi","team_ref":"ceo","source":"chatgpt_plan","model":"simulated-smidr"}`,
	}
	for _, body := range cases {
		w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", body, ownerHeaders())
		if w.Code != 400 {
			t.Fatalf("%s => %d %s", body, w.Code, w.Body)
		}
		saved, _ := s.cfg.Store.GetSession(session.ID)
		if saved.Turn != nil || len(saved.Messages) != 0 {
			t.Fatalf("%s persisted %+v", body, saved)
		}
	}
	starts, modelStarts, clientStarts, _, _ := remote.snapshot()
	if starts != 0 || modelStarts != 0 || clientStarts != 0 {
		t.Fatalf("starts=%d model=%d client=%d", starts, modelStarts, clientStarts)
	}
}

func TestSanitizePlanCodes(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	for _, code := range []string{"session_unavailable", "model_unavailable", "plan_exhausted", "incomplete_response", "client_unavailable", "malformed_response", "cancelled", "invalid_request"} {
		got := sanitizeExplicitTurnReason(&envai.APIError{Status: 422, Code: code, Message: sentinel})
		if got != code {
			t.Fatal(code, got)
		}
		if strings.Contains(got, sentinel) || strings.Contains(got, "SENTINEL") {
			t.Fatal(code)
		}
	}
	if got := sanitizeExplicitTurnReason(envai.ErrClientInferenceHandshake); got != "envai client inference handshake rejected" {
		t.Fatal(got)
	}
	if got := sanitizeExplicitTurnReason(envai.ErrClientInferenceRejected); got != "envai client inference rejected" {
		t.Fatal(got)
	}
	if got := sanitizeExplicitTurnReason(&envai.APIError{Status: 500, Code: "SENTINEL-CODE", Message: sentinel}); got != "remote turn admission failed" {
		t.Fatal(got)
	}
	if got := sanitizeExplicitTurnReason(fmt.Errorf("%w: %s %s", envai.ErrUnsupportedFeature, clientInferenceSimulationFeature, sentinel)); got != clientInferenceSimulationFeature+" unavailable" {
		t.Fatal(got)
	}
	if got := sanitizeExplicitTurnReason(errors.New(sentinel)); got != "remote turn admission failed" {
		t.Fatal(got)
	}
}

func TestExplicitTurnFailedPlanCodes(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	for _, tc := range []struct {
		data string
		want string
	}{
		{`{"code":"plan_exhausted","message":"` + sentinel + `"}`, "plan_exhausted"},
		{`{"error":{"code":"session_unavailable","message":"` + sentinel + `"}}`, "session_unavailable"},
		{`{"code":"client_unavailable","message":"` + sentinel + `"}`, "client_unavailable"},
		{`{"code":"SENTINEL-CODE","message":"` + sentinel + `"}`, "unknown native turn failure"},
	} {
		if got := explicitTurnFailedDetail(json.RawMessage(tc.data)); got != tc.want {
			t.Fatalf("%s => %s want %s", tc.data, got, tc.want)
		}
		if strings.Contains(explicitTurnFailedDetail(json.RawMessage(tc.data)), "SENTINEL") {
			t.Fatal(tc.data)
		}
	}
}

func TestPlanTerminalAndObserverSanitized(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak"
	remote := newPlanFakeRemote()
	s := planServer(t, remote)
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.StartSessionTurnWithModelAndSource(session.ID, "request-plan", "hi", "simulated-smidr", "chatgpt_plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.AttachSessionTurn(session.ID, "request-plan", "chat", "turn"); err != nil {
		t.Fatal(err)
	}
	event := watchEvent(1, "turn", "turn.failed")
	event.Data = json.RawMessage(`{"code":"plan_exhausted","message":"` + sentinel + `"}`)
	if err := s.observeEvent(t.Context(), session.ID, event); err != nil {
		t.Fatal(err)
	}
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || !strings.Contains(saved.Turn.Reason, "plan_exhausted") {
		t.Fatalf("%+v", saved.Turn)
	}
	if strings.Contains(saved.Turn.Reason, sentinel) {
		t.Fatal(saved.Turn.Reason)
	}
	relaySession := newChatSession(t, s)
	if _, err := s.cfg.Store.StartSessionTurnWithModelSourceAndRelay(relaySession.ID, "request-relay", "hi", "", "project", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.AttachSessionTurn(relaySession.ID, "request-relay", "chat", "turn"); err != nil {
		t.Fatal(err)
	}
	relayEvent := watchEvent(1, "turn", "turn.failed")
	relayEvent.Data = json.RawMessage(`{"code":"session_unavailable","message":"` + sentinel + `"}`)
	if err := s.observeEvent(t.Context(), relaySession.ID, relayEvent); err != nil {
		t.Fatal(err)
	}
	relaySaved := getChat(t, s, relaySession.ID)
	if relaySaved.Turn.Status != managerstate.Paused || !strings.Contains(relaySaved.Turn.Reason, "session_unavailable") {
		t.Fatalf("%+v", relaySaved.Turn)
	}
	if strings.Contains(relaySaved.Turn.Reason, sentinel) {
		t.Fatal(relaySaved.Turn.Reason)
	}
	relayEvent2 := watchEvent(2, "turn", "turn.failed")
	relayEvent2.Data = json.RawMessage(`{"code":"SENTINEL-CODE","message":"` + sentinel + `"}`)
	_ = relayEvent2
	if relaySaved.Turn.Relay != true {
		t.Fatal(relaySaved.Turn)
	}
	if saved.Turn.Relay {
		t.Fatal(saved.Turn)
	}
}

type failingClientRemote struct {
	*planFakeBase
	inferenceErr error
}

func (f *failingClientRemote) StartClientInference(_ context.Context, _ string, _ envai.ClientInferenceInput, _ *planinference.Adapter) (envai.Turn, error) {
	f.mu.Lock()
	f.clientStarts++
	f.mu.Unlock()
	return envai.Turn{}, f.inferenceErr
}

func TestScheduleRelayHandshakeFailureSanitizedNoRetry(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&envai.APIError{Status: 500, Code: "SENTINEL-CODE", Message: sentinel}, "remote turn admission failed"},
		{&envai.APIError{Code: "plan_exhausted", Message: sentinel}, "plan_exhausted"},
		{envai.ErrClientInferenceHandshake, "envai client inference handshake rejected"},
	} {
		base := &planFakeBase{features: []string{"strict_model", "turn_model_override", clientInferenceSimulationFeature}, models: []envai.ChatModel{{ID: "vendor/alpha"}}}
		remote := &failingClientRemote{planFakeBase: base, inferenceErr: tc.err}
		s := testServer(t, func(c *Config) {
			c.Remote = remote
			c.WorkspaceID = "workspace"
			c.CEOTeamID = "ceo"
			c.ChatGPTPlanSimulation = true
		})
		session := newChatSession(t, s)
		if _, err := s.cfg.Store.StartSessionTurnWithModelSourceAndRelay(session.ID, "request-relay", "hi", "", "project", true); err != nil {
			t.Fatal(err)
		}
		s.scheduleSession(session.ID, false)
		s.wg.Wait()
		saved := getChat(t, s, session.ID)
		if saved.Turn.Status != managerstate.Paused {
			t.Fatalf("expected paused got %+v err=%v", saved.Turn, tc.err)
		}
		if !strings.Contains(saved.Turn.Reason, tc.want) {
			t.Fatalf("reason %q want %q err %v", saved.Turn.Reason, tc.want, tc.err)
		}
		if strings.Contains(saved.Turn.Reason, sentinel) {
			t.Fatal(saved.Turn.Reason)
		}
		_, _, clientStarts, _, _ := base.snapshot()
		if clientStarts != 1 {
			t.Fatalf("ambiguous handshake retried clientStarts=%d", clientStarts)
		}
	}
}

func TestExplicitProjectNotEligibleStaysOrdinary(t *testing.T) {
	remote := newPlanFakeRemote()
	s := testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
	})
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"ordinary","source":"project"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		starts, _, _, _, _ := remote.snapshot()
		return starts == 1
	})
	saved := getChat(t, s, session.ID)
	if saved.Turn.Relay {
		t.Fatal(saved.Turn)
	}
	_, _, clientStarts, _, _ := remote.snapshot()
	if clientStarts != 0 {
		t.Fatal(clientStarts)
	}
	withModel := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+withModel.ID+"/messages", `{"message":"model","source":"project","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	awaitPlanCondition(t, func() bool {
		_, modelStarts, _, _, _ := remote.snapshot()
		return modelStarts == 1
	})
}

func TestPlanInferenceKindsReferenced(t *testing.T) {
	if planinference.KindPlanExhausted != "plan_exhausted" {
		t.Fatal(planinference.ErrPlanExhausted)
	}
}
