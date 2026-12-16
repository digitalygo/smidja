package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/localworkspace"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

const localFirstParentSecret = "PARENT-SECRET-SENTINEL"

type localFirstFakeRemote struct {
	team              envai.TeamDetail
	agents            map[string]envai.AgentDefinition
	teamErr, agentErr error
	getTeamCalls      int
	getAgentCalls     int
	createChatErr     error
	chatTeams         []string
	chatSeq           int
	opResult          envai.LocalOperationResult
	opStatus          int
	opErr             error
	ops               []envai.LocalOperationInput
	opProofs          []string
	opChats           []string
	events            []envai.Event
	followErr         error
	followCalls       int
	verifyReq         envai.ToolRequest
	verifyQueue       []envai.ToolRequest
	verifyErr         error
	verifyCalls       int
	startTurnCalls    int
	submissions       []string
	submissionProofs  []string
	submissionCallIDs []string
}

func (f *localFirstFakeRemote) Capabilities(context.Context) (envai.Capabilities, error) {
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"local_first_operations", "strict_model"}}, nil
}
func (f *localFirstFakeRemote) ListTeams(context.Context) ([]envai.Team, error) { return nil, nil }
func (f *localFirstFakeRemote) CreateChat(_ context.Context, _, teamID string) (envai.Chat, error) {
	f.chatTeams = append(f.chatTeams, teamID)
	if f.createChatErr != nil {
		return envai.Chat{}, f.createChatErr
	}
	f.chatSeq++
	return envai.Chat{ID: fmt.Sprintf("chat-%d", f.chatSeq), TeamID: teamID}, nil
}
func (f *localFirstFakeRemote) StartTurn(context.Context, string, string) (envai.Turn, error) {
	f.startTurnCalls++
	return envai.Turn{TurnID: "turn-unused"}, nil
}
func (f *localFirstFakeRemote) FollowTurn(_ context.Context, chatID, turnID string, _ int64, handler envai.EventHandler) (envai.TurnResult, error) {
	f.followCalls++
	result := envai.TurnResult{ChatID: chatID, TurnID: turnID}
	for _, event := range f.events {
		if handler != nil {
			if err := handler(event); err != nil {
				return result, err
			}
		}
		if event.TurnID == turnID && event.Type == "agent.text.done" && event.Agent != nil && event.Agent.Role == "orchestrator" {
			var payload struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(event.Data, &payload)
			result.Output = payload.Text
		}
		if event.Type == "turn.completed" {
			result.Terminal = event
		}
	}
	if f.followErr != nil {
		return result, f.followErr
	}
	return result, nil
}
func (f *localFirstFakeRemote) CancelTurn(context.Context, string) error { return nil }
func (f *localFirstFakeRemote) GetTeam(_ context.Context, teamID string) (envai.TeamDetail, error) {
	f.getTeamCalls++
	if f.teamErr != nil {
		return envai.TeamDetail{}, f.teamErr
	}
	if f.team.ID != "" && f.team.ID != teamID {
		return envai.TeamDetail{}, errors.New("wrong team")
	}
	return f.team, nil
}
func (f *localFirstFakeRemote) GetAgent(_ context.Context, agentID string) (envai.AgentDefinition, error) {
	f.getAgentCalls++
	if f.agentErr != nil {
		return envai.AgentDefinition{}, f.agentErr
	}
	definition, ok := f.agents[agentID]
	if !ok {
		return envai.AgentDefinition{}, errors.New("unknown agent")
	}
	return definition, nil
}
func (f *localFirstFakeRemote) LocalOperation(ctx context.Context, chatID string, input envai.LocalOperationInput) (envai.LocalOperationResult, int, error) {
	f.opProofs = append(f.opProofs, envai.TurnProofFromContext(ctx))
	f.ops = append(f.ops, input)
	f.opChats = append(f.opChats, chatID)
	return f.opResult, f.opStatus, f.opErr
}
func (f *localFirstFakeRemote) VerifyToolRequest(context.Context, envai.Event) (envai.ToolRequest, error) {
	f.verifyCalls++
	if f.verifyErr != nil {
		return envai.ToolRequest{}, f.verifyErr
	}
	if len(f.verifyQueue) > 0 {
		request := f.verifyQueue[0]
		f.verifyQueue = f.verifyQueue[1:]
		return request, nil
	}
	return f.verifyReq, nil
}
func (f *localFirstFakeRemote) SubmitToolOutput(ctx context.Context, _ string, callID string, output string, _ bool) error {
	f.submissionProofs = append(f.submissionProofs, envai.TurnProofFromContext(ctx))
	f.submissions = append(f.submissions, output)
	f.submissionCallIDs = append(f.submissionCallIDs, callID)
	return nil
}

func localFirstClientAssignment() envai.LocalOperationResult {
	return envai.LocalOperationResult{Status: "client_assignment", Agent: localFirstCoderWireName, Model: "local/coder-model"}
}

type localFirstFakeLivePlan struct {
	catalog     []planinference.CatalogEntry
	calls       int
	systems     []string
	models      []string
	toolResults []string
	userTexts   []string
	script      func(call int, req *agent.TurnRequest, plan *localFirstFakeLivePlan) (*agent.AssistantMessage, error)
}

func (f *localFirstFakeLivePlan) Catalog(context.Context) ([]planinference.CatalogEntry, error) {
	return f.catalog, nil
}

func (f *localFirstFakeLivePlan) StreamTurn(_ context.Context, req *agent.TurnRequest, _ func(string), _ func(string)) (*agent.AssistantMessage, error) {
	f.calls++
	f.systems = append(f.systems, req.System)
	f.models = append(f.models, req.Model)
	for _, message := range req.Messages {
		if message.User != nil {
			f.userTexts = append(f.userTexts, string(message.User.Content))
		}
		if message.ToolResult != nil {
			for _, block := range message.ToolResult.Content {
				f.toolResults = append(f.toolResults, block.Text)
			}
		}
	}
	if f.script != nil {
		return f.script(f.calls, req, f)
	}
	return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Model: req.Model, StopReason: "stop", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "child finished"}}}, nil
}

func textAssistant(model, text string) *agent.AssistantMessage {
	return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Model: model, StopReason: "stop", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: text}}}
}

func localFirstSession() managerstate.Session {
	return managerstate.Session{ID: "session-1", Title: "local", Messages: []managerstate.Message{
		{ID: "m1", Role: "user", Content: "do the thing " + localFirstParentSecret},
		{ID: "m2", Role: "assistant", Content: "earlier reply " + localFirstParentSecret},
	}}
}

const linuxSecureFileDescriptorError = "operation requires Linux secure file descriptors and is not supported on this platform"

func assertLocalFirstConfinedWrite(t *testing.T, result agent.Result, path, expected string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if runtime.GOOS != "linux" {
		if !result.IsError || !strings.Contains(resultText(result), linuxSecureFileDescriptorError) || !os.IsNotExist(err) {
			t.Fatalf("unsupported workspace write was not refused: %q, read=%v", resultText(result), err)
		}
		return
	}
	if result.IsError || err != nil || string(body) != expected {
		t.Fatalf("confined write result=%q file=%q error=%v", resultText(result), body, err)
	}
}

func localFirstWorkspaceFixture(t *testing.T) (string, string) {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("workspace note body"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("OUTSIDE-SECRET-BODY"), 0600); err != nil {
		t.Fatal(err)
	}
	canonicalWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	return canonicalWorkspace, outside
}

func localFirstToolServer(t *testing.T, workspace string, remote *localFirstFakeRemote, plan *localFirstFakeLivePlan) *Server {
	t.Helper()
	return testServer(t, func(c *Config) {
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = "local-team"
		c.ManagedTeams = privateconfigTeams()
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
		c.Remote = remote
		c.LivePlan = plan
		c.ToolBindings = map[string]ToolBinding{"read": {Name: "read"}}
	})
}

func privateconfigTeams() map[string]privateconfig.Team {
	return map[string]privateconfig.Team{"local-team": localFirstTestManifest()}
}

func findTool(t *testing.T, tools []agent.Tool, name string) agent.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name() == name {
			return tool
		}
	}
	t.Fatalf("tool %s not found in %v", name, toolNames(tools))
	return nil
}

func toolNames(tools []agent.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name())
	}
	return names
}

func resultText(result agent.Result) string {
	var builder strings.Builder
	for _, block := range result.Content {
		builder.WriteString(block.Text)
	}
	return builder.String()
}

func TestLocalFirstToolsSelection(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	ctx := context.Background()
	session := localFirstSession()

	rootTools, err := s.localFirstTools(ctx, session, "")
	if err != nil {
		t.Fatal(err)
	}
	names := toolNames(rootTools)
	want := []string{"delegate_task", "wiki_read", "wiki_ls", "exa_search", "calculator", "read", "git_status"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("root tools %v want %v", names, want)
	}
	for _, tool := range rootTools {
		if strings.Contains(string(tool.Schema()), localFirstParentSecret) || strings.Contains(tool.Description(), localFirstParentSecret) {
			t.Fatal("parent secret leaked into tool metadata")
		}
	}
	delegate := findTool(t, rootTools, "delegate_task")
	if !strings.Contains(string(delegate.Schema()), `"coder"`) || strings.Contains(string(delegate.Schema()), "ghost") {
		t.Fatalf("delegate schema %s", delegate.Schema())
	}

	childTools, err := s.localFirstTools(ctx, session, "coder")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(toolNames(childTools), ",") != "read,list,write,edit,grep,git_diff,wiki_read,wiki_ls,exa_search,calculator" {
		t.Fatalf("child tools %v", toolNames(childTools))
	}
	childExa := findTool(t, childTools, "exa_search")
	if !strings.Contains(string(childExa.Schema()), `"query"`) || strings.Contains(string(childExa.Schema()), "numResults") {
		t.Fatalf("child exa schema %s", childExa.Schema())
	}
	if _, err := s.localFirstTools(ctx, session, "ghost"); err == nil {
		t.Fatal("excluded member must error")
	}
	if _, err := s.localFirstTools(ctx, session, "smidr"); err == nil {
		t.Fatal("root agent must not be a delegate target")
	}
	if len(remote.chatTeams) != 0 {
		t.Fatalf("selection must not create chats: %v", remote.chatTeams)
	}
}

func TestLocalFirstToolsUnconfiguredAndPartial(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	s := testServer(t, nil)
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil || len(tools) != 0 {
		t.Fatalf("unconfigured: %v %v", tools, err)
	}
	partial := testServer(t, func(c *Config) { c.LocalWorkspace = workspace })
	if _, err := partial.localFirstTools(context.Background(), localFirstSession(), ""); err == nil {
		t.Fatal("partial configuration must error")
	}
	partial2 := testServer(t, func(c *Config) { c.LocalFirstTeam = "local-team" })
	if _, err := partial2.localFirstTools(context.Background(), localFirstSession(), ""); err == nil {
		t.Fatal("partial configuration must error")
	}
}

func TestLocalFirstToolsRequiresOperationsRemote(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &chatRemote{}
	s := testServer(t, func(c *Config) {
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = "local-team"
		c.ManagedTeams = privateconfigTeams()
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
		c.Remote = remote
	})
	if _, err := s.localFirstTools(context.Background(), localFirstSession(), ""); err == nil {
		t.Fatal("root selection without local-operations support must error")
	}
	childTools, err := s.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil || len(childTools) == 0 {
		t.Fatalf("child sandbox tools must not need the Teams operations route: %v %v", childTools, err)
	}
}

func TestLocalFirstDelegateHappyPathKeepsOutputLocal(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: localFirstClientAssignment(), opStatus: 200}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	delegate := findTool(t, tools, "delegate_task")
	result := delegate.Exec(context.Background(), json.RawMessage(`{"description":"Read note","prompt":"Read note.txt and summarize it","subagent_type":"coder"}`))
	if result.IsError || resultText(result) != "child finished" {
		t.Fatalf("result %+v", result)
	}
	if len(remote.chatTeams) != 1 || remote.chatTeams[0] != "ceo-team" || len(remote.ops) != 1 || remote.ops[0].Tool != "delegate_task" {
		t.Fatalf("chats=%v ops=%+v", remote.chatTeams, remote.ops)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(remote.ops[0].Arguments, &forwarded); err != nil {
		t.Fatal(err)
	}
	if len(forwarded) != 3 || forwarded["subagent_type"] != localFirstCoderWireName || forwarded["prompt"] != "Read note.txt and summarize it" {
		t.Fatalf("forwarded %+v", forwarded)
	}
	if remote.ops[0].ExpectedSource != "client" || remote.ops[0].ExpectedModel != "local/coder-model" || remote.ops[0].Member != "" {
		t.Fatalf("pins %+v", remote.ops[0])
	}
	if remote.followCalls != 0 || remote.startTurnCalls != 0 {
		t.Fatalf("client assignment must not follow or start a turn: follow=%d start=%d", remote.followCalls, remote.startTurnCalls)
	}
	if strings.Contains(string(remote.ops[0].Arguments), localFirstParentSecret) {
		t.Fatal("parent history leaked into the Teams operation")
	}
	if len(plan.systems) != 1 || plan.systems[0] != "Code carefully in the workspace." || plan.models[0] != "local/coder-model" {
		t.Fatalf("child context systems=%q models=%v", plan.systems, plan.models)
	}
	for _, text := range plan.userTexts {
		if strings.Contains(text, localFirstParentSecret) {
			t.Fatal("parent history leaked into the child task")
		}
	}
	if len(remote.submissions) != 0 {
		t.Fatalf("child output must never be submitted back to Teams: %v", remote.submissions)
	}
}

func TestLocalFirstDelegateAssignmentValidation(t *testing.T) {
	cases := []struct {
		name   string
		result envai.LocalOperationResult
		status int
		err    error
	}{
		{"model mismatch", envai.LocalOperationResult{Status: "client_assignment", Agent: localFirstCoderWireName, Model: "vendor/other"}, 200, nil},
		{"agent mismatch", envai.LocalOperationResult{Status: "client_assignment", Agent: "ghost", Model: "local/coder-model"}, 200, nil},
		{"logical name echo", envai.LocalOperationResult{Status: "client_assignment", Agent: "coder", Model: "local/coder-model"}, 200, nil},
		{"agent id echo", envai.LocalOperationResult{Status: "client_assignment", Agent: "agent-1", Model: "local/coder-model"}, 200, nil},
		{"wrong status field", envai.LocalOperationResult{Status: "queued", Agent: localFirstCoderWireName, Model: "local/coder-model"}, 200, nil},
		{"http 202 for client", envai.LocalOperationResult{Status: "accepted", TurnID: "turn-9"}, 202, nil},
		{"transport error", envai.LocalOperationResult{}, 0, errors.New("offline sentinel")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workspace, _ := localFirstWorkspaceFixture(t)
			remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(), opResult: tc.result, opStatus: tc.status, opErr: tc.err}
			plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
			s := localFirstToolServer(t, workspace, remote, plan)
			tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
			if err != nil {
				t.Fatal(err)
			}
			result := findTool(t, tools, "delegate_task").Exec(context.Background(), json.RawMessage(`{"description":"Read note","prompt":"Read note.txt","subagent_type":"coder"}`))
			if !result.IsError {
				t.Fatalf("expected error result, got %q", resultText(result))
			}
			if plan.calls != 0 {
				t.Fatalf("child must not run after a rejected assignment: %d", plan.calls)
			}
			if remote.followCalls != 0 {
				t.Fatalf("rejected assignment must not follow a turn: %d", remote.followCalls)
			}
			if strings.Contains(resultText(result), "Read note.txt") {
				t.Fatal("error result echoes the task")
			}
		})
	}
}

func TestLocalFirstDelegateRejectsBeforeNetwork(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: localFirstClientAssignment(), opStatus: 200}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	delegate := findTool(t, tools, "delegate_task")
	for _, args := range []string{
		`{"description":"x","prompt":"y","subagent_type":"ghost"}`,
		`{"description":"x","prompt":"y","subagent_type":"Coder"}`,
		`{"description":"x","subagent_type":"coder"}`,
		`{"description":"x","prompt":"y","subagent_type":"coder","background":true}`,
		`{"description":"x","prompt":"y","subagent_type":"coder","task_id":"abc"}`,
		`{"description":"x","prompt":"y","subagent_type":"coder","surprise":1}`,
		`{"description":"x","prompt":"y","subagent_type":"coder"} {}`,
		`{"description":"x","prompt":"y","subagent_type":"coder"} garbage`,
		`{"description":"x","prompt":"y","prompt":"z","subagent_type":"coder"}`,
		`not-json`,
	} {
		if result := delegate.Exec(context.Background(), json.RawMessage(args)); !result.IsError {
			t.Errorf("args %s unexpectedly succeeded: %q", args, resultText(result))
		}
	}
	nested := withLocalFirstDepth(context.Background(), localFirstMaxDepth)
	if result := delegate.Exec(nested, json.RawMessage(`{"description":"x","prompt":"y","subagent_type":"coder"}`)); !result.IsError {
		t.Fatal("nested delegation must be rejected")
	}
	if len(remote.ops) != 0 || len(remote.chatTeams) != 0 || plan.calls != 0 {
		t.Fatalf("rejections reached the network or child: ops=%d chats=%d calls=%d", len(remote.ops), len(remote.chatTeams), plan.calls)
	}
}

func TestLocalFirstDelegateRejectsAgentDefinitionIDEcho(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: envai.LocalOperationResult{Status: "client_assignment", Agent: "agent-1", Model: "local/coder-model"}, opStatus: 200}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	result := findTool(t, tools, "delegate_task").Exec(context.Background(), json.RawMessage(`{"description":"Read note","prompt":"Read it","subagent_type":"coder"}`))
	if !result.IsError || plan.calls != 0 {
		t.Fatalf("agent id echo must be rejected without running the child: %q calls=%d", resultText(result), plan.calls)
	}
}

func TestLocalFirstChildUsesConfinedSandboxTools(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: localFirstClientAssignment(), opStatus: 200}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	plan.script = func(call int, req *agent.TurnRequest, p *localFirstFakeLivePlan) (*agent.AssistantMessage, error) {
		if call == 1 {
			return &agent.AssistantMessage{Role: string(agent.RoleAssistant), Model: req.Model, StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call-1", Name: "read", Arguments: json.RawMessage(`{"path":"note.txt"}`)}}}, nil
		}
		return textAssistant(req.Model, "child summarized the note"), nil
	}
	s := localFirstToolServer(t, workspace, remote, plan)
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	result := findTool(t, tools, "delegate_task").Exec(context.Background(), json.RawMessage(`{"description":"Read note","prompt":"Read note.txt","subagent_type":"coder"}`))
	if result.IsError || resultText(result) != "child summarized the note" {
		t.Fatalf("result %+v", result)
	}
	joined := strings.Join(plan.toolResults, "\n")
	if !strings.Contains(joined, "workspace note body") {
		t.Fatalf("child did not receive confined read result: %q", joined)
	}
	if len(remote.submissions) != 0 {
		t.Fatal("child output returned to Teams")
	}
}

func TestLocalFirstNativeOperations(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: envai.LocalOperationResult{TurnID: "turn-1"}, opStatus: 202}
	remote.events = []envai.Event{
		{ChatID: "chat-1", TurnID: "turn-1", Sequence: 1, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"wiki page body"}`)},
		{ChatID: "chat-1", TurnID: "turn-1", Sequence: 2, Type: "turn.completed"},
	}
	plan := &localFirstFakeLivePlan{}
	s := localFirstToolServer(t, workspace, remote, plan)
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string]string{
		"wiki_read":  `{"page":"home"}`,
		"wiki_ls":    `{}`,
		"exa_search": `{"query":"smidja"}`,
		"calculator": `{"expression":"2 + 3 * 4"}`,
	} {
		before := len(remote.ops)
		result := findTool(t, tools, name).Exec(context.Background(), json.RawMessage(args))
		if result.IsError || resultText(result) != "wiki page body" {
			t.Errorf("%s: %+v", name, result)
		}
		if len(remote.ops) != before+1 || remote.ops[before].Tool != name {
			t.Errorf("%s: ops %+v", name, remote.ops)
		}
		if remote.ops[before].Member != "" || remote.ops[before].ExpectedSource != "" || remote.ops[before].ExpectedModel != "" {
			t.Errorf("%s: root op must omit member and pins: %+v", name, remote.ops[before])
		}
	}
	if len(remote.opProofs) != 4 {
		t.Fatalf("each explicit operation must carry one turn proof: %d", len(remote.opProofs))
	}
	seenProofs := map[string]bool{}
	for _, proof := range remote.opProofs {
		if len(proof) != 64 || seenProofs[proof] {
			t.Fatalf("turn proofs must be fresh per explicit operation: %q", proof)
		}
		seenProofs[proof] = true
	}
	if len(remote.chatTeams) != 4 {
		t.Fatalf("each explicit operation creates a fresh chat: %v", remote.chatTeams)
	}
}

func TestLocalFirstNativeRejectsInvalidArguments(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(), opResult: envai.LocalOperationResult{TurnID: "turn-1"}, opStatus: 202}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ tool, args string }{
		{"wiki_read", `{}`},
		{"wiki_read", `{"page":"home","extra":1}`},
		{"wiki_ls", `{"path":"/"}`},
		{"exa_search", `{"query":"q","numResults":3}`},
		{"exa_search", `{"query":"q","type":"deep"}`},
		{"exa_search", `{"query":"q","text":true}`},
		{"wiki_read", `{"page":"home"} {}`},
		{"wiki_read", `{"page":"home"} garbage`},
		{"wiki_read", `{"page":"a","page":"b"}`},
		{"calculator", `{"expression":"1"} {"expression":"2"}`},
		{"exa_search", `{}`},
		{"calculator", `{"expression":""}`},
		{"calculator", `{"expression":"1","extra":2}`},
	}
	for _, tc := range cases {
		if result := findTool(t, tools, tc.tool).Exec(context.Background(), json.RawMessage(tc.args)); !result.IsError {
			t.Errorf("%s %s unexpectedly succeeded", tc.tool, tc.args)
		}
	}
	if len(remote.ops) != 0 || len(remote.chatTeams) != 0 {
		t.Fatalf("invalid arguments reached the network: ops=%d chats=%d", len(remote.ops), len(remote.chatTeams))
	}
}

func TestLocalFirstNativeRequires202AndCompletion(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	for _, tc := range []struct {
		name    string
		status  int
		result  envai.LocalOperationResult
		events  []envai.Event
		followE error
	}{
		{"http 200", 200, envai.LocalOperationResult{TurnID: "turn-1"}, nil, nil},
		{"missing turn", 202, envai.LocalOperationResult{}, nil, nil},
		{"agent echo mismatch", 202, envai.LocalOperationResult{Status: "accepted", Agent: "evil", TurnID: "turn-1"}, nil, nil},
		{"follow fails", 202, envai.LocalOperationResult{TurnID: "turn-1"}, nil, errors.New("stream gone")},
		{"empty output", 202, envai.LocalOperationResult{TurnID: "turn-1"}, []envai.Event{{ChatID: "chat-1", TurnID: "turn-1", Sequence: 1, Type: "turn.completed"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(), opResult: tc.result, opStatus: tc.status, events: tc.events, followErr: tc.followE}
			s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
			tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
			if err != nil {
				t.Fatal(err)
			}
			result := findTool(t, tools, "wiki_ls").Exec(context.Background(), json.RawMessage(`{}`))
			if !result.IsError {
				t.Fatalf("expected failure, got %q", resultText(result))
			}
			if len(remote.ops) != 1 {
				t.Fatalf("operation must be attempted exactly once: %d", len(remote.ops))
			}
		})
	}
}

func TestLocalFirstNativeToolRequestUsesSignedDispatcherOnce(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	notePath := filepath.Join(workspace, "note.txt")
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: envai.LocalOperationResult{TurnID: "turn-1"}, opStatus: 202}
	args, _ := json.Marshal(map[string]string{"path": notePath})
	remote.verifyReq = envai.ToolRequest{CallID: "call-1", ToolName: "read", Kind: "client", Args: args}
	remote.events = []envai.Event{
		{ChatID: "chat-1", TurnID: "other-turn", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "chat-1", TurnID: "turn-1", Sequence: 2, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "other-chat", TurnID: "turn-1", Sequence: 3, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "chat-1", TurnID: "turn-1", Sequence: 4, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"done after file"}`)},
		{ChatID: "chat-1", TurnID: "turn-1", Sequence: 5, Type: "turn.completed"},
	}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	result := findTool(t, tools, "wiki_read").Exec(context.Background(), json.RawMessage(`{"page":"home"}`))
	if result.IsError || resultText(result) != "done after file" {
		t.Fatalf("result %+v", result)
	}
	if remote.verifyCalls != 1 {
		t.Fatalf("only the admitted chat/turn may dispatch: verify=%d", remote.verifyCalls)
	}
	if len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], "workspace note body") {
		t.Fatalf("dispatcher output %+v", remote.submissions)
	}
	if len(remote.opProofs) != 1 || len(remote.submissionProofs) != 1 || remote.opProofs[0] == "" || remote.submissionProofs[0] != remote.opProofs[0] {
		t.Fatalf("tool output proof must exactly match the local operation proof: ops=%v submissions=%v", remote.opProofs, remote.submissionProofs)
	}
	if strings.Contains(remote.submissions[0], remote.opProofs[0]) || strings.Contains(resultText(result), remote.opProofs[0]) {
		t.Fatal("turn proof leaked into tool output or operation result")
	}
}

func TestLocalFirstSandboxConfinement(t *testing.T) {
	workspace, outside := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	read := findTool(t, tools, "read")
	result := read.Exec(context.Background(), json.RawMessage(`{"path":"note.txt"}`))
	if result.IsError || !strings.Contains(resultText(result), "workspace note body") {
		t.Fatalf("confined read: %+v", result)
	}
	escapes := []string{
		`{"path":"../` + filepath.Base(outside) + `/secret.txt"}`,
		`{"path":"` + filepath.Join(outside, "secret.txt") + `"}`,
		`{"path":"../../etc/passwd"}`,
	}
	for _, args := range escapes {
		result := read.Exec(context.Background(), json.RawMessage(args))
		if !result.IsError || strings.Contains(resultText(result), "OUTSIDE-SECRET-BODY") {
			t.Errorf("escape %s: %+v", args, result)
		}
	}
	link := filepath.Join(workspace, "escape-link")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), link); err == nil {
		result := read.Exec(context.Background(), json.RawMessage(`{"path":"escape-link"}`))
		if !result.IsError || strings.Contains(resultText(result), "OUTSIDE-SECRET-BODY") {
			t.Fatalf("symlink escape: %+v", result)
		}
	}
	write := findTool(t, tools, "write")
	result = write.Exec(context.Background(), json.RawMessage(`{"path":"created.txt","content":"made inside","expected_sha256":""}`))
	assertLocalFirstConfinedWrite(t, result, filepath.Join(workspace, "created.txt"), "made inside")
	result = write.Exec(context.Background(), json.RawMessage(`{"path":"../outside-write.txt","content":"escape","expected_sha256":""}`))
	if !result.IsError {
		t.Fatal("write escape must be rejected")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(workspace), "outside-write.txt")); !os.IsNotExist(err) {
		t.Fatalf("write escaped the workspace: %v", err)
	}
	list := findTool(t, tools, "list")
	result = list.Exec(context.Background(), json.RawMessage(`{"path":"."}`))
	if result.IsError || !strings.Contains(resultText(result), "note.txt") {
		t.Fatalf("confined list: %q", resultText(result))
	}
	grepTool := findTool(t, tools, "grep")
	result = grepTool.Exec(context.Background(), json.RawMessage(`{"path":".","pattern":"workspace note"}`))
	if result.IsError || !strings.Contains(resultText(result), "note.txt") {
		t.Fatalf("confined grep: %q", resultText(result))
	}
}

func TestLocalFirstSandboxRejectsProcessAndBadArgs(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	s := localFirstToolServer(t, workspace, &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}, &localFirstFakeLivePlan{})
	handle, err := localworkspace.Open(workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	direct := s.execLocalFirstSandbox(context.Background(), handle, "bash", json.RawMessage(`{"command":"id"}`))
	if !direct.IsError {
		t.Fatal("bash must never execute through local-first tools")
	}
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	result := findTool(t, tools, "read").Exec(context.Background(), json.RawMessage(`{"path":"note.txt","command":"id"}`))
	if !result.IsError {
		t.Fatal("command-bearing arguments must be rejected")
	}
	result = findTool(t, tools, "read").Exec(context.Background(), json.RawMessage(`{"path":"note.txt","surprise":true}`))
	if !result.IsError {
		t.Fatal("unknown fields must be rejected")
	}
}

func TestLocalFirstGitToolsStayInWorkspace(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	workspace, _ := localFirstWorkspaceFixture(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", workspace}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("add", "note.txt")
	runGit("-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-qm", "base")
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("changed body\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := localFirstToolServer(t, workspace, &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}, &localFirstFakeLivePlan{})
	rootTools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	status := findTool(t, rootTools, "git_status").Exec(context.Background(), json.RawMessage(`{"path":"."}`))
	diff := findTool(t, tools, "git_diff").Exec(context.Background(), json.RawMessage(`{"path":".","file":"note.txt"}`))
	if runtime.GOOS != "linux" {
		for _, result := range []agent.Result{status, diff} {
			if !result.IsError || !strings.Contains(resultText(result), linuxSecureFileDescriptorError) || strings.Contains(resultText(result), "changed body") {
				t.Fatalf("unsupported Git operation: %q", resultText(result))
			}
		}
	} else {
		if status.IsError || !strings.Contains(resultText(status), "note.txt") {
			t.Fatalf("git_status: %q", resultText(status))
		}
		if diff.IsError || !strings.Contains(resultText(diff), "changed body") {
			t.Fatalf("git_diff: %q", resultText(diff))
		}
	}
	escape := findTool(t, tools, "git_diff").Exec(context.Background(), json.RawMessage(`{"path":".","file":"../secret.txt"}`))
	if !escape.IsError {
		t.Fatal("repository file escape must be rejected")
	}
}

func localFirstProjectRemote(workspace string) *localFirstFakeRemote {
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: envai.LocalOperationResult{Status: "accepted", TurnID: "turn-9"}, opStatus: 202}
	remote.events = []envai.Event{
		{ChatID: "chat-1", TurnID: "turn-9", Sequence: 2, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"review complete"}`)},
		{ChatID: "chat-1", TurnID: "turn-9", Sequence: 3, Type: "turn.completed"},
	}
	return remote
}

func localFirstExecDelegate(t *testing.T, s *Server, args string) agent.Result {
	t.Helper()
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	return findTool(t, tools, "delegate_task").Exec(context.Background(), json.RawMessage(args))
}

func TestLocalFirstDelegateProjectReviewerFollowsAdmittedTurn(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}}
	remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review note.txt changes","subagent_type":"reviewer"}`)
	if result.IsError || resultText(result) != "review complete" {
		t.Fatalf("result %+v", result)
	}
	if len(remote.ops) != 1 || remote.ops[0].ExpectedSource != "project" || remote.ops[0].ExpectedModel != "vendor/review-model" || remote.ops[0].Member != "" {
		t.Fatalf("ops %+v", remote.ops)
	}
	var forwarded map[string]any
	if err := json.Unmarshal(remote.ops[0].Arguments, &forwarded); err != nil {
		t.Fatal(err)
	}
	if len(forwarded) != 3 || forwarded["subagent_type"] != localFirstReviewerWireName {
		t.Fatalf("forwarded %+v", forwarded)
	}
	if strings.Contains(string(remote.ops[0].Arguments), localFirstParentSecret) {
		t.Fatal("parent history leaked into the project delegation")
	}
	if plan.calls != 0 || remote.followCalls != 1 || remote.startTurnCalls != 0 {
		t.Fatalf("project route must follow once without local child or extra start: plan=%d follow=%d start=%d", plan.calls, remote.followCalls, remote.startTurnCalls)
	}
	if remote.verifyCalls != 1 || len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], "workspace note body") {
		t.Fatalf("verify=%d submissions=%v", remote.verifyCalls, remote.submissions)
	}
	if len(remote.submissionCallIDs) != 1 || remote.submissionCallIDs[0] != "call-1" {
		t.Fatalf("submission binding %v", remote.submissionCallIDs)
	}
	if len(remote.opProofs) != 1 || len(remote.submissionProofs) != 1 || remote.opProofs[0] == "" || remote.submissionProofs[0] != remote.opProofs[0] {
		t.Fatalf("reviewer tool output proof must exactly match the local operation proof: ops=%v submissions=%v", remote.opProofs, remote.submissionProofs)
	}
	if strings.Contains(remote.submissions[0], remote.opProofs[0]) || strings.Contains(resultText(result), remote.opProofs[0]) || strings.Contains(string(remote.ops[0].Arguments), remote.opProofs[0]) {
		t.Fatal("turn proof leaked into reviewer output, result or forwarded arguments")
	}
}

func TestLocalFirstDelegateProjectRejectsClientAssignmentStatus(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: envai.LocalOperationResult{Status: "client_assignment", Agent: localFirstReviewerWireName, Model: "vendor/review-model"}, opStatus: 200}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
	if !result.IsError || plan.calls != 0 || remote.followCalls != 0 {
		t.Fatalf("opposite status must not run child or follow: %q plan=%d follow=%d", resultText(result), plan.calls, remote.followCalls)
	}
}

func TestLocalFirstReviewerSignedToolPolicy(t *testing.T) {
	cases := []struct {
		name     string
		toolName string
		args     string
		wantText string
	}{
		{"bash never runs", "bash", `{"command":"touch SHOULD_NOT_EXIST"}`, "not approved"},
		{"write is not a reviewer tool", "write", `{"path":"created.txt","content":"escape","expected_sha256":""}`, "not approved"},
		{"edit is not a reviewer tool", "edit", `{"path":"note.txt","old_text":"workspace","new_text":"changed","expected_sha256":""}`, "not approved"},
		{"unknown manager tool", "manager.teams_delegate", `{}`, "not approved"},
		{"extension tool", "extension:evil", `{"path":"note.txt"}`, "not approved"},
		{"read with command field", "read", `{"path":"note.txt","command":"id"}`, "invalid tool arguments"},
		{"grep trailing garbage", "grep", `{"path":".","pattern":"note"} {}`, "invalid tool arguments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workspace, outside := localFirstWorkspaceFixture(t)
			remote := localFirstProjectRemote(workspace)
			remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: tc.toolName, Kind: "client", Args: json.RawMessage(tc.args)}}
			remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
			s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
			result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
			if result.IsError || resultText(result) != "review complete" {
				t.Fatalf("turn should continue with an error output: %+v", result)
			}
			if len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], tc.wantText) {
				t.Fatalf("submissions %v want %q", remote.submissions, tc.wantText)
			}
			if strings.Contains(remote.submissions[0], "OUTSIDE-SECRET-BODY") || strings.Contains(remote.submissions[0], "workspace note body") {
				t.Fatalf("rejected tool leaked a file body: %v", remote.submissions)
			}
			if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(workspace, "created.txt")); !os.IsNotExist(err) {
				t.Fatalf("rejected write created a file: %v", err)
			}
		})
	}
}

func TestLocalFirstReviewerSignedToolRejectsPathsOutsideWorkspace(t *testing.T) {
	workspace, outside := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	args, _ := json.Marshal(map[string]string{"path": filepath.Join(outside, "secret.txt")})
	remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: "read", Kind: "client", Args: args}}
	remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
	if result.IsError || len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], "outside the local workspace") || strings.Contains(remote.submissions[0], "OUTSIDE-SECRET-BODY") {
		t.Fatalf("result %+v submissions %v", result, remote.submissions)
	}
}

func TestLocalFirstReviewerDuplicateCallRejectedWithoutReexecution(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	request := envai.ToolRequest{CallID: "call-1", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	remote.verifyQueue = []envai.ToolRequest{request, request}
	remote.events = []envai.Event{
		{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "chat-1", TurnID: "turn-9", Sequence: 2, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"review complete"}`)},
		{ChatID: "chat-1", TurnID: "turn-9", Sequence: 3, Type: "turn.completed"},
	}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
	if !result.IsError {
		t.Fatalf("duplicate call must reject the bound operation: %+v", result)
	}
	if len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], "workspace note body") {
		t.Fatalf("replay must execute once and submit nothing for the duplicate: %v", remote.submissions)
	}
}

func TestLocalFirstBoundOperationRechecksStricterPolicy(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	manifest := s.cfg.ManagedTeams["local-team"]
	manifest.Agents[2].Tools = []string{"git_diff"}
	s.cfg.ManagedTeams["local-team"] = manifest
	resolved, err := resolveLocalFirstWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	remote.verifyReq = envai.ToolRequest{CallID: "call-1", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}
	operation := newLocalFirstBoundToolOperation(s, "chat-1", "turn-9", resolved, []string{"read", "git_diff"}, "reviewer")
	proof, err := newLiveBoundProof()
	if err != nil {
		t.Fatal(err)
	}
	if !operation.bindTurnProof(proof) {
		t.Fatal("direct bound operation must accept its turn proof")
	}
	event := envai.Event{ChatID: "chat-1", TurnID: "turn-9", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	if err := operation.handle(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], "not approved") || strings.Contains(remote.submissions[0], "workspace note body") {
		t.Fatalf("stricter current policy must refuse the pinned tool: %v", remote.submissions)
	}
}

func TestLocalFirstBoundOperationProofBindingRevocationAndForeignTurn(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	resolved, err := resolveLocalFirstWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	operation := newLocalFirstBoundToolOperation(s, "chat-1", "turn-9", resolved, []string{"read", "git_diff"}, "reviewer")
	sameTurn := envai.Event{ChatID: "chat-1", TurnID: "turn-9", Type: "agent.tool.request", Data: json.RawMessage(`{}`)}
	remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}}
	if err := operation.handle(context.Background(), sameTurn); err == nil {
		t.Fatal("unbound operation must not execute a signed tool request")
	}
	if remote.verifyCalls != 0 || len(remote.submissions) != 0 {
		t.Fatalf("unbound operation verified or submitted: verify=%d submissions=%v", remote.verifyCalls, remote.submissions)
	}
	proof, err := newLiveBoundProof()
	if err != nil {
		t.Fatal(err)
	}
	if !operation.bindTurnProof(proof) {
		t.Fatal("first turn proof bind must succeed")
	}
	otherProof, err := newLiveBoundProof()
	if err != nil {
		t.Fatal(err)
	}
	if operation.bindTurnProof(otherProof) || operation.bindTurnProof("") {
		t.Fatal("bound operation must not accept a second or empty proof")
	}
	if err := operation.handle(context.Background(), sameTurn); err != nil {
		t.Fatal(err)
	}
	if len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], "workspace note body") {
		t.Fatalf("bound same-turn submission = %v", remote.submissions)
	}
	if len(remote.submissionProofs) != 1 || remote.submissionProofs[0] != proof {
		t.Fatalf("submission proof must exactly match the bound proof: %v", remote.submissionProofs)
	}
	if strings.Contains(remote.submissions[0], proof) {
		t.Fatal("turn proof leaked into the signed tool output")
	}
	remote.verifyQueue = append(remote.verifyQueue, envai.ToolRequest{CallID: "call-foreign", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
	for _, event := range []envai.Event{
		{ChatID: "chat-1", TurnID: "foreign-turn", Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "other-chat", TurnID: "turn-9", Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
	} {
		if err := operation.handle(context.Background(), event); err == nil {
			t.Fatalf("foreign event %+v must be rejected", event)
		}
	}
	if remote.verifyCalls != 1 || len(remote.submissions) != 1 {
		t.Fatalf("foreign turn must not verify or execute: verify=%d submissions=%v", remote.verifyCalls, remote.submissions)
	}
	operation.revokeTurnProof()
	var nilOperation *localFirstBoundToolOperation
	nilOperation.revokeTurnProof()
	if err := operation.handle(context.Background(), sameTurn); err == nil {
		t.Fatal("revoked operation must not execute again")
	}
	if err := operation.submit(context.Background(), "call-replay", "replay", false); err == nil {
		t.Fatal("revoked operation must not submit without its proof")
	}
	if operation.bindTurnProof(otherProof) {
		t.Fatal("revoked operation must not accept a replacement proof")
	}
	if remote.verifyCalls != 1 || len(remote.submissions) != 1 || len(remote.submissionProofs) != 1 {
		t.Fatalf("revocation must stop replay without fallback submission: verify=%d submissions=%v proofs=%v", remote.verifyCalls, remote.submissions, remote.submissionProofs)
	}
}

func TestLocalFirstDelegateProjectProofRejectsForeignTextAndTool(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}}
	remote.events = append([]envai.Event{
		{ChatID: "chat-1", TurnID: "foreign-turn", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "chat-1", TurnID: "foreign-turn", Sequence: 2, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"FOREIGN-SENTINEL-INJECTION"}`)},
		{ChatID: "other-chat", TurnID: "turn-9", Sequence: 3, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
		{ChatID: "chat-1", TurnID: "turn-9", Sequence: 4, Type: "agent.tool.request", Data: json.RawMessage(`{}`)},
	}, remote.events...)
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review note.txt changes","subagent_type":"reviewer"}`)
	if result.IsError || resultText(result) != "review complete" {
		t.Fatalf("result %+v", result)
	}
	if strings.Contains(resultText(result), "FOREIGN-SENTINEL-INJECTION") {
		t.Fatal("foreign turn text entered the delegated project result")
	}
	if plan.calls != 0 || remote.verifyCalls != 1 || len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], "workspace note body") {
		t.Fatalf("only the admitted turn may dispatch: plan=%d verify=%d submissions=%v", plan.calls, remote.verifyCalls, remote.submissions)
	}
	if len(remote.opProofs) != 1 || len(remote.submissionProofs) != 1 || remote.opProofs[0] == "" || remote.submissionProofs[0] != remote.opProofs[0] {
		t.Fatalf("reviewer proof must exactly match the initial operation proof: ops=%v submissions=%v", remote.opProofs, remote.submissionProofs)
	}
	if strings.Contains(resultText(result), remote.opProofs[0]) || strings.Contains(remote.submissions[0], remote.opProofs[0]) || strings.Contains(string(remote.ops[0].Arguments), remote.opProofs[0]) {
		t.Fatal("turn proof leaked into result, submission or forwarded arguments")
	}
}

func TestLocalFirstDelegateLocalRouteProofNeverReachesModelOrJournal(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(), opResult: localFirstClientAssignment(), opStatus: 200}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	session := newChatSession(t, s)
	started, err := s.cfg.Store.StartSessionTurnWithModelAndSource(session.ID, "req-1", "delegate please", "", "project")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := s.localFirstTools(context.Background(), started, "")
	if err != nil {
		t.Fatal(err)
	}
	result := findTool(t, tools, "delegate_task").Exec(context.Background(), json.RawMessage(`{"description":"Read note","prompt":"Read note.txt and summarize it","subagent_type":"coder"}`))
	if result.IsError || resultText(result) != "child finished" {
		t.Fatalf("result %+v", result)
	}
	if len(remote.opProofs) != 1 || len(remote.opProofs[0]) != 64 {
		t.Fatalf("local operation proofs = %v", remote.opProofs)
	}
	proof := remote.opProofs[0]
	if plan.calls != 1 {
		t.Fatalf("local child plan calls = %d", plan.calls)
	}
	modelFacing := strings.Join(append(append(append([]string{}, plan.systems...), plan.userTexts...), plan.models...), "\n") + strings.Join(plan.toolResults, "\n")
	if strings.Contains(modelFacing, proof) || strings.Contains(resultText(result), proof) {
		t.Fatal("turn proof reached the local model or its result")
	}
	if len(remote.submissions) != 0 || len(remote.submissionProofs) != 0 {
		t.Fatalf("local child result must not be submitted with a proof: %v", remote.submissions)
	}
	saved, err := s.cfg.Store.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), proof) {
		t.Fatal("turn proof leaked into the persisted session")
	}
	if len(saved.LocalChildResults) != 1 || saved.LocalChildResults[0].Text != "child finished" {
		t.Fatalf("retained local child results = %+v", saved.LocalChildResults)
	}
}

func TestLocalFirstDelegateLocalRouteRetainsChildResult(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: localFirstClientAssignment(), opStatus: 200}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	session := newChatSession(t, s)
	started, err := s.cfg.Store.StartSessionTurnWithModelAndSource(session.ID, "req-1", "delegate please", "", "project")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := s.localFirstTools(context.Background(), started, "")
	if err != nil {
		t.Fatal(err)
	}
	result := findTool(t, tools, "delegate_task").Exec(context.Background(), json.RawMessage(`{"description":"Read note","prompt":"Read note.txt and summarize it","subagent_type":"coder"}`))
	if result.IsError || resultText(result) != "child finished" {
		t.Fatalf("result %+v", result)
	}
	saved, err := s.cfg.Store.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.LocalChildResults) != 1 {
		t.Fatalf("local child results = %+v", saved.LocalChildResults)
	}
	retained := saved.LocalChildResults[0]
	if retained.RequestID != "req-1" || retained.Member != "coder" || retained.Agent != localFirstCoderWireName || retained.Model != "local/coder-model" || retained.Text != "child finished" {
		t.Fatalf("retained = %+v", retained)
	}
	for _, message := range saved.Messages {
		if strings.Contains(message.Content, "child finished") {
			t.Fatalf("child result must stay out of the conversation: %+v", message)
		}
	}
	if len(remote.submissions) != 0 {
		t.Fatalf("child result must never be submitted to Teams: %v", remote.submissions)
	}
}

func TestLocalFirstReviewerToolBudgetFailsClosed(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	textDone := remote.events[0]
	completed := remote.events[1]
	remote.events = nil
	for i := 0; i <= localFirstMaxReviewerToolCalls; i++ {
		remote.verifyQueue = append(remote.verifyQueue, envai.ToolRequest{CallID: fmt.Sprintf("call-%d", i), ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)})
		remote.events = append(remote.events, envai.Event{ChatID: "chat-1", TurnID: "turn-9", Sequence: int64(i + 1), Type: "agent.tool.request", Data: json.RawMessage(`{}`)})
	}
	remote.events = append(remote.events, textDone, completed)
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
	if result.IsError || len(remote.submissions) != localFirstMaxReviewerToolCalls+1 {
		t.Fatalf("result %+v submissions=%d", result, len(remote.submissions))
	}
	if !strings.Contains(remote.submissions[localFirstMaxReviewerToolCalls], "budget") {
		t.Fatalf("over-budget call must be refused: %q", remote.submissions[localFirstMaxReviewerToolCalls])
	}
}

func TestScanLocalFirstGitConfig(t *testing.T) {
	cases := []struct {
		name string
		data string
		bad  bool
	}{
		{"clean", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n", false},
		{"comments only", "; comment\n# another\n\n", false},
		{"pager section", "[pager]\n\tdiff = evil\n", true},
		{"core pager", "[core]\n\tpager = evil\n", true},
		{"include", "[include]\n\tpath = ../evil.config\n", true},
		{"includeif", "[includeIf \"gitdir:x\"]\n\tpath = ../evil.config\n", true},
		{"filter", "[filter \"evil\"]\n\tclean = evil\n", true},
		{"diff external", "[diff]\n\texternal = evil\n", true},
		{"diff command", "[diff \"evil\"]\n\ttextconv = evil\n", true},
		{"difftool", "[difftool \"evil\"]\n\tcmd = evil\n", true},
		{"fsmonitor", "[core]\n\tfsmonitor = evil\n", true},
		{"hookspath", "[core]\n\thooksPath = ../hooks\n", true},
		{"worktree config", "[extensions]\n\tworktreeConfig = true\n", true},
		{"malformed", "[core\n\tbare = false\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := scanLocalFirstGitConfig([]byte(tc.data))
			if tc.bad && err == nil {
				t.Fatal("expected rejection")
			}
			if !tc.bad && err != nil {
				t.Fatalf("expected acceptance: %v", err)
			}
		})
	}
}

func TestLocalFirstReviewerGitDiffWithoutRepositoryIsRefused(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: "git_diff", Kind: "client", Args: json.RawMessage(`{"path":"."}`)}}
	remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
	expected := "not approved"
	if runtime.GOOS != "linux" {
		expected = `"code":"unsupported_platform"`
	}
	if result.IsError || len(remote.submissions) != 1 || !strings.Contains(remote.submissions[0], expected) {
		t.Fatalf("result %+v submissions %v", result, remote.submissions)
	}
}

func TestLocalFirstReviewerInvalidSignatureFailsClosed(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	remote.verifyErr = errors.New("invalid signature sentinel")
	remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
	if !result.IsError || len(remote.submissions) != 0 || remote.followCalls != 1 {
		t.Fatalf("invalid signature must fail closed: %q submissions=%v follow=%d", resultText(result), remote.submissions, remote.followCalls)
	}
	if strings.Contains(resultText(result), "signature sentinel") {
		t.Fatal("verification error leaked into the result")
	}
}

func TestLocalFirstReviewerDisconnectHasNoFallback(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := localFirstProjectRemote(workspace)
	remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: "read", Kind: "client", Args: json.RawMessage(`{"path":"note.txt"}`)}}
	remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
	remote.followErr = errors.New("stream gone")
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
	if !result.IsError || plan.calls != 0 || remote.followCalls != 1 || remote.startTurnCalls != 0 {
		t.Fatalf("disconnect must not retry or fall back: %q plan=%d follow=%d start=%d", resultText(result), plan.calls, remote.followCalls, remote.startTurnCalls)
	}
}

func TestLocalFirstChildNativeOperationsCarryMember(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(),
		opResult: envai.LocalOperationResult{Status: "accepted", TurnID: "turn-1"}, opStatus: 202}
	remote.events = []envai.Event{
		{ChatID: "chat-1", TurnID: "turn-1", Sequence: 1, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"wiki page body"}`)},
		{ChatID: "chat-1", TurnID: "turn-1", Sequence: 2, Type: "turn.completed"},
	}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	result := findTool(t, tools, "wiki_read").Exec(context.Background(), json.RawMessage(`{"page":"home"}`))
	if result.IsError || resultText(result) != "wiki page body" {
		t.Fatalf("child wiki_read %+v", result)
	}
	if len(remote.ops) != 1 || remote.ops[0].Member != localFirstCoderWireName || remote.ops[0].ExpectedSource != "" {
		t.Fatalf("child op %+v", remote.ops)
	}
	result = findTool(t, tools, "exa_search").Exec(context.Background(), json.RawMessage(`{"query":"q","numResults":3}`))
	if !result.IsError || len(remote.ops) != 1 {
		t.Fatalf("child exa must be query only: %q ops=%d", resultText(result), len(remote.ops))
	}
	result = findTool(t, tools, "read").Exec(context.Background(), json.RawMessage(`{"path":"note.txt"}`))
	if result.IsError || len(remote.ops) != 1 {
		t.Fatalf("local file reads must stay local: %q ops=%d", resultText(result), len(remote.ops))
	}
}

func TestLocalFirstReviewerGitDiffRejectsMaliciousRepoConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	for _, tc := range []struct {
		name      string
		malicious bool
	}{
		{"clean config diffs", false},
		{"diff driver config refused", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, _ := localFirstWorkspaceFixture(t)
			marker := filepath.Join(t.TempDir(), "marker")
			runGit := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", workspace}, args...)...)
				cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}
			runGit("init", "-q")
			runGit("add", "note.txt")
			runGit("-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-qm", "base")
			if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("changed body\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.malicious {
				configPath := filepath.Join(workspace, ".git", "config")
				data, err := os.ReadFile(configPath)
				if err != nil {
					t.Fatal(err)
				}
				data = append(data, []byte("[diff \"evil\"]\n\tcommand = touch "+marker+"\n")...)
				if err := os.WriteFile(configPath, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			remote := localFirstProjectRemote(workspace)
			remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: "git_diff", Kind: "client", Args: json.RawMessage(`{"path":".","file":"note.txt"}`)}}
			remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
			s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
			result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
			if result.IsError || len(remote.submissions) != 1 {
				t.Fatalf("result %+v submissions %v", result, remote.submissions)
			}
			if runtime.GOOS != "linux" {
				if !strings.Contains(remote.submissions[0], `"code":"unsupported_platform"`) || strings.Contains(remote.submissions[0], "changed body") {
					t.Fatalf("unsupported Git diff did not fail closed: %v", remote.submissions)
				}
			} else if tc.malicious {
				if !strings.Contains(remote.submissions[0], "not approved") {
					t.Fatalf("malicious config must refuse the diff: %v", remote.submissions)
				}
			} else if !strings.Contains(remote.submissions[0], "changed body") {
				t.Fatalf("clean repo diff missing: %v", remote.submissions)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("diff driver executed despite refusal: %v", err)
			}
		})
	}
}

func TestLocalFirstSandboxProtectedPathsAndSymlinks(t *testing.T) {
	workspace, outside := localFirstWorkspaceFixture(t)
	if err := os.WriteFile(filepath.Join(workspace, ".env"), []byte("MANAGER_SECRET_ENV_BODY"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "sub", "good.txt"), []byte("sub good body"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "linkdir")); err != nil {
		t.Fatal(err)
	}
	s := localFirstToolServer(t, workspace, &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}, &localFirstFakeLivePlan{})
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tool, args string }{
		{"read", `{"path":".env"}`},
		{"read", `{"path":"sub/.env"}`},
		{"read", `{"path":"linkdir/secret.txt"}`},
		{"write", `{"path":".env","content":"pwned","expected_sha256":""}`},
		{"write", `{"path":"linkdir/pwned.txt","content":"pwned","expected_sha256":""}`},
		{"list", `{"path":".env"}`},
		{"grep", `{"path":".env","pattern":"MANAGER_SECRET"}`},
	} {
		result := findTool(t, tools, tc.tool).Exec(context.Background(), json.RawMessage(tc.args))
		if !result.IsError || strings.Contains(resultText(result), "MANAGER_SECRET_ENV_BODY") || strings.Contains(resultText(result), "OUTSIDE-SECRET-BODY") {
			t.Errorf("%s %s: %+v", tc.tool, tc.args, result)
		}
	}
	if body, err := os.ReadFile(filepath.Join(workspace, ".env")); err != nil || string(body) != "MANAGER_SECRET_ENV_BODY" {
		t.Fatalf("protected write changed .env: %q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink write escaped: %v", err)
	}
	listResult := findTool(t, tools, "list").Exec(context.Background(), json.RawMessage(`{"path":"."}`))
	if listResult.IsError || !strings.Contains(resultText(listResult), "note.txt") || strings.Contains(resultText(listResult), `".env"`) || strings.Contains(resultText(listResult), "MANAGER_SECRET_ENV_BODY") {
		t.Fatalf("list must omit protected entries: %q", resultText(listResult))
	}
	grepResult := findTool(t, tools, "grep").Exec(context.Background(), json.RawMessage(`{"path":".","pattern":"MANAGER_SECRET"}`))
	if grepResult.IsError || strings.Contains(resultText(grepResult), "MANAGER_SECRET_ENV_BODY") {
		t.Fatalf("grep must skip protected files: %q", resultText(grepResult))
	}
	good := findTool(t, tools, "read").Exec(context.Background(), json.RawMessage(`{"path":"sub/good.txt"}`))
	if good.IsError || !strings.Contains(resultText(good), "sub good body") {
		t.Fatalf("allowed nested read: %+v", good)
	}
}

func TestLocalFirstWorkspaceUnderUserConfigRejectedAtSelection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	workspace := filepath.Join(home, ".config", "project")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	s := localFirstToolServer(t, workspace, &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}, &localFirstFakeLivePlan{})
	if _, err := s.localFirstTools(context.Background(), localFirstSession(), "coder"); err == nil {
		t.Fatal("workspace under user config must be rejected")
	}
	if _, err := s.localFirstTools(context.Background(), localFirstSession(), ""); err == nil {
		t.Fatal("root selection under user config must be rejected")
	}
}

func TestLocalFirstConfineAndGitWrappers(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	workspace, _ := localFirstWorkspaceFixture(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", workspace}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if confined, err := confineLocalFirstPath(workspace, "note.txt"); err != nil || !strings.HasSuffix(confined, "note.txt") {
		t.Fatalf("confined benign path %q %v", confined, err)
	}
	if _, err := confineLocalFirstPath(workspace, ".env"); err == nil {
		t.Fatal("confined protected path must fail")
	}
	if _, err := confineLocalFirstPath(workspace, "../outside.txt"); err == nil {
		t.Fatal("confined outside path must fail")
	}
	if err := validateLocalFirstRepoFile("note.txt"); err != nil {
		t.Fatalf("valid repo file: %v", err)
	}
	if err := validateLocalFirstRepoFile("../outside.txt"); err == nil {
		t.Fatal("invalid repo file must fail")
	}
	runGit("init", "-q")
	gitDir, err := localFirstWorkspaceGitDir(workspace, workspace)
	configErr := localFirstGitConfigSafe(workspace, workspace)
	if runtime.GOOS != "linux" {
		if gitDir != "" || err == nil || !strings.Contains(err.Error(), linuxSecureFileDescriptorError) || configErr == nil || !strings.Contains(configErr.Error(), linuxSecureFileDescriptorError) {
			t.Fatalf("unsupported Git access: dir=%q err=%v config=%v", gitDir, err, configErr)
		}
	} else {
		if err != nil || !strings.HasSuffix(gitDir, ".git") {
			t.Fatalf("git dir %q %v", gitDir, err)
		}
		if configErr != nil {
			t.Fatalf("benign git config safe: %v", configErr)
		}
	}
	configPath := filepath.Join(workspace, ".git", "config")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, []byte("[filter \"evil\"]\n\tclean = evil\n")...)
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := localFirstGitConfigSafe(workspace, workspace); err == nil {
		t.Fatal("malicious git config must fail validation")
	}
}

func TestLocalFirstReviewerProtectedAndScopedGitResults(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	runReviewer := func(t *testing.T, toolName string, args string) []string {
		t.Helper()
		workspace, _ := localFirstWorkspaceFixture(t)
		runGit := func(gitArgs ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", workspace}, gitArgs...)...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", gitArgs, err, out)
			}
		}
		if err := os.WriteFile(filepath.Join(workspace, ".env"), []byte("REVIEWER_SECRET_ENV_V1"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit("init", "-q")
		runGit("add", "-A")
		runGit("-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-qm", "base")
		if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("reviewer changed marker\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspace, ".env"), []byte("REVIEWER_SECRET_ENV_V2"), 0600); err != nil {
			t.Fatal(err)
		}
		remote := localFirstProjectRemote(workspace)
		remote.verifyQueue = []envai.ToolRequest{{CallID: "call-1", ToolName: toolName, Kind: "client", Args: json.RawMessage(args)}}
		remote.events = append([]envai.Event{{ChatID: "chat-1", TurnID: "turn-9", Sequence: 1, Type: "agent.tool.request", Data: json.RawMessage(`{}`)}}, remote.events...)
		s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
		result := localFirstExecDelegate(t, s, `{"description":"Review diff","prompt":"Review it","subagent_type":"reviewer"}`)
		if result.IsError {
			t.Fatalf("reviewer turn should complete with a tool submission: %+v", result)
		}
		if len(remote.submissions) != 1 {
			t.Fatalf("submissions %v", remote.submissions)
		}
		return remote.submissions
	}
	t.Run("protected read denied", func(t *testing.T) {
		submissions := runReviewer(t, "read", `{"path":".env"}`)
		if strings.Contains(submissions[0], "REVIEWER_SECRET_ENV") || !strings.Contains(submissions[0], "protected") {
			t.Fatalf("submission %v", submissions)
		}
	})
	t.Run("protected diff denied", func(t *testing.T) {
		submissions := runReviewer(t, "git_diff", `{"path":".","file":".env"}`)
		if strings.Contains(submissions[0], "REVIEWER_SECRET_ENV") || !strings.Contains(submissions[0], "not approved") {
			t.Fatalf("submission %v", submissions)
		}
	})
	t.Run("unfiltered diff scoped", func(t *testing.T) {
		submissions := runReviewer(t, "git_diff", `{"path":"."}`)
		expected := "reviewer changed marker"
		if runtime.GOOS != "linux" {
			expected = `"code":"unsupported_platform"`
			if strings.Contains(submissions[0], "reviewer changed marker") {
				t.Fatalf("unsupported Git diff disclosed file contents: %v", submissions)
			}
		}
		if !strings.Contains(submissions[0], expected) || strings.Contains(submissions[0], "REVIEWER_SECRET_ENV") || strings.Contains(submissions[0], ".env") {
			t.Fatalf("submission %v", submissions)
		}
	})
}
