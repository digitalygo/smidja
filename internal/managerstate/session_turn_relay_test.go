package managerstate

import "testing"

func TestSessionTurnRelaySnapshotSurvivesRestore(t *testing.T) {
	s, dir := openTestStore(t)
	session, err := s.CreateSession("CEO")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.StartSessionTurnWithModelSourceAndRelay(session.ID, "request1", "hello", "", "project", true)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Turn.Source != "project" || !pending.Turn.Relay {
		t.Fatal(pending.Turn)
	}
	if _, err = s.AttachSessionTurn(session.ID, "request1", "chat1", "turn1"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restored, err := reopened.GetSession(session.ID)
	if err != nil || !restored.Turn.Relay || restored.Turn.TurnID != "turn1" {
		t.Fatal(restored, err)
	}
	completed, err := reopened.CompleteSessionTurn(session.ID, "request1", "done")
	if err != nil || !completed.Turn.Relay {
		t.Fatal(completed, err)
	}
	next, err := reopened.StartSessionTurnWithModelAndSource(session.ID, "request2", "next", "", "project")
	if err != nil || next.Turn.Relay {
		t.Fatal(next, err)
	}
}

func TestSessionTurnRelayValidation(t *testing.T) {
	s, _ := openTestStore(t)
	session, _ := s.CreateSession("CEO")
	for _, tc := range []struct {
		model, source string
		relay         bool
	}{
		{"simulated-smidr", "chatgpt_plan", true},
		{"", "", true},
		{"", "unknown", true},
	} {
		if _, err := s.StartSessionTurnWithModelSourceAndRelay(session.ID, "bad", "hello", tc.model, tc.source, tc.relay); err == nil {
			t.Fatal(tc)
		}
	}
	saved, err := s.GetSession(session.ID)
	if err != nil || saved.Turn != nil || len(saved.Messages) != 0 {
		t.Fatal(saved, err)
	}
	relay, err := s.StartSessionTurnWithModelSourceAndRelay(session.ID, "relay", "hello", "vendor/model", "project", true)
	if err != nil || !relay.Turn.Relay || relay.Turn.Model != "vendor/model" {
		t.Fatal(relay, err)
	}
}
