package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type liveBoundSubmission struct {
	callID  string
	output  string
	isError bool
	proof   string
}

type liveBoundFakeRemote struct {
	mu           sync.Mutex
	verifyReq    envai.ToolRequest
	verifyErr    error
	submissions  []liveBoundSubmission
	submitErr    error
	task         envai.DetachedTask
	taskErr      error
	detachedReq  envai.ToolRequest
	detachedErr  error
	detachedSeen bool
}

func (f *liveBoundFakeRemote) Capabilities(context.Context) (envai.Capabilities, error) {
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"local_first_operations", "local_first_delegations", "strict_model"}}, nil
}
func (f *liveBoundFakeRemote) ListTeams(context.Context) ([]envai.Team, error) { return nil, nil }
func (f *liveBoundFakeRemote) CreateChat(context.Context, string, string) (envai.Chat, error) {
	return envai.Chat{ID: "chat-1"}, nil
}
func (f *liveBoundFakeRemote) StartTurn(context.Context, string, string) (envai.Turn, error) {
	return envai.Turn{TurnID: "turn-unused"}, nil
}
func (f *liveBoundFakeRemote) FollowTurn(context.Context, string, string, int64, envai.EventHandler) (envai.TurnResult, error) {
	return envai.TurnResult{Terminal: envai.Event{Type: "turn.completed"}, Output: "done"}, nil
}
func (f *liveBoundFakeRemote) CancelTurn(context.Context, string) error { return nil }
func (f *liveBoundFakeRemote) GetTeam(context.Context, string) (envai.TeamDetail, error) {
	return localDelegationsTestTeams(), nil
}
func (f *liveBoundFakeRemote) GetAgent(_ context.Context, agentID string) (envai.AgentDefinition, error) {
	definition, ok := localDelegationsTestAgents()[agentID]
	if !ok {
		return envai.AgentDefinition{}, errors.New("unknown agent")
	}
	return definition, nil
}
func (f *liveBoundFakeRemote) VerifyToolRequest(context.Context, envai.Event) (envai.ToolRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.verifyErr != nil {
		return envai.ToolRequest{}, f.verifyErr
	}
	return f.verifyReq, nil
}
func (f *liveBoundFakeRemote) SubmitToolOutput(ctx context.Context, _ string, callID string, output string, isError bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submissions = append(f.submissions, liveBoundSubmission{callID: callID, output: output, isError: isError, proof: envai.TurnProofFromContext(ctx)})
	return f.submitErr
}
func (f *liveBoundFakeRemote) Task(context.Context, string, string) (envai.DetachedTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.taskErr != nil {
		return envai.DetachedTask{}, f.taskErr
	}
	return f.task, nil
}
func (f *liveBoundFakeRemote) VerifyDetachedToolRequest(context.Context, envai.Event, string, string) (envai.ToolRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detachedSeen = true
	if f.detachedErr != nil {
		return envai.ToolRequest{}, f.detachedErr
	}
	return f.detachedReq, nil
}
func (f *liveBoundFakeRemote) submission(index int) liveBoundSubmission {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submissions[index]
}
func (f *liveBoundFakeRemote) submissionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submissions)
}

func liveBoundTestManifest() privateconfig.Team {
	return privateconfig.Team{
		Name: "Local",
		Agents: []privateconfig.Agent{
			{Name: "smidr", Instructions: "Coordinate locally.", Model: "vendor/root-model", Tools: []string{"read", "list", "grep", "git_status", "git_diff", "write", "bash"}},
			{Name: "coder", Instructions: "Code carefully.", Model: "local/coder-model", ModelSource: "chatgpt_plan", Tools: []string{"read", "list", "grep", "git_diff", "write", "edit", "bash"}},
		},
	}
}

func liveBoundWorkspace(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("workspace note body"), 0600); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func liveBoundTestServer(t *testing.T, remote *liveBoundFakeRemote, workspace string) *Server {
	t.Helper()
	return testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
		c.LivePlan = newFakeLivePlan("live-model", "local/coder-model")
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = "local-team"
		c.ManagedTeams = map[string]privateconfig.Team{"local-team": liveBoundTestManifest()}
		c.ToolBindings = map[string]ToolBinding{
			"ns_read":    {Name: "read"},
			"ns_list":    {Name: "list"},
			"ns_write":   {Name: "write"},
			"ns_edit":    {Name: "edit"},
			"ns_bash":    {Name: "bash"},
			"ns_gitdiff": {Name: "git_diff"},
		}
	})
}

func registerLiveBound(t *testing.T, s *Server, sessionID, requestID, chatID, turnID string, policy []string, ctx context.Context) *liveBoundAuthority {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	authority, err := s.newLiveBoundAuthority(sessionID, requestID, ctx)
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := resolveLocalFirstWorkspace(s.cfg.LocalWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	operation := newLocalFirstBoundToolOperation(s, chatID, turnID, workspace, policy, "")
	if !s.activateLiveBoundAuthority(authority, chatID, turnID, operation) {
		t.Fatal("authority activation failed")
	}
	s.markLocalDelegationTurn(sessionID, requestID, chatID, turnID)
	return authority
}

func liveBoundToolEvent(chatID, turnID string) envai.Event {
	return envai.Event{ChatID: chatID, TurnID: turnID, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
}

func TestLiveBoundOrdinaryTurnRejectsAliases(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	notePath := filepath.Join(workspace, "note.txt")
	remote := &liveBoundFakeRemote{verifyReq: envai.ToolRequest{CallID: "call-read", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(strconvQuotePath(notePath))}}
	s := liveBoundTestServer(t, remote, workspace)
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "foreign-turn")); err != nil {
		t.Fatal(err)
	}
	submission := remote.submission(0)
	if !submission.isError || strings.Contains(submission.output, "workspace note body") || submission.proof != "" {
		t.Fatalf("ordinary read submission = %+v", submission)
	}
	writeArgs, _ := json.Marshal(map[string]string{"path": notePath, "content": "pwned sentinel", "expected_sha256": sha256OfFile(notePath)})
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-write", ToolName: "ns_write", Kind: "client", Args: writeArgs}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "foreign-turn")); err != nil {
		t.Fatal(err)
	}
	submission = remote.submission(1)
	body, err := os.ReadFile(notePath)
	if err != nil || string(body) != "workspace note body" || !submission.isError {
		t.Fatalf("write escaped: body=%q submission=%+v", body, submission)
	}
	bashTarget := filepath.Join(workspace, "bash-sentinel.txt")
	bashArgs, _ := json.Marshal(map[string]string{"command": "touch " + bashTarget})
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-bash", ToolName: "ns_bash", Kind: "client", Args: bashArgs}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "foreign-turn")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bashTarget); !os.IsNotExist(err) {
		t.Fatalf("bash executed through signed ingress: %v", err)
	}
	if submission := remote.submission(2); !submission.isError {
		t.Fatalf("bash submission = %+v", submission)
	}
}

func TestLiveBoundAuthorizedReadUsesPolicyScopedExecutor(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	authority := registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read", "git_diff"}, nil)
	other := registerLiveBound(t, s, "session-b", "req-b", "chat-1", "turn-b", []string{}, nil)
	if authority.proof == other.proof || authority.matchesProof(other.proof) || other.matchesProof(authority.proof) {
		t.Fatal("turn proofs must be unique per owned turn")
	}
	if !authority.matchesProof(authority.proof) {
		t.Fatal("authority must match its own proof")
	}
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-ok", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	submission := remote.submission(0)
	if submission.isError || !strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("authorized read submission = %+v", submission)
	}
	if submission.proof != authority.proof {
		t.Fatal("authorized submission must carry the bound turn proof")
	}
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-denied-turn", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-b")); err != nil {
		t.Fatal(err)
	}
	submission = remote.submission(1)
	if !submission.isError || strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("policy-denied turn submission = %+v", submission)
	}
	writeArgs, _ := json.Marshal(map[string]string{"path": "note.txt", "content": "pwned sentinel", "expected_sha256": sha256OfFile(filepath.Join(workspace, "note.txt"))})
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-write-bound", ToolName: "ns_write", Kind: "client", Args: writeArgs}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	submission = remote.submission(2)
	body, err := os.ReadFile(filepath.Join(workspace, "note.txt"))
	if err != nil || string(body) != "workspace note body" || !submission.isError {
		t.Fatalf("effectful callback on bound turn: body=%q submission=%+v", body, submission)
	}
	for _, tc := range []struct{ chatID, turnID, callID string }{
		{"chat-2", "turn-a", "call-cross-chat"},
		{"chat-1", "turn-unknown", "call-cross-turn"},
	} {
		remote.mu.Lock()
		remote.verifyReq = envai.ToolRequest{CallID: tc.callID, ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
		remote.mu.Unlock()
		if err := s.handleTool(context.Background(), liveBoundToolEvent(tc.chatID, tc.turnID)); err != nil {
			t.Fatal(err)
		}
		submission = remote.submission(remote.submissionCount() - 1)
		if !submission.isError || strings.Contains(submission.output, "workspace note body") {
			t.Fatalf("cross-session %s/%s submission = %+v", tc.chatID, tc.turnID, submission)
		}
	}
}

func TestLiveBoundRevokedAndDisconnectedTurnsReject(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	s.clearLocalDelegationTurn("session-a", "req-a")
	if grant := s.resolveLiveBoundAuthority("chat-1", "turn-a"); grant != nil {
		t.Fatal("cleared authority must not resolve")
	}
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-revoked", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-a")); err != nil {
		t.Fatal(err)
	}
	submission := remote.submission(0)
	if !submission.isError || strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("revoked submission = %+v", submission)
	}
	ctx, cancel := context.WithCancel(context.Background())
	registerLiveBound(t, s, "session-c", "req-c", "chat-1", "turn-c", []string{"read"}, ctx)
	cancel()
	if grant := s.resolveLiveBoundAuthority("chat-1", "turn-c"); grant != nil {
		t.Fatal("disconnected authority must not resolve")
	}
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-disconnected", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-c")); err != nil {
		t.Fatal(err)
	}
	submission = remote.submission(1)
	if !submission.isError || strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("disconnected submission = %+v", submission)
	}
	registerLiveBound(t, s, "session-d", "req-d", "chat-1", "turn-d", []string{"read"}, nil)
	s.clearLiveBoundAuthoritiesForSession("session-d")
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-cancelled-session", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "turn-d")); err != nil {
		t.Fatal(err)
	}
	submission = remote.submission(2)
	if !submission.isError || strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("cancelled session submission = %+v", submission)
	}
	if _, stream := s.cfg.LivePlan.(*fakeLivePlan).counts(); stream != 0 {
		t.Fatal("rejected callbacks must stay passive and never reach the local model")
	}
}

func TestLiveBoundDetachedIngressUsesOriginAuthority(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{task: envai.DetachedTask{TaskID: "task-1", OriginTurnID: "turn-a", Status: "running"}}
	s := liveBoundTestServer(t, remote, workspace)
	payload, _ := json.Marshal(envai.DetachedEvent{TaskID: "task-1", OriginTurnID: "turn-a", EventType: "agent.tool.request", EventPayload: json.RawMessage(`{}`)})
	event := envai.Event{ID: "e1", Sequence: 1, ChatID: "chat-1", Type: "task.event", Data: payload}
	remote.mu.Lock()
	remote.detachedReq = envai.ToolRequest{CallID: "call-detached-denied", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	if err := s.handleDetachedTool(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	submission := remote.submission(0)
	if !submission.isError || strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("detached without authority = %+v", submission)
	}
	registerLiveBound(t, s, "session-a", "req-a", "chat-1", "turn-a", []string{"read"}, nil)
	remote.mu.Lock()
	remote.detachedReq = envai.ToolRequest{CallID: "call-detached-ok", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	if err := s.handleDetachedTool(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	submission = remote.submission(1)
	if submission.isError || !strings.Contains(submission.output, "workspace note body") {
		t.Fatalf("detached with origin authority = %+v", submission)
	}
}

func TestLiveBoundForeignWatchTextExcludedFromLocalHistory(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	session, err := s.cfg.Store.CreateSession("watch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Store.AttachSessionIdentity(session.ID, "chat-1", "ceo", "ceo-team"); err != nil {
		t.Fatal(err)
	}
	foreignText := envai.Event{ID: "foreign-1", Sequence: 1, ChatID: "chat-1", TurnID: "foreign-turn", Type: "agent.text.done", Agent: &envai.Agent{InstanceID: "root", Role: "orchestrator"}, Data: json.RawMessage(`{"text":"FOREIGN-SENTINEL-INJECTION"}`)}
	if err := s.observeEvent(context.Background(), session.ID, foreignText); err != nil {
		t.Fatal(err)
	}
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-watch-read", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.mu.Unlock()
	foreignTool := envai.Event{ID: "foreign-2", Sequence: 2, ChatID: "chat-1", TurnID: "foreign-turn", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := s.observeEvent(context.Background(), session.ID, foreignTool); err != nil {
		t.Fatal(err)
	}
	if remote.submissionCount() != 0 {
		t.Fatalf("watch unknown-turn read must be passive, submissions = %v", remote.submissions)
	}
	saved, err := s.cfg.Store.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	var foreign *managerstate.Message
	for i := range saved.Messages {
		if saved.Messages[i].ID == "foreign-1" {
			foreign = &saved.Messages[i]
		}
	}
	if foreign == nil || foreign.LocalInitiated {
		t.Fatalf("foreign watch message = %+v", foreign)
	}
	if _, err := s.cfg.Store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "req-local", "local prompt", "live-model", planSourceChatGPTPlan, false, planModeLive); err != nil {
		t.Fatal(err)
	}
	saved, err = s.cfg.Store.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	history, prompt, err := localHistory(saved, "req-local")
	if err != nil || prompt != "local prompt" {
		t.Fatalf("history prompt=%q err=%v", prompt, err)
	}
	for _, message := range history {
		text := ""
		if message.User != nil {
			text = string(message.User.Content)
		}
		if message.Assistant != nil {
			for _, block := range message.Assistant.Content {
				text += block.Text
			}
		}
		if strings.Contains(text, "FOREIGN-SENTINEL-INJECTION") {
			t.Fatal("foreign SSE text entered privileged local history")
		}
	}
	if len(saved.Messages) != 2 || !saved.Messages[1].LocalInitiated || saved.Messages[1].ID != "req-local-user" {
		t.Fatalf("locally initiated message metadata = %+v", saved.Messages)
	}
}

func TestLiveBoundDelegationStartBindsProofWithoutJournalLeak(t *testing.T) {
	remote := newFakeLocalDelegationRemote()
	live := newFakeLivePlan("local/coder-model")
	s := localDelegationTestServer(t, remote, live)
	workspace, err := resolveLocalFirstWorkspace(s.cfg.LocalWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("workspace note body"), 0600); err != nil {
		t.Fatal(err)
	}
	s.cfg.ToolBindings = map[string]ToolBinding{"ns_read": {Name: "read"}}
	args, _ := json.Marshal(map[string]string{"path": "note.txt"})
	remote.verifyReq = envai.ToolRequest{CallID: "call-start-read", ToolName: "ns_read", Kind: "client", Args: args}
	remote.events = []envai.Event{
		{ChatID: "chat-1", TurnID: "turn-ld", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{Version: 3, ID: "e1", Sequence: 2, ChatID: "chat-1", TurnID: "turn-ld", Type: "agent.text.done", Agent: &envai.Agent{InstanceID: "root", Role: "orchestrator"}, Data: json.RawMessage(`{"text":"parent reply"}`)},
		{Version: 3, ID: "e2", Sequence: 3, ChatID: "chat-1", TurnID: "turn-ld", Type: "turn.completed", Agent: &envai.Agent{InstanceID: "root", Role: "orchestrator"}},
	}
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"do it"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	s.wg.Wait()
	begin, _, _ := remote.captured()
	if len(begin.TurnProof) != 64 {
		t.Fatalf("begin turn proof = %q", begin.TurnProof)
	}
	if _, err := hex.DecodeString(begin.TurnProof); err != nil {
		t.Fatalf("begin turn proof is not opaque hex: %v", err)
	}
	remote.mu.Lock()
	submissions := append([]string(nil), remote.submissions...)
	remote.mu.Unlock()
	if len(submissions) != 1 || !strings.Contains(submissions[0], "workspace note body") {
		t.Fatalf("bound delegation read submissions = %v", submissions)
	}
	saved := getChat(t, s, session.ID)
	encoded, _ := json.Marshal(saved)
	if strings.Contains(string(encoded), begin.TurnProof) {
		t.Fatal("turn proof leaked into session journal")
	}
	if saved.Turn == nil || saved.Turn.Status != managerstate.Completed {
		t.Fatalf("turn = %+v", saved.Turn)
	}
	if grant := s.resolveLiveBoundAuthority("chat-1", "turn-ld"); grant != nil {
		t.Fatal("authority must end with the admitted turn")
	}
}

func TestLiveBoundAuthorityGuardsAndRejectErrors(t *testing.T) {
	workspace := liveBoundWorkspace(t)
	remote := &liveBoundFakeRemote{}
	s := liveBoundTestServer(t, remote, workspace)
	if s.activateLiveBoundAuthority(nil, "chat-1", "turn-a", nil) {
		t.Fatal("nil authority must not activate")
	}
	authority, err := s.newLiveBoundAuthority("session-x", "req-x", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	authority.revoked = true
	operation := newLocalFirstBoundToolOperation(s, "chat-1", "turn-a", workspace, []string{"read"}, "")
	if s.activateLiveBoundAuthority(authority, "chat-1", "turn-a", operation) {
		t.Fatal("revoked authority must not activate")
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	stale, err := s.newLiveBoundAuthority("session-y", "req-y", cancelledCtx)
	if err != nil {
		t.Fatal(err)
	}
	if s.activateLiveBoundAuthority(stale, "chat-1", "turn-y", operation) {
		t.Fatal("expired authority must not activate")
	}
	if grant := s.resolveLiveBoundAuthority("", "turn-a"); grant != nil {
		t.Fatal("empty chat must not resolve")
	}
	if grant := s.resolveLiveBoundAuthority("chat-1", ""); grant != nil {
		t.Fatal("empty turn must not resolve")
	}
	s.clearLiveBoundAuthority("", "")
	s.clearLiveBoundAuthoritiesForSession("")
	var nilGrant *liveBoundGrant
	if result := nilGrant.execute(context.Background(), envai.ToolRequest{}); result.OK || result.Error == "" {
		t.Fatalf("nil grant execute = %+v", result)
	}
	if authority.matchesProof("") || (*liveBoundAuthority)(nil).matchesProof(authority.proof) {
		t.Fatal("empty or nil authority must not match a proof")
	}
	remote.mu.Lock()
	remote.verifyReq = envai.ToolRequest{CallID: "call-deny", ToolName: "ns_read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.submitErr = &envai.APIError{Status: 409, Code: "tool_already_resolved", Message: "resolved"}
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "foreign-turn")); err != nil {
		t.Fatalf("already resolved rejection must be swallowed: %v", err)
	}
	remote.mu.Lock()
	remote.submitErr = errors.New("submit sentinel")
	remote.verifyReq.CallID = "call-deny-2"
	remote.mu.Unlock()
	if err := s.handleTool(context.Background(), liveBoundToolEvent("chat-1", "foreign-turn")); err == nil || !strings.Contains(err.Error(), "submit sentinel") {
		t.Fatalf("rejection submit error = %v", err)
	}
}

func TestLiveBoundNonLiveManagerUnchanged(t *testing.T) {
	remote := &chatRemote{tool: envai.ToolRequest{CallID: "call-plain-write", ToolName: "ns_write", Kind: "client", Args: json.RawMessage(`{}`)}}
	s := chatServer(t, remote)
	target := filepath.Join(t.TempDir(), "plain.txt")
	sha := sha256OfFile(target)
	args, _ := json.Marshal(map[string]string{"path": target, "content": "plain body", "expected_sha256": sha})
	remote.tool.Args = args
	s.cfg.ToolBindings = map[string]ToolBinding{"ns_write": {Name: "write"}}
	event := envai.Event{ChatID: "chat", TurnID: "turn", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := s.handleTool(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != "plain body" {
		t.Fatalf("non-live broad execute changed: body=%q err=%v outputs=%v", body, err, remote.outputs)
	}
}

func strconvQuotePath(path string) string {
	encoded, _ := json.Marshal(map[string]string{"path": path})
	return string(encoded)
}

func sha256OfFile(path string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
