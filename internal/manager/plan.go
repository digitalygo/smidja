package manager

import (
	"context"
	"errors"
	"strings"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/planinference"
	"github.com/digitalygo/smidja/internal/privateconfig"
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
	s.mu.Unlock()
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
