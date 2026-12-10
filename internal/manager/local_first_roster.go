package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/localworkspace"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

const localFirstWireSourceClient = "client"

var localFirstSafeSandboxTools = map[string]bool{
	"read":       true,
	"list":       true,
	"grep":       true,
	"git_status": true,
	"git_diff":   true,
	"write":      true,
	"edit":       true,
}

type localFirstTeamMetadataRemote interface {
	GetTeam(context.Context, string) (envai.TeamDetail, error)
	GetAgent(context.Context, string) (envai.AgentDefinition, error)
}

type localFirstMemberRecord struct {
	Name           string
	WireName       string
	AgentID        string
	Model          string
	Source         string
	ManifestModel  string
	ManifestSource string
	Instructions   string
	Tools          []string
}

type localFirstRoster struct {
	Workspace    string
	RootName     string
	RootWireName string
	RootTools    []string
	Members      []localFirstMemberRecord
}

func (r *localFirstRoster) member(name string) (localFirstMemberRecord, bool) {
	for _, candidate := range r.Members {
		if candidate.Name == name {
			return candidate, true
		}
	}
	return localFirstMemberRecord{}, false
}

func (s *Server) localFirstConfigured() bool {
	return s.cfg.LocalFirstTeam != "" || s.cfg.LocalWorkspace != ""
}

func resolveLocalFirstWorkspace(value string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) || !filepath.IsAbs(value) {
		return "", errors.New("local workspace must be an absolute configured path")
	}
	cleaned := filepath.Clean(value)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("local workspace is unavailable: %w", err)
	}
	if resolved == string(filepath.Separator) {
		return "", errors.New("local workspace must not be the filesystem root")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("local workspace is unavailable: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("local workspace must be a directory")
	}
	return resolved, nil
}

func (s *Server) loadLocalFirstManifest() (privateconfig.Team, error) {
	ref := s.cfg.LocalFirstTeam
	if team, ok := s.cfg.ManagedTeams[ref]; ok {
		return validateLocalFirstManifest(team)
	}
	if strings.HasPrefix(ref, "private:") {
		if s.cfg.Private == nil {
			return privateconfig.Team{}, errors.New("owner-personal roster unavailable")
		}
		entity, err := s.cfg.Private.Get(ref)
		if err != nil {
			return privateconfig.Team{}, err
		}
		if entity.Kind != "team" || entity.ArchivedAt != nil {
			return privateconfig.Team{}, errors.New("owner-personal roster unavailable")
		}
		var team privateconfig.Team
		if err := json.Unmarshal(entity.Payload, &team); err != nil {
			return privateconfig.Team{}, err
		}
		return validateLocalFirstManifest(team)
	}
	return privateconfig.Team{}, errors.New("local-first roster must be a managed team or owner-personal reference")
}

func validateLocalFirstManifest(team privateconfig.Team) (privateconfig.Team, error) {
	if len(team.Agents) == 0 {
		return team, errors.New("local-first roster has no agents")
	}
	seen := map[string]bool{}
	for _, agent := range team.Agents {
		if strings.TrimSpace(agent.Name) == "" || agent.Name != strings.TrimSpace(agent.Name) {
			return team, errors.New("local-first roster agents require exact names")
		}
		if seen[agent.Name] {
			return team, errors.New("local-first roster agent names must be unique")
		}
		seen[agent.Name] = true
		if strings.TrimSpace(agent.Instructions) == "" {
			return team, errors.New("local-first roster agents require instructions")
		}
		switch agent.ModelSource {
		case "", planSourceProject, planSourceChatGPTPlan:
		default:
			return team, errors.New("local-first roster agent has an invalid model source")
		}
	}
	return team, nil
}

type localFirstTeamsAgent struct {
	AgentID    string
	Name       string
	MemberName string
	Role       string
	Model      string
	Source     string
	Valid      bool
}

func (r localFirstTeamsAgent) matches(name string) bool {
	return r.Role == name || r.MemberName == name || r.Name == name
}

func canonicalLocalFirstSource(source string) string {
	if source == localFirstWireSourceClient {
		return planSourceChatGPTPlan
	}
	return source
}

func isLocalPlanSource(source string) bool {
	return source == planSourceChatGPTPlan || source == localFirstWireSourceClient
}

func localPlanSourcesEquivalent(a, b string) bool {
	return a == b || (isLocalPlanSource(a) && isLocalPlanSource(b))
}

func resolveLocalFirstTeamsAgent(definition envai.AgentDefinition) localFirstTeamsAgent {
	record := localFirstTeamsAgent{AgentID: definition.ID, Name: definition.Name}
	sourceValue, hasSource := definition.Config["source"]
	clientValue, hasClient := definition.Config["client_model"]
	planValue, hasPlan := definition.Config[envai.PlanModelConfigKey]
	explicitSource := ""
	if hasSource {
		source, ok := sourceValue.(string)
		if !ok {
			return record
		}
		switch source {
		case planSourceProject, planSourceChatGPTPlan:
			explicitSource = source
		case localFirstWireSourceClient:
			explicitSource = planSourceChatGPTPlan
		default:
			return record
		}
	}
	inferredSource := planSourceProject
	record.Model = definition.Model
	if hasPlan || hasClient {
		inferredSource = planSourceChatGPTPlan
		record.Model = ""
	}
	if hasPlan {
		model, ok := planValue.(string)
		if !ok || model == "" {
			return record
		}
		record.Model = model
	}
	if hasClient {
		model, ok := clientValue.(string)
		if !ok || model == "" {
			return record
		}
		if hasPlan && record.Model != model {
			return record
		}
		record.Model = model
	}
	if explicitSource != "" && explicitSource != inferredSource {
		return record
	}
	record.Source = inferredSource
	if envai.ValidateTurnModel(record.Model) != nil {
		return record
	}
	record.Valid = true
	return record
}

func (s *Server) loadLocalFirstTeams(ctx context.Context) ([]localFirstTeamsAgent, string, bool, error) {
	if s.cfg.CEOTeamID == "" {
		return nil, "", false, nil
	}
	remote, ok := s.cfg.Remote.(localFirstTeamMetadataRemote)
	if !ok {
		return nil, "", false, nil
	}
	team, err := remote.GetTeam(ctx, s.cfg.CEOTeamID)
	if err != nil {
		return nil, "", false, err
	}
	agents := []localFirstTeamsAgent{}
	seen := map[string]bool{}
	load := func(agentID, role, memberName string) error {
		if agentID == "" || seen[agentID] {
			return nil
		}
		seen[agentID] = true
		definition, err := remote.GetAgent(ctx, agentID)
		if err != nil {
			return err
		}
		record := resolveLocalFirstTeamsAgent(definition)
		record.Role = role
		record.MemberName = memberName
		agents = append(agents, record)
		return nil
	}
	for _, member := range team.Members {
		if err := load(member.AgentDefinitionID, member.Role, member.Name); err != nil {
			return nil, "", false, err
		}
	}
	if err := load(team.OrchestratorID, "", ""); err != nil {
		return nil, "", false, err
	}
	return agents, team.OrchestratorID, true, nil
}

func localFirstManifestMatchesPersisted(agent privateconfig.Agent, record localFirstTeamsAgent) bool {
	if !record.Valid {
		return false
	}
	if agent.ModelSource == "" {
		return agent.Model != "" && agent.Model == record.Model
	}
	if isLocalPlanSource(agent.ModelSource) {
		return isLocalPlanSource(record.Source) && agent.Model == record.Model
	}
	return agent.ModelSource == canonicalLocalFirstSource(record.Source) && agent.Model == record.Model
}

func validLocalFirstDefinitionName(name string) bool {
	if name == "" || len(name) > 128 || name != strings.TrimSpace(name) {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func localFirstWireNameAmbiguous(roster *localFirstRoster, member localFirstMemberRecord) bool {
	if roster == nil || member.WireName == "" {
		return false
	}
	count := 0
	for _, candidate := range roster.Members {
		if candidate.WireName != "" && candidate.WireName == member.WireName {
			count++
		}
	}
	return count > 1
}

func localFirstDelegateRoute(source string) (string, bool, bool) {
	switch canonicalLocalFirstSource(source) {
	case planSourceChatGPTPlan:
		return localFirstWireSourceClient, true, true
	case planSourceProject:
		return planSourceProject, false, true
	default:
		return "", false, false
	}
}

func withoutLocalFirstWriteTools(tools []string) []string {
	filtered := []string{}
	for _, tool := range tools {
		if !localFirstLocalWriteTools[tool] {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func (s *Server) localFirstSandboxToolName(candidate string) (string, bool) {
	if candidate == "bash" {
		return "", false
	}
	if localFirstSafeSandboxTools[candidate] {
		return candidate, true
	}
	if binding, ok := s.cfg.ToolBindings[candidate]; ok && binding.ClientID == "" && localFirstSafeSandboxTools[binding.Name] {
		return binding.Name, true
	}
	return "", false
}

func (s *Server) localFirstApprovedTools(agent privateconfig.Agent) []string {
	approved := []string{}
	seen := map[string]bool{}
	for _, candidate := range agent.Tools {
		if candidate == "bash" {
			if agent.ModelSource == planSourceChatGPTPlan && s.localTasksEnabled() && !seen["bash"] {
				seen["bash"] = true
				approved = append(approved, "bash")
			}
			continue
		}
		name, ok := s.localFirstSandboxToolName(candidate)
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		approved = append(approved, name)
	}
	return approved
}

func (s *Server) openLocalFirstWorkspace(readOnly bool) (*localworkspace.Workspace, error) {
	if approved := s.cfg.ApprovedLocalWorkspace; approved != nil {
		return approved.Reopen(readOnly)
	}
	return localworkspace.Open(s.cfg.LocalWorkspace, readOnly)
}

func (s *Server) localFirstRoster(ctx context.Context) (*localFirstRoster, error) {
	workspace, err := resolveLocalFirstWorkspace(s.cfg.LocalWorkspace)
	if err != nil {
		return nil, err
	}
	return s.localFirstRosterAt(ctx, workspace)
}

func (s *Server) localFirstRosterAt(ctx context.Context, workspace string) (*localFirstRoster, error) {
	manifest, err := s.loadLocalFirstManifest()
	if err != nil {
		return nil, err
	}
	teamsAgents, orchestratorID, teamsAvailable, err := s.loadLocalFirstTeams(ctx)
	if err != nil {
		return nil, err
	}
	rootIndex := 0
	rootWireName := ""
	rootSource := manifest.Agents[0].EffectiveModelSource()
	if teamsAvailable && orchestratorID != "" {
		for _, record := range teamsAgents {
			if record.AgentID != orchestratorID {
				continue
			}
			rootWireName = record.Name
			for index, agent := range manifest.Agents {
				if record.matches(agent.Name) {
					rootIndex = index
					rootSource = agent.EffectiveModelSource()
					if record.Valid {
						rootSource = record.Source
					}
				}
			}
		}
	}
	rootTools := s.localFirstApprovedTools(manifest.Agents[rootIndex])
	if rootSource != planSourceChatGPTPlan {
		rootTools = withoutLocalFirstWriteTools(rootTools)
		rootTools = withoutLocalFirstBashTools(rootTools)
	}
	roster := &localFirstRoster{Workspace: workspace, RootName: manifest.Agents[rootIndex].Name, RootWireName: rootWireName, RootTools: rootTools}
	for index, agent := range manifest.Agents {
		if index == rootIndex {
			continue
		}
		model := agent.Model
		source := agent.EffectiveModelSource()
		agentID := ""
		wireName := ""
		if teamsAvailable {
			matched := false
			exact := false
			for _, record := range teamsAgents {
				if record.AgentID == orchestratorID {
					continue
				}
				if !record.matches(agent.Name) {
					continue
				}
				matched = true
				agentID = record.AgentID
				wireName = record.Name
				if !record.Valid || !localFirstManifestMatchesPersisted(agent, record) {
					model = ""
					break
				}
				exact = true
				model = record.Model
				source = record.Source
				break
			}
			if isLocalPlanSource(agent.ModelSource) && !exact {
				return nil, errors.New("local-first declared local member has no exact Teams definition")
			}
			if !matched {
				continue
			}
		}
		if envai.ValidateTurnModel(model) != nil {
			continue
		}
		if source != planSourceProject && source != planSourceChatGPTPlan {
			continue
		}
		memberTools := s.localFirstApprovedTools(agent)
		if source != planSourceChatGPTPlan {
			memberTools = withoutLocalFirstWriteTools(memberTools)
			memberTools = withoutLocalFirstBashTools(memberTools)
		}
		roster.Members = append(roster.Members, localFirstMemberRecord{
			Name:           agent.Name,
			WireName:       wireName,
			AgentID:        agentID,
			Model:          model,
			Source:         source,
			ManifestModel:  agent.Model,
			ManifestSource: agent.EffectiveModelSource(),
			Instructions:   agent.Instructions,
			Tools:          memberTools,
		})
	}
	return roster, nil
}
