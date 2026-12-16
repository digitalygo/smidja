package manager

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

func localDelegationsTestManifest() privateconfig.Team {
	return privateconfig.Team{
		Name: "Local",
		Agents: []privateconfig.Agent{
			{Name: "smidr", Instructions: "Coordinate locally.", Model: "vendor/root-model", Tools: []string{"read", "git_status", "bash"}},
			{Name: "coder", Instructions: "Code carefully in the workspace.", Model: "local/coder-model", ModelSource: "chatgpt_plan", Tools: []string{"read", "list", "grep", "git_diff", "write", "edit", "bash", "unknown_tool"}},
			{Name: "ghost", Instructions: "Manifest only.", Model: "vendor/ghost-model", Tools: []string{"read"}},
		},
	}
}

func localDelegationsTestTeams() envai.TeamDetail {
	return envai.TeamDetail{
		ID:             "ceo-team",
		Name:           "Ceo",
		OrchestratorID: "agent-0",
		Members: []envai.TeamMemberDetail{
			{AgentDefinitionID: "agent-1", Name: "wrapped-coder", Role: "coder", Position: 1},
			{AgentDefinitionID: "agent-2", Name: "teams-only", Role: "teams-only", Position: 2},
		},
	}
}

func localDelegationsTestAgents() map[string]envai.AgentDefinition {
	return map[string]envai.AgentDefinition{
		"agent-0": {ID: "agent-0", AgentInput: envai.AgentInput{Name: "wrapped-root", Model: "vendor/teams-root", Mode: "primary"}},
		"agent-1": {ID: "agent-1", AgentInput: envai.AgentInput{Name: "wrapped-coder", Mode: "subagent", Config: map[string]any{envai.PlanModelConfigKey: "local/coder-model"}}},
		"agent-2": {ID: "agent-2", AgentInput: envai.AgentInput{Name: "teams-only", Model: "vendor/teams-only", Mode: "subagent"}},
	}
}

type fakeLocalDelegationRemote struct {
	*localFirstFakeRemote

	mu             sync.Mutex
	metadataCalls  int
	startCalls     int
	startTurnCalls int
	begin          envai.LocalDelegationBegin
	handler        envai.LocalDelegationAssignHandler
	handlerCtx     context.Context
	startErr       error
	turnID         string
	started        chan struct{}
	startedOnce    sync.Once
	releaseFollow  chan struct{}
}

func newFakeLocalDelegationRemote() *fakeLocalDelegationRemote {
	return &fakeLocalDelegationRemote{
		localFirstFakeRemote: &localFirstFakeRemote{team: localDelegationsTestTeams(), agents: localDelegationsTestAgents()},
		turnID:               "turn-ld",
		started:              make(chan struct{}),
	}
}

func (r *fakeLocalDelegationRemote) GetTeam(_ context.Context, teamID string) (envai.TeamDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadataCalls++
	if r.teamErr != nil {
		return envai.TeamDetail{}, r.teamErr
	}
	if r.team.ID != "" && r.team.ID != teamID {
		return envai.TeamDetail{}, errors.New("wrong team")
	}
	return r.team, nil
}

func (r *fakeLocalDelegationRemote) GetAgent(_ context.Context, agentID string) (envai.AgentDefinition, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadataCalls++
	if r.agentErr != nil {
		return envai.AgentDefinition{}, r.agentErr
	}
	definition, ok := r.agents[agentID]
	if !ok {
		return envai.AgentDefinition{}, errors.New("unknown agent")
	}
	return definition, nil
}

func (r *fakeLocalDelegationRemote) StartTurn(ctx context.Context, chatID, message string) (envai.Turn, error) {
	r.mu.Lock()
	r.startTurnCalls++
	r.mu.Unlock()
	return envai.Turn{TurnID: r.turnID}, nil
}

func (r *fakeLocalDelegationRemote) StartLocalDelegations(ctx context.Context, _ string, begin envai.LocalDelegationBegin, handler envai.LocalDelegationAssignHandler) (envai.Turn, error) {
	r.mu.Lock()
	r.startCalls++
	r.begin = begin
	r.handler = handler
	r.handlerCtx = ctx
	r.mu.Unlock()
	r.startedOnce.Do(func() { close(r.started) })
	if r.startErr != nil {
		return envai.Turn{}, r.startErr
	}
	return envai.Turn{Status: "accepted", TurnID: r.turnID}, nil
}

func (r *fakeLocalDelegationRemote) FollowTurn(ctx context.Context, chatID, turnID string, after int64, handler envai.EventHandler) (envai.TurnResult, error) {
	if r.releaseFollow != nil {
		select {
		case <-r.releaseFollow:
		case <-ctx.Done():
			return envai.TurnResult{}, ctx.Err()
		}
	}
	return r.localFirstFakeRemote.FollowTurn(ctx, chatID, turnID, after, handler)
}

func (r *fakeLocalDelegationRemote) counts() (starts, turnStarts int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startCalls, r.startTurnCalls
}

func (r *fakeLocalDelegationRemote) captured() (envai.LocalDelegationBegin, envai.LocalDelegationAssignHandler, context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.begin, r.handler, r.handlerCtx
}

func localDelegationTestServer(t *testing.T, remote *fakeLocalDelegationRemote, live *fakeLivePlan) *Server {
	t.Helper()
	return testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
		c.LivePlan = live
		c.LocalWorkspace = t.TempDir()
		c.LocalFirstTeam = "local-team"
		c.ManagedTeams = map[string]privateconfig.Team{"local-team": localDelegationsTestManifest()}
	})
}

func waitForLocalDelegationStarted(t *testing.T, remote *fakeLocalDelegationRemote) {
	t.Helper()
	select {
	case <-remote.started:
	case <-time.After(10 * time.Second):
		t.Fatal("local delegation start never signalled")
	}
}

func waitForSessionTurnStatus(t *testing.T, s *Server, id, status string) managerstate.Session {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		session, err := s.cfg.Store.GetSession(id)
		if err == nil && session.Turn != nil && session.Turn.Status == status {
			return session
		}
		if time.Now().After(deadline) {
			t.Fatalf("session turn never reached %q; last=%+v err=%v", status, session.Turn, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func parentReplyEvents(turnID string) []envai.Event {
	return []envai.Event{
		{Version: 3, ID: "e1", Sequence: 1, ChatID: "chat-1", TurnID: turnID, Type: "agent.text.done", Agent: &envai.Agent{InstanceID: "root", Role: "orchestrator"}, Data: json.RawMessage(`{"text":"parent reply"}`)},
		{Version: 3, ID: "e2", Sequence: 2, ChatID: "chat-1", TurnID: turnID, Type: "turn.completed", Agent: &envai.Agent{InstanceID: "root", Role: "orchestrator"}},
	}
}

func TestResolveLocalDelegationSnapshotExactDefinitionNames(t *testing.T) {
	remote := newFakeLocalDelegationRemote()
	live := newFakeLivePlan("local/coder-model")
	s := localDelegationTestServer(t, remote, live)
	snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
	if err != nil || !eligible {
		t.Fatalf("snapshot eligible=%v err=%v", eligible, err)
	}
	t.Cleanup(func() { snapshot.bound.Close() })
	members := snapshot.beginMembers()
	if len(members) != 1 || members[0].Agent != "wrapped-coder" || members[0].Model != "local/coder-model" {
		t.Fatalf("members = %+v", members)
	}
	member, ok := snapshot.byAgent["wrapped-coder"]
	if !ok || member.logicalName != "coder" || member.model != "local/coder-model" || member.instructions != "Code carefully in the workspace." {
		t.Fatalf("member = %+v ok=%v", member, ok)
	}
	if _, ok := snapshot.byAgent["coder"]; ok {
		t.Fatal("role/logical alias must not be a snapshot key")
	}
	if strings.Contains(strings.Join(member.tools, ","), "bash") {
		t.Fatalf("tools = %v", member.tools)
	}
}

func TestResolveLocalDelegationSnapshotGates(t *testing.T) {
	t.Run("declared local without live client fails closed", func(t *testing.T) {
		remote := newFakeLocalDelegationRemote()
		s := testServer(t, func(c *Config) {
			c.Remote = remote
			c.WorkspaceID = "ws-1"
			c.CEOTeamID = "ceo-team"
			c.LocalWorkspace = t.TempDir()
			c.LocalFirstTeam = "local-team"
			c.ManagedTeams = map[string]privateconfig.Team{"local-team": localDelegationsTestManifest()}
		})
		snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
		if err == nil || eligible || snapshot != nil {
			t.Fatalf("snapshot=%+v eligible=%v err=%v", snapshot, eligible, err)
		}
	})

	t.Run("no declared local members stays ordinary", func(t *testing.T) {
		remote := newFakeLocalDelegationRemote()
		manifest := localDelegationsTestManifest()
		manifest.Agents[1].Model = "vendor/coder-model"
		manifest.Agents[1].ModelSource = "project"
		s := testServer(t, func(c *Config) {
			c.Remote = remote
			c.WorkspaceID = "ws-1"
			c.CEOTeamID = "ceo-team"
			c.LocalWorkspace = t.TempDir()
			c.LocalFirstTeam = "local-team"
			c.ManagedTeams = map[string]privateconfig.Team{"local-team": manifest}
		})
		snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
		if err != nil || eligible || snapshot != nil {
			t.Fatalf("snapshot=%+v eligible=%v err=%v", snapshot, eligible, err)
		}
	})

	t.Run("partial local config", func(t *testing.T) {
		remote := newFakeLocalDelegationRemote()
		live := newFakeLivePlan("local/coder-model")
		s := localDelegationTestServer(t, remote, live)
		s.cfg.LocalWorkspace = ""
		snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
		if err != nil || eligible || snapshot != nil {
			t.Fatalf("snapshot=%+v eligible=%v err=%v", snapshot, eligible, err)
		}
	})

	t.Run("invalid definition name fails closed", func(t *testing.T) {
		remote := newFakeLocalDelegationRemote()
		agents := localDelegationsTestAgents()
		bad := agents["agent-1"]
		bad.Name = "bad name!"
		agents["agent-1"] = bad
		remote.agents = agents
		s := localDelegationTestServer(t, remote, newFakeLivePlan("local/coder-model"))
		snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
		if err == nil || eligible || snapshot != nil {
			t.Fatalf("snapshot=%+v eligible=%v err=%v", snapshot, eligible, err)
		}
	})

	t.Run("teams metadata error fails closed", func(t *testing.T) {
		remote := newFakeLocalDelegationRemote()
		remote.teamErr = errors.New("teams offline sentinel")
		s := localDelegationTestServer(t, remote, newFakeLivePlan("local/coder-model"))
		snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
		if err == nil || eligible || snapshot != nil {
			t.Fatalf("snapshot=%+v eligible=%v err=%v", snapshot, eligible, err)
		}
	})

	t.Run("duplicate definition names fail closed", func(t *testing.T) {
		remote := newFakeLocalDelegationRemote()
		agents := localDelegationsTestAgents()
		ghost := agents["agent-2"]
		ghost.Name = "wrapped-coder"
		ghost.Model = ""
		ghost.Config = map[string]any{envai.PlanModelConfigKey: "local/ghost-model"}
		agents["agent-2"] = ghost
		remote.agents = agents
		team := localDelegationsTestTeams()
		team.Members[1].Role = "ghost"
		remote.team = team
		s := localDelegationTestServer(t, remote, newFakeLivePlan("local/coder-model", "local/ghost-model"))
		manifest := s.cfg.ManagedTeams["local-team"]
		manifest.Agents[2].Model = "local/ghost-model"
		manifest.Agents[2].ModelSource = "chatgpt_plan"
		s.cfg.ManagedTeams["local-team"] = manifest
		snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
		if err == nil || eligible || snapshot != nil {
			t.Fatalf("snapshot=%+v eligible=%v err=%v", snapshot, eligible, err)
		}
	})
}

func localDelegationAssignFixture(t *testing.T) (*Server, *fakeLivePlan, managerstate.Session, *localDelegationSnapshot, context.Context) {
	t.Helper()
	remote := newFakeLocalDelegationRemote()
	live := newFakeLivePlan("local/coder-model")
	live.handler = func(_ int, _ *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error) {
		onText("child output sentinel")
		return liveAssistantMessage("child output sentinel"), nil
	}
	s := localDelegationTestServer(t, remote, live)
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AppendMessage(session.ID, managerstate.Message{ID: "seed", Role: "user", Content: "HISTORY-SENTINEL"}); err != nil {
		t.Fatal(err)
	}
	snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
	if err != nil || !eligible {
		t.Fatalf("snapshot eligible=%v err=%v", eligible, err)
	}
	t.Cleanup(func() { snapshot.bound.Close() })
	return s, live, session, snapshot, context.Background()
}

func TestHandleLocalDelegationAssignMatchesSnapshotAndStaysPrivate(t *testing.T) {
	s, live, session, snapshot, ctx := localDelegationAssignFixture(t)
	before, err := s.cfg.Store.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.handleLocalDelegationAssign(ctx, session, snapshot, envai.LocalDelegationAssign{ID: "a1", Agent: "wrapped-coder", Model: "local/coder-model", Task: "fresh task"}); !got {
		t.Fatal("valid assign must complete")
	}
	_, stream := live.counts()
	if stream != 1 {
		t.Fatalf("stream calls = %d", stream)
	}
	captured := live.requestAt(0)
	if captured.model != "local/coder-model" || captured.system != "Code carefully in the workspace." || len(captured.texts) != 1 || captured.texts[0] != "user:fresh task" {
		t.Fatalf("captured = %+v", captured)
	}
	for _, tool := range captured.toolNames {
		if tool == "bash" || tool == "delegate_task" {
			t.Fatalf("child tools must be confined sandbox tools: %v", captured.toolNames)
		}
	}
	after, err := s.cfg.Store.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Messages) != len(before.Messages) {
		t.Fatalf("child mutated session messages: before=%d after=%d", len(before.Messages), len(after.Messages))
	}
	for _, message := range after.Messages {
		if strings.Contains(message.Content, "child output sentinel") || strings.Contains(message.Content, "fresh task") {
			t.Fatalf("child content leaked into session: %+v", message)
		}
	}
	if len(after.LocalChildResults) != 1 {
		t.Fatalf("local child results = %+v", after.LocalChildResults)
	}
	retained := after.LocalChildResults[0]
	if retained.Member != "coder" || retained.Agent != "wrapped-coder" || retained.Model != "local/coder-model" || retained.Text != "child output sentinel" {
		t.Fatalf("retained child result = %+v", retained)
	}

	rejections := []envai.LocalDelegationAssign{
		{ID: "r1", Agent: "coder", Model: "local/coder-model", Task: "alias task"},
		{ID: "r2", Agent: "wrapped-root", Model: "local/coder-model", Task: "root task"},
		{ID: "r3", Agent: "wrapped-coder", Model: "vendor/evil-model", Task: "override task"},
		{ID: "r4", Agent: "wrapped-coder", Model: "local/coder-model", Task: "  "},
		{ID: "r5", Agent: "unknown-agent", Model: "local/coder-model", Task: "unknown task"},
	}
	for _, assign := range rejections {
		if s.handleLocalDelegationAssign(ctx, session, snapshot, assign) {
			t.Errorf("assign %s must be rejected", assign.ID)
		}
	}
	if _, stream := live.counts(); stream != 1 {
		t.Fatalf("rejected assigns must not start model turns, stream = %d", stream)
	}
}

func TestHandleLocalDelegationAssignCancellation(t *testing.T) {
	s, live, session, snapshot, _ := localDelegationAssignFixture(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if s.handleLocalDelegationAssign(cancelled, session, snapshot, envai.LocalDelegationAssign{ID: "a1", Agent: "wrapped-coder", Model: "local/coder-model", Task: "task"}); streamCalls(live) != 0 {
		t.Fatal("cancelled context must not start a model turn")
	} else if got := s.handleLocalDelegationAssign(cancelled, session, snapshot, envai.LocalDelegationAssign{ID: "a1", Agent: "wrapped-coder", Model: "local/coder-model", Task: "task"}); got {
		t.Fatal("cancelled context must fail")
	}

	live.block.Store(true)
	ctx, cancelNow := context.WithCancel(context.Background())
	result := make(chan bool, 1)
	go func() {
		result <- s.handleLocalDelegationAssign(ctx, session, snapshot, envai.LocalDelegationAssign{ID: "a2", Agent: "wrapped-coder", Model: "local/coder-model", Task: "blocking task"})
	}()
	select {
	case <-live.started:
	case <-time.After(5 * time.Second):
		t.Fatal("child never started")
	}
	cancelNow()
	select {
	case got := <-result:
		if got {
			t.Fatal("cancelled child must fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child did not stop on cancellation")
	}
}

func streamCalls(live *fakeLivePlan) int {
	_, stream := live.counts()
	return stream
}

func TestHandleLocalDelegationAssignConcurrentValid(t *testing.T) {
	s, live, session, snapshot, ctx := localDelegationAssignFixture(t)
	const workers = 8
	results := make(chan bool, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- s.handleLocalDelegationAssign(ctx, session, snapshot, envai.LocalDelegationAssign{
				ID: "c" + string(rune('0'+i)), Agent: "wrapped-coder", Model: "local/coder-model", Task: "task",
			})
		}(i)
	}
	wg.Wait()
	close(results)
	for got := range results {
		if !got {
			t.Fatal("concurrent valid assign failed")
		}
	}
	if _, stream := live.counts(); stream != workers {
		t.Fatalf("stream calls = %d want %d", stream, workers)
	}
}

func TestLocalDelegationProjectTurnIntegration(t *testing.T) {
	t.Run("receipt only", func(t *testing.T) { testLocalDelegationProjectTurn(t, false) })
	t.Run("share final result", func(t *testing.T) { testLocalDelegationProjectTurn(t, true) })
}

func testLocalDelegationProjectTurn(t *testing.T, shareFinalResult bool) {
	t.Helper()
	remote := newFakeLocalDelegationRemote()
	remote.events = parentReplyEvents("turn-ld")
	remote.releaseFollow = make(chan struct{})
	live := newFakeLivePlan("local/coder-model")
	live.handler = func(_ int, _ *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error) {
		onText("child output sentinel")
		return liveAssistantMessage("child output sentinel"), nil
	}
	s := localDelegationTestServer(t, remote, live)
	s.cfg.LocalDelegationShareFinalResult = shareFinalResult
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AppendMessage(session.ID, managerstate.Message{ID: "seed", Role: "user", Content: "HISTORY-SENTINEL"}); err != nil {
		t.Fatal(err)
	}
	postLiveMessage(t, s, session.ID, `{"message":"Build it"}`)
	waitForLocalDelegationStarted(t, remote)
	begin, handler, handlerCtx := remote.captured()
	if handler == nil || handlerCtx == nil {
		t.Fatal("handler not captured")
	}
	if begin.Message != "Build it" || begin.Model != "" || len(begin.Members) != 1 || begin.Members[0].Agent != "wrapped-coder" || begin.Members[0].Model != "local/coder-model" {
		t.Fatalf("begin = %+v", begin)
	}
	assign := envai.LocalDelegationAssign{ID: "a1", Agent: "wrapped-coder", Model: "local/coder-model", Task: "fresh task"}
	if shareFinalResult {
		if begin.FinalResult == nil {
			t.Fatal("explicit final-result mode did not reach the client's start request")
		}
		if result, completed := begin.FinalResult(handlerCtx, assign); !completed || result != "child output sentinel" {
			t.Fatalf("valid assign returned result=%q completed=%v", result, completed)
		}
	} else {
		if begin.FinalResult != nil {
			t.Fatal("receipt-only turn registered a final-result handler")
		}
		if !handler(handlerCtx, assign) {
			t.Fatal("valid assign must complete")
		}
	}
	if _, stream := live.counts(); stream != 1 {
		t.Fatalf("stream calls = %d", stream)
	}
	captured := live.requestAt(0)
	if len(captured.texts) != 1 || captured.texts[0] != "user:fresh task" {
		t.Fatalf("child request texts = %v", captured.texts)
	}
	if handler(handlerCtx, envai.LocalDelegationAssign{ID: "a2", Agent: "coder", Model: "local/coder-model", Task: "alias task"}) {
		t.Fatal("role alias assign must be rejected")
	}
	if _, stream := live.counts(); stream != 1 {
		t.Fatalf("alias assign started a model turn, stream = %d", stream)
	}
	close(remote.releaseFollow)
	finished := waitForSessionTurnStatus(t, s, session.ID, managerstate.Completed)
	if finished.Turn.Output != "parent reply" {
		t.Fatalf("turn output = %q", finished.Turn.Output)
	}
	for _, message := range finished.Messages {
		if strings.Contains(message.Content, "child output sentinel") {
			t.Fatalf("child output leaked into session: %+v", message)
		}
	}
	if len(finished.LocalChildResults) != 1 {
		t.Fatalf("local child results = %+v", finished.LocalChildResults)
	}
	retained := finished.LocalChildResults[0]
	if retained.Member != "coder" || retained.Agent != "wrapped-coder" || retained.Model != "local/coder-model" || retained.Text != "child output sentinel" || retained.RequestID != finished.Turn.RequestID {
		t.Fatalf("retained child result = %+v turn=%+v", retained, finished.Turn)
	}
	if s.isLocalDelegationTurn(finished.ChatID, "turn-ld") {
		t.Fatal("completed delegation turn must be cleared")
	}
	if err := handlerCtx.Err(); err == nil {
		t.Fatal("parent terminal must cancel local delegation context")
	}
	starts, turnStarts := remote.counts()
	if starts != 1 || turnStarts != 0 {
		t.Fatalf("starts=%d turnStarts=%d, want exactly one local delegation start and no plain StartTurn", starts, turnStarts)
	}
}

func TestLocalDelegationAdmissionFailureHasNoFallbackTurn(t *testing.T) {
	remote := newFakeLocalDelegationRemote()
	remote.startErr = errors.New("admission uncertain sentinel")
	live := newFakeLivePlan("local/coder-model")
	s := localDelegationTestServer(t, remote, live)
	session := newChatSession(t, s)
	postLiveMessage(t, s, session.ID, `{"message":"Build it"}`)
	waitForLocalDelegationStarted(t, remote)
	s.wg.Wait()
	finished, err := s.cfg.Store.GetSession(session.ID)
	if err != nil || finished.Turn == nil || finished.Turn.Status != managerstate.Paused {
		t.Fatalf("session = %+v err=%v", finished.Turn, err)
	}
	starts, turnStarts := remote.counts()
	if starts != 1 || turnStarts != 0 {
		t.Fatalf("starts=%d turnStarts=%d, uncertain admission must not fall back to StartTurn", starts, turnStarts)
	}
	if _, stream := live.counts(); stream != 0 {
		t.Fatalf("stream calls = %d", stream)
	}
}

func TestLocalDelegationHelperGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"wrapped-coder", true},
		{"a.b_c-D9", true},
		{"", false},
		{" padded", false},
		{"bad name", false},
		{"bad/name", false},
		{strings.Repeat("a", 256), false},
	} {
		if got := validLocalDelegationDefinitionName(tc.name); got != tc.want {
			t.Errorf("validLocalDelegationDefinitionName(%q) = %v want %v", tc.name, got, tc.want)
		}
	}

	s, _, session, snapshot, _ := localDelegationAssignFixture(t)
	if s.handleLocalDelegationAssign(nil, session, snapshot, envai.LocalDelegationAssign{ID: "x", Agent: "wrapped-coder", Model: "local/coder-model", Task: "task"}) {
		t.Error("nil context must fail")
	}
	if s.handleLocalDelegationAssign(context.Background(), session, nil, envai.LocalDelegationAssign{ID: "x", Agent: "wrapped-coder", Model: "local/coder-model", Task: "task"}) {
		t.Error("nil snapshot must fail")
	}
	if s.handleLocalDelegationAssign(withLocalFirstDepth(context.Background(), localFirstMaxDepth), session, snapshot, envai.LocalDelegationAssign{ID: "x", Agent: "wrapped-coder", Model: "local/coder-model", Task: "task"}) {
		t.Error("depth limit must fail")
	}
	if s.handleLocalDelegationAssign(context.Background(), session, snapshot, envai.LocalDelegationAssign{ID: "x", Agent: "wrapped-coder", Model: "local/coder-model", Task: strings.Repeat("x", localFirstMaxArgsBytes+1)}) {
		t.Error("oversize task must fail")
	}
	if _, err := s.startLocalDelegationTurn(session, "req-1", "message", nil); err == nil {
		t.Error("nil snapshot must fail to start")
	}

	plain := testServer(t, func(c *Config) {
		c.Remote = &liveSpyRemote{}
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
	})
	snapshot2, eligible, err := plain.resolveLocalDelegationSnapshot(context.Background())
	if err != nil || eligible || snapshot2 != nil {
		t.Fatalf("unconfigured snapshot = %+v eligible=%v err=%v", snapshot2, eligible, err)
	}
	if _, err := plain.startLocalDelegationTurn(session, "req-1", "message", &localDelegationSnapshot{byAgent: map[string]localDelegationMemberSnapshot{}}); err == nil {
		t.Error("remote without local delegations must fail closed")
	}
}

func TestLocalDelegationDeclaredMismatchFailsClosedWithoutPaidFallback(t *testing.T) {
	remote := newFakeLocalDelegationRemote()
	agents := localDelegationsTestAgents()
	coder := agents["agent-1"]
	coder.Model = "vendor/teams-coder"
	coder.Config = map[string]any{"source": "project"}
	agents["agent-1"] = coder
	remote.agents = agents
	remote.events = parentReplyEvents("turn-ld")
	live := newFakeLivePlan("local/coder-model")
	s := localDelegationTestServer(t, remote, live)
	session := newChatSession(t, s)
	postLiveMessage(t, s, session.ID, `{"message":"Build it"}`)
	finished := waitForSessionTurnStatus(t, s, session.ID, managerstate.Paused)
	starts, turnStarts := remote.counts()
	if starts != 0 || turnStarts != 0 {
		t.Fatalf("starts=%d turnStarts=%d, declared local mismatch must not start a paid fallback turn", starts, turnStarts)
	}
	if _, stream := live.counts(); stream != 0 {
		t.Fatalf("stream calls = %d", stream)
	}
	if len(finished.LocalChildResults) != 0 {
		t.Fatalf("no child result may be retained: %+v", finished.LocalChildResults)
	}
}

func TestResolveLocalDelegationSnapshotClientAliasEquivalent(t *testing.T) {
	remote := newFakeLocalDelegationRemote()
	agents := localDelegationsTestAgents()
	coder := agents["agent-1"]
	coder.Model = "vendor/teams-coder"
	coder.Config = map[string]any{"source": "client", "client_model": "local/coder-model"}
	agents["agent-1"] = coder
	remote.agents = agents
	s := localDelegationTestServer(t, remote, newFakeLivePlan("local/coder-model"))
	snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
	if err != nil || !eligible {
		t.Fatalf("client alias snapshot eligible=%v err=%v", eligible, err)
	}
	t.Cleanup(func() { snapshot.bound.Close() })
	members := snapshot.beginMembers()
	if len(members) != 1 || members[0].Agent != "wrapped-coder" || members[0].Model != "local/coder-model" {
		t.Fatalf("members = %+v", members)
	}
}

func mutateDelegationManifestTools(t *testing.T, s *Server, tools []string, instructions string) {
	t.Helper()
	manifest := s.cfg.ManagedTeams["local-team"]
	manifest.Agents[1].Tools = append([]string(nil), tools...)
	if instructions != "" {
		manifest.Agents[1].Instructions = instructions
	}
	s.cfg.ManagedTeams["local-team"] = manifest
}

func TestLocalDelegationSnapshotPinnedNeverExpands(t *testing.T) {
	remote := newFakeLocalDelegationRemote()
	live := newFakeLivePlan("local/coder-model")
	live.handler = func(_ int, _ *agent.TurnRequest, onText func(string)) (*agent.AssistantMessage, error) {
		onText("pinned child output")
		return liveAssistantMessage("pinned child output"), nil
	}
	s := localDelegationTestServer(t, remote, live)
	manifest := s.cfg.ManagedTeams["local-team"]
	manifest.Agents[1].Tools = []string{"read"}
	s.cfg.ManagedTeams["local-team"] = manifest
	session := newChatSession(t, s)
	snapshot, eligible, err := s.resolveLocalDelegationSnapshot(context.Background())
	if err != nil || !eligible {
		t.Fatalf("snapshot eligible=%v err=%v", eligible, err)
	}
	t.Cleanup(func() { snapshot.bound.Close() })
	mutateDelegationManifestTools(t, s, []string{"read", "write", "edit"}, "EXPANDED-INSTRUCTIONS-SENTINEL")
	if !s.handleLocalDelegationAssign(context.Background(), session, snapshot, envai.LocalDelegationAssign{ID: "a1", Agent: "wrapped-coder", Model: "local/coder-model", Task: "fresh task"}) {
		t.Fatal("pinned assign must complete")
	}
	captured := live.requestAt(0)
	if captured.system != "Code carefully in the workspace." {
		t.Fatalf("pinned instructions changed: %q", captured.system)
	}
	for _, tool := range captured.toolNames {
		if tool == "write" || tool == "edit" {
			t.Fatalf("midturn expansion leaked tool %s: %v", tool, captured.toolNames)
		}
	}
	if len(captured.toolNames) == 0 {
		t.Fatal("pinned read tool must remain available")
	}
}

func TestLocalDelegationSnapshotRechecksStricterPermissions(t *testing.T) {
	s, live, session, snapshot, ctx := localDelegationAssignFixture(t)
	mutateDelegationManifestTools(t, s, []string{"list"}, "")
	if !s.handleLocalDelegationAssign(ctx, session, snapshot, envai.LocalDelegationAssign{ID: "a1", Agent: "wrapped-coder", Model: "local/coder-model", Task: "fresh task"}) {
		t.Fatal("assign with stricter permissions must complete")
	}
	captured := live.requestAt(0)
	for _, tool := range captured.toolNames {
		if tool == "read" {
			t.Fatalf("removed read tool must not run midturn: %v", captured.toolNames)
		}
	}
}

func boundDelegationToolServer(t *testing.T, remote *chatRemote) *Server {
	t.Helper()
	return testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "workspace"
		c.CEOTeamID = "ceo"
		c.ToolBindings = map[string]ToolBinding{
			"laptop_read": {Name: "read", ClientID: "laptop"},
			"read":        {Name: "read"},
		}
	})
}

func runningBoundSession(t *testing.T, s *Server) managerstate.Session {
	t.Helper()
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.StartSessionTurnWithModelAndSource(session.ID, "req-1", "hello", "vendor/model", "project"); err != nil {
		t.Fatal(err)
	}
	started, err := s.cfg.Store.AttachSessionTurn(session.ID, "req-1", "chat", "turn")
	if err != nil {
		t.Fatal(err)
	}
	return started
}

func TestBoundDelegationToolOfflineDeviceIsError(t *testing.T) {
	remote := &chatRemote{tool: envai.ToolRequest{CallID: "call-1", ToolName: "laptop_read", Kind: "client", Args: json.RawMessage(`{"path":"x"}`)}}
	s := boundDelegationToolServer(t, remote)
	session := runningBoundSession(t, s)
	s.markLocalDelegationTurn(session.ID, "req-1", "chat", "turn")
	event := watchEvent(1, "turn", "agent.tool.request")
	if err := s.handleTool(context.Background(), event); err == nil {
		t.Fatal("offline device under a delegation bound must be an error")
	}
	if remote.submits != 0 {
		t.Fatalf("no output may be submitted for an offline device: %+v", remote.outputs)
	}
	if _, err := s.cfg.Store.GetTool("call-1"); !errors.Is(err, managerstate.ErrNotFound) {
		t.Fatalf("offline device must not reserve a tool operation: %v", err)
	}
	s.clearLocalDelegationTurn(session.ID, "req-1")
	if err := s.handleTool(context.Background(), event); err != nil {
		t.Fatalf("ordinary turn must retain soft device errors: %v", err)
	}
	if remote.submits != 1 || !remote.outputErrors[0] {
		t.Fatalf("ordinary offline output = submits=%d errors=%v outputs=%v", remote.submits, remote.outputErrors, remote.outputs)
	}
}

func TestObserveEventRejectsUnsolicitedToolForDelegationTurn(t *testing.T) {
	remote := &chatRemote{tool: envai.ToolRequest{CallID: "call-1", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}}
	s := boundDelegationToolServer(t, remote)
	session := runningBoundSession(t, s)
	s.markLocalDelegationTurn(session.ID, "req-1", "chat", "turn")
	unsolicited := watchEvent(1, "other-turn", "agent.tool.request")
	if err := s.observeEvent(context.Background(), session.ID, unsolicited); err == nil {
		t.Fatal("unsolicited tool request for a delegation turn must be rejected")
	}
	if remote.submits != 0 {
		t.Fatalf("unsolicited request must not execute or submit: %+v", remote.outputs)
	}
	if _, err := s.cfg.Store.GetTool("call-1"); !errors.Is(err, managerstate.ErrNotFound) {
		t.Fatalf("unsolicited request must not reserve a tool operation: %v", err)
	}
	saved, err := s.cfg.Store.GetSession(session.ID)
	if err != nil || saved.LastSequence != 0 {
		t.Fatalf("rejected event must not advance sequence: %+v %v", saved, err)
	}
	solicited := watchEvent(1, "turn", "agent.tool.request")
	if err := s.observeEvent(context.Background(), session.ID, solicited); err != nil {
		t.Fatalf("solicited tool request must be handled: %v", err)
	}
	if remote.submits != 1 {
		t.Fatalf("solicited request must submit once: %d", remote.submits)
	}
}
