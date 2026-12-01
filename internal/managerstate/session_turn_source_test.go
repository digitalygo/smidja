package managerstate

import "testing"

func TestSessionTurnSourceSnapshotSurvivesRestore(t *testing.T) {
	s, dir := openTestStore(t)
	session, err := s.CreateSession("CEO")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.StartSessionTurnWithModelAndSource(session.ID, "request1", "hello", "simulated-smidr", "chatgpt_plan")
	if err != nil {
		t.Fatal(err)
	}
	if pending.Turn.Source != "chatgpt_plan" || pending.Turn.Model != "simulated-smidr" {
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
	if err != nil || restored.Turn.Source != "chatgpt_plan" || restored.Turn.Model != "simulated-smidr" || restored.Turn.TurnID != "turn1" {
		t.Fatal(restored, err)
	}
	completed, err := reopened.CompleteSessionTurn(session.ID, "request1", "done")
	if err != nil || completed.Turn.Source != "chatgpt_plan" {
		t.Fatal(completed, err)
	}
	next, err := reopened.StartSessionTurnWithModelAndSource(session.ID, "request2", "next", "", "project")
	if err != nil || next.Turn.Source != "project" || next.Turn.Model != "" {
		t.Fatal(next, err)
	}
}

func TestSessionTurnSourceValidation(t *testing.T) {
	s, _ := openTestStore(t)
	session, _ := s.CreateSession("CEO")
	for _, tc := range []struct{ model, source string }{
		{"simulated-smidr", "unknown"},
		{"simulated-smidr", "ChatGPT_Plan"},
		{"", "chatgpt_plan"},
		{" bad", "chatgpt_plan"},
		{"simulated-smidr", " chatgpt_plan"},
	} {
		if _, err := s.StartSessionTurnWithModelAndSource(session.ID, "bad-"+tc.source+"-"+tc.model, "hello", tc.model, tc.source); err == nil {
			t.Fatal(tc)
		}
	}
	saved, err := s.GetSession(session.ID)
	if err != nil || saved.Turn != nil || len(saved.Messages) != 0 {
		t.Fatal(saved, err)
	}
	legacy, err := s.StartSessionTurnWithModel(session.ID, "legacy", "hello", "vendor/model")
	if err != nil || legacy.Turn.Source != "" || legacy.Turn.Model != "vendor/model" {
		t.Fatal(legacy, err)
	}
}
