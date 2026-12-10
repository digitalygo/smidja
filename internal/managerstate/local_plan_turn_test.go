package managerstate

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func TestLivePlanTurnLifecycleAndValidation(t *testing.T) {
	s, dir := openTestStore(t)
	session, err := s.CreateSession("live")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "live-1", "LIVE-SENTINEL", "live-model", "chatgpt_plan", false, PlanModeLive)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Turn.PlanMode != PlanModeLive || pending.Turn.Source != "chatgpt_plan" || pending.Turn.Model != "live-model" || pending.Turn.TurnID != "" || pending.ChatID != "" {
		t.Fatal(pending.Turn, pending.ChatID)
	}
	if !pending.Turn.IsLivePlan() {
		t.Fatal("live predicate")
	}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"attach remote", func() error { _, err := s.AttachSessionTurn(session.ID, "live-1", "chat", "turn"); return err }},
		{"record remote output", func() error { _, err := s.RecordSessionOutput(session.ID, "live-1", "remote"); return err }},
		{"complete remote", func() error { _, err := s.CompleteSessionTurn(session.ID, "live-1", "remote"); return err }},
		{"resume follow", func() error { _, err := s.ResumeSessionFollow(session.ID, "live-1"); return err }},
		{"record sequence", func() error { _, err := s.RecordSessionSequence(session.ID, "live-1", 1); return err }},
		{"complete local empty", func() error { _, err := s.CompleteLocalSessionTurn(session.ID, "live-1", "  "); return err }},
		{"start second live", func() error {
			_, err := s.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "live-2", "again", "live-model", "chatgpt_plan", false, PlanModeLive)
			return err
		}},
		{"start project during live", func() error {
			_, err := s.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "live-2", "again", "", "project", false, "")
			return err
		}},
	} {
		if err := tc.call(); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	completed, err := s.CompleteLocalSessionTurn(session.ID, "live-1", "local done")
	if err != nil {
		t.Fatal(err)
	}
	if completed.Turn.Status != Completed || completed.Turn.PlanMode != PlanModeLive || completed.Turn.TurnID != "" || completed.ChatID != "" || len(completed.Messages) != 2 || completed.Messages[1].Role != "assistant" || completed.Messages[1].Content != "local done" || completed.Messages[1].TurnID != "" {
		t.Fatal(completed)
	}
	if _, err := s.CompleteLocalSessionTurn(session.ID, "live-1", "again"); !errors.Is(err, ErrConflict) {
		t.Fatal("duplicate local completion accepted")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restored, err := reopened.GetSession(session.ID)
	if err != nil || restored.Turn.PlanMode != PlanModeLive || restored.Turn.Status != Completed || len(restored.Messages) != 2 || restored.Messages[0].Content != "LIVE-SENTINEL" {
		t.Fatal(restored, err)
	}
	next, err := reopened.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "proj-1", "next", "", "project", false, "")
	if err != nil || next.Turn.PlanMode != "" || next.Turn.Source != "project" {
		t.Fatal(next, err)
	}
}

func TestLivePlanTurnValidation(t *testing.T) {
	s, _ := openTestStore(t)
	session, err := s.CreateSession("live")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		model, source, planMode string
		relay                   bool
	}{
		{"live-model", "project", PlanModeLive, false},
		{"live-model", "chatgpt_plan", PlanModeLive, true},
		{"", "chatgpt_plan", PlanModeLive, false},
		{"live-model", "chatgpt_plan", "bogus", false},
		{"live-model", "chatgpt_plan", "Live", false},
		{"", "project", PlanModeSimulation, false},
		{"sim-model", "project", PlanModeSimulation, false},
	}
	for i, tc := range cases {
		_, err := s.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, fmt.Sprintf("bad-%d", i), "hello", tc.model, tc.source, tc.relay, tc.planMode)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	saved, err := s.GetSession(session.ID)
	if err != nil || saved.Turn != nil || len(saved.Messages) != 0 {
		t.Fatal(saved, err)
	}
	simulated, err := s.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "sim-1", "hello", "sim-model", "chatgpt_plan", false, PlanModeSimulation)
	if err != nil || simulated.Turn.PlanMode != PlanModeSimulation || simulated.Turn.IsLivePlan() {
		t.Fatal(simulated, err)
	}
	if _, err := s.CompleteLocalSessionTurn(session.ID, "sim-1", "local"); !errors.Is(err, ErrConflict) {
		t.Fatal("simulation turn completed locally")
	}
	paused, err := s.PauseSessionTurn(session.ID, "sim-1", "stream lost")
	if err != nil || paused.Turn.Status != Paused {
		t.Fatal(paused, err)
	}
	cancelled, err := s.CancelSessionTurn(session.ID, "sim-1")
	if err != nil || cancelled.Turn.Status != Cancelled || cancelled.Turn.PlanMode != PlanModeSimulation {
		t.Fatal(cancelled, err)
	}
	live, err := s.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "live-1", "hello", "live-model", "chatgpt_plan", false, PlanModeLive)
	if err != nil || live.Turn.PlanMode != PlanModeLive {
		t.Fatal(live, err)
	}
	pausedLive, err := s.PauseSessionTurn(session.ID, "live-1", "provider revoked")
	if err != nil || pausedLive.Turn.Status != Paused || pausedLive.Turn.Reason != "provider revoked" {
		t.Fatal(pausedLive, err)
	}
	if _, err := s.CompleteLocalSessionTurn(session.ID, "live-1", "late"); !errors.Is(err, ErrConflict) {
		t.Fatal("paused live turn completed")
	}
	if _, err := s.ResumeSessionFollow(session.ID, "live-1"); !errors.Is(err, ErrConflict) {
		t.Fatal("paused live turn resumed")
	}
	cancelledLive, err := s.CancelSessionTurn(session.ID, "live-1")
	if err != nil || cancelledLive.Turn.Status != Cancelled {
		t.Fatal(cancelledLive, err)
	}
	if _, err := s.CompleteLocalSessionTurn(session.ID, "live-1", "late"); !errors.Is(err, ErrConflict) {
		t.Fatal("cancelled live turn completed")
	}
}

const (
	liveExploreNone = iota
	liveExploreLiveSubmitting
	liveExploreLivePaused
	liveExploreProjectSubmitting
	liveExploreProjectRunning
	liveExploreProjectPaused
	liveExploreTerminal
)

type liveExploreModel struct {
	state       int
	messages    int
	currentReq  string
	terminalReq string
	chatID      string
}

func (m *liveExploreModel) apply(action, requestID string) bool {
	switch action {
	case "startLive":
		if m.state == liveExploreNone || m.state == liveExploreTerminal {
			m.state = liveExploreLiveSubmitting
			m.messages++
			m.currentReq = requestID
			return true
		}
	case "startProject":
		if m.state == liveExploreNone || m.state == liveExploreTerminal {
			m.state = liveExploreProjectSubmitting
			m.messages++
			m.currentReq = requestID
			return true
		}
	case "completeLocal":
		if m.state == liveExploreLiveSubmitting {
			m.state = liveExploreTerminal
			m.messages++
			m.terminalReq = m.currentReq
			return true
		}
	case "pause":
		switch m.state {
		case liveExploreLiveSubmitting:
			m.state = liveExploreLivePaused
			return true
		case liveExploreProjectSubmitting, liveExploreProjectRunning:
			m.state = liveExploreProjectPaused
			return true
		}
	case "cancel":
		switch m.state {
		case liveExploreLiveSubmitting, liveExploreLivePaused, liveExploreProjectSubmitting, liveExploreProjectRunning, liveExploreProjectPaused:
			m.state = liveExploreTerminal
			m.terminalReq = m.currentReq
			return true
		}
	case "attach":
		if m.state == liveExploreProjectSubmitting {
			m.state = liveExploreProjectRunning
			m.chatID = "chat"
			return true
		}
	}
	return false
}

func TestLivePlanTurnFiniteStateExploration(t *testing.T) {
	actions := []string{"startLive", "startProject", "completeLocal", "pause", "cancel", "attach"}
	const depth = 4
	sequence := make([]string, depth)
	var run func(step int)
	run = func(step int) {
		if step == depth {
			runLiveExploreSequence(t, append([]string(nil), sequence...))
			return
		}
		for _, action := range actions {
			sequence[step] = action
			run(step + 1)
		}
	}
	run(0)
}

func runLiveExploreSequence(t *testing.T, actions []string) {
	t.Helper()
	store, _ := openTestStore(t)
	session, err := store.CreateSession("explore")
	if err != nil {
		t.Fatal(err)
	}
	model := &liveExploreModel{state: liveExploreNone, currentReq: "req-none"}
	for step, action := range actions {
		requestID := fmt.Sprintf("req-%d", step)
		before, err := store.GetSession(session.ID)
		if err != nil {
			t.Fatal(err)
		}
		target := model.currentReq
		if action == "startLive" || action == "startProject" {
			target = requestID
		}
		var callErr error
		switch action {
		case "startLive":
			_, callErr = store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, target, "LIVE-SENTINEL", "live-model", "chatgpt_plan", false, PlanModeLive)
		case "startProject":
			_, callErr = store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, target, "project hello", "", "project", false, "")
		case "completeLocal":
			_, callErr = store.CompleteLocalSessionTurn(session.ID, target, "local done")
		case "pause":
			_, callErr = store.PauseSessionTurn(session.ID, target, "paused")
		case "cancel":
			_, callErr = store.CancelSessionTurn(session.ID, target)
		case "attach":
			_, callErr = store.AttachSessionTurn(session.ID, target, "chat", "turn")
		}
		expected := model.apply(action, target)
		if (callErr == nil) != expected {
			t.Fatalf("sequence %v step %d action %s state-before expected-success=%v err=%v", actions, step, action, expected, callErr)
		}
		after, err := store.GetSession(session.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !expected {
			if !errors.Is(callErr, ErrConflict) {
				t.Fatalf("sequence %v step %d action %s err=%v want conflict", actions, step, action, callErr)
			}
			if !reflect.DeepEqual(before.Turn, after.Turn) || !reflect.DeepEqual(before.Messages, after.Messages) || before.ChatID != after.ChatID {
				t.Fatalf("sequence %v step %d rejected action mutated state", actions, step)
			}
			continue
		}
		if len(after.Messages) != model.messages {
			t.Fatalf("sequence %v step %d messages=%d want %d", actions, step, len(after.Messages), model.messages)
		}
		if after.Turn == nil {
			t.Fatalf("sequence %v step %d missing turn", actions, step)
		}
		if after.ChatID != model.chatID {
			t.Fatalf("sequence %v step %d chat changed to %q want %q", actions, step, after.ChatID, model.chatID)
		}
		if after.Turn.IsLivePlan() && after.Turn.TurnID != "" {
			t.Fatalf("sequence %v step %d live turn gained remote turn identity %+v", actions, step, after.Turn)
		}
		switch model.state {
		case liveExploreLiveSubmitting, liveExploreLivePaused:
			if after.Turn.PlanMode != PlanModeLive || after.Turn.Source != "chatgpt_plan" || after.Turn.Model != "live-model" || after.Turn.Relay {
				t.Fatalf("sequence %v step %d live turn = %+v", actions, step, after.Turn)
			}
		case liveExploreProjectSubmitting, liveExploreProjectRunning, liveExploreProjectPaused:
			if after.Turn.PlanMode != "" || after.Turn.Source != "project" || after.Turn.IsLivePlan() {
				t.Fatalf("sequence %v step %d project turn = %+v", actions, step, after.Turn)
			}
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	_ = model.terminalReq
}
