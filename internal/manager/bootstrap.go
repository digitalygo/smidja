package manager

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/machinetools"
	"github.com/digitalygo/smidja/internal/planinference"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type BootstrapRemote interface {
	RegisterTool(context.Context, envai.ToolDefinition) (envai.ToolDefinition, error)
	CreateAgent(context.Context, envai.AgentInput) (envai.AgentDefinition, error)
	CreateTeam(context.Context, envai.TeamInput) (envai.Team, error)
}

type BootstrapResult struct {
	Namespace    string                 `json:"namespace"`
	Model        string                 `json:"model"`
	AgentID      string                 `json:"agent_id,omitempty"`
	TeamID       string                 `json:"team_id,omitempty"`
	ToolIDs      map[string]string      `json:"tool_ids"`
	ToolBindings map[string]ToolBinding `json:"tool_bindings"`
}

type SimulationRemote interface {
	BootstrapRemote
	Capabilities(context.Context) (envai.Capabilities, error)
	ListModels(context.Context) ([]envai.ChatModel, error)
}

type BootstrapSimulationResult struct {
	BootstrapResult
	SimulationTeamID   string            `json:"simulation_team_id,omitempty"`
	SimulationAgentIDs map[string]string `json:"simulation_agent_ids,omitempty"`
	SimulationDigest   string            `json:"simulation_digest,omitempty"`
}

const SimulationTeamRevision = "simulation-v1"

const LocalFirstTeamRevision = "local-first-v1"

type LocalFirstRemote interface {
	RegisterTool(context.Context, envai.ToolDefinition) (envai.ToolDefinition, error)
	CreateAgent(context.Context, envai.AgentInput) (envai.AgentDefinition, error)
	CreateTeam(context.Context, envai.TeamInput) (envai.Team, error)
	Capabilities(context.Context) (envai.Capabilities, error)
	ListModels(context.Context) ([]envai.ChatModel, error)
}

type LocalFirstRosterEntry struct {
	Role        string `json:"role"`
	AgentName   string `json:"agent_name"`
	AgentID     string `json:"agent_id"`
	Model       string `json:"model"`
	ModelSource string `json:"model_source"`
}

type LocalFirstManagerInstructions struct {
	CEOTeamID          string                        `json:"ceo_team_id"`
	ChatGPTPlanEnabled bool                          `json:"chatgpt_plan_enabled"`
	CEOPlanModel       string                        `json:"ceo_plan_model"`
	LocalWorkspace     string                        `json:"local_workspace"`
	ManagedTeamKey     string                        `json:"managed_team_key"`
	PrivateTeamRef     string                        `json:"private_team_ref"`
	ManagedTeams       map[string]privateconfig.Team `json:"managed_teams"`
	ToolBindings       map[string]ToolBinding        `json:"tool_bindings"`
	Notes              []string                      `json:"notes"`
}

type LocalFirstBootstrapResult struct {
	Namespace           string                         `json:"namespace"`
	Revision            string                         `json:"revision"`
	TeamID              string                         `json:"team_id,omitempty"`
	LocalFirstTeamID    string                         `json:"local_first_team_id,omitempty"`
	OrchestratorID      string                         `json:"orchestrator_id,omitempty"`
	AgentIDs            map[string]string              `json:"agent_ids"`
	AgentNames          map[string]string              `json:"agent_names,omitempty"`
	Roster              []LocalFirstRosterEntry        `json:"roster"`
	Digest              string                         `json:"digest,omitempty"`
	ToolIDs             map[string]string              `json:"tool_ids"`
	ToolBindings        map[string]ToolBinding         `json:"tool_bindings"`
	LocalFirstLid       privateconfig.Team             `json:"local_first_lid"`
	ManagerInstructions *LocalFirstManagerInstructions `json:"manager_instructions,omitempty"`
}

var localFirstAllowedNativeTools = map[string]bool{
	"wiki_read":  true,
	"wiki_ls":    true,
	"exa_search": true,
	"calculator": true,
}

var localFirstNativePermissionByTool = map[string]string{
	"wiki_read":  "read",
	"wiki_ls":    "list",
	"exa_search": "websearch",
	"calculator": "calculator",
}

var localFirstRemoteClientTools = map[string]bool{
	"read":       true,
	"list":       true,
	"grep":       true,
	"git_status": true,
	"git_diff":   true,
}

var localFirstLocalWriteTools = map[string]bool{
	"write": true,
	"edit":  true,
}

func hasDuplicate(values []string) bool {
	seen := map[string]bool{}
	for _, value := range values {
		if seen[value] {
			return true
		}
		seen[value] = true
	}
	return false
}

func validateLocalFirstSetupTeam(team privateconfig.Team) error {
	if strings.TrimSpace(team.Name) == "" || len(team.Agents) == 0 {
		return errors.New("local-first Lid requires a name and at least one agent")
	}
	seenNames := map[string]bool{}
	modelSources := map[string]string{}
	hasChatGPTPlan := false
	for _, agent := range team.Agents {
		if strings.TrimSpace(agent.Name) == "" || agent.Name != strings.TrimSpace(agent.Name) || len(agent.Name) > 255 || seenNames[agent.Name] {
			return errors.New("local-first Lid agents require unique exact names")
		}
		seenNames[agent.Name] = true
		if strings.TrimSpace(agent.Instructions) == "" {
			return errors.New("local-first Lid agents require instructions")
		}
		if agent.Model == planinference.SimulatorSmidrModel || agent.Model == planinference.SimulatorCoderModel {
			return errors.New("local-first Lid must not use simulation plan models")
		}
		if err := envai.ValidateTurnModel(agent.Model); err != nil {
			return errors.New("local-first Lid agents require an explicit exact model ID")
		}
		switch agent.ModelSource {
		case planSourceChatGPTPlan:
			hasChatGPTPlan = true
		case planSourceProject:
		default:
			return fmt.Errorf("local-first Lid agent %s requires an explicit model_source of chatgpt_plan or project", agent.Name)
		}
		if existing, ok := modelSources[agent.Model]; ok && existing != agent.ModelSource {
			return fmt.Errorf("local-first Lid model %s must not be used with both chatgpt_plan and project sources", agent.Model)
		}
		modelSources[agent.Model] = agent.ModelSource
		if hasDuplicate(agent.NativeTools) || hasDuplicate(agent.Tools) {
			return errors.New("local-first Lid agent tools must not contain duplicates")
		}
		for _, tool := range agent.NativeTools {
			if !localFirstAllowedNativeTools[tool] {
				return fmt.Errorf("local-first Lid agent %s native tool %s is not allowed", agent.Name, tool)
			}
		}
		for _, tool := range agent.Tools {
			if localFirstRemoteClientTools[tool] {
				continue
			}
			if tool == "bash" && agent.ModelSource == planSourceChatGPTPlan {
				continue
			}
			if localFirstLocalWriteTools[tool] && agent.ModelSource == planSourceChatGPTPlan {
				continue
			}
			return fmt.Errorf("local-first Lid agent %s tool %s is not allowed", agent.Name, tool)
		}
	}
	if !hasChatGPTPlan {
		return errors.New("local-first Lid requires at least one agent with model_source chatgpt_plan")
	}
	return nil
}

func BootstrapLocalFirst(ctx context.Context, remote LocalFirstRemote, namespace string, lid privateconfig.Team) (LocalFirstBootstrapResult, error) {
	result := LocalFirstBootstrapResult{
		Namespace: namespace, Revision: LocalFirstTeamRevision,
		AgentIDs: map[string]string{}, Roster: []LocalFirstRosterEntry{},
		ToolIDs: map[string]string{}, ToolBindings: map[string]ToolBinding{},
		LocalFirstLid: lid,
	}
	if remote == nil || !bootstrapNamespace.MatchString(namespace) {
		return result, errors.New("local-first setup requires a remote and lowercase namespace (1-64 letters/digits/underscores)")
	}
	if err := validateLocalFirstSetupTeam(lid); err != nil {
		return result, err
	}
	hasChatGPTPlan := false
	hasProject := false
	for _, agent := range lid.Agents {
		if agent.ModelSource == planSourceChatGPTPlan {
			hasChatGPTPlan = true
		}
		if agent.ModelSource == planSourceProject {
			hasProject = true
		}
	}
	capabilities, err := remote.Capabilities(ctx)
	if err != nil {
		return result, fmt.Errorf("local-first capability check: %w", err)
	}
	if !capabilities.Has(envai.LocalFirstOperationsFeature) {
		return result, fmt.Errorf("local-first capability %s unavailable", envai.LocalFirstOperationsFeature)
	}
	if hasChatGPTPlan && hasProject && !capabilities.Has(envai.LocalFirstDelegationsFeature) {
		return result, fmt.Errorf("local-first mixed model sources require capabilities %s and %s", envai.LocalFirstOperationsFeature, envai.LocalFirstDelegationsFeature)
	}
	if hasProject {
		models, err := remote.ListModels(ctx)
		if err != nil {
			return result, fmt.Errorf("local-first project model catalog: %w", err)
		}
		catalog := map[string]bool{}
		for _, entry := range models {
			catalog[entry.ID] = true
		}
		for _, agent := range lid.Agents {
			if agent.ModelSource == planSourceProject && !catalog[agent.Model] {
				return result, fmt.Errorf("local-first project model %s for agent %s is not in the server model catalog", agent.Model, agent.Name)
			}
		}
	}
	definitions := map[string]machinetools.Definition{}
	for _, definition := range machinetools.Definitions() {
		definitions[definition.Name] = definition
	}
	selected := []string{}
	seenSelected := map[string]bool{}
	for _, agent := range lid.Agents {
		for _, tool := range agent.Tools {
			if !localFirstRemoteClientTools[tool] {
				continue
			}
			if !seenSelected[tool] {
				seenSelected[tool] = true
				selected = append(selected, tool)
			}
		}
	}
	toolRefs := map[string]string{}
	for _, tool := range selected {
		definition := definitions[tool]
		name := namespace + "_" + tool
		registered, err := remote.RegisterTool(ctx, envai.ToolDefinition{Name: name, Kind: "client", Description: definition.Description, Parameters: definition.Parameters, TimeoutSeconds: 600})
		if err != nil {
			return result, fmt.Errorf("local-first tool %s: %w; partial resources retained, inspect before retry", name, err)
		}
		if registered.ID == "" || registered.Name != name {
			return result, fmt.Errorf("local-first tool %s returned invalid identity; outcome uncertain", name)
		}
		toolRefs[tool] = name
		result.ToolIDs[name] = registered.ID
		result.ToolBindings[name] = ToolBinding{Name: tool}
	}
	materializedTeam := lid
	materializedTeam.Agents = make([]privateconfig.Agent, len(lid.Agents))
	for index, agent := range lid.Agents {
		remoteTools := []string{}
		for _, tool := range agent.Tools {
			if localFirstRemoteClientTools[tool] {
				remoteTools = append(remoteTools, tool)
			}
		}
		agent.Tools = remoteTools
		materializedTeam.Agents[index] = agent
	}
	materialized, err := materializeTeam(ctx, remote, namespace, LocalFirstTeamRevision, materializedTeam, toolRefs, materializationPolicy{allowedNativeTools: localFirstAllowedNativeTools, nativePermissionTools: true, strictToolEcho: true})
	result.AgentIDs = materialized.AgentIDs
	result.AgentNames = materialized.AgentNames
	result.Digest = materialized.Digest
	result.OrchestratorID = materialized.OrchestratorID
	for _, agent := range lid.Agents {
		if id, ok := materialized.AgentIDs[agent.Name]; ok {
			result.Roster = append(result.Roster, LocalFirstRosterEntry{Role: agent.Name, AgentName: materialized.AgentNames[agent.Name], AgentID: id, Model: agent.Model, ModelSource: agent.ModelSource})
		}
	}
	if err != nil {
		return result, fmt.Errorf("local-first Lid: %w", err)
	}
	result.TeamID = materialized.TeamID
	result.LocalFirstTeamID = materialized.TeamID
	managedKey := namespace + "_local_first"
	bindings := map[string]ToolBinding{}
	for name, binding := range result.ToolBindings {
		bindings[name] = binding
	}
	ceoPlanModel := ""
	if lid.Agents[0].ModelSource == planSourceChatGPTPlan {
		ceoPlanModel = lid.Agents[0].Model
	}
	notes := []string{
		"Set ceo_team_id in manager.json to the team_id printed by this setup.",
		"Set chatgpt_plan_enabled to true.",
		"Set local_workspace to an absolute operator-owned workspace path.",
		"Managed path: copy local_first_lid into managed_teams under managed_team_key and set local_first_team to managed_team_key.",
		"Private path: create an owner private team holding the same local_first_lid manifest, use private_team_ref as its reference, and set local_first_team to private_team_ref.",
		"Copy tool_bindings into manager.json.",
		"Server native tools are granted through derived permissions only (wiki_read to read, wiki_ls to list, exa_search to websearch, calculator to calculator) and tools_enabled stays empty for them.",
		"write and edit stay local to chatgpt_plan agents in the configured workspace, are not registered on Teams, and project agents are read-only.",
		"bash stays local to chatgpt_plan agents: it is not registered on Teams and runs only exact operator-allowlisted commands in a rootless sandbox after per-invocation terminal approval when the manager configures local task commands.",
		"This setup grants no shell, cron, or blanket client tools on Teams and makes no provider inference call.",
	}
	if ceoPlanModel != "" {
		notes = append(notes, "Set ceo_plan_model to the root agent plan model.")
	}
	result.ManagerInstructions = &LocalFirstManagerInstructions{
		CEOTeamID:          materialized.TeamID,
		ChatGPTPlanEnabled: true,
		CEOPlanModel:       ceoPlanModel,
		LocalWorkspace:     "/absolute/path/to/the/local/workspace",
		ManagedTeamKey:     managedKey,
		PrivateTeamRef:     "private:" + managedKey,
		ManagedTeams:       map[string]privateconfig.Team{managedKey: lid},
		ToolBindings:       bindings,
		Notes:              notes,
	}
	return result, nil
}

func validateSimulationTeam(team privateconfig.Team) error {
	if strings.TrimSpace(team.Name) == "" || len(team.Agents) != 3 {
		return errors.New("simulation Lid requires a name and exactly three agents (smidr, coder, reviewer)")
	}
	root, coder, reviewer := team.Agents[0], team.Agents[1], team.Agents[2]
	if root.Name != "smidr" || coder.Name != "coder" || reviewer.Name != "reviewer" {
		return errors.New("simulation Lid agents must be exactly smidr, coder, reviewer in that order")
	}
	if root.Model != planinference.SimulatorSmidrModel || root.ModelSource != planSourceChatGPTPlan {
		return errors.New("simulation Lid root must use model simulated-smidr with model_source chatgpt_plan")
	}
	if coder.Model != planinference.SimulatorCoderModel || coder.ModelSource != planSourceChatGPTPlan {
		return errors.New("simulation Lid coder must use model simulated-coder with model_source chatgpt_plan")
	}
	if reviewer.ModelSource != planSourceProject || reviewer.Model == "" || reviewer.Model == planinference.SimulatorSmidrModel || reviewer.Model == planinference.SimulatorCoderModel {
		return errors.New("simulation Lid reviewer must use an explicit provider model with model_source project")
	}
	if err := envai.ValidateTurnModel(reviewer.Model); err != nil {
		return errors.New("simulation Lid reviewer model must be an exact provider model ID")
	}
	for _, agent := range team.Agents {
		if strings.TrimSpace(agent.Instructions) == "" || len(agent.Tools) != 0 {
			return errors.New("simulation Lid agents require instructions and must not enable client-side tools")
		}
	}
	if len(root.NativeTools) != 0 || len(reviewer.NativeTools) != 0 {
		return errors.New("simulation Lid root and reviewer must not enable native tools")
	}
	if len(coder.NativeTools) != 1 || coder.NativeTools[0] != planinference.SimulatorCalculatorTool {
		return errors.New("simulation Lid coder must enable exactly the native calculator tool")
	}
	return nil
}

func BootstrapSimulation(ctx context.Context, remote SimulationRemote, namespace, model string, lid privateconfig.Team, revision string) (BootstrapSimulationResult, error) {
	var result BootstrapSimulationResult
	if err := validateSimulationTeam(lid); err != nil {
		return result, err
	}
	if remote == nil {
		return result, errors.New("simulation bootstrap requires a remote")
	}
	if revision == "" {
		revision = SimulationTeamRevision
	}
	capabilities, err := remote.Capabilities(ctx)
	if err != nil {
		return result, fmt.Errorf("simulation capability check: %w", err)
	}
	if !capabilities.Has(clientInferenceSimulationFeature) {
		return result, fmt.Errorf("simulation capability %s unavailable", clientInferenceSimulationFeature)
	}
	models, err := remote.ListModels(ctx)
	if err != nil {
		return result, fmt.Errorf("simulation reviewer model catalog: %w", err)
	}
	reviewerModel := lid.Agents[2].Model
	found := false
	for _, entry := range models {
		if entry.ID == reviewerModel {
			found = true
		}
	}
	if !found {
		return result, errors.New("simulation reviewer model is not in the server model catalog")
	}
	bootstrap, err := Bootstrap(ctx, remote, namespace, model)
	result.BootstrapResult = bootstrap
	if err != nil {
		return result, err
	}
	materialized, err := materializeTeam(ctx, remote, namespace, revision, lid, map[string]string{}, materializationPolicy{calculatorPermissionAgents: map[string]bool{"smidr": true, "coder": true}})
	if err != nil {
		return result, fmt.Errorf("simulation Lid: %w", err)
	}
	result.SimulationTeamID = materialized.TeamID
	result.SimulationAgentIDs = materialized.AgentIDs
	result.SimulationDigest = materialized.Digest
	return result, nil
}

var bootstrapNamespace = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func Bootstrap(ctx context.Context, remote BootstrapRemote, namespace, model string) (BootstrapResult, error) {
	result := BootstrapResult{Namespace: namespace, Model: model, ToolIDs: map[string]string{}, ToolBindings: map[string]ToolBinding{}}
	if remote == nil || !bootstrapNamespace.MatchString(namespace) || strings.TrimSpace(model) == "" {
		return result, errors.New("bootstrap requires a remote, lowercase namespace (1-64 letters/digits/underscores), and explicit model")
	}
	type bindingDefinition struct {
		definition machinetools.Definition
		binding    ToolBinding
	}
	definitions := make([]bindingDefinition, 0)
	for _, definition := range machinetools.Definitions() {
		definitions = append(definitions, bindingDefinition{definition, ToolBinding{Name: definition.Name}})
	}
	for _, definition := range ManagerToolDefinitions() {
		definitions = append(definitions, bindingDefinition{definition, ToolBinding{Name: "manager." + definition.Name}})
	}
	references := make([]envai.ToolReference, 0, len(definitions))
	for _, entry := range definitions {
		name := namespace + "_" + entry.definition.Name
		registered, err := remote.RegisterTool(ctx, envai.ToolDefinition{Name: name, Kind: "client", Description: entry.definition.Description, Parameters: entry.definition.Parameters, TimeoutSeconds: 600})
		if err != nil {
			return result, fmt.Errorf("bootstrap tool %s: %w; partial resources retained, inspect before retry", name, err)
		}
		if registered.ID == "" || registered.Name != name {
			return result, fmt.Errorf("bootstrap tool %s returned invalid identity; outcome uncertain", name)
		}
		result.ToolIDs[name] = registered.ID
		result.ToolBindings[name] = entry.binding
		references = append(references, envai.ToolReference{Name: name})
	}
	prompt := "You are Smidr, the owner's assistant in Smidja. Coordinate Lid and sequential Verk; do not pretend to execute tools or invent successful results. Start long-running Verk with the supplied tasks_start client tool, then remain available for new requests. Native completion events supply results later. Before reporting a task status, read tasks_get because a newer resume or cancellation may have superseded the event. Read task progress and full outputs with tasks_get. Use clients_list to discover online devices and clients_get to inspect an offline device only when relevant. Never claim an offline device is available. Use the owner's requested device, or ask when ambiguous. Ask for clarification when a Verk is blocked, then resume that task at its blocked phase. Do not replace Verk phases with prompt-only shortcuts. Bash is not a sandbox. Obtain user approval before persistent private Lid or extension changes. Installed package updates do not require a generic approval. Do not request or expose provider credentials. Tools are installation-namespaced; match their descriptions to the actions above."
	agent, err := remote.CreateAgent(ctx, envai.AgentInput{Name: namespace + "_ceo", Description: "Smidr", SystemPrompt: prompt, Model: model, Mode: "primary", ExternalToolsEnabled: references})
	if err != nil {
		return result, fmt.Errorf("bootstrap Smidr: %w; registered tools retained, inspect before retry", err)
	}
	result.AgentID = agent.ID
	if agent.ID == "" || agent.Model != model {
		return result, errors.New("bootstrap Smidr identity/model does not match requested configuration; inspect remote agent")
	}
	team, err := remote.CreateTeam(ctx, envai.TeamInput{Name: namespace + "_ceo", Description: "Smidja personal manager Smidr", OrchestratorID: agent.ID})
	if err != nil {
		return result, fmt.Errorf("bootstrap Lid: %w; created agent and tools retained, inspect before retry", err)
	}
	result.TeamID = team.ID
	if team.ID == "" {
		return result, errors.New("bootstrap Lid returned no ID; outcome uncertain")
	}
	return result, nil
}
