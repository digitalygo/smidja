package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
)

type chatModelCatalog interface {
	ListModels(context.Context) ([]envai.ChatModel, error)
}

type turnModelRemote interface {
	StartTurnWithModel(context.Context, string, string, string) (envai.Turn, error)
}

func (s *Server) chatModelsAPI(w http.ResponseWriter, r *http.Request) {
	response := map[string]any{"models": []envai.ChatModel{}}
	live := s.cfg.LivePlan != nil
	if live {
		response["plan_mode"] = planModeLive
		response["default_source"] = planSourceProject
		entries, catalogErr := s.cfg.LivePlan.Catalog(r.Context())
		if catalogErr == nil {
			cleaned := cleanLiveCatalog(entries)
			response["plan_models"] = s.livePlanModelsList(cleaned)
			if s.ceoPlanModelExplicit && s.cfg.CEOPlanModel != "" && liveCatalogContains(cleaned, s.cfg.CEOPlanModel) {
				response["default_source"] = planSourceChatGPTPlan
				response["default_plan_model"] = s.cfg.CEOPlanModel
			}
		} else {
			response["plan_models"] = []envai.ChatModel{}
		}
	}
	if s.cfg.Remote == nil {
		writeJSON(w, 200, response)
		return
	}
	catalog, catalogOK := s.cfg.Remote.(chatModelCatalog)
	_, turnOK := s.cfg.Remote.(turnModelRemote)
	ordinaryEligible := catalogOK && turnOK
	needCapabilities := ordinaryEligible || s.cfg.ChatGPTPlanSimulation || s.cfg.ChatGPTPlanRelay
	var capabilities envai.Capabilities
	if needCapabilities {
		fetched, err := s.cfg.Remote.Capabilities(r.Context())
		if err != nil {
			if live {
				writeJSON(w, 200, response)
				return
			}
			if ordinaryEligible || s.cfg.ChatGPTPlanSimulation {
				writeJSON(w, 502, map[string]any{"error": "chat model catalog unavailable", "code": "chat_models_unavailable"})
				return
			}
		} else {
			capabilities = fetched
			if s.cfg.ChatGPTPlanRelay && fetched.Has(envai.ClientInferenceRelayFeature) {
				_, response["teams_relay_available"] = s.cfg.Remote.(clientInferenceRemote)
			}
			if s.simulationEligible(capabilities) {
				response["plan_mode"] = planModeSimulation
				response["plan_models"] = s.planModelsList()
				if s.ceoPlanModelExplicit && s.cfg.CEOPlanModel != "" {
					response["default_source"] = "chatgpt_plan"
					response["default_plan_model"] = s.cfg.CEOPlanModel
				} else {
					response["default_source"] = "project"
				}
			}
		}
	}
	if !ordinaryEligible {
		writeJSON(w, 200, response)
		return
	}
	if !capabilities.Has("turn_model_override") || !capabilities.Has("strict_model") {
		writeJSON(w, 200, response)
		return
	}
	models, err := catalog.ListModels(r.Context())
	if err != nil {
		if live {
			writeJSON(w, 200, response)
			return
		}
		writeJSON(w, 502, map[string]any{"error": "chat model catalog unavailable", "code": "chat_models_unavailable"})
		return
	}
	if models == nil {
		models = []envai.ChatModel{}
	}
	response["models"] = models
	writeJSON(w, 200, response)
}

func parseTurnModel(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", errors.New("model must be a non-empty string")
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil {
		return "", errors.New("model must be a non-empty string")
	}
	if err := envai.ValidateTurnModel(model); err != nil {
		return "", errors.New("model must be an exact non-empty model ID")
	}
	return model, nil
}

func (s *Server) isSmidrSession(session managerstate.Session) bool {
	if session.WorkflowTaskID != "" {
		return false
	}
	if session.TeamRef == "" {
		return session.ChatID == "" && session.TeamID == ""
	}
	return session.TeamRef == "ceo" && session.TeamID != "" && session.TeamID == s.cfg.CEOTeamID
}

func allowlistedExplicitModelCode(code string) (string, bool) {
	switch code {
	case "invalid_model", "unknown_model", "model_unavailable", "model_incompatible", "model_catalog_unavailable", "strict_model_unavailable":
		return code, true
	}
	return "", false
}

func allowlistedPlanCode(code string) (string, bool) {
	switch planinference.Kind(code) {
	case planinference.KindSessionUnavailable, planinference.KindModelUnavailable, planinference.KindPlanExhausted, planinference.KindIncompleteResponse, planinference.KindClientUnavailable, planinference.KindMalformedResponse, planinference.KindCancelled, planinference.KindInvalidRequest:
		return code, true
	}
	return "", false
}

func allowlistedTurnCode(code string) (string, bool) {
	if allowlisted, ok := allowlistedExplicitModelCode(code); ok {
		return allowlisted, true
	}
	return allowlistedPlanCode(code)
}

func isPlanOrRelayTurn(turn *managerstate.SessionTurn) bool {
	if turn == nil {
		return false
	}
	return turn.Source == planSourceChatGPTPlan || turn.Relay
}

func sanitizeExplicitTurnReason(err error) string {
	if err == nil {
		return "remote turn admission failed"
	}
	if errors.Is(err, envai.ErrClientInferenceHandshake) {
		return "envai client inference handshake rejected"
	}
	if errors.Is(err, envai.ErrClientInferenceRejected) {
		return "envai client inference rejected"
	}
	var api *envai.APIError
	if errors.As(err, &api) {
		if code, ok := allowlistedTurnCode(api.Code); ok {
			return code
		}
		return "remote turn admission failed"
	}
	if errors.Is(err, envai.ErrUnsupportedFeature) {
		if strings.Contains(err.Error(), envai.ClientInferenceRelayFeature) {
			return envai.ClientInferenceRelayFeature + " unavailable"
		}
		if strings.Contains(err.Error(), clientInferenceSimulationFeature) {
			return clientInferenceSimulationFeature + " unavailable"
		}
		if strings.Contains(err.Error(), "strict_model") && !strings.Contains(err.Error(), "turn_model_override") {
			return "strict_model unavailable"
		}
		return "turn_model_override unavailable"
	}
	if errors.Is(err, envai.ErrContractMismatch) {
		return "envai contract mismatch"
	}
	return "remote turn admission failed"
}

func explicitObserverErrorDetail(err error) string {
	if errors.Is(err, envai.ErrReplayGap) {
		return "envai replay gap or reset"
	}
	if errors.Is(err, envai.ErrStreamInterrupted) {
		return "envai stream interrupted before terminal event"
	}
	if reason := sanitizeExplicitTurnReason(err); reason != "remote turn admission failed" {
		return reason
	}
	return "remote chat stream unavailable"
}

func explicitTurnFailedDetail(data json.RawMessage) string {
	var payload struct {
		Code  string          `json:"code"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &payload); err == nil {
		code := payload.Code
		if code == "" && len(payload.Error) > 0 {
			var nested struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(payload.Error, &nested); err == nil {
				code = nested.Code
			}
		}
		if allowlisted, ok := allowlistedTurnCode(code); ok {
			return allowlisted
		}
	}
	return "unknown native turn failure"
}
