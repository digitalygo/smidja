package managerstate

import (
	"strings"
	"testing"
)

func TestSessionTurnModelSnapshotSurvivesRestore(t *testing.T) {
	s, dir := openTestStore(t)
	session, err := s.CreateSession("CEO")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.StartSessionTurnWithModel(session.ID, "request1", "hello", "vendor/model")
	if err != nil {
		t.Fatal(err)
	}
	if pending.Turn.Model != "vendor/model" {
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
	if err != nil || restored.Turn.Model != "vendor/model" || restored.Turn.TurnID != "turn1" {
		t.Fatal(restored, err)
	}
	if _, err = reopened.PauseSessionTurn(session.ID, "request1", "paused"); err != nil {
		t.Fatal(err)
	}
	following, err := reopened.ResumeSessionFollow(session.ID, "request1")
	if err != nil || following.Turn.Model != "vendor/model" {
		t.Fatal(following, err)
	}
	completed, err := reopened.CompleteSessionTurn(session.ID, "request1", "done")
	if err != nil || completed.Turn.Model != "vendor/model" {
		t.Fatal(completed, err)
	}
	next, err := reopened.StartSessionTurn(session.ID, "request2", "next")
	if err != nil || next.Turn.Model != "" {
		t.Fatal(next, err)
	}
	if _, err = reopened.CancelSessionTurn(session.ID, "request2"); err != nil {
		t.Fatal(err)
	}
	third, err := reopened.StartSessionTurnWithModel(session.ID, "request3", "other", "vendor/other")
	if err != nil || third.Turn.Model != "vendor/other" {
		t.Fatal(third, err)
	}
}

func TestSessionTurnModelValidation(t *testing.T) {
	s, _ := openTestStore(t)
	session, _ := s.CreateSession("CEO")
	for _, model := range []string{" vendor/model", "vendor/model ", "vendor/ model", "vendor/\nmodel", "vendor/\tmodel", "vendor/\r\nmodel", "vendor/\x01model", "vendor/\x7fmodel", strings.Repeat("x", 513)} {
		if _, err := s.StartSessionTurnWithModel(session.ID, "request-"+model, "hello", model); err == nil {
			t.Fatal(model)
		}
	}
	saved, err := s.GetSession(session.ID)
	if err != nil || saved.Turn != nil || len(saved.Messages) != 0 {
		t.Fatal(saved, err)
	}
	ordinary, err := s.StartSessionTurn(session.ID, "request", "hello")
	if err != nil || ordinary.Turn.Model != "" {
		t.Fatal(ordinary, err)
	}
}
