package manager

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/localtask"
	"github.com/digitalygo/smidja/internal/localworkspace"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type localTaskFakeRunner struct {
	available bool
	output    string
	calls     int
	lastName  string
}

func (f *localTaskFakeRunner) Available(context.Context) bool { return f.available }
func (f *localTaskFakeRunner) Label() string                  { return "fake-label" }
func (f *localTaskFakeRunner) Run(_ context.Context, invocation localtask.Invocation) (localtask.RawResult, error) {
	f.calls++
	f.lastName = invocation.CommandName
	return localtask.RawResult{Output: []byte(f.output), ExitCode: 0}, nil
}

type localTaskFakeApprover struct {
	approve  bool
	requests []localtask.ApprovalRequest
}

func (f *localTaskFakeApprover) Approve(_ context.Context, request localtask.ApprovalRequest) (bool, error) {
	f.requests = append(f.requests, request)
	return f.approve, nil
}

func localTaskManifest() privateconfig.Team {
	return privateconfig.Team{Name: "Local", Agents: []privateconfig.Agent{
		{Name: "smidr", Instructions: "Root locally.", Model: "gpt-5.5", ModelSource: "chatgpt_plan", Tools: []string{"read", "bash"}},
		{Name: "coder", Instructions: "Code locally.", Model: "local/coder-model", ModelSource: "chatgpt_plan", Tools: []string{"read", "write", "edit", "bash"}},
		{Name: "reviewer", Instructions: "Review remotely.", Model: "vendor/review-model", ModelSource: "project", Tools: []string{"read", "git_diff", "bash"}},
	}}
}

func localTaskAgents() map[string]envai.AgentDefinition {
	return map[string]envai.AgentDefinition{
		"agent-0": {ID: "agent-0", AgentInput: envai.AgentInput{Name: "wrapped-root", Mode: "primary", Config: map[string]any{envai.PlanModelConfigKey: "gpt-5.5"}}},
		"agent-1": {ID: "agent-1", AgentInput: envai.AgentInput{Name: "wrapped-coder", Mode: "subagent", Config: map[string]any{envai.PlanModelConfigKey: "local/coder-model"}}},
		"agent-3": {ID: "agent-3", AgentInput: envai.AgentInput{Name: "wrapped-reviewer", Model: "vendor/review-model", Mode: "subagent"}},
	}
}

func localTaskTeams() envai.TeamDetail {
	return envai.TeamDetail{
		ID:             "ceo-team",
		Name:           "Ceo",
		OrchestratorID: "agent-0",
		Members: []envai.TeamMemberDetail{
			{AgentDefinitionID: "agent-1", Name: "wrapped-coder", Role: "coder", Position: 1},
			{AgentDefinitionID: "agent-3", Name: "wrapped-reviewer", Role: "reviewer", Position: 2},
		},
	}
}

func localTaskService(t *testing.T, runner *localTaskFakeRunner, approver *localTaskFakeApprover) *localtask.Service {
	t.Helper()
	if runner == nil {
		runner = &localTaskFakeRunner{available: true, output: "task-output"}
	}
	if approver == nil {
		approver = &localTaskFakeApprover{approve: true}
	}
	service, err := localtask.New(localtask.Config{
		Commands: map[string]localtask.Command{
			"go-test": {Argv: []string{"go", "test", "./..."}},
			"hello":   {Script: "printf hello"},
		},
		Runner:   runner,
		Approver: approver,
		TempDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func localTaskServer(t *testing.T, workspace string, service *localtask.Service, manifest *privateconfig.Team) *Server {
	t.Helper()
	remote := &localFirstFakeRemote{team: localTaskTeams(), agents: localTaskAgents()}
	return testServer(t, func(c *Config) {
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = "local-team"
		team := localTaskManifest()
		if manifest != nil {
			team = *manifest
		}
		c.ManagedTeams = map[string]privateconfig.Team{"local-team": team}
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
		c.Remote = remote
		c.LocalTasks = service
	})
}

func localTaskWorkspacePath(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("manager note"), 0o644); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func findLocalTaskTool(t *testing.T, tools []agent.Tool, name string) agent.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name() == name {
			return tool
		}
	}
	t.Fatalf("tool %s not found in %v", name, toolNames(tools))
	return nil
}

func hasLocalTaskTool(tools []agent.Tool, name string) bool {
	for _, tool := range tools {
		if tool.Name() == name {
			return true
		}
	}
	return false
}

func execBash(t *testing.T, tool agent.Tool, args string) agent.Result {
	t.Helper()
	return tool.Exec(context.Background(), json.RawMessage(args))
}

func TestLocalTaskRootAndChildToolsRunAfterApproval(t *testing.T) {
	workspace := localTaskWorkspacePath(t)
	runner := &localTaskFakeRunner{available: true, output: "task-output"}
	approver := &localTaskFakeApprover{approve: true}
	server := localTaskServer(t, workspace, localTaskService(t, runner, approver), nil)
	ctx := context.Background()
	session := localFirstSession()

	rootTools, err := server.localFirstTools(ctx, session, "")
	if err != nil {
		t.Fatal(err)
	}
	rootTool := findLocalTaskTool(t, rootTools, "bash")
	schema := string(rootTool.Schema())
	if !strings.Contains(schema, `"go-test"`) || !strings.Contains(schema, `"hello"`) || !strings.Contains(schema, `"name"`) || strings.Contains(schema, `"command":`) {
		t.Fatalf("bash schema = %s", schema)
	}
	result := execBash(t, rootTool, `{"name":"go-test"}`)
	if result.IsError || !strings.Contains(resultText(result), "task-output") || !strings.Contains(resultText(result), `"ok":true`) {
		t.Fatalf("root result = %+v", result)
	}
	if len(approver.requests) != 1 || approver.requests[0].CommandName != "go-test" || approver.requests[0].Display != "go test ./..." {
		t.Fatalf("approvals = %+v", approver.requests)
	}

	childTools, err := server.localFirstTools(ctx, session, "coder")
	if err != nil {
		t.Fatal(err)
	}
	childTool := findLocalTaskTool(t, childTools, "bash")
	result = execBash(t, childTool, `{"name":"hello"}`)
	if result.IsError || runner.calls != 2 || runner.lastName != "hello" {
		t.Fatalf("child result = %+v runner=%+v", result, runner)
	}
}

func TestLocalTaskRootAndChildRejectStaleWorkspace(t *testing.T) {
	ctx := context.Background()
	workspace := localTaskWorkspacePath(t)
	approved, err := localworkspace.Open(workspace, true)
	if err != nil {
		t.Fatal(err)
	}
	defer approved.Close()
	runner := &localTaskFakeRunner{available: true}
	approver := &localTaskFakeApprover{approve: true}
	s := localTaskServer(t, workspace, localTaskService(t, runner, approver), nil)
	s.cfg.ApprovedLocalWorkspace = approved
	root, err := s.localFirstTools(ctx, localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeLocalFirstTools(root)
	child, err := s.localFirstTools(ctx, localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	defer closeLocalFirstTools(child)
	replaceLocalFirstWorkspace(t, workspace)
	for _, tools := range [][]agent.Tool{root, child} {
		result := execBash(t, findLocalTaskTool(t, tools, "bash"), `{"name":"hello"}`)
		if !result.IsError || !strings.Contains(resultText(result), "snapshot_failed") {
			t.Fatalf("named task accepted replacement: %s", resultText(result))
		}
	}
	if len(approver.requests) != 0 || runner.calls != 0 {
		t.Fatal("named task reached approval or execution with a replaced workspace")
	}
	if _, err := s.localFirstTools(ctx, localFirstSession(), ""); err == nil {
		t.Fatal("a new turn accepted a replacement for the configured workspace")
	}
}

func TestLocalTaskDeniedApprovalDoesNotRun(t *testing.T) {
	workspace := localTaskWorkspacePath(t)
	runner := &localTaskFakeRunner{available: true, output: "task-output"}
	server := localTaskServer(t, workspace, localTaskService(t, runner, &localTaskFakeApprover{approve: false}), nil)
	tools, err := server.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	tool := findLocalTaskTool(t, tools, "bash")
	result := execBash(t, tool, `{"name":"hello"}`)
	if !result.IsError || !strings.Contains(resultText(result), "approval_denied") || runner.calls != 0 {
		t.Fatalf("result = %+v calls=%d", result, runner.calls)
	}
}

func TestLocalTaskRejectsExtraArgsAndUnknownNames(t *testing.T) {
	workspace := localTaskWorkspacePath(t)
	runner := &localTaskFakeRunner{available: true, output: "task-output"}
	approver := &localTaskFakeApprover{approve: true}
	server := localTaskServer(t, workspace, localTaskService(t, runner, approver), nil)
	tools, err := server.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	tool := findLocalTaskTool(t, tools, "bash")
	for _, args := range []string{`{"name":"hello","command":"id"}`, `{"name":"hello","extra":1}`, `{}`, `{"name":""}`, `{"name":1}`, `{"Name":"hello"}`, `{"name":null}`, `{"name":"hello","name":"go-test"}`, `{"name":"hello"} {}`, `{"name":"` + strings.Repeat("a", 4096) + `"}`} {
		result := execBash(t, tool, args)
		if !result.IsError {
			t.Fatalf("args %s accepted: %+v", args, result)
		}
	}
	if runner.calls != 0 || len(approver.requests) != 0 {
		t.Fatalf("invalid args reached runner or approver: calls=%d approvals=%d", runner.calls, len(approver.requests))
	}
	result := execBash(t, tool, `{"name":"nope"}`)
	if !result.IsError || !strings.Contains(resultText(result), "unknown_command") || len(approver.requests) != 0 {
		t.Fatalf("unknown result = %+v approvals=%d", result, len(approver.requests))
	}
}

func TestLocalTaskProjectReviewerGetsNoBash(t *testing.T) {
	workspace := localTaskWorkspacePath(t)
	server := localTaskServer(t, workspace, localTaskService(t, nil, nil), nil)
	ctx := context.Background()
	roster, err := server.localFirstRoster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reviewer, ok := roster.member("reviewer")
	if !ok {
		t.Fatal("reviewer missing from roster")
	}
	for _, tool := range reviewer.Tools {
		if tool == "bash" {
			t.Fatalf("project reviewer retained bash in roster tools %v", reviewer.Tools)
		}
	}
	coder, ok := roster.member("coder")
	if !ok || !localFirstPolicyAllows(coder.Tools, "bash") {
		t.Fatalf("local coder must retain bash, got %+v ok=%v", coder, ok)
	}
	tools, err := server.localFirstTools(ctx, localFirstSession(), "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if hasLocalTaskTool(tools, "bash") {
		t.Fatalf("project reviewer offered bash: %v", toolNames(tools))
	}
}

func TestLocalTaskRequiresRosterGrantAndService(t *testing.T) {
	workspace := localTaskWorkspacePath(t)
	manifest := localTaskManifest()
	for index := range manifest.Agents {
		filtered := []string{}
		for _, tool := range manifest.Agents[index].Tools {
			if tool != "bash" {
				filtered = append(filtered, tool)
			}
		}
		manifest.Agents[index].Tools = filtered
	}
	ctx := context.Background()
	withService := localTaskServer(t, workspace, localTaskService(t, nil, nil), &manifest)
	tools, err := withService.localFirstTools(ctx, localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	if hasLocalTaskTool(tools, "bash") {
		t.Fatal("bash offered without roster grant")
	}
	withoutService := localTaskServer(t, workspace, nil, nil)
	tools, err = withoutService.localFirstTools(ctx, localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	if hasLocalTaskTool(tools, "bash") {
		t.Fatal("bash offered without configured local tasks")
	}
}

func TestLocalTaskPinnedChildRespectsSnapshotTools(t *testing.T) {
	workspace := localTaskWorkspacePath(t)
	server := localTaskServer(t, workspace, localTaskService(t, nil, nil), nil)
	ctx := context.Background()
	session := localFirstSession()
	withBash := localDelegationMemberSnapshot{logicalName: "coder", wireName: "wrapped-coder", source: planSourceChatGPTPlan, model: "local/coder-model", tools: []string{"read", "bash"}}
	tools, err := server.pinnedLocalFirstTools(ctx, session, withBash, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !hasLocalTaskTool(tools, "bash") {
		t.Fatalf("pinned child with bash grant not offered bash: %v", toolNames(tools))
	}
	withoutBash := withBash
	withoutBash.tools = []string{"read"}
	tools, err = server.pinnedLocalFirstTools(ctx, session, withoutBash, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hasLocalTaskTool(tools, "bash") {
		t.Fatalf("pinned child without bash grant offered bash: %v", toolNames(tools))
	}
}

func TestLocalTaskRejectsRemoteBindings(t *testing.T) {
	runner := &localTaskFakeRunner{available: true}
	approver := &localTaskFakeApprover{approve: true}
	s := localTaskServer(t, localTaskWorkspacePath(t), localTaskService(t, runner, approver), nil)
	remote := s.cfg.Remote.(*localFirstFakeRemote)
	s.cfg.ToolBindings = map[string]ToolBinding{
		"remote-alias": {Name: "bash", ClientID: "remote-client"},
		"local-alias":  {Name: "bash"},
	}
	ctx := context.Background()
	for name := range s.cfg.ToolBindings {
		remote.verifyReq = envai.ToolRequest{ToolName: name, CallID: name, Args: json.RawMessage(`{"name":"hello"}`)}
		if err := s.handleTool(ctx, envai.Event{ChatID: "chat", TurnID: "turn", Type: "agent.tool.request"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(remote.submissions) != 2 || runner.calls != 0 || len(approver.requests) != 0 {
		t.Fatalf("remote request not rejected: submissions=%v runner=%d approvals=%d", remote.submissions, runner.calls, len(approver.requests))
	}
	for _, result := range remote.submissions {
		if !strings.Contains(result, "not approved") {
			t.Fatalf("remote request not rejected: %q", result)
		}
	}
	if result := s.execLocalFirstBash(ctx, nil, nil); !result.IsError {
		t.Fatal("empty invocation succeeded")
	}
}

func TestLocalTaskRejectsServerDelegationGrant(t *testing.T) {
	s, live, session, snapshot, ctx := localDelegationAssignFixture(t)
	s.cfg.LocalTasks = localTaskService(t, nil, nil)
	member := snapshot.byAgent["wrapped-coder"]
	member.tools = append(member.tools, "bash")
	snapshot.byAgent["wrapped-coder"] = member
	handle, err := snapshot.bound.Reopen(false)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	s.localFirstToolsFn = func(context.Context, managerstate.Session, string) ([]agent.Tool, error) {
		return s.localFirstBashTool(handle, member.tools), nil
	}
	if !s.handleLocalDelegationAssign(ctx, session, snapshot, envai.LocalDelegationAssign{ID: "task-1", Agent: "wrapped-coder", Model: "local/coder-model", Task: "Do not expose local task commands"}) {
		t.Fatal("otherwise valid assignment was rejected")
	}
	for _, tool := range live.requestAt(0).toolNames {
		if tool == "bash" {
			t.Fatal("remote delegation can ask the local model to run Bash")
		}
	}
}

func TestLocalTaskSetupRejectsProjectGrantBeforeMutation(t *testing.T) {
	team := localFirstFixtureTeam()
	team.Agents[2].Tools = append(team.Agents[2].Tools, "bash")
	remote := localFirstRemote()
	if _, err := BootstrapLocalFirst(context.Background(), remote, "instance", team); err == nil || !strings.Contains(err.Error(), "bash is not allowed") || remote.mutations != 0 {
		t.Fatalf("remote Bash grant was not blocked: %v mutations=%v", err, remote.mutations)
	}
}

func TestLocalTaskSetupKeepsBashLocal(t *testing.T) {
	team := localFirstFixtureTeam()
	team.Agents[0].Tools = append(team.Agents[0].Tools, "bash")
	team.Agents[1].Tools = append(team.Agents[1].Tools, "bash")
	remote := localFirstRemote()
	result, err := BootstrapLocalFirst(context.Background(), remote, "instance", team)
	if err != nil {
		t.Fatal(err, remote.mutations)
	}
	for _, tool := range remote.tools {
		if strings.Contains(tool.Name, "bash") {
			t.Fatalf("bash registered remotely as %q", tool.Name)
		}
	}
	if _, ok := result.ToolBindings["instance_bash"]; ok {
		t.Fatal("bash present in remote tool bindings")
	}
	for _, agent := range remote.agents {
		for _, ref := range agent.ExternalToolsEnabled {
			if strings.Contains(ref.Name, "bash") {
				t.Fatalf("bash granted remotely to agent %q", agent.Name)
			}
		}
	}
	if result.ManagerInstructions == nil {
		t.Fatal("manager instructions missing")
	}
	lid := result.ManagerInstructions.ManagedTeams["instance_local_first"]
	found := false
	for _, agent := range lid.Agents {
		for _, tool := range agent.Tools {
			if tool == "bash" && agent.ModelSource == planSourceChatGPTPlan {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("local bash grant not retained in manager lid: %+v", lid.Agents)
	}
}
