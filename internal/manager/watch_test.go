package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
)

type observingRemote struct {
	chatRemote
	calls    chan int64
	events   chan envai.Event
	failures chan error
}

func (f *observingRemote) StreamEvents(ctx context.Context, _ string, after int64, handler envai.EventHandler) error {
	select {
	case f.calls <- after:
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-f.failures:
			return err
		case event := <-f.events:
			if err := handler(event); err != nil {
				return err
			}
		}
	}
}
func observingServer(t *testing.T) (*Server, *observingRemote, managerstate.Session) {
	t.Helper()
	remote := &observingRemote{calls: make(chan int64, 8), events: make(chan envai.Event, 8), failures: make(chan error, 8)}
	s := testServer(t, func(c *Config) { c.Remote = remote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionRemote(session.ID, "chat"); err != nil {
		t.Fatal(err)
	}
	return s, remote, session
}
func awaitWatch(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("observer did not reach expected state")
}
func watchEvent(sequence int64, turn, kind string) envai.Event {
	return envai.Event{ID: kind + ":" + turn, ChatID: "chat", TurnID: turn, Sequence: sequence, Type: kind}
}
func startObserved(t *testing.T, s *Server, id string) {
	t.Helper()
	if _, err := s.cfg.Store.StartSessionTurn(id, "request", "message"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.AttachSessionTurn(id, "request", "chat", "turn"); err != nil {
		t.Fatal(err)
	}
}
func rootOutput(sequence int64, turn, text string) envai.Event {
	event := watchEvent(sequence, turn, "agent.text.done")
	event.Agent = &envai.Agent{Role: "orchestrator"}
	event.Data, _ = json.Marshal(map[string]string{"text": text})
	return event
}

func TestObserverRemainsLiveForNativeDelivery(t *testing.T) {
	s, remote, session := observingServer(t)
	startObserved(t, s, session.ID)
	if !s.observeSession(session.ID) || !s.observeSession(session.ID) {
		t.Fatal("observer unavailable")
	}
	if after := <-remote.calls; after != 0 {
		t.Fatal(after)
	}
	remote.events <- rootOutput(1, "turn", "initial output")
	remote.events <- watchEvent(2, "turn", "turn.completed")
	awaitWatch(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Completed })
	remote.events <- watchEvent(3, "", "delivery.accepted")
	remote.events <- rootOutput(4, "native-delivery-turn", "background result")
	awaitWatch(t, func() bool { return getChat(t, s, session.ID).LastSequence == 4 })
	saved := getChat(t, s, session.ID)
	if len(saved.Messages) != 3 || saved.Messages[2].Content != "background result" {
		t.Fatal(saved.Messages)
	}
	select {
	case <-remote.calls:
		t.Fatal("duplicate observer")
	default:
	}
	if err := s.observeEvent(context.Background(), session.ID, rootOutput(4, "native-delivery-turn", "background result")); err != nil {
		t.Fatal(err)
	}
	if len(getChat(t, s, session.ID).Messages) != 3 {
		t.Fatal("duplicate passive final")
	}
	remote.failures <- io.EOF
	awaitWatch(t, func() bool {
		select {
		case after := <-remote.calls:
			if after != 4 {
				t.Error(after)
			}
			return true
		default:
			return false
		}
	})
	remote.failures <- envai.ErrReplayGap
	awaitWatch(t, func() bool { return len(getChat(t, s, session.ID).Messages) == 4 })
	if !strings.Contains(getChat(t, s, session.ID).Messages[3].Content, "explicit recovery") {
		t.Fatal("missing recovery diagnostic")
	}
}
func TestObserverErrorsAndTerminalStates(t *testing.T) {
	s, _, session := observingServer(t)
	startObserved(t, s, session.ID)
	for _, event := range []envai.Event{{ID: "bad", ChatID: "other", Sequence: 1}, watchEvent(2, "turn", "ping"), rootOutput(1, "turn", "invalid")} {
		if event.Type == "agent.text.done" {
			event.Data = json.RawMessage(`{`)
		}
		if err := s.observeEvent(context.Background(), session.ID, event); err == nil {
			t.Fatal("accepted invalid event", event)
		}
	}
	if err := s.observeEvent(context.Background(), session.ID, watchEvent(1, "turn", "turn.completed")); err == nil {
		t.Fatal("accepted completion without output")
	}
	if err := s.observeEvent(context.Background(), session.ID, watchEvent(1, "turn", "turn.cancelled")); err != nil {
		t.Fatal(err)
	}
	if getChat(t, s, session.ID).Turn.Status != managerstate.Cancelled {
		t.Fatal("not cancelled")
	}
	event := watchEvent(2, "turn", "agent.tool.request")
	if err := s.observeEvent(context.Background(), session.ID, event); err != nil {
		t.Fatal(err)
	}
	event = watchEvent(3, "", "agent.tool.request")
	if err := s.observeEvent(context.Background(), session.ID, event); err == nil {
		t.Fatal("missing tool identity accepted")
	}
	event = rootOutput(3, "passive", "ignored child")
	parent := "parent"
	event.Agent.ParentID = &parent
	if err := s.observeEvent(context.Background(), session.ID, event); err != nil {
		t.Fatal(err)
	}
	if len(getChat(t, s, session.ID).Messages) != 1 {
		t.Fatal("child final exposed as CEO")
	}
	other := newChatSession(t, s)
	if s.observeSession(other.ID) || s.observeSession("missing") {
		t.Fatal("watched unbound chat")
	}
	if err := s.observeEvent(context.Background(), "missing", event); err == nil {
		t.Fatal("missing session accepted")
	}
}
func TestObserverTransportFailurePausesTurn(t *testing.T) {
	s, remote, session := observingServer(t)
	startObserved(t, s, session.ID)
	s.observeSession(session.ID)
	<-remote.calls
	remote.failures <- errors.New("connection lost")
	awaitWatch(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Paused })
	if err := s.observeEvent(context.Background(), session.ID, rootOutput(1, "turn", "late")); err == nil {
		t.Fatal("paused turn silently consumed")
	}
	if getChat(t, s, session.ID).LastSequence != 0 {
		t.Fatal("cursor advanced for paused turn")
	}
}
func TestObserverSubmittingRaceCancellation(t *testing.T) {
	s, _, session := observingServer(t)
	if _, err := s.cfg.Store.StartSessionTurn(session.ID, "request", "message"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.observeEvent(ctx, session.ID, rootOutput(1, "turn", "early")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestObservedScheduleUsesStreamInsteadOfFollow(t *testing.T) {
	s, remote, session := observingServer(t)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hello"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Body)
	}
	select {
	case <-remote.calls:
	case <-time.After(time.Second):
		t.Fatal("no observer")
	}
	remote.events <- rootOutput(1, "turn", "done")
	remote.events <- watchEvent(2, "turn", "turn.completed")
	awaitWatch(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Completed })
	if remote.follows != 0 {
		t.Fatal("used per-turn follower instead of native chat observer")
	}
}
func TestChatCursorPersists(t *testing.T) {
	dir := t.TempDir()
	store, err := managerstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession("persisted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.RecordChatSequence(session.ID, 1); err == nil {
		t.Fatal("cursor without remote chat")
	}
	if _, err = store.AttachSessionRemote(session.ID, "chat"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.RecordChatSequence(session.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = store.RecordChatSequence(session.ID, 3); err == nil {
		t.Fatal("cursor gap accepted")
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = managerstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := store.GetSession(session.ID)
	if err != nil || saved.LastSequence != 1 {
		t.Fatal(saved, err)
	}
	remote := &observingRemote{calls: make(chan int64, 1), events: make(chan envai.Event), failures: make(chan error)}
	server, err := New(Config{Token: testToken, Store: store, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	select {
	case after := <-remote.calls:
		if after != 1 {
			t.Fatal(after)
		}
	case <-time.After(time.Second):
		t.Fatal("startup did not restore observer")
	}
}

func TestObserverNativeToolsFailuresAndReconnectRoute(t *testing.T) {
	s, remote, session := observingServer(t)
	remote.tool = envai.ToolRequest{CallID: "passive-call", ToolName: "disabled", Args: json.RawMessage(`{}`)}
	if err := s.observeEvent(context.Background(), session.ID, watchEvent(1, "native-turn", "agent.tool.request")); err != nil {
		t.Fatal(err)
	}
	if remote.submits != 1 || !remote.outputErrors[0] {
		t.Fatal("native passive tool not serviced")
	}
	event := watchEvent(2, "", "task.event")
	event.Data = json.RawMessage(`{"event_type":"agent.text.done","task_id":"task"}`)
	if err := s.observeEvent(context.Background(), session.ID, event); err != nil {
		t.Fatal(err)
	}
	event = watchEvent(3, "", "task.event")
	event.Data = json.RawMessage(`{"event_type":"agent.tool.request","task_id":"task"}`)
	if err := s.observeEvent(context.Background(), session.ID, event); err == nil {
		t.Fatal("unverified detached tool accepted")
	}
	startObserved(t, s, session.ID)
	event = watchEvent(3, "turn", "turn.failed")
	event.Data = json.RawMessage(`{"error":"provider unavailable"}`)
	if err := s.observeEvent(context.Background(), session.ID, event); err != nil {
		t.Fatal(err)
	}
	if getChat(t, s, session.ID).Turn.Status != managerstate.Paused {
		t.Fatal("failed turn not paused")
	}
	w := request(s, "POST", "/api/sessions/"+session.ID+"/observe", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	select {
	case after := <-remote.calls:
		if after != 3 {
			t.Fatal(after)
		}
	case <-time.After(time.Second):
		t.Fatal("reconnect did not start stream")
	}
	blank := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+blank.ID+"/observe", `{}`, ownerHeaders())
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	plain := chatServer(t, &chatRemote{})
	plainSession := newChatSession(t, plain)
	_, _ = plain.cfg.Store.AttachSessionRemote(plainSession.ID, "chat")
	w = request(plain, "POST", "/api/sessions/"+plainSession.ID+"/observe", `{}`, ownerHeaders())
	if w.Code != 503 {
		t.Fatal(w.Code, w.Body)
	}
}

func observingServerInDir(t *testing.T, dir string) (*Server, *observingRemote, managerstate.Session) {
	t.Helper()
	remote := &observingRemote{calls: make(chan int64, 8), events: make(chan envai.Event, 8), failures: make(chan error, 8)}
	store, err := managerstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Token: testToken, Store: store, Remote: remote, WorkspaceID: "workspace", CEOTeamID: "ceo"})
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(); store.Close() })
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionRemote(session.ID, "chat"); err != nil {
		t.Fatal(err)
	}
	return s, remote, session
}
func startExplicitObserved(t *testing.T, s *Server, id, model string) {
	t.Helper()
	if _, err := s.cfg.Store.StartSessionTurnWithModel(id, "request", "message", model); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.AttachSessionTurn(id, "request", "chat", "turn"); err != nil {
		t.Fatal(err)
	}
}
func assertExplicitObserverClean(t *testing.T, s *Server, dir, id string) {
	t.Helper()
	saved := getChat(t, s, id)
	texts := []string{}
	if saved.Turn != nil {
		texts = append(texts, saved.Turn.Reason)
	}
	for _, message := range saved.Messages {
		texts = append(texts, message.Content)
	}
	journal, err := os.ReadFile(filepath.Join(dir, "manager.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	texts = append(texts, string(journal))
	w := request(s, "GET", "/api/sessions/"+id, "", ownerHeaders())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	texts = append(texts, w.Body.String())
	for _, text := range texts {
		for _, forbidden := range []string{"SENTINEL", "attacker.example"} {
			if strings.Contains(text, forbidden) {
				t.Fatal("sentinel persisted or exposed", text)
			}
		}
	}
}

func TestObserverExplicitStreamErrorSanitized(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"generic", errors.New(sentinel), "remote chat stream unavailable"},
		{"unknownCode", &envai.APIError{Status: 500, Code: "SENTINEL-CODE", Message: sentinel}, "remote chat stream unavailable"},
		{"typedModel", &envai.APIError{Status: 422, Code: "model_unavailable", Message: sentinel}, "model_unavailable"},
		{"typedStrict", &envai.APIError{Status: 422, Code: "strict_model_unavailable", Message: sentinel}, "strict_model_unavailable"},
		{"contract", fmt.Errorf("wrap %s: %w", sentinel, envai.ErrContractMismatch), "envai contract mismatch"},
		{"unsupportedStrict", fmt.Errorf("%w: strict_model %s", envai.ErrUnsupportedFeature, sentinel), "strict_model unavailable"},
		{"unsupportedOverride", fmt.Errorf("%w: turn_model_override %s", envai.ErrUnsupportedFeature, sentinel), "turn_model_override unavailable"},
		{"replay", fmt.Errorf("%w %s", envai.ErrReplayGap, sentinel), "envai replay gap or reset"},
		{"interrupted", fmt.Errorf("%w %s", envai.ErrStreamInterrupted, sentinel), "envai stream interrupted before terminal event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, remote, session := observingServerInDir(t, dir)
			startExplicitObserved(t, s, session.ID, "vendor/model")
			if !s.observeSession(session.ID) {
				t.Fatal("observer unavailable")
			}
			<-remote.calls
			remote.failures <- tc.err
			awaitWatch(t, func() bool {
				observed := getChat(t, s, session.ID)
				if observed.Turn.Status != managerstate.Paused {
					return false
				}
				for _, message := range observed.Messages {
					if message.Role == "system" {
						return true
					}
				}
				return false
			})
			saved := getChat(t, s, session.ID)
			if !strings.Contains(saved.Turn.Reason, tc.want) {
				t.Fatal(saved.Turn.Reason)
			}
			if saved.Turn.Model != "vendor/model" || saved.Turn.RequestID != "request" {
				t.Fatal(saved.Turn)
			}
			var system string
			for _, message := range saved.Messages {
				if message.Role == "system" {
					system = message.Content
				}
			}
			if !strings.Contains(system, tc.want) || !strings.Contains(system, "explicit recovery") {
				t.Fatal(system)
			}
			if err := s.observeEvent(context.Background(), session.ID, rootOutput(1, "turn", "late")); err == nil {
				t.Fatal("paused turn silently consumed")
			}
			if getChat(t, s, session.ID).LastSequence != 0 {
				t.Fatal("cursor advanced for paused turn")
			}
			assertExplicitObserverClean(t, s, dir, session.ID)
		})
	}
}

func TestObserverExplicitTurnFailedSanitized(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"typedFlat", `{"code":"model_incompatible","message":"` + sentinel + `"}`, "model_incompatible"},
		{"typedNested", `{"error":{"code":"unknown_model","message":"` + sentinel + `"}}`, "unknown_model"},
		{"unknownCode", `{"code":"SENTINEL-CODE","message":"` + sentinel + `"}`, "unknown native turn failure"},
		{"stringError", `{"error":"` + sentinel + `"}`, "unknown native turn failure"},
		{"rawSentinel", sentinel, "unknown native turn failure"},
		{"empty", `{}`, "unknown native turn failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, _, session := observingServerInDir(t, dir)
			startExplicitObserved(t, s, session.ID, "vendor/model")
			event := watchEvent(1, "turn", "turn.failed")
			event.Data = json.RawMessage(tc.data)
			if err := s.observeEvent(context.Background(), session.ID, event); err != nil {
				t.Fatal(err)
			}
			saved := getChat(t, s, session.ID)
			if saved.Turn.Status != managerstate.Paused || !strings.Contains(saved.Turn.Reason, tc.want) {
				t.Fatal(saved.Turn)
			}
			if saved.Turn.Model != "vendor/model" || saved.Turn.RequestID != "request" {
				t.Fatal(saved.Turn)
			}
			if len(saved.Messages) != 1 || saved.LastSequence != 1 {
				t.Fatal(saved.Messages, saved.LastSequence)
			}
			assertExplicitObserverClean(t, s, dir, session.ID)
		})
	}
}

func TestObserverExplicitNonMatchingEventsDoNotPause(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	dir := t.TempDir()
	s, _, session := observingServerInDir(t, dir)
	startExplicitObserved(t, s, session.ID, "vendor/model")
	event := watchEvent(1, "other-turn", "turn.failed")
	event.Data = json.RawMessage(`{"code":"model_unavailable","message":"` + sentinel + `"}`)
	if err := s.observeEvent(context.Background(), session.ID, event); err != nil {
		t.Fatal(err)
	}
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Running || saved.Turn.Reason != "" || saved.LastSequence != 1 {
		t.Fatal(saved.Turn, saved.LastSequence)
	}
	assertExplicitObserverClean(t, s, dir, session.ID)
	child := rootOutput(2, "turn", sentinel)
	parent := "parent"
	child.Agent.ParentID = &parent
	if err := s.observeEvent(context.Background(), session.ID, child); err != nil {
		t.Fatal(err)
	}
	saved = getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Running || saved.Turn.OutputRecorded || len(saved.Messages) != 1 {
		t.Fatal(saved.Turn, saved.Messages)
	}
	assertExplicitObserverClean(t, s, dir, session.ID)
	detached := watchEvent(3, "", "task.event")
	detached.Data = json.RawMessage(`{"event_type":"agent.text.done","task_id":"task","note":"` + sentinel + `"}`)
	if err := s.observeEvent(context.Background(), session.ID, detached); err != nil {
		t.Fatal(err)
	}
	if getChat(t, s, session.ID).Turn.Status != managerstate.Running {
		t.Fatal("detached event paused explicit turn")
	}
	assertExplicitObserverClean(t, s, dir, session.ID)
	wrongChat := watchEvent(4, "turn", "turn.failed")
	wrongChat.ChatID = "other"
	wrongChat.Data = json.RawMessage(`{"code":"model_unavailable","message":"` + sentinel + `"}`)
	if err := s.observeEvent(context.Background(), session.ID, wrongChat); err == nil {
		t.Fatal("wrong chat accepted")
	}
	saved = getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Running || saved.LastSequence != 3 {
		t.Fatal(saved.Turn, saved.LastSequence)
	}
	assertExplicitObserverClean(t, s, dir, session.ID)
	if err := s.observeEvent(context.Background(), session.ID, rootOutput(4, "turn", "done")); err != nil {
		t.Fatal(err)
	}
	if err := s.observeEvent(context.Background(), session.ID, watchEvent(5, "turn", "turn.completed")); err != nil {
		t.Fatal(err)
	}
	failed := watchEvent(6, "turn", "turn.failed")
	failed.Data = json.RawMessage(`{"code":"model_unavailable","message":"` + sentinel + `"}`)
	if err := s.observeEvent(context.Background(), session.ID, failed); err != nil {
		t.Fatal(err)
	}
	saved = getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Reason != "" || saved.LastSequence != 6 {
		t.Fatal(saved.Turn, saved.LastSequence)
	}
	assertExplicitObserverClean(t, s, dir, session.ID)
	blank := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionRemote(blank.ID, "chat"); err != nil {
		t.Fatal(err)
	}
	orphan := watchEvent(1, "turn", "turn.failed")
	orphan.Data = json.RawMessage(`{"code":"model_unavailable","message":"` + sentinel + `"}`)
	if err := s.observeEvent(context.Background(), blank.ID, orphan); err != nil {
		t.Fatal(err)
	}
	if getChat(t, s, blank.ID).Turn != nil {
		t.Fatal("orphan failure created turn")
	}
	assertExplicitObserverClean(t, s, dir, blank.ID)
}

func TestObserverExplicitStreamErrorAfterCompletionSanitizesAppendOnly(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	dir := t.TempDir()
	s, remote, session := observingServerInDir(t, dir)
	startExplicitObserved(t, s, session.ID, "vendor/model")
	if !s.observeSession(session.ID) {
		t.Fatal("observer unavailable")
	}
	<-remote.calls
	remote.events <- rootOutput(1, "turn", "done")
	remote.events <- watchEvent(2, "turn", "turn.completed")
	awaitWatch(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Completed })
	remote.failures <- errors.New(sentinel)
	awaitWatch(t, func() bool {
		for _, message := range getChat(t, s, session.ID).Messages {
			if message.Role == "system" {
				return true
			}
		}
		return false
	})
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Reason != "" {
		t.Fatal(saved.Turn)
	}
	var system string
	for _, message := range saved.Messages {
		if message.Role == "system" {
			system = message.Content
		}
	}
	if !strings.Contains(system, "remote chat stream unavailable") || !strings.Contains(system, "explicit recovery") {
		t.Fatal(system)
	}
	assertExplicitObserverClean(t, s, dir, session.ID)
}

func TestObserverOrdinaryStreamAndTurnFailedPreserved(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	s, remote, session := observingServer(t)
	startObserved(t, s, session.ID)
	if !s.observeSession(session.ID) {
		t.Fatal("observer unavailable")
	}
	<-remote.calls
	remote.failures <- errors.New(sentinel)
	awaitWatch(t, func() bool { return getChat(t, s, session.ID).Turn.Status == managerstate.Paused })
	saved := getChat(t, s, session.ID)
	if !strings.Contains(saved.Turn.Reason, sentinel) {
		t.Fatal(saved.Turn.Reason)
	}
	var system string
	for _, message := range saved.Messages {
		if message.Role == "system" {
			system = message.Content
		}
	}
	if !strings.Contains(system, sentinel) || !strings.Contains(system, "explicit recovery") {
		t.Fatal(system)
	}
	s2, remote2, session2 := observingServer(t)
	startObserved(t, s2, session2.ID)
	event := watchEvent(1, "turn", "turn.failed")
	event.Data = json.RawMessage(`{"error":"` + sentinel + `"}`)
	if err := s2.observeEvent(context.Background(), session2.ID, event); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(getChat(t, s2, session2.ID).Turn.Reason, sentinel) {
		t.Fatal(getChat(t, s2, session2.ID).Turn.Reason)
	}
	blank := newChatSession(t, s2)
	if _, err := s2.cfg.Store.AttachSessionRemote(blank.ID, "chat"); err != nil {
		t.Fatal(err)
	}
	if !s2.observeSession(blank.ID) {
		t.Fatal("observer unavailable")
	}
	<-remote2.calls
	remote2.failures <- errors.New(sentinel)
	awaitWatch(t, func() bool {
		for _, message := range getChat(t, s2, blank.ID).Messages {
			if message.Role == "system" {
				return true
			}
		}
		return false
	})
	var blankSystem string
	for _, message := range getChat(t, s2, blank.ID).Messages {
		if message.Role == "system" {
			blankSystem = message.Content
		}
	}
	if !strings.Contains(blankSystem, sentinel) {
		t.Fatal(blankSystem)
	}
}
