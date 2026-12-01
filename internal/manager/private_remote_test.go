package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type teamRemote struct {
	agents                            []envai.AgentInput
	team                              envai.TeamInput
	calls, failAt                     int
	wrongModel, emptyAgent, emptyTeam bool
	dropConfig, wrongConfig           bool
	dropPermissions, wrongPermissions bool
}

func (f *teamRemote) CreateAgent(_ context.Context, input envai.AgentInput) (envai.AgentDefinition, error) {
	f.calls++
	if f.calls == f.failAt {
		return envai.AgentDefinition{}, errors.New("uncertain")
	}
	f.agents = append(f.agents, input)
	if f.wrongModel {
		input.Model = "wrong"
	}
	if f.dropConfig {
		input.Config = nil
	}
	if f.wrongConfig && input.Config != nil {
		input.Config = map[string]any{envai.PlanModelConfigKey: "wrong-plan-model"}
	}
	if f.dropPermissions {
		input.Permissions = nil
	}
	if f.wrongPermissions && input.Permissions != nil {
		input.Permissions = map[string]bool{"calculator": true, "execute": true}
	}
	id := fmt.Sprintf("agent-%d", len(f.agents))
	if f.emptyAgent {
		id = ""
	}
	return envai.AgentDefinition{ID: id, AgentInput: input}, nil
}
func (f *teamRemote) CreateTeam(_ context.Context, input envai.TeamInput) (envai.Team, error) {
	f.calls++
	if f.calls == f.failAt {
		return envai.Team{}, errors.New("uncertain")
	}
	f.team = input
	if f.emptyTeam {
		return envai.Team{}, nil
	}
	return envai.Team{ID: "team"}, nil
}
func teamInput() privateconfig.Team {
	return privateconfig.Team{Name: "Odoo", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Coordinate leads and tasks", Model: "model-a", Tools: []string{"read", "read"}}, {Name: "leads", Instructions: "Handle leads", Model: "model-b", Tools: []string{"read"}}, {Name: "tasks", Instructions: "Handle tasks", Model: "model-c"}}}
}
func TestMaterializeTeam(t *testing.T) {
	fake := &teamRemote{}
	input := teamInput()
	refs := map[string]string{"read": "instance_odoo_read"}
	result, err := MaterializeTeam(context.Background(), fake, "instance", "revision1", input, refs)
	if err != nil {
		t.Fatal(err)
	}
	if result.TeamID != "team" || result.OrchestratorID != "agent-1" || len(result.AgentIDs) != 3 || len(result.Digest) != 64 {
		t.Fatal(result)
	}
	if fake.agents[0].Mode != "primary" || fake.agents[1].Mode != "subagent" || fake.agents[2].Mode != "subagent" || len(fake.agents[0].ExternalToolsEnabled) != 1 || fake.agents[0].ExternalToolsEnabled[0].Name != "instance_odoo_read" {
		t.Fatal(fake.agents)
	}
	if !strings.Contains(fake.agents[0].SystemPrompt, fake.agents[1].Name) || !strings.Contains(fake.agents[0].SystemPrompt, `"role":"leads"`) {
		t.Fatal("missing exact delegation mapping", fake.agents[0].SystemPrompt)
	}
	if len(fake.team.Members) != 2 || fake.team.Members[0].AgentDefinitionID != "agent-2" || fake.team.Members[0].Role != "leads" || fake.team.OrchestratorID != "agent-1" {
		t.Fatal(fake.team)
	}
	for _, agent := range fake.agents {
		if len(agent.Permissions) != 0 {
			t.Fatalf("ordinary Lid must not grant permissions: %+v", agent)
		}
	}
	changed := &teamRemote{}
	next, err := MaterializeTeam(context.Background(), changed, "instance", "revision2", input, refs)
	if err != nil || next.Digest == result.Digest || changed.team.Name == fake.team.Name {
		t.Fatal(next, err)
	}
	single := teamInput()
	single.Agents = single.Agents[:1]
	if _, err := MaterializeTeam(context.Background(), &teamRemote{}, "instance", "1", single, refs); err != nil {
		t.Fatal(err)
	}
}
func TestMaterializeTeamNativeTools(t *testing.T) {
	fake := &teamRemote{}
	team := privateconfig.Team{Name: "Native", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Work", Model: "model-a", NativeTools: []string{"calculator", "calculator"}}}}
	if _, err := MaterializeTeam(context.Background(), fake, "instance", "1", team, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.agents) != 1 || len(fake.agents[0].ToolsEnabled) != 1 || fake.agents[0].ToolsEnabled[0].Name != "calculator" {
		t.Fatalf("agents = %+v", fake.agents)
	}
	if len(fake.agents[0].ExternalToolsEnabled) != 0 {
		t.Fatalf("native tool must not be external: %+v", fake.agents[0])
	}
	if len(fake.agents[0].Permissions) != 0 {
		t.Fatalf("native tool alone must not grant permissions: %+v", fake.agents[0])
	}
	bad := &teamRemote{}
	invalid := privateconfig.Team{Name: "Native", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Work", Model: "model-a", NativeTools: []string{"not a tool"}}}}
	if _, err := MaterializeTeam(context.Background(), bad, "instance", "1", invalid, map[string]string{}); err == nil || bad.calls != 0 {
		t.Fatalf("invalid native tool err = %v calls = %d", err, bad.calls)
	}
	for _, tool := range []string{"bash", "cron", "web_search"} {
		unsupported := &teamRemote{}
		team := privateconfig.Team{Name: "Native", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Work", Model: "model-a", NativeTools: []string{tool}}}}
		if _, err := MaterializeTeam(context.Background(), unsupported, "instance", "1", team, map[string]string{}); err == nil || unsupported.calls != 0 || len(unsupported.agents) != 0 {
			t.Fatalf("unsupported native tool %s err = %v calls = %d", tool, err, unsupported.calls)
		}
	}
	lateUnsupported := &teamRemote{}
	mixed := privateconfig.Team{Name: "Native", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Work", Model: "model-a", NativeTools: []string{"calculator"}}, {Name: "coder", Instructions: "Code", Model: "model-b", NativeTools: []string{"cron"}}}}
	if _, err := MaterializeTeam(context.Background(), lateUnsupported, "instance", "1", mixed, map[string]string{}); err == nil || lateUnsupported.calls != 0 || len(lateUnsupported.agents) != 0 {
		t.Fatalf("late unsupported native tool err = %v calls = %d", err, lateUnsupported.calls)
	}
}
func TestMaterializeTeamSimulationCalculatorPermissions(t *testing.T) {
	team := privateconfig.Team{Name: "Simulation", Agents: []privateconfig.Agent{{Name: "smidr", Instructions: "Coordinate", Model: "simulated-smidr", ModelSource: "chatgpt_plan"}, {Name: "coder", Instructions: "Code", Model: "simulated-coder", ModelSource: "chatgpt_plan", NativeTools: []string{"calculator"}}, {Name: "reviewer", Instructions: "Review", Model: "fixture-model"}}}
	policy := materializationPolicy{calculatorPermissionAgents: map[string]bool{"smidr": true, "coder": true}}
	fake := &teamRemote{}
	simulation, err := materializeTeam(context.Background(), fake, "instance", "1", team, map[string]string{}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.agents) != 3 {
		t.Fatalf("agents = %+v", fake.agents)
	}
	for _, agent := range fake.agents[:2] {
		if len(agent.Permissions) != 1 || !agent.Permissions["calculator"] {
			t.Fatalf("granted agent = %+v", agent)
		}
	}
	if len(fake.agents[0].ToolsEnabled) != 0 || len(fake.agents[1].ToolsEnabled) != 1 || fake.agents[1].ToolsEnabled[0].Name != "calculator" || len(fake.agents[2].Permissions) != 0 {
		t.Fatalf("simulation grants = %+v", fake.agents)
	}
	for _, broken := range []*teamRemote{{dropPermissions: true}, {wrongPermissions: true}} {
		if _, err := materializeTeam(context.Background(), broken, "instance", "1", team, map[string]string{}, policy); err == nil || !strings.Contains(err.Error(), "permission mismatch") {
			t.Fatalf("expected permission mismatch got %v", err)
		}
	}
	ordinary := &teamRemote{}
	plain, err := MaterializeTeam(context.Background(), ordinary, "instance", "1", team, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if simulation.Digest == plain.Digest {
		t.Fatal("simulation grant must be part of the materialization digest")
	}
	for _, agent := range ordinary.agents {
		if len(agent.Permissions) != 0 {
			t.Fatalf("ordinary path must not grant permissions: %+v", agent)
		}
	}
}
func TestMaterializeTeamPreflight(t *testing.T) {
	for _, mutate := range []func(*privateconfig.Team){func(v *privateconfig.Team) { v.Name = "" }, func(v *privateconfig.Team) { v.Agents = nil }, func(v *privateconfig.Team) { v.Agents[1].Model = "" }, func(v *privateconfig.Team) { v.Agents[1].Instructions = "" }, func(v *privateconfig.Team) { v.Agents[1].Name = v.Agents[0].Name }, func(v *privateconfig.Team) { v.Agents[1].Tools = []string{"unknown"} }} {
		input := teamInput()
		mutate(&input)
		fake := &teamRemote{}
		if _, err := MaterializeTeam(context.Background(), fake, "instance", "1", input, map[string]string{"read": "remote_read"}); err == nil || fake.calls != 0 {
			t.Fatal(err, fake.calls)
		}
	}
	if _, err := MaterializeTeam(context.Background(), nil, "instance", "1", teamInput(), nil); err == nil {
		t.Fatal("nil remote")
	}
}
func TestMaterializeTeamPlanConfigSendAndVerify(t *testing.T) {
	team := privateconfig.Team{Name: "Mixed", Agents: []privateconfig.Agent{
		{Name: "manager", Instructions: "Coordinate", Model: "vendor/root"},
		{Name: "coder", Instructions: "Code", Model: "simulated-coder", ModelSource: "chatgpt_plan"},
	}}
	fake := &teamRemote{}
	result, err := MaterializeTeam(context.Background(), fake, "instance", "1", team, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if result.TeamID != "team" || len(fake.agents) != 2 {
		t.Fatal(result, fake.agents)
	}
	ordinaryRaw, err := json.Marshal(fake.agents[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ordinaryRaw), `"config"`) || fake.agents[0].Model != "vendor/root" {
		t.Fatal(string(ordinaryRaw), fake.agents[0])
	}
	if fake.agents[1].Model != "" || fake.agents[1].Config[envai.PlanModelConfigKey] != "simulated-coder" {
		t.Fatal(fake.agents[1])
	}
	planRaw, err := json.Marshal(fake.agents[1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(planRaw), `"config":{"smidja_plan_model":"simulated-coder"}`) {
		t.Fatal(string(planRaw))
	}
	for _, broken := range []*teamRemote{{dropConfig: true}, {wrongConfig: true}} {
		brokenFake := broken
		brokenResult, brokenErr := MaterializeTeam(context.Background(), brokenFake, "instance", "1", team, map[string]string{})
		if brokenErr == nil || !strings.Contains(brokenErr.Error(), "config mismatch") {
			t.Fatalf("expected config mismatch got %v", brokenErr)
		}
		if brokenResult.TeamID != "" || brokenFake.calls != 2 {
			t.Fatalf("claimed team without echo %+v calls=%d", brokenResult, brokenFake.calls)
		}
	}
	ordinaryFake := &teamRemote{dropConfig: true}
	ordinary := privateconfig.Team{Name: "Ordinary", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Work", Model: "vendor/root"}}}
	if _, err := MaterializeTeam(context.Background(), ordinaryFake, "instance", "1", ordinary, map[string]string{}); err != nil {
		t.Fatal("ordinary must not require plan echo", err)
	}
	first := &teamRemote{}
	firstResult, err := MaterializeTeam(context.Background(), first, "instance", "1", team, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	second := &teamRemote{}
	secondResult, err := MaterializeTeam(context.Background(), second, "instance", "1", team, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if firstResult.Digest != secondResult.Digest || first.team.Name != second.team.Name {
		t.Fatal("plan materialization must be idempotent for same revision", firstResult.Digest, secondResult.Digest)
	}
	otherPlan := privateconfig.Team{Name: "Mixed", Agents: []privateconfig.Agent{
		{Name: "manager", Instructions: "Coordinate", Model: "vendor/root"},
		{Name: "coder", Instructions: "Code", Model: "simulated-smidr", ModelSource: "chatgpt_plan"},
	}}
	otherFake := &teamRemote{}
	otherResult, err := MaterializeTeam(context.Background(), otherFake, "instance", "1", otherPlan, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if otherResult.Digest == firstResult.Digest {
		t.Fatal("plan digest must reflect plan model")
	}
}

func TestMaterializeTeamPartialFailure(t *testing.T) {
	for at := 1; at <= 4; at++ {
		fake := &teamRemote{failAt: at}
		result, err := MaterializeTeam(context.Background(), fake, "instance", "1", teamInput(), map[string]string{"read": "remote_read"})
		if err == nil || fake.calls != at || len(result.AgentIDs) != at-1 {
			t.Fatal(result, err, fake.calls)
		}
	}
	for _, fake := range []*teamRemote{{wrongModel: true}, {emptyAgent: true}, {emptyTeam: true}} {
		if _, err := MaterializeTeam(context.Background(), fake, "instance", "1", teamInput(), map[string]string{"read": "remote_read"}); err == nil {
			t.Fatal("invalid remote identity")
		}
	}
}
