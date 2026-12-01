package manager

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type simulationRemoteFake struct {
	features  []string
	models    []envai.ChatModel
	mutations int
	agents    []envai.AgentInput
}

func (f *simulationRemoteFake) RegisterTool(_ context.Context, input envai.ToolDefinition) (envai.ToolDefinition, error) {
	f.mutations++
	input.ID = "id_" + input.Name
	return input, nil
}

func (f *simulationRemoteFake) CreateAgent(_ context.Context, input envai.AgentInput) (envai.AgentDefinition, error) {
	f.mutations++
	f.agents = append(f.agents, input)
	return envai.AgentDefinition{ID: "agent-" + strings.TrimSpace(input.Name) + "-" + string(rune('0'+len(f.agents))), AgentInput: input}, nil
}

func (f *simulationRemoteFake) CreateTeam(_ context.Context, input envai.TeamInput) (envai.Team, error) {
	f.mutations++
	return envai.Team{ID: "team-" + input.Name}, nil
}

func (f *simulationRemoteFake) Capabilities(context.Context) (envai.Capabilities, error) {
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: f.features}, nil
}

func (f *simulationRemoteFake) ListModels(context.Context) ([]envai.ChatModel, error) {
	return f.models, nil
}

func simulationFixtureTeam() privateconfig.Team {
	return privateconfig.Team{Name: "Simulation", Description: "Simulated CEO", Agents: []privateconfig.Agent{
		{Name: "smidr", Instructions: "Coordinate simulated work.", Model: "simulated-smidr", ModelSource: "chatgpt_plan"},
		{Name: "coder", Instructions: "Write the benign simulated example.", Model: "simulated-coder", ModelSource: "chatgpt_plan", NativeTools: []string{"calculator"}},
		{Name: "reviewer", Instructions: "Review the benign simulated example.", Model: "fixture-model", ModelSource: "project"},
	}}
}

func simulationRemote() *simulationRemoteFake {
	return &simulationRemoteFake{features: []string{clientInferenceSimulationFeature}, models: []envai.ChatModel{{ID: "fixture-model", DisplayName: "Fixture"}}}
}

func TestBootstrapSimulationSuccess(t *testing.T) {
	remote := simulationRemote()
	result, err := BootstrapSimulation(context.Background(), remote, "instance", "fixture-model", simulationFixtureTeam(), SimulationTeamRevision)
	if err != nil {
		t.Fatal(err)
	}
	if result.TeamID == "" || result.SimulationTeamID == "" || result.SimulationTeamID == result.TeamID {
		t.Fatalf("teams = %+v", result)
	}
	if len(result.SimulationAgentIDs) != 3 || result.SimulationDigest == "" {
		t.Fatalf("simulation = %+v", result)
	}
	if len(remote.agents) < 4 {
		t.Fatalf("agents = %+v", remote.agents)
	}
	simulated := remote.agents[len(remote.agents)-3:]
	if simulated[0].Config[envai.PlanModelConfigKey] != "simulated-smidr" || simulated[0].Model != "" {
		t.Fatalf("root = %+v", simulated[0])
	}
	if len(simulated[0].Permissions) != 1 || !simulated[0].Permissions["calculator"] || len(simulated[0].ToolsEnabled) != 0 {
		t.Fatalf("root grant = %+v", simulated[0])
	}
	if simulated[1].Config[envai.PlanModelConfigKey] != "simulated-coder" || simulated[1].Model != "" {
		t.Fatalf("coder = %+v", simulated[1])
	}
	if len(simulated[1].Permissions) != 1 || !simulated[1].Permissions["calculator"] {
		t.Fatalf("coder grant = %+v", simulated[1])
	}
	if len(simulated[1].ToolsEnabled) != 1 || simulated[1].ToolsEnabled[0].Name != "calculator" {
		t.Fatalf("coder tools = %+v", simulated[1].ToolsEnabled)
	}
	if simulated[2].Model != "fixture-model" || len(simulated[2].ToolsEnabled) != 0 || len(simulated[2].Permissions) != 0 {
		t.Fatalf("reviewer = %+v", simulated[2])
	}
	for _, agent := range simulated {
		if len(agent.ExternalToolsEnabled) != 0 {
			t.Fatalf("simulated agent must not enable client tools: %+v", agent)
		}
	}
}

func TestBootstrapSimulationRequiresCapabilityBeforeMutation(t *testing.T) {
	remote := simulationRemote()
	remote.features = nil
	if _, err := BootstrapSimulation(context.Background(), remote, "instance", "fixture-model", simulationFixtureTeam(), SimulationTeamRevision); err == nil {
		t.Fatal("missing simulator capability accepted")
	}
	if remote.mutations != 0 {
		t.Fatalf("remote mutated without capability: %d", remote.mutations)
	}
}

func TestBootstrapSimulationReviewerMustBeInCatalogBeforeMutation(t *testing.T) {
	remote := simulationRemote()
	remote.models = []envai.ChatModel{{ID: "other-model", DisplayName: "Other"}}
	if _, err := BootstrapSimulation(context.Background(), remote, "instance", "fixture-model", simulationFixtureTeam(), SimulationTeamRevision); err == nil {
		t.Fatal("non-catalog reviewer accepted")
	}
	if remote.mutations != 0 {
		t.Fatalf("remote mutated before catalog check: %d", remote.mutations)
	}
}

func TestBootstrapSimulationFixtureValidation(t *testing.T) {
	mutations := []func(*privateconfig.Team){
		func(v *privateconfig.Team) { v.Agents[0].Model = "wrong" },
		func(v *privateconfig.Team) { v.Agents[0].ModelSource = "project" },
		func(v *privateconfig.Team) { v.Agents[1].Name = "writer" },
		func(v *privateconfig.Team) { v.Agents[2].Model = "simulated-coder" },
		func(v *privateconfig.Team) { v.Agents[2].ModelSource = "" },
		func(v *privateconfig.Team) { v.Agents[0].NativeTools = []string{"calculator"} },
		func(v *privateconfig.Team) { v.Agents[1].NativeTools = nil },
		func(v *privateconfig.Team) { v.Agents[1].NativeTools = []string{"calculator", "bash"} },
		func(v *privateconfig.Team) { v.Agents[1].Tools = []string{"read"} },
		func(v *privateconfig.Team) { v.Agents = v.Agents[:2] },
	}
	for _, mutate := range mutations {
		team := simulationFixtureTeam()
		mutate(&team)
		remote := simulationRemote()
		if _, err := BootstrapSimulation(context.Background(), remote, "instance", "fixture-model", team, SimulationTeamRevision); err == nil {
			t.Fatalf("invalid fixture accepted: %+v", team)
		}
		if remote.mutations != 0 {
			t.Fatalf("invalid fixture mutated remote: %d", remote.mutations)
		}
	}
	if _, err := BootstrapSimulation(context.Background(), nil, "instance", "fixture-model", simulationFixtureTeam(), SimulationTeamRevision); err == nil {
		t.Fatal("nil remote accepted")
	}
}

func TestBootstrapSimulationCapabilityFailure(t *testing.T) {
	remote := simulationRemote()
	remote.features = []string{"unrelated"}
	_, err := BootstrapSimulation(context.Background(), remote, "instance", "fixture-model", simulationFixtureTeam(), SimulationTeamRevision)
	if err == nil || !strings.Contains(err.Error(), clientInferenceSimulationFeature) {
		t.Fatalf("err = %v", err)
	}
	if remote.mutations != 0 {
		t.Fatalf("mutations = %d", remote.mutations)
	}
}

func TestBootstrapSimulationCatalogFailure(t *testing.T) {
	remote := &failingCatalogRemote{simulationRemoteFake: simulationRemote()}
	if _, err := BootstrapSimulation(context.Background(), remote, "instance", "fixture-model", simulationFixtureTeam(), SimulationTeamRevision); err == nil {
		t.Fatal("catalog failure accepted")
	}
	if remote.mutations != 0 {
		t.Fatalf("mutations = %d", remote.mutations)
	}
}

type failingCatalogRemote struct {
	*simulationRemoteFake
}

func (f *failingCatalogRemote) ListModels(context.Context) ([]envai.ChatModel, error) {
	return nil, errors.New("catalog unavailable")
}
