package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/planinference"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type localFirstBootstrapFake struct {
	features     []string
	models       []envai.ChatModel
	modelsErr    error
	mutations    int
	tools        []envai.ToolDefinition
	agents       []envai.AgentInput
	team         envai.TeamInput
	failToolAt   int
	dropPerms    bool
	extraPerm    bool
	dropTools    bool
	extraTool    bool
	wrongName    bool
	planEchoDrop bool
}

func (f *localFirstBootstrapFake) RegisterTool(_ context.Context, input envai.ToolDefinition) (envai.ToolDefinition, error) {
	f.mutations++
	if f.failToolAt == len(f.tools)+1 {
		return envai.ToolDefinition{}, errors.New("tool outcome uncertain")
	}
	f.tools = append(f.tools, input)
	input.ID = "id_" + input.Name
	return input, nil
}

func (f *localFirstBootstrapFake) CreateAgent(_ context.Context, input envai.AgentInput) (envai.AgentDefinition, error) {
	f.mutations++
	f.agents = append(f.agents, input)
	echo := input
	if f.dropPerms {
		echo.Permissions = nil
	}
	if f.extraPerm && echo.Permissions != nil {
		extra := map[string]bool{"bash": true}
		for name, granted := range echo.Permissions {
			extra[name] = granted
		}
		echo.Permissions = extra
	}
	if f.dropTools {
		echo.ToolsEnabled = nil
		echo.ExternalToolsEnabled = nil
	}
	if f.extraTool {
		echo.ExternalToolsEnabled = append(append([]envai.ToolReference{}, echo.ExternalToolsEnabled...), envai.ToolReference{Name: "instance_bash"})
	}
	if f.wrongName {
		echo.Name = "smidr"
	}
	if f.planEchoDrop && echo.Config != nil {
		delete(echo.Config, envai.PlanModelConfigKey)
	}
	return envai.AgentDefinition{ID: fmt.Sprintf("agent-%d", len(f.agents)), AgentInput: echo}, nil
}

func (f *localFirstBootstrapFake) CreateTeam(_ context.Context, input envai.TeamInput) (envai.Team, error) {
	f.mutations++
	f.team = input
	return envai.Team{ID: "local-first-team"}, nil
}

func (f *localFirstBootstrapFake) Capabilities(context.Context) (envai.Capabilities, error) {
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: f.features}, nil
}

func (f *localFirstBootstrapFake) ListModels(context.Context) ([]envai.ChatModel, error) {
	if f.modelsErr != nil {
		return nil, f.modelsErr
	}
	return f.models, nil
}

func localFirstFixtureTeam() privateconfig.Team {
	return privateconfig.Team{Name: "Local-first CEO", Description: "Local-first Lid", Agents: []privateconfig.Agent{
		{Name: "smidr", Instructions: "Coordinate local-first work.", Model: "gpt-5.5", ModelSource: "chatgpt_plan", NativeTools: []string{"wiki_read", "wiki_ls", "exa_search", "calculator"}, Tools: []string{"read", "git_status", "write", "edit"}},
		{Name: "coder", Instructions: "Inspect the workspace.", Model: "gpt-5.5", ModelSource: "chatgpt_plan", NativeTools: []string{"calculator"}, Tools: []string{"read", "list", "grep", "git_status", "git_diff", "write", "edit"}},
		{Name: "reviewer", Instructions: "Review the change.", Model: "fixture/paid-model", ModelSource: "project", NativeTools: []string{"wiki_read", "wiki_ls", "exa_search", "calculator"}, Tools: []string{"read", "git_diff"}},
	}}
}

func localFirstRemote() *localFirstBootstrapFake {
	return &localFirstBootstrapFake{features: []string{envai.LocalFirstOperationsFeature, envai.LocalFirstDelegationsFeature}, models: []envai.ChatModel{{ID: "fixture/paid-model", DisplayName: "Paid"}}}
}

func toolRefNames(refs []envai.ToolReference) []string {
	names := []string{}
	for _, ref := range refs {
		names = append(names, ref.Name)
	}
	return names
}

func TestBootstrapLocalFirstSuccess(t *testing.T) {
	remote := localFirstRemote()
	result, err := BootstrapLocalFirst(context.Background(), remote, "instance", localFirstFixtureTeam())
	if err != nil {
		t.Fatal(err)
	}
	if result.TeamID != "local-first-team" || result.LocalFirstTeamID != result.TeamID || len(result.AgentIDs) != 3 || result.Digest == "" || result.OrchestratorID != "agent-1" {
		t.Fatalf("result = %+v", result)
	}
	wantTools := map[string]bool{"instance_read": true, "instance_git_status": true, "instance_list": true, "instance_grep": true, "instance_git_diff": true}
	if len(result.ToolIDs) != len(wantTools) || len(remote.tools) != len(wantTools) {
		t.Fatalf("tools = %v %v", result.ToolIDs, remote.tools)
	}
	for _, tool := range remote.tools {
		if !wantTools[tool.Name] || tool.Kind != "client" || tool.TimeoutSeconds != 600 || result.ToolBindings[tool.Name].Name != strings.TrimPrefix(tool.Name, "instance_") {
			t.Fatalf("tool = %+v bindings = %v", tool, result.ToolBindings)
		}
		if strings.Contains(tool.Name, "bash") || strings.Contains(tool.Name, "write") || strings.Contains(tool.Name, "tasks_") {
			t.Fatalf("blanket tool registered: %s", tool.Name)
		}
	}
	if len(result.Roster) != 3 {
		t.Fatalf("roster = %+v", result.Roster)
	}
	for index, entry := range result.Roster {
		wantRole := []string{"smidr", "coder", "reviewer"}[index]
		if entry.Role != wantRole || entry.AgentName == wantRole || !strings.HasSuffix(entry.AgentName, fmt.Sprintf("_a%d", index)) || entry.AgentID == "" {
			t.Fatalf("roster entry = %+v", entry)
		}
	}
	if len(remote.agents) != 3 {
		t.Fatalf("agents = %+v", remote.agents)
	}
	root, coder, reviewer := remote.agents[0], remote.agents[1], remote.agents[2]
	for index, agent := range remote.agents {
		if agent.Name != result.Roster[index].AgentName {
			t.Fatalf("agent %d name = %q want opaque %q", index, agent.Name, result.Roster[index].AgentName)
		}
	}
	if root.Model != "" || root.Config[envai.PlanModelConfigKey] != "gpt-5.5" {
		t.Fatalf("root = %+v", root)
	}
	if len(root.Permissions) != 4 || !root.Permissions["read"] || !root.Permissions["list"] || !root.Permissions["websearch"] || !root.Permissions["calculator"] {
		t.Fatalf("root permissions = %v", root.Permissions)
	}
	if len(root.ToolsEnabled) != 0 {
		t.Fatalf("root native tools must stay empty so only derived permissions grant server tools: %v", root.ToolsEnabled)
	}
	for index, agent := range remote.agents {
		if len(agent.ToolsEnabled) != 0 {
			t.Fatalf("agent %d tools_enabled = %v, want empty", index, agent.ToolsEnabled)
		}
		for _, ref := range agent.ExternalToolsEnabled {
			if strings.Contains(ref.Name, "write") || strings.Contains(ref.Name, "edit") || strings.Contains(ref.Name, "bash") {
				t.Fatalf("agent %d external tools = %v, write/edit/bash must not be registered on Teams", index, agent.ExternalToolsEnabled)
			}
		}
	}
	if strings.Join(toolRefNames(root.ExternalToolsEnabled), ",") != "instance_read,instance_git_status" {
		t.Fatalf("root client = %v", root.ExternalToolsEnabled)
	}
	if coder.Config[envai.PlanModelConfigKey] != "gpt-5.5" || len(coder.Permissions) != 1 || !coder.Permissions["calculator"] {
		t.Fatalf("coder = %+v", coder)
	}
	if strings.Join(toolRefNames(coder.ExternalToolsEnabled), ",") != "instance_read,instance_list,instance_grep,instance_git_status,instance_git_diff" {
		t.Fatalf("coder client = %v", coder.ExternalToolsEnabled)
	}
	if reviewer.Model != "fixture/paid-model" || len(reviewer.Config) != 0 {
		t.Fatalf("reviewer = %+v", reviewer)
	}
	if strings.Join(toolRefNames(reviewer.ExternalToolsEnabled), ",") != "instance_read,instance_git_diff" {
		t.Fatalf("reviewer client = %v", reviewer.ExternalToolsEnabled)
	}
	if len(reviewer.Permissions) != 4 || !reviewer.Permissions["read"] || !reviewer.Permissions["list"] || !reviewer.Permissions["websearch"] || !reviewer.Permissions["calculator"] {
		t.Fatalf("reviewer permissions = %v", reviewer.Permissions)
	}
	if result.ManagerInstructions.ManagedTeams["instance_local_first"].Agents[1].Tools[len(result.ManagerInstructions.ManagedTeams["instance_local_first"].Agents[1].Tools)-1] != "edit" {
		t.Fatalf("local write/edit tools must stay in the manager manifest for chatgpt_plan agents: %+v", result.ManagerInstructions.ManagedTeams["instance_local_first"].Agents[1])
	}
	if remote.team.Name == "smidr" || remote.team.OrchestratorID != "agent-1" || len(remote.team.Members) != 2 {
		t.Fatalf("team = %+v", remote.team)
	}
	if remote.team.Members[0].Role != "coder" || remote.team.Members[0].AgentDefinitionID != "agent-2" || remote.team.Members[1].Role != "reviewer" || remote.team.Members[1].AgentDefinitionID != "agent-3" {
		t.Fatalf("members = %+v", remote.team.Members)
	}
	if result.ManagerInstructions == nil || result.ManagerInstructions.CEOTeamID != result.TeamID || !result.ManagerInstructions.ChatGPTPlanEnabled || result.ManagerInstructions.CEOPlanModel != "gpt-5.5" {
		t.Fatalf("instructions = %+v", result.ManagerInstructions)
	}
	if result.ManagerInstructions.ManagedTeamKey != "instance_local_first" || result.ManagerInstructions.PrivateTeamRef != "private:instance_local_first" {
		t.Fatalf("team refs = %+v", result.ManagerInstructions)
	}
	if len(result.ManagerInstructions.ManagedTeams["instance_local_first"].Agents) != 3 || len(result.ManagerInstructions.ToolBindings) != len(wantTools) {
		t.Fatalf("instructions content = %+v", result.ManagerInstructions)
	}
}

func TestBootstrapLocalFirstPreflightBeforeMutation(t *testing.T) {
	t.Run("capability", func(t *testing.T) {
		remote := localFirstRemote()
		remote.features = []string{"strict_model"}
		if _, err := BootstrapLocalFirst(context.Background(), remote, "instance", localFirstFixtureTeam()); err == nil || !strings.Contains(err.Error(), envai.LocalFirstOperationsFeature) {
			t.Fatalf("err = %v", err)
		}
		if remote.mutations != 0 {
			t.Fatalf("mutations = %d", remote.mutations)
		}
	})
	t.Run("reviewer not in catalog", func(t *testing.T) {
		remote := localFirstRemote()
		remote.models = []envai.ChatModel{{ID: "other/model"}}
		if _, err := BootstrapLocalFirst(context.Background(), remote, "instance", localFirstFixtureTeam()); err == nil {
			t.Fatal("non-catalog reviewer accepted")
		}
		if remote.mutations != 0 {
			t.Fatalf("mutations = %d", remote.mutations)
		}
	})
	t.Run("catalog failure", func(t *testing.T) {
		remote := localFirstRemote()
		remote.modelsErr = errors.New("catalog unavailable")
		if _, err := BootstrapLocalFirst(context.Background(), remote, "instance", localFirstFixtureTeam()); err == nil {
			t.Fatal("catalog failure accepted")
		}
		if remote.mutations != 0 {
			t.Fatalf("mutations = %d", remote.mutations)
		}
	})
	t.Run("invalid namespace", func(t *testing.T) {
		remote := localFirstRemote()
		if _, err := BootstrapLocalFirst(context.Background(), remote, "Bad Name", localFirstFixtureTeam()); err == nil || remote.mutations != 0 {
			t.Fatalf("err = %v mutations = %d", err, remote.mutations)
		}
	})
	if _, err := BootstrapLocalFirst(context.Background(), nil, "instance", localFirstFixtureTeam()); err == nil {
		t.Fatal("nil remote accepted")
	}
}

func TestBootstrapLocalFirstRejectsUnallowedGrants(t *testing.T) {
	mutations := []func(*privateconfig.Team){
		func(v *privateconfig.Team) { v.Agents[0].ModelSource = "project" },
		func(v *privateconfig.Team) { v.Agents[0].ModelSource = "" },
		func(v *privateconfig.Team) { v.Agents[0].Model = "simulated-smidr" },
		func(v *privateconfig.Team) { v.Agents[0].Model = " gpt-5.5" },
		func(v *privateconfig.Team) { v.Agents[1].ModelSource = "project" },
		func(v *privateconfig.Team) { v.Agents[1].Model = "simulated-coder" },
		func(v *privateconfig.Team) { v.Agents[2].ModelSource = "client" },
		func(v *privateconfig.Team) { v.Agents[0].ModelSource = "client" },
		func(v *privateconfig.Team) { v.Agents[2].ModelSource = "" },
		func(v *privateconfig.Team) { v.Agents[2].Model = "gpt-5.5" },
		func(v *privateconfig.Team) { v.Agents[2].Model = "simulated-coder" },
		func(v *privateconfig.Team) { v.Agents[1].Name = v.Agents[0].Name },
		func(v *privateconfig.Team) { v.Agents[1].Name = " coder" },
		func(v *privateconfig.Team) { v.Agents = nil },
		func(v *privateconfig.Team) { v.Agents[0].Instructions = " " },
		func(v *privateconfig.Team) { v.Agents[0].NativeTools = []string{"bash"} },
		func(v *privateconfig.Team) { v.Agents[0].NativeTools = []string{"cron"} },
		func(v *privateconfig.Team) { v.Agents[1].NativeTools = []string{"write"} },
		func(v *privateconfig.Team) { v.Agents[2].NativeTools = []string{"calculator", "calculator"} },
		func(v *privateconfig.Team) { v.Agents[2].Tools = []string{"bash"} },
		func(v *privateconfig.Team) { v.Agents[2].Tools = []string{"read", "bash"} },
		func(v *privateconfig.Team) { v.Agents[2].Tools = []string{"read", "write"} },
		func(v *privateconfig.Team) { v.Agents[2].Tools = []string{"read", "edit"} },
		func(v *privateconfig.Team) { v.Agents[2].Tools = []string{"read", "git_diff", "bash"} },
		func(v *privateconfig.Team) { v.Agents[0].Tools = []string{"manager.tasks_start"} },
		func(v *privateconfig.Team) { v.Agents[0].Tools = []string{"delegate_task"} },
		func(v *privateconfig.Team) { v.Agents[0].Tools = []string{"read", "read"} },
		func(v *privateconfig.Team) { v.Agents[0].Tools = []string{"unknown_tool"} },
	}
	for index, mutate := range mutations {
		team := localFirstFixtureTeam()
		mutate(&team)
		remote := localFirstRemote()
		if _, err := BootstrapLocalFirst(context.Background(), remote, "instance", team); err == nil {
			t.Fatalf("case %d accepted: %+v", index, team)
		}
		if remote.mutations != 0 {
			t.Fatalf("case %d mutated remote: %d", index, remote.mutations)
		}
	}
}

func TestBootstrapLocalFirstEchoMismatchFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*localFirstBootstrapFake)
	}{
		{"drop permissions", func(f *localFirstBootstrapFake) { f.dropPerms = true }},
		{"extra permission", func(f *localFirstBootstrapFake) { f.extraPerm = true }},
		{"drop tools", func(f *localFirstBootstrapFake) { f.dropTools = true }},
		{"extra tool", func(f *localFirstBootstrapFake) { f.extraTool = true }},
		{"wrong opaque name", func(f *localFirstBootstrapFake) { f.wrongName = true }},
		{"drop plan echo", func(f *localFirstBootstrapFake) { f.planEchoDrop = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := localFirstRemote()
			tc.mutate(remote)
			result, err := BootstrapLocalFirst(context.Background(), remote, "instance", localFirstFixtureTeam())
			if err == nil {
				t.Fatal("echo mismatch accepted")
			}
			if result.TeamID != "" {
				t.Fatalf("team claimed on mismatch: %+v", result)
			}
			if !strings.Contains(err.Error(), "inspect") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestBootstrapLocalFirstRegistrationPartialFailure(t *testing.T) {
	remote := localFirstRemote()
	remote.failToolAt = 2
	result, err := BootstrapLocalFirst(context.Background(), remote, "instance", localFirstFixtureTeam())
	if err == nil || len(result.ToolIDs) != 1 || result.TeamID != "" || len(remote.agents) != 0 {
		t.Fatalf("result = %+v err = %v agents = %d", result, err, len(remote.agents))
	}
}

func TestBootstrapLocalFirstGenericRolesAndMixedCapabilities(t *testing.T) {
	t.Run("mixed sources require both capabilities", func(t *testing.T) {
		remote := localFirstRemote()
		remote.features = []string{envai.LocalFirstOperationsFeature}
		_, err := BootstrapLocalFirst(context.Background(), remote, "instance", localFirstFixtureTeam())
		if err == nil || !strings.Contains(err.Error(), envai.LocalFirstDelegationsFeature) {
			t.Fatalf("err = %v", err)
		}
		if remote.mutations != 0 {
			t.Fatalf("mutations = %d", remote.mutations)
		}
	})
	t.Run("pure chatgpt_plan needs only operations", func(t *testing.T) {
		remote := localFirstRemote()
		remote.features = []string{envai.LocalFirstOperationsFeature}
		remote.models = nil
		team := privateconfig.Team{Name: "Generic", Agents: []privateconfig.Agent{
			{Name: "lead", Instructions: "Coordinate.", Model: "gpt-5.5", ModelSource: "chatgpt_plan", NativeTools: []string{"wiki_read"}, Tools: []string{"read", "write", "edit"}},
			{Name: "builder", Instructions: "Build.", Model: "gpt-5.5-builder", ModelSource: "chatgpt_plan", Tools: []string{"read", "list", "write"}},
		}}
		result, err := BootstrapLocalFirst(context.Background(), remote, "instance", team)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Roster) != 2 || result.Roster[0].Role != "lead" || result.Roster[1].Role != "builder" {
			t.Fatalf("roster = %+v", result.Roster)
		}
		if result.ManagerInstructions == nil || result.ManagerInstructions.CEOPlanModel != "gpt-5.5" {
			t.Fatalf("instructions = %+v", result.ManagerInstructions)
		}
		if len(remote.tools) != 2 {
			t.Fatalf("only reader tools may register on Teams: %v", remote.tools)
		}
		for _, agent := range remote.agents {
			if len(agent.ToolsEnabled) != 0 {
				t.Fatalf("tools_enabled = %v, want empty", agent.ToolsEnabled)
			}
		}
		if len(remote.agents[0].Permissions) != 1 || !remote.agents[0].Permissions["read"] {
			t.Fatalf("lead permissions = %v", remote.agents[0].Permissions)
		}
		if len(remote.agents[1].Permissions) != 0 {
			t.Fatalf("builder permissions = %v, want none", remote.agents[1].Permissions)
		}
	})
}

var localFirstStoredReservedTools = map[string]bool{
	"read": true, "list": true, "stat": true, "write": true, "execute": true,
	"wiki_read": true, "wiki_ls": true, "wiki_write": true,
	"skill_read": true, "skill_list": true, "skill_write": true,
	"exa_search": true, "exa_contents": true, "calculator": true, "convert_units": true,
	"set_chat_title": true, "delegate_task": true, "cron": true,
}

type localFirstStoredRemote struct {
	features []string
	catalog  map[string]bool
	tools    map[string]bool
	agents   map[string]envai.AgentDefinition
	team     envai.TeamDetail
	seq      int
}

func newLocalFirstStoredRemote() *localFirstStoredRemote {
	return &localFirstStoredRemote{
		features: []string{envai.LocalFirstOperationsFeature, envai.LocalFirstDelegationsFeature},
		catalog:  map[string]bool{"fixture/paid-model": true},
		tools:    map[string]bool{},
		agents:   map[string]envai.AgentDefinition{},
	}
}

func (r *localFirstStoredRemote) RegisterTool(_ context.Context, input envai.ToolDefinition) (envai.ToolDefinition, error) {
	if localFirstStoredReservedTools[input.Name] {
		return envai.ToolDefinition{}, errors.New("reserved tool name")
	}
	if r.tools[input.Name] {
		return envai.ToolDefinition{}, errors.New("duplicate tool")
	}
	r.tools[input.Name] = true
	input.ID = "tool-" + input.Name
	return input, nil
}

func (r *localFirstStoredRemote) CreateAgent(_ context.Context, input envai.AgentInput) (envai.AgentDefinition, error) {
	if input.Model != "" && !r.catalog[input.Model] {
		return envai.AgentDefinition{}, errors.New("model not in catalog")
	}
	r.seq++
	stored := envai.AgentDefinition{ID: fmt.Sprintf("stored-%d", r.seq), AgentInput: input}
	r.agents[stored.ID] = stored
	return stored, nil
}

func (r *localFirstStoredRemote) CreateTeam(_ context.Context, input envai.TeamInput) (envai.Team, error) {
	members := []envai.TeamMemberDetail{}
	for index, member := range input.Members {
		stored := r.agents[member.AgentDefinitionID]
		members = append(members, envai.TeamMemberDetail{AgentDefinitionID: member.AgentDefinitionID, Name: stored.Name, Role: member.Role, Position: index + 1})
	}
	r.team = envai.TeamDetail{ID: "stored-team", Name: input.Name, Description: input.Description, OrchestratorID: input.OrchestratorID, Members: members}
	return envai.Team{ID: r.team.ID, Name: input.Name, OrchestratorID: input.OrchestratorID}, nil
}

func (r *localFirstStoredRemote) Capabilities(context.Context) (envai.Capabilities, error) {
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: r.features}, nil
}

func (r *localFirstStoredRemote) ListModels(context.Context) ([]envai.ChatModel, error) {
	models := []envai.ChatModel{}
	for id := range r.catalog {
		models = append(models, envai.ChatModel{ID: id})
	}
	return models, nil
}

func (r *localFirstStoredRemote) ListTeams(context.Context) ([]envai.Team, error) {
	return []envai.Team{{ID: r.team.ID, Name: r.team.Name, OrchestratorID: r.team.OrchestratorID}}, nil
}

func (r *localFirstStoredRemote) CreateChat(context.Context, string, string) (envai.Chat, error) {
	return envai.Chat{}, errors.New("chat creation not used in roundtrip")
}

func (r *localFirstStoredRemote) StartTurn(context.Context, string, string) (envai.Turn, error) {
	return envai.Turn{}, errors.New("turn start not used in roundtrip")
}

func (r *localFirstStoredRemote) FollowTurn(context.Context, string, string, int64, envai.EventHandler) (envai.TurnResult, error) {
	return envai.TurnResult{}, errors.New("follow not used in roundtrip")
}

func (r *localFirstStoredRemote) CancelTurn(context.Context, string) error { return nil }

func (r *localFirstStoredRemote) GetTeam(_ context.Context, teamID string) (envai.TeamDetail, error) {
	if r.team.ID != teamID {
		return envai.TeamDetail{}, errors.New("unknown team")
	}
	return r.team, nil
}

func (r *localFirstStoredRemote) GetAgent(_ context.Context, agentID string) (envai.AgentDefinition, error) {
	stored, ok := r.agents[agentID]
	if !ok {
		return envai.AgentDefinition{}, errors.New("unknown agent")
	}
	return stored, nil
}

func (r *localFirstStoredRemote) LocalOperation(context.Context, string, envai.LocalOperationInput) (envai.LocalOperationResult, int, error) {
	return envai.LocalOperationResult{}, 0, errors.New("local operation not used in roundtrip")
}

func TestBootstrapLocalFirstProductionRoundTripStartsLiveManager(t *testing.T) {
	remote := newLocalFirstStoredRemote()
	team := privateconfig.Team{Name: "Generic local-first", Agents: []privateconfig.Agent{
		{Name: "lead", Instructions: "Coordinate local work.", Model: "gpt-5.5", ModelSource: "chatgpt_plan", NativeTools: []string{"wiki_read", "wiki_ls", "exa_search", "calculator"}, Tools: []string{"read", "git_status", "write", "edit"}},
		{Name: "builder", Instructions: "Build in the workspace.", Model: "gpt-5.5-builder", ModelSource: "chatgpt_plan", NativeTools: []string{"calculator"}, Tools: []string{"read", "list", "grep", "git_status", "git_diff", "write", "edit"}},
		{Name: "auditor", Instructions: "Review read-only.", Model: "fixture/paid-model", ModelSource: "project", NativeTools: []string{"wiki_read", "calculator"}, Tools: []string{"read", "git_diff"}},
		{Name: "scout", Instructions: "Scout local files.", Model: "gpt-5.5-scout", ModelSource: "chatgpt_plan", NativeTools: []string{"wiki_ls"}, Tools: []string{"read", "list"}},
	}}
	result, err := BootstrapLocalFirst(context.Background(), remote, "instance", team)
	if err != nil {
		t.Fatal(err)
	}
	if len(remote.tools) != 5 {
		t.Fatalf("stored tools = %v", remote.tools)
	}
	for name := range remote.tools {
		if strings.Contains(name, "write") || strings.Contains(name, "edit") || strings.Contains(name, "bash") {
			t.Fatalf("local-only tool registered on Teams: %s", name)
		}
	}
	storedByRole := map[string]envai.AgentDefinition{}
	for _, stored := range remote.agents {
		role := "lead"
		for _, member := range remote.team.Members {
			if member.AgentDefinitionID == stored.ID {
				role = member.Role
			}
		}
		storedByRole[role] = stored
	}
	lead := storedByRole["lead"]
	if len(lead.Permissions) != 4 || !lead.Permissions["read"] || !lead.Permissions["list"] || !lead.Permissions["websearch"] || !lead.Permissions["calculator"] || len(lead.ToolsEnabled) != 0 {
		t.Fatalf("stored lead = %+v", lead)
	}
	if lead.Model != "" || lead.Config[envai.PlanModelConfigKey] != "gpt-5.5" {
		t.Fatalf("stored lead model = %+v", lead)
	}
	builder := storedByRole["builder"]
	if len(builder.Permissions) != 1 || !builder.Permissions["calculator"] || builder.Config[envai.PlanModelConfigKey] != "gpt-5.5-builder" {
		t.Fatalf("stored builder = %+v", builder)
	}
	for _, ref := range builder.ExternalToolsEnabled {
		if strings.Contains(ref.Name, "write") || strings.Contains(ref.Name, "edit") {
			t.Fatalf("builder external tools include local-only tools: %v", builder.ExternalToolsEnabled)
		}
	}
	auditor := storedByRole["auditor"]
	if auditor.Model != "fixture/paid-model" || len(auditor.Permissions) != 2 || !auditor.Permissions["read"] || !auditor.Permissions["calculator"] {
		t.Fatalf("stored auditor = %+v", auditor)
	}
	if _, hasPlan := auditor.Config[envai.PlanModelConfigKey]; hasPlan {
		t.Fatalf("project auditor must not carry a plan model: %+v", auditor.Config)
	}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("workspace note body"), 0600); err != nil {
		t.Fatal(err)
	}
	instructions := result.ManagerInstructions
	if instructions == nil {
		t.Fatal("missing manager instructions")
	}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "gpt-5.5"}, {Model: "gpt-5.5-builder"}, {Model: "gpt-5.5-scout"}}}
	server := testServer(t, func(c *Config) {
		c.Remote = remote
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = instructions.CEOTeamID
		c.CEOPlanModel = instructions.CEOPlanModel
		c.LivePlan = plan
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = instructions.ManagedTeamKey
		c.ManagedTeams = instructions.ManagedTeams
		c.ToolBindings = instructions.ToolBindings
	})
	ctx := context.Background()
	roster, err := server.localFirstRoster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if roster.RootName != "lead" || roster.RootWireName != result.Roster[0].AgentName {
		t.Fatalf("roster root = %+v", roster)
	}
	if strings.Join(roster.RootTools, ",") != "read,git_status,write,edit" {
		t.Fatalf("root tools = %v", roster.RootTools)
	}
	builderMember, ok := roster.member("builder")
	if !ok || builderMember.Source != "chatgpt_plan" || builderMember.Model != "gpt-5.5-builder" || builderMember.WireName != result.Roster[1].AgentName {
		t.Fatalf("builder member = %+v ok=%v", builderMember, ok)
	}
	if !strings.Contains(strings.Join(builderMember.Tools, ","), "write") || !strings.Contains(strings.Join(builderMember.Tools, ","), "edit") {
		t.Fatalf("builder tools = %v", builderMember.Tools)
	}
	auditorMember, ok := roster.member("auditor")
	if !ok || auditorMember.Source != "project" || auditorMember.Model != "fixture/paid-model" || auditorMember.WireName != result.Roster[2].AgentName {
		t.Fatalf("auditor member = %+v ok=%v", auditorMember, ok)
	}
	if strings.Join(auditorMember.Tools, ",") != "read,git_diff" {
		t.Fatalf("auditor tools = %v, want read-only", auditorMember.Tools)
	}
	scoutMember, ok := roster.member("scout")
	if !ok || scoutMember.Source != "chatgpt_plan" || scoutMember.Model != "gpt-5.5-scout" {
		t.Fatalf("scout member = %+v ok=%v", scoutMember, ok)
	}
	session := localFirstSession()
	rootTools, err := server.localFirstTools(ctx, session, "")
	if err != nil {
		t.Fatal(err)
	}
	delegate := findTool(t, rootTools, "delegate_task")
	for _, name := range []string{"builder", "auditor", "scout"} {
		if !strings.Contains(string(delegate.Schema()), `"`+name+`"`) {
			t.Fatalf("delegate schema missing %s: %s", name, delegate.Schema())
		}
	}
	for _, tool := range rootTools {
		if tool.Name() == "bash" {
			t.Fatal("root tools must not include bash")
		}
	}
	written := findTool(t, rootTools, "write").Exec(ctx, []byte(`{"path":"made-by-lead.txt","content":"lead made this","expected_sha256":""}`))
	if written.IsError {
		t.Fatalf("lead confined write failed: %q", resultText(written))
	}
	body, err := os.ReadFile(filepath.Join(workspace, "made-by-lead.txt"))
	if err != nil || string(body) != "lead made this" {
		t.Fatalf("lead written file = %q err=%v", body, err)
	}
	builderTools, err := server.localFirstTools(ctx, session, "builder")
	if err != nil {
		t.Fatal(err)
	}
	written = findTool(t, builderTools, "write").Exec(ctx, []byte(`{"path":"made-by-builder.txt","content":"builder made this","expected_sha256":""}`))
	if written.IsError {
		t.Fatalf("builder confined write failed: %q", resultText(written))
	}
	body, err = os.ReadFile(filepath.Join(workspace, "made-by-builder.txt"))
	if err != nil || string(body) != "builder made this" {
		t.Fatalf("builder written file = %q err=%v", body, err)
	}
	auditorTools, err := server.localFirstTools(ctx, session, "auditor")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range auditorTools {
		if tool.Name() == "write" || tool.Name() == "edit" || tool.Name() == "bash" {
			t.Fatalf("project auditor tools must be read-only, found %s", tool.Name())
		}
	}
}
