package manager

import (
	"context"
	"errors"
	"strings"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type LivePlan interface {
	agent.Client
	Catalog(context.Context) ([]planinference.CatalogEntry, error)
}

const (
	planModeLive       = managerstate.PlanModeLive
	planModeRelay      = managerstate.PlanModeRelay
	planModeRelayWrite = managerstate.PlanModeRelayWrite
	planModeSimulation = managerstate.PlanModeSimulation
)

const clientInferenceSimulationFeature = "smidja_client_inference_simulation"

const (
	planSourceProject     = "project"
	planSourceChatGPTPlan = "chatgpt_plan"
)

type clientInferenceRemote interface {
	StartClientInference(context.Context, string, envai.ClientInferenceInput, *planinference.Adapter) (envai.Turn, error)
}

func parsePlanSource(raw string) (string, error) {
	switch raw {
	case "", planSourceProject:
		return planSourceProject, nil
	case planSourceChatGPTPlan:
		return planSourceChatGPTPlan, nil
	default:
		return "", errors.New("source must be project or chatgpt_plan")
	}
}

func (s *Server) planCatalog() []planinference.CatalogEntry {
	if s.planDriver == nil {
		return nil
	}
	return s.planDriver.Catalog()
}

func cleanLiveCatalog(entries []planinference.CatalogEntry) []planinference.CatalogEntry {
	cleaned := []planinference.CatalogEntry{}
	seen := map[string]bool{}
	for _, entry := range entries {
		if envai.ValidateTurnModel(entry.Model) != nil || seen[entry.Model] {
			continue
		}
		seen[entry.Model] = true
		cleaned = append(cleaned, entry)
	}
	return cleaned
}

func liveCatalogContains(entries []planinference.CatalogEntry, model string) bool {
	if envai.ValidateTurnModel(model) != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Model == model {
			return true
		}
	}
	return false
}

func (s *Server) livePlanModelsList(entries []planinference.CatalogEntry) []envai.ChatModel {
	models := []envai.ChatModel{}
	for _, entry := range entries {
		models = append(models, envai.ChatModel{ID: entry.Model, DisplayName: entry.Model})
	}
	return models
}

func isLivePlanTurn(turn *managerstate.SessionTurn) bool {
	return turn.IsLivePlan()
}

func sanitizeLivePlanReason(err error) string {
	if err == nil {
		return "local plan turn failed"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return string(planinference.KindCancelled)
	}
	var planErr *planinference.Error
	if errors.As(err, &planErr) {
		if code, ok := allowlistedPlanCode(string(planErr.Kind())); ok {
			return code
		}
	}
	var classifier planinference.ErrorClassifier
	if errors.As(err, &classifier) {
		if code, ok := allowlistedPlanCode(string(classifier.PlanErrorKind())); ok {
			return code
		}
	}
	return "local plan turn failed"
}

func (s *Server) isPlanCatalogModel(model string) bool {
	for _, entry := range s.planCatalog() {
		if entry.Model == model {
			return true
		}
	}
	return false
}

func (s *Server) planModelsList() []envai.ChatModel {
	models := []envai.ChatModel{}
	for _, entry := range s.planCatalog() {
		display := entry.Model
		switch entry.Model {
		case planinference.SimulatorSmidrModel:
			display = "Simulated Smidr"
		case planinference.SimulatorCoderModel:
			display = "Simulated Coder"
		}
		models = append(models, envai.ChatModel{ID: entry.Model, DisplayName: display})
	}
	return models
}

func (s *Server) simulationEligible(capabilities envai.Capabilities) bool {
	if !s.cfg.ChatGPTPlanSimulation || s.planAdapter == nil {
		return false
	}
	if _, ok := s.cfg.Remote.(clientInferenceRemote); !ok {
		return false
	}
	return capabilities.Has(clientInferenceSimulationFeature)
}

func (s *Server) planTurnContext(sessionID, requestID string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(s.ctx)
	key := sessionID + ":" + requestID
	s.mu.Lock()
	if s.planTurns == nil {
		s.planTurns = map[string]context.CancelFunc{}
	}
	if previous, ok := s.planTurns[key]; ok && previous != nil {
		previous()
	}
	s.planTurns[key] = cancel
	s.mu.Unlock()
	return ctx, cancel
}

func (s *Server) cancelPlanTurn(sessionID, requestID string) {
	key := sessionID + ":" + requestID
	s.mu.Lock()
	cancel, ok := s.planTurns[key]
	if ok {
		delete(s.planTurns, key)
	}
	s.mu.Unlock()
	s.clearLocalDelegationTurn(sessionID, requestID)
	if ok && cancel != nil {
		cancel()
	}
}

func (s *Server) cancelPlanTurnForSession(sessionID string) {
	prefix := sessionID + ":"
	s.mu.Lock()
	var cancels []context.CancelFunc
	for key, cancel := range s.planTurns {
		if strings.HasPrefix(key, prefix) {
			cancels = append(cancels, cancel)
			delete(s.planTurns, key)
		}
	}
	for key := range s.localDelegationTurns {
		if strings.HasPrefix(key, prefix) {
			delete(s.localDelegationTurns, key)
		}
	}
	s.mu.Unlock()
	s.clearLiveBoundAuthoritiesForSession(sessionID)
	for _, cancel := range cancels {
		if cancel != nil {
			cancel()
		}
	}
}

func teamHasPlanSource(team privateconfig.Team) bool {
	for _, agent := range team.Agents {
		if agent.EffectiveModelSource() == planSourceChatGPTPlan {
			return true
		}
	}
	return false
}

func validateManagedTeams(teams map[string]privateconfig.Team) error {
	for id, team := range teams {
		if id == "" || id != strings.TrimSpace(id) || strings.Contains(id, "/") || strings.HasPrefix(id, "private:") || strings.HasPrefix(id, "client:") {
			return errors.New("managed_teams keys must be stable non-empty IDs without path or reserved prefixes")
		}
		if strings.TrimSpace(team.Name) == "" || len(team.Agents) == 0 {
			return errors.New("managed team name and agents required")
		}
		seen := map[string]bool{}
		for _, agent := range team.Agents {
			if strings.TrimSpace(agent.Name) == "" || seen[agent.Name] {
				return errors.New("managed team agent names must be present and unique")
			}
			seen[agent.Name] = true
			switch agent.ModelSource {
			case "", planSourceProject, planSourceChatGPTPlan:
			default:
				return errors.New("managed team agent model_source must be project or chatgpt_plan")
			}
			if strings.TrimSpace(agent.Model) == "" || strings.TrimSpace(agent.Instructions) == "" {
				return errors.New("managed team agents require explicit models and instructions")
			}
			if agent.EffectiveModelSource() == planSourceChatGPTPlan {
				if err := envai.ValidateTurnModel(agent.Model); err != nil {
					return errors.New("managed team plan agent model must be an exact plan model ID")
				}
			}
		}
	}
	return nil
}
