package managerstate

import (
	"errors"
	"strings"
	"testing"
)

func TestRecordLocalChildResultScopedAndDurable(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession("chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartSessionTurnWithModelAndSource(session.ID, "req-1", "hello", "vendor/model", "project"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachSessionTurn(session.ID, "req-1", "chat", "turn-1"); err != nil {
		t.Fatal(err)
	}
	saved, err := store.RecordLocalChildResult(session.ID, "req-1", "coder", "wrapped-coder", "local/coder-model", "child final text")
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.LocalChildResults) != 1 {
		t.Fatalf("results = %+v", saved.LocalChildResults)
	}
	retained := saved.LocalChildResults[0]
	if retained.RequestID != "req-1" || retained.Member != "coder" || retained.Agent != "wrapped-coder" || retained.Model != "local/coder-model" || retained.Text != "child final text" || retained.At.IsZero() {
		t.Fatalf("retained = %+v", retained)
	}
	for _, message := range saved.Messages {
		if strings.Contains(message.Content, "child final text") {
			t.Fatalf("child text leaked into conversation: %+v", message)
		}
	}
	if _, err := store.RecordLocalChildResult(session.ID, "other-request", "coder", "wrapped-coder", "local/coder-model", "text"); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched request scope = %v", err)
	}
	if _, err := store.RecordLocalChildResult(session.ID, "req-1", "coder", "wrapped-coder", "local/coder-model", "  "); !errors.Is(err, ErrConflict) {
		t.Fatalf("blank text = %v", err)
	}
	if _, err := store.RecordLocalChildResult(session.ID, "req-1", "coder", "wrapped-coder", " bad", "text"); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid model = %v", err)
	}
	if _, err := store.RecordLocalChildResult(session.ID, "req-1", " padded", "wrapped-coder", "local/coder-model", "text"); !errors.Is(err, ErrConflict) {
		t.Fatalf("padded member = %v", err)
	}
	if _, err := store.RecordLocalChildResult(session.ID, "req-1", "coder", "wrapped-coder", "local/coder-model", strings.Repeat("x", MaxLocalChildResultBytes+1)); !errors.Is(err, ErrConflict) {
		t.Fatalf("oversize text = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restored, err := reopened.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.LocalChildResults) != 1 || restored.LocalChildResults[0].Text != "child final text" {
		t.Fatalf("restored = %+v", restored.LocalChildResults)
	}
}

func TestRecordLocalChildResultWithoutTurnScope(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session, err := store.CreateSession("chat")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.RecordLocalChildResult(session.ID, "", "coder", "wrapped-coder", "local/coder-model", "unscoped text")
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.LocalChildResults) != 1 || saved.LocalChildResults[0].RequestID != "" {
		t.Fatalf("results = %+v", saved.LocalChildResults)
	}
}
