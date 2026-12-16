package manager

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
)

func (s *Server) requireTeamsRelay(ctx context.Context) error {
	if !s.cfg.ChatGPTPlanRelay || s.cfg.LivePlan == nil || s.cfg.LocalWorkspace == "" || s.cfg.LocalFirstTeam == "" {
		return errors.New("Teams inference relay requires a local plan and an approved workspace and team")
	}
	if _, ok := s.cfg.Remote.(clientInferenceRemote); !ok {
		return fmt.Errorf("%w: %s", envai.ErrUnsupportedFeature, envai.ClientInferenceRelayFeature)
	}
	if _, ok := s.cfg.Remote.(chatStreamRemote); !ok {
		return errors.New("Teams inference relay requires a native chat event stream")
	}
	capabilities, err := s.cfg.Remote.Capabilities(ctx)
	if err != nil || !capabilities.Has(envai.ClientInferenceRelayFeature) {
		return fmt.Errorf("%w: %s", envai.ErrUnsupportedFeature, envai.ClientInferenceRelayFeature)
	}
	return nil
}

func (s *Server) startTeamsRelay(session managerstate.Session, requestID, message string) (envai.Turn, error) {
	ctx, _ := s.planTurnContext(session.ID, requestID)
	if err := s.requireTeamsRelay(ctx); err != nil {
		return envai.Turn{}, err
	}
	adapter, err := planinference.NewAuthenticatedDriver(s.cfg.LivePlan, []planinference.CatalogEntry{{Model: session.Turn.Model}})
	if err != nil {
		return envai.Turn{}, err
	}
	allowWrite := session.Turn.PlanMode == planModeRelayWrite
	workspace, err := s.openLocalFirstWorkspace(!allowWrite)
	if err != nil {
		return envai.Turn{}, err
	}
	transferred := false
	defer func() {
		if !transferred {
			workspace.Close()
		}
	}()
	policy, err := s.teamsRelayRootPolicy(ctx, workspace.RootPath())
	if err != nil {
		return envai.Turn{}, err
	}
	authority, err := s.newLiveBoundAuthority(session.ID, requestID, ctx)
	if err != nil {
		return envai.Turn{}, err
	}
	remote := s.cfg.Remote.(clientInferenceRemote)
	turn, err := remote.StartClientInference(ctx, session.ChatID, envai.ClientInferenceInput{
		Live: true, RootSource: planSourceChatGPTPlan, RootModel: session.Turn.Model, Message: message, TurnProof: authority.proof, ClientTools: s.teamsRelayToolNames(policy, allowWrite),
		OnClose: func() {
			s.mu.Lock()
			authority.revoked = true
			s.mu.Unlock()
			s.clearLocalDelegationTurn(session.ID, requestID)
		},
	}, adapter)
	if err != nil {
		return envai.Turn{}, err
	}
	operation := newLocalFirstBoundToolOperationWithWorkspace(s, session.ChatID, turn.TurnID, workspace, policy, "")
	operation.teamsRelay = true
	operation.allowRelayWrite = allowWrite
	if !s.activateLiveBoundAuthority(authority, session.ChatID, turn.TurnID, operation) {
		operation.revokeTurnProof()
		return envai.Turn{}, errors.New("Teams inference relay turn authority is unavailable")
	}
	transferred = true
	s.markLocalDelegationTurn(session.ID, requestID, session.ChatID, turn.TurnID)
	return turn, nil
}

func (s *Server) teamsRelayRootPolicy(ctx context.Context, workspace string) ([]string, error) {
	roster, err := s.localFirstRosterAt(ctx, workspace)
	if err != nil {
		return nil, err
	}
	manifest, err := s.loadLocalFirstManifest()
	if err != nil {
		return nil, err
	}
	for _, candidate := range manifest.Agents {
		if candidate.Name == roster.RootName {
			return s.localFirstApprovedTools(candidate), nil
		}
	}
	return nil, errors.New("Teams inference relay root missing from approved local roster")
}

func (s *Server) teamsRelayToolNames(rootPolicy []string, allowWrite bool) []string {
	tools := []string{}
	for name, binding := range s.cfg.ToolBindings {
		if binding.ClientID == "" && teamsRelayAllowsLocalTool(binding.Name, allowWrite) && localFirstPolicyAllows(rootPolicy, binding.Name) {
			tools = append(tools, name)
		}
	}
	sort.Strings(tools)
	return tools
}

func isTeamsRelayTurn(turn *managerstate.SessionTurn) bool {
	return turn != nil && (turn.PlanMode == planModeRelay || turn.PlanMode == planModeRelayWrite)
}

func teamsRelayAllowsLocalTool(name string, allowWrite bool) bool {
	return localFirstReviewerTools[name] || allowWrite && (name == "write" || name == "edit")
}

type scopedTeamsToolRemote interface {
	VerifyScopedToolRequest(context.Context, envai.Event) (envai.ToolRequest, error)
}

func (s *Server) handleTeamsRelayTool(ctx context.Context, event envai.Event) error {
	if s.workflowToolCancelled(event.ChatID) {
		return errors.New("cancellation forbids further relay tools")
	}
	remote, ok := s.cfg.Remote.(scopedTeamsToolRemote)
	if !ok {
		return errors.New("scoped relay tool signature verification unavailable")
	}
	request, err := remote.VerifyScopedToolRequest(ctx, event)
	if err != nil {
		return err
	}
	return s.executeVerifiedTool(withSignedToolBound(ctx), event, request)
}
