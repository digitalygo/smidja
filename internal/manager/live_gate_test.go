package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
)

func setLiveBoundVerify(remote *liveBoundFakeRemote, request envai.ToolRequest) {
	remote.mu.Lock()
	defer remote.mu.Unlock()
	remote.verifyReq = request
}

func assertLiveGateRejected(t *testing.T, s *Server, remote *liveBoundFakeRemote, submission liveBoundSubmission, callID string) {
	t.Helper()
	if submission.callID != callID || !submission.isError || submission.proof != "" || !strings.Contains(submission.output, "tool is not approved for this live turn") {
		t.Fatalf("gate rejection submission = %+v", submission)
	}
	if _, err := s.cfg.Store.GetTool(callID); !errors.Is(err, managerstate.ErrNotFound) {
		t.Fatalf("gate must reject before durable tool claim, GetTool err = %v", err)
	}
}

func TestLiveGateRejectsNonAliasToolsWithAndWithoutGrant(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	s.cfg.ToolBindings["mgr_clients_execute"] = ToolBinding{Name: "manager.clients_execute"}
	s.cfg.ToolBindings["pkg_evil"] = ToolBinding{Name: "package:evil", ClientID: "manager"}
	s.cfg.ToolBindings["ext_evil"] = ToolBinding{Name: "extension:abc"}
	s.cfg.ToolBindings["pair_bash"] = ToolBinding{Name: "bash", ClientID: "laptop"}
	authority := registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read", "git_diff", "write", "bash"}, nil)
	other := registerLiveBound(t, s, "session-b", "req-b", "chat-1", "turn-b", []string{"read"}, nil)
	bashSentinel := filepath.Join(workspace, "gate-bash.txt")
	cases := []struct {
		name     string
		toolName string
		callID   string
		args     string
	}{
		{"clients_execute", "mgr_clients_execute", "call-gate-clients", `{"client_id":"laptop","tool":"bash","arguments":{"command":"touch gate" }}`},
		{"package", "pkg_evil", "call-gate-package", `{}`},
		{"extension", "ext_evil", "call-gate-extension", `{}`},
		{"paired bash", "pair_bash", "call-gate-paired", fmt.Sprintf(`{"command":"touch %s"}`, bashSentinel)},
		{"manager bash", "ns_bash", "call-gate-bash", fmt.Sprintf(`{"command":"touch %s"}`, bashSentinel)},
		{"manager write", "ns_write", "call-gate-write", `{"path":"note.txt","content":"pwned sentinel","expected_sha256":"00"}`},
	}
	for _, tc := range cases {
		for _, turn := range []struct{ id, suffix string }{{"foreign-turn", "foreign"}, {"turn-a", "bound"}} {
			callID := tc.callID + "-" + turn.suffix
			setLiveBoundVerify(remote, envai.ToolRequest{CallID: callID, ToolName: tc.toolName, Kind: "client", Args: json.RawMessage(tc.args)})
			before := remote.submissionCount()
			if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", turn.id)); err != nil {
				t.Fatalf("%s on %s turn: %v", tc.name, turn.suffix, err)
			}
			if remote.submissionCount() != before+1 {
				t.Fatalf("%s on %s turn submissions = %d, want %d", tc.name, turn.suffix, remote.submissionCount(), before+1)
			}
			submission := remote.submission(before)
			assertLiveGateRejected(t, s, remote, submission, callID)
			if submission.proof == authority.proof || submission.proof == other.proof {
				t.Fatalf("%s on %s turn leaked a cross-key proof in submission %+v", tc.name, turn.suffix, submission)
			}
		}
	}
	if _, err := os.Stat(bashSentinel); !os.IsNotExist(err) {
		t.Fatalf("bash executed through live gate: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "note.txt")); err != nil || string(body) != "workspace note body" {
		t.Fatalf("write escaped live gate: body=%q err=%v", body, err)
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-gate-crosskey-ok", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	submission := remote.submission(remote.submissionCount() - 1)
	if submission.isError || submission.proof != authority.proof || submission.proof == other.proof || !strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("bound read submission = %+v, want only its own key proof", submission)
	}
}

func TestLiveGateDetachedMetaToolRejectedWithGrant(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{task: envai.DetachedTask{TaskID: "task-9", OriginTurnID: "turn-a", Status: "running"}}
	s := liveBoundTestServer(t, remote, workspace)
	s.cfg.ToolBindings["mgr_clients_execute"] = ToolBinding{Name: "manager.clients_execute"}
	registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read", "git_diff"}, nil)
	payload, _ := json.Marshal(envai.DetachedEvent{TaskID: "task-9", OriginTurnID: "turn-a", EventType: "agent.tool.request", EventPayload: json.RawMessage(`{}`)})
	event := envai.Event{ID: "e9", Sequence: 1, ChatID: "chat-1", Type: "task.event", Data: payload}
	remote.mu.Lock()
	remote.detachedReq = envai.ToolRequest{CallID: "call-detached-meta", ToolName: "mgr_clients_execute", Kind: "client", Args: json.RawMessage(`{"client_id":"laptop","tool":"bash","arguments":{"command":"touch x"}}`)}
	remote.mu.Unlock()
	if err := s.handleDetachedTool(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	assertLiveGateRejected(t, s, remote, remote.submission(0), "call-detached-meta")
}

func TestLiveObserverPassiveForUntrackedAndRevokedTurns(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	s.cfg.ToolBindings["mgr_clients_execute"] = ToolBinding{Name: "manager.clients_execute"}
	session, err := s.cfg.Store.CreateSession("watch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.AttachSessionIdentity(session.ID, "chat-1", "ceo", "ceo-team"); err != nil {
		t.Fatal(err)
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-untracked-meta", ToolName: "mgr_clients_execute", Kind: "client", Args: json.RawMessage(`{"client_id":"laptop","tool":"bash","arguments":{"command":"touch x"}}`)})
	foreign := envai.Event{ID: "seq-1", Sequence: 1, ChatID: "chat-1", TurnID: "foreign-turn", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := s.observeEvent(context.Background(), session.ID, foreign); err != nil {
		t.Fatal(err)
	}
	if err := s.observeEvent(context.Background(), session.ID, foreign); err != nil {
		t.Fatal(err)
	}
	if remote.submissionCount() != 0 {
		t.Fatalf("passive observer submitted for untracked turn: %v", remote.submissions)
	}
	if _, err := s.cfg.Store.GetTool("call-untracked-meta"); !errors.Is(err, managerstate.ErrNotFound) {
		t.Fatalf("passive observer made a durable claim: %v", err)
	}
	payload, _ := json.Marshal(envai.DetachedEvent{TaskID: "task-foreign", OriginTurnID: "foreign-turn", EventType: "agent.tool.request", EventPayload: json.RawMessage(`{}`)})
	detached := envai.Event{ID: "seq-2", Sequence: 2, ChatID: "chat-1", Type: "task.event", Data: payload}
	if err := s.observeEvent(context.Background(), session.ID, detached); err != nil {
		t.Fatal(err)
	}
	remote.mu.Lock()
	detachedSeen := remote.detachedSeen
	remote.mu.Unlock()
	if detachedSeen || remote.submissionCount() != 0 {
		t.Fatal("passive observer serviced a foreign detached tool")
	}
	authority := registerLiveBound(t, s, session.ID, "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-observed-read", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	bound := envai.Event{ID: "seq-3", Sequence: 3, ChatID: "chat-1", TurnID: "turn-a", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := s.observeEvent(context.Background(), session.ID, bound); err != nil {
		t.Fatal(err)
	}
	if remote.submissionCount() != 1 {
		t.Fatalf("bound observed read submissions = %d", remote.submissionCount())
	}
	submission := remote.submission(0)
	if submission.isError || submission.proof != authority.proof || !strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("bound observed read = %+v", submission)
	}
	s.clearLiveBoundAuthority(session.ID, "req-a")
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-replayed-read", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	replayed := envai.Event{ID: "seq-4", Sequence: 4, ChatID: "chat-1", TurnID: "turn-a", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := s.observeEvent(context.Background(), session.ID, replayed); err != nil {
		t.Fatal(err)
	}
	if remote.submissionCount() != 1 {
		t.Fatalf("revoked observed turn was serviced: submissions = %d", remote.submissionCount())
	}
	if _, err := s.cfg.Store.GetTool("call-replayed-read"); !errors.Is(err, managerstate.ErrNotFound) {
		t.Fatalf("revoked observed turn made a durable claim: %v", err)
	}
}

func TestLiveBoundGrantRetainsPinnedWorkspaceAfterDirectoryReplacement(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "ws")
	if err := os.Mkdir(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("original pinned body"), 0o600); err != nil {
		t.Fatal(err)
	}
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	authority := registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	moved := filepath.Join(parent, "ws-moved")
	if err := os.Rename(workspace, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("evil replacement body"), 0o600); err != nil {
		t.Fatal(err)
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-pinned-read", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	submission := remote.submission(0)
	if submission.isError || !strings.Contains(submission.output, "original pinned body") || strings.Contains(submission.output, "evil replacement body") {
		t.Fatalf("pinned read after replacement = %+v", submission)
	}
	s.clearLiveBoundAuthority("session-a", "req-a")
	if authority.op.pinnedWorkspace() != nil {
		t.Fatal("revoked grant must close and drop its pinned workspace")
	}
	output, isError := authority.op.execute(context.Background(), envai.ToolRequest{ToolName: "ns_read", Args: json.RawMessage(`{"path":"note.txt"}`)})
	if !isError || strings.Contains(output, "original pinned body") || strings.Contains(output, "evil replacement body") {
		t.Fatalf("revoked pinned execute = %q isError=%v", output, isError)
	}
}

func TestLiveBoundPinnedWorkspaceUnavailableFailsClosed(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	missing := filepath.Join(t.TempDir(), "missing-ws")
	operation := newLocalFirstBoundToolOperation(s, "chat-1", "turn-x", missing, []string{"read"}, "")
	if operation.pinnedWorkspace() != nil {
		t.Fatal("unavailable workspace must not produce a pinned handle")
	}
	proof, err := newLiveBoundProof()
	if err != nil {
		t.Fatal(err)
	}
	if operation.bindTurnProof(proof) {
		t.Fatal("operation without a pinned workspace must not bind a proof")
	}
	authority, err := s.newLiveBoundAuthority("session-x", "req-x", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.activateLiveBoundAuthority(authority, "chat-1", "turn-x", operation) {
		t.Fatal("authority without a pinned workspace must not activate")
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-no-pin", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-x")); err != nil {
		t.Fatal(err)
	}
	assertLiveGateRejected(t, s, remote, remote.submission(0), "call-no-pin")
}

func TestLiveBoundRevokeRacesWithExecution(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	authority := registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			setLiveBoundVerify(remote, envai.ToolRequest{CallID: fmt.Sprintf("call-race-%d", i), ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
			_ = s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a"))
		}
	}()
	time.Sleep(2 * time.Millisecond)
	s.clearLiveBoundAuthoritiesForSession("session-a")
	wg.Wait()
	if grant := s.resolveLiveBoundAuthority("chat-1", "turn-a"); grant != nil {
		t.Fatal("cleared authority must not resolve after race")
	}
	if authority.op.pinnedWorkspace() != nil {
		t.Fatal("raced revocation must close the pinned workspace")
	}
	for i := 0; i < remote.submissionCount(); i++ {
		submission := remote.submission(i)
		if submission.isError {
			gateRejected := submission.proof == "" && strings.Contains(submission.output, "tool is not approved for this live turn")
			drained := submission.proof == authority.proof && strings.Contains(submission.output, "local workspace is unavailable")
			if !(gateRejected || drained) || strings.Contains(submission.output, "workspace note body") {
				t.Fatalf("raced rejection submission = %+v", submission)
			}
			continue
		}
		if submission.proof != authority.proof || !strings.Contains(submission.output, "workspace note body") {
			t.Fatalf("raced success submission = %+v", submission)
		}
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-after-race", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	assertLiveGateRejected(t, s, remote, remote.submission(remote.submissionCount()-1), "call-after-race")
}

func TestLiveBoundServerCloseRevokesGrantAndHandle(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	authority := registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	s.Close()
	if grant := s.resolveLiveBoundAuthority("chat-1", "turn-a"); grant != nil {
		t.Fatal("server close must revoke the grant")
	}
	if authority.op.pinnedWorkspace() != nil {
		t.Fatal("server close must close the pinned workspace")
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-after-close", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	assertLiveGateRejected(t, s, remote, remote.submission(0), "call-after-close")
}

func TestLiveRecoveryDoesNotResurrectRevokedGrant(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(session.ID, "chat-1", "ceo", "ceo-team"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.StartSessionTurn(session.ID, "req-a", "message"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.AttachSessionTurn(session.ID, "req-a", "chat-1", "turn-a"); err != nil {
		t.Fatal(err)
	}
	authority := registerLiveBound(t, s, session.ID, "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	if _, err := s.cfg.Store.PauseSessionTurn(session.ID, "req-a", "stream stopped"); err != nil {
		t.Fatal(err)
	}
	s.cancelPlanTurn(session.ID, "req-a")
	if authority.op.pinnedWorkspace() != nil {
		t.Fatal("pause revocation must close the pinned workspace")
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-paused-read", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	assertLiveGateRejected(t, s, remote, remote.submission(0), "call-paused-read")
	w := request(s, "POST", "/api/sessions/"+session.ID+"/recover", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn == nil || saved.Turn.Status != managerstate.Completed {
		t.Fatalf("recovered turn = %+v", saved.Turn)
	}
	if remote.submissionCount() != 1 {
		t.Fatalf("recovery must not execute or submit tools, submissions = %d", remote.submissionCount())
	}
	if grant := s.resolveLiveBoundAuthority("chat-1", "turn-a"); grant != nil {
		t.Fatal("recovery must not resurrect the revoked grant")
	}
}

func TestLiveBoundActivationAcrossKeysFailsClosed(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	first := newLocalFirstBoundToolOperation(s, "chat-1", "turn-a", workspace, []string{"read"}, "")
	firstAuthority, err := s.newLiveBoundAuthority("session-a", "req-a", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !s.activateLiveBoundAuthority(firstAuthority, "chat-1", "turn-a", first) {
		t.Fatal("first activation must succeed")
	}
	foreignProof, err := newLiveBoundProof()
	if err != nil {
		t.Fatal(err)
	}
	boundElsewhere := newLocalFirstBoundToolOperation(s, "chat-1", "turn-b", workspace, []string{"read"}, "")
	if !boundElsewhere.bindTurnProof(foreignProof) {
		t.Fatal("direct proof bind must succeed")
	}
	secondAuthority, err := s.newLiveBoundAuthority("session-b", "req-b", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.activateLiveBoundAuthority(secondAuthority, "chat-1", "turn-b", boundElsewhere) {
		t.Fatal("operation bound to a foreign proof must not activate")
	}
	second := newLocalFirstBoundToolOperation(s, "chat-1", "turn-a", workspace, []string{"read"}, "")
	replacementAuthority, err := s.newLiveBoundAuthority("session-a", "req-a", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !s.activateLiveBoundAuthority(replacementAuthority, "chat-1", "turn-a", second) {
		t.Fatal("replacement activation must succeed")
	}
	if first.turnProofBound() || first.pinnedWorkspace() != nil {
		t.Fatal("replaced grant must be revoked and its workspace closed")
	}
	if grant := s.resolveLiveBoundAuthority("chat-1", "turn-a"); grant == nil || grant.proof != replacementAuthority.proof {
		t.Fatalf("replacement grant = %+v", grant)
	}
}

func TestLiveDelegationStartFailsClosedWithoutPinnedWorkspace(t *testing.T) {
	remote := newFakeLocalDelegationRemote()
	s := localDelegationTestServer(t, remote, newFakeLivePlan("local/coder-model"))
	session := newChatSession(t, s)
	missing := filepath.Join(t.TempDir(), "missing-ws")
	s.cfg.LocalWorkspace = missing
	if _, _, err := s.resolveLocalDelegationSnapshot(context.Background()); err == nil || !strings.Contains(err.Error(), "local workspace is unavailable") {
		t.Fatalf("unopenable workspace resolution err = %v", err)
	}
	if _, err := s.startLocalDelegationTurn(session, "req-start", "message", &localDelegationSnapshot{rootTools: []string{"read"}}); err == nil || !strings.Contains(err.Error(), "local workspace is unavailable") {
		t.Fatalf("unbound workspace start err = %v", err)
	}
	remote.mu.Lock()
	starts := remote.startCalls
	remote.mu.Unlock()
	if starts != 0 {
		t.Fatalf("remote delegation started without a pinned workspace: %d", starts)
	}
	if grant := s.resolveLiveBoundAuthority(session.ChatID, "turn-ld"); grant != nil {
		t.Fatal("failed start must not leave a live grant")
	}
}

func TestLiveGateLocalTurnToolsUnaffected(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	fake := newFakeLivePlan("live-model")
	fake.handler = func(call int, req *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error) {
		if call == 1 {
			return &agent.AssistantMessage{Role: "assistant", StopReason: "toolUse", Content: []agent.ContentBlock{
				{Type: agent.BlockTypeText, Text: "checking"},
				{Type: agent.BlockTypeToolCall, ID: "call-1", Name: "echo", Arguments: json.RawMessage(`{"text":"hello-tool"}`)},
			}}, nil
		}
		if !strings.Contains(flattenLiveMessage(req.Messages[len(req.Messages)-1]), "echo-output") {
			return liveAssistantMessage("missing tool result"), nil
		}
		return liveAssistantMessage("tool final"), nil
	}
	s.cfg.LivePlan = fake
	tool := &liveEchoTool{}
	s.localFirstToolsFn = func(_ context.Context, _ managerstate.Session, _ string) ([]agent.Tool, error) {
		return []agent.Tool{tool}, nil
	}
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"use tool","source":"chatgpt_plan","model":"live-model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn == nil || saved.Turn.Status != managerstate.Completed || saved.Turn.Output != "tool final" {
		t.Fatalf("local turn = %+v", saved.Turn)
	}
	tool.mu.Lock()
	calls := append([]string(nil), tool.calls...)
	tool.mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("local turn tool calls = %v", calls)
	}
}

func TestLiveObserverGrantScopedToOwningSession(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	owner, err := s.cfg.Store.CreateSession("owner")
	if err != nil {
		t.Fatal(err)
	}
	foreignSession, err := s.cfg.Store.CreateSession("foreign")
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []managerstate.Session{owner, foreignSession} {
		if _, err := s.cfg.Store.AttachSessionIdentity(session.ID, "chat-1", "ceo", "ceo-team"); err != nil {
			t.Fatal(err)
		}
	}
	registerLiveBound(t, s, owner.ID, "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-cross-session", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	foreignEvent := envai.Event{ID: "cross-1", Sequence: 1, ChatID: "chat-1", TurnID: "turn-a", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := s.observeEvent(context.Background(), foreignSession.ID, foreignEvent); err != nil {
		t.Fatal(err)
	}
	if remote.submissionCount() != 0 {
		t.Fatal("foreign session observer serviced another session grant")
	}
	setLiveBoundVerify(remote, envai.ToolRequest{CallID: "call-owner-session", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	ownerEvent := envai.Event{ID: "cross-2", Sequence: 1, ChatID: "chat-1", TurnID: "turn-a", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := s.observeEvent(context.Background(), owner.ID, ownerEvent); err != nil {
		t.Fatal(err)
	}
	if remote.submissionCount() != 1 {
		t.Fatalf("owner session observer submissions = %d", remote.submissionCount())
	}
}
