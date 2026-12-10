package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/localworkspace"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
)

const localSmidrSystemPrompt = "You are Smidr, the owner's assistant in Smidja running locally with a live plan model. Answer the user directly. Use only the tools supplied in this local turn and do not claim a tool, task, or remote result exists unless a tool result in this turn shows it. Do not request or expose provider credentials."

type orderedDeltaBuffer struct {
	text strings.Builder
}

func (b *orderedDeltaBuffer) Write(p []byte) (int, error) {
	return b.text.Write(p)
}

func (s *Server) localFirstTurnTools(ctx context.Context, session managerstate.Session, member string, bound *localworkspace.Workspace) ([]agent.Tool, error) {
	if s.localFirstToolsFn != nil {
		return s.localFirstToolsFn(ctx, session, member)
	}
	return s.localFirstToolsForTurn(ctx, session, member, bound)
}

func (s *Server) localPlanClient() agent.Client {
	if s.cfg.LivePlan != nil {
		return s.cfg.LivePlan
	}
	if s.planDriver != nil {
		return s.planDriver
	}
	return nil
}

func (s *Server) authorizeLocalModel(ctx context.Context, model string) error {
	if envai.ValidateTurnModel(model) != nil {
		return planinference.ErrModelUnavailable
	}
	if s.cfg.LivePlan != nil {
		entries, err := s.cfg.LivePlan.Catalog(ctx)
		if err != nil {
			return err
		}
		if !liveCatalogContains(cleanLiveCatalog(entries), model) {
			return planinference.ErrModelUnavailable
		}
		return nil
	}
	if s.planDriver != nil {
		for _, entry := range s.planDriver.Catalog() {
			if entry.Model == model {
				return nil
			}
		}
		return planinference.ErrModelUnavailable
	}
	return errors.New("local plan is not configured")
}

func localHistory(session managerstate.Session, requestID string) ([]*agent.Message, string, error) {
	history := []*agent.Message{}
	prompt := ""
	for _, message := range session.Messages {
		if message.ID == requestID+"-user" {
			prompt = message.Content
			continue
		}
		if !message.LocalInitiated {
			continue
		}
		switch message.Role {
		case "user":
			content, err := json.Marshal(message.Content)
			if err != nil {
				return nil, "", err
			}
			history = append(history, &agent.Message{User: &agent.UserMessage{Role: string(agent.RoleUser), Content: content}})
		case "assistant":
			history = append(history, &agent.Message{Assistant: &agent.AssistantMessage{Role: string(agent.RoleAssistant), StopReason: "stop", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: message.Content}}}})
		}
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, "", planinference.ErrInvalidRequest
	}
	return history, prompt, nil
}

func finalAssistantText(history []*agent.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		message := history[i]
		if message == nil || message.Assistant == nil {
			continue
		}
		var text strings.Builder
		for _, block := range message.Assistant.Content {
			if block.Type == agent.BlockTypeText {
				text.WriteString(block.Text)
			}
		}
		return text.String()
	}
	return ""
}

func (s *Server) runLivePlanTurn(sessionID, requestID string) {
	ctx, cancel := s.planTurnContext(sessionID, requestID)
	defer cancel()
	pause := func(err error) {
		_, _ = s.cfg.Store.PauseSessionTurn(sessionID, requestID, sanitizeLivePlanReason(err))
		s.cancelPlanTurn(sessionID, requestID)
	}
	session, err := s.cfg.Store.GetSession(sessionID)
	if err != nil || !isLivePlanTurn(session.Turn) || session.Turn.RequestID != requestID || session.Turn.Status != "submitting" {
		return
	}
	var bound *localworkspace.Workspace
	if s.localFirstToolsFn == nil && s.cfg.LocalWorkspace != "" && s.cfg.LocalFirstTeam != "" {
		bound, err = s.openLocalFirstWorkspace(true)
		if err != nil {
			pause(errors.New("local workspace is unavailable"))
			return
		}
		defer bound.Close()
	}
	model := session.Turn.Model
	if err := s.authorizeLocalModel(ctx, model); err != nil {
		pause(err)
		return
	}
	tools, err := s.localFirstTurnTools(ctx, session, "", bound)
	if err != nil {
		pause(err)
		return
	}
	defer closeLocalFirstTools(tools)
	history, prompt, err := localHistory(session, requestID)
	if err != nil {
		pause(err)
		return
	}
	deltas := &orderedDeltaBuffer{}
	completed, err := agent.RunTurn(ctx, &agent.LoopDeps{Client: s.cfg.LivePlan, Tools: tools, Stdout: deltas}, model, localSmidrSystemPrompt, history, prompt)
	if err != nil {
		pause(err)
		return
	}
	text := finalAssistantText(completed)
	if strings.TrimSpace(text) == "" {
		pause(planinference.ErrMalformedResponse)
		return
	}
	current, err := s.cfg.Store.GetSession(sessionID)
	if err != nil || !isLivePlanTurn(current.Turn) || current.Turn.RequestID != requestID || current.Turn.Status != "submitting" {
		return
	}
	if _, err := s.cfg.Store.CompleteLocalSessionTurn(sessionID, requestID, text); err != nil {
		pause(err)
		return
	}
	s.cancelPlanTurn(sessionID, requestID)
}

type livePlanRequiredContextKey struct{}

func withLivePlanRequired(ctx context.Context) context.Context {
	return context.WithValue(ctx, livePlanRequiredContextKey{}, true)
}

func livePlanRequired(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	required, _ := ctx.Value(livePlanRequiredContextKey{}).(bool)
	return required
}

type localChildSpec struct {
	member       string
	model        string
	instructions string
	task         string
	pinned       *localDelegationMemberSnapshot
	bound        *localworkspace.Workspace
}

func (s *Server) recordLocalChildResult(session managerstate.Session, requestID string, member localDelegationMemberSnapshot, text string) error {
	if s.cfg.Store == nil {
		return errors.New("local child result store unavailable")
	}
	if _, err := s.cfg.Store.GetSession(session.ID); err != nil {
		return nil
	}
	_, err := s.cfg.Store.RecordLocalChildResult(session.ID, requestID, member.logicalName, member.wireName, member.model, text)
	return err
}

func isLocalFirstNativeToolName(name string) bool {
	for _, definition := range localFirstNativeToolDefinitions {
		if definition.Name == name {
			return true
		}
	}
	return false
}

func localFirstToolsMatchWorkspace(tools []agent.Tool, bound *localworkspace.Workspace) bool {
	if bound == nil {
		return true
	}
	for _, tool := range tools {
		if carried, ok := tool.(localFirstTool); ok && carried.workspace != nil && !carried.workspace.SameRoot(bound) {
			return false
		}
	}
	return true
}

func (s *Server) pinnedLocalFirstTools(ctx context.Context, session managerstate.Session, member localDelegationMemberSnapshot, bound *localworkspace.Workspace) ([]agent.Tool, error) {
	current, err := s.localFirstTurnTools(ctx, session, member.logicalName, bound)
	if err != nil {
		return nil, err
	}
	if !localFirstToolsMatchWorkspace(current, bound) {
		closeLocalFirstTools(current)
		return nil, errors.New("local workspace changed during turn")
	}
	nativeOK := false
	if s.localFirstToolsFn == nil {
		roster, rosterErr := s.localFirstRosterAt(ctx, boundRootPath(bound))
		if rosterErr != nil {
			closeLocalFirstTools(current)
			return nil, rosterErr
		}
		if currentMember, ok := roster.member(member.logicalName); ok && currentMember.AgentID == member.agentID && currentMember.WireName == member.wireName && currentMember.Model == member.model && canonicalLocalFirstSource(currentMember.Source) == canonicalLocalFirstSource(member.source) {
			nativeOK = true
		}
	}
	pinned := make(map[string]bool, len(member.tools))
	for _, name := range member.tools {
		pinned[name] = true
	}
	tools := []agent.Tool{}
	for _, tool := range current {
		if tool == nil {
			continue
		}
		if isLocalFirstNativeToolName(tool.Name()) {
			if nativeOK {
				tools = append(tools, tool)
			}
			continue
		}
		if pinned[tool.Name()] {
			tools = append(tools, tool)
		}
	}
	if len(tools) == 0 {
		closeLocalFirstTools(current)
	}
	return tools, nil
}

func boundRootPath(bound *localworkspace.Workspace) string {
	if bound != nil {
		return bound.RootPath()
	}
	return ""
}

func (s *Server) runLocalFirstChild(ctx context.Context, session managerstate.Session, member, model, instructions, task string) (string, error) {
	return s.runLocalFirstChildSpec(ctx, session, localChildSpec{member: member, model: model, instructions: instructions, task: task})
}

func (s *Server) runLocalFirstChildPinned(ctx context.Context, session managerstate.Session, member localDelegationMemberSnapshot, task string) (string, error) {
	return s.runLocalFirstChildPinnedWorkspace(ctx, session, member, task, nil)
}

func (s *Server) runLocalFirstChildPinnedWorkspace(ctx context.Context, session managerstate.Session, member localDelegationMemberSnapshot, task string, bound *localworkspace.Workspace) (string, error) {
	pinned := member
	pinned.tools = append([]string(nil), member.tools...)
	return s.runLocalFirstChildSpec(ctx, session, localChildSpec{member: member.logicalName, model: member.model, instructions: member.instructions, task: task, pinned: &pinned, bound: bound})
}

func (s *Server) runLocalFirstChildSpec(ctx context.Context, session managerstate.Session, spec localChildSpec) (string, error) {
	if ctx == nil {
		return "", errors.New("local plan child requires a context")
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(err))
	}
	if envai.ValidateTurnModel(spec.model) != nil {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(planinference.ErrModelUnavailable))
	}
	if strings.TrimSpace(spec.task) == "" {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(planinference.ErrInvalidRequest))
	}
	liveFlow := spec.pinned != nil || livePlanRequired(ctx)
	if liveFlow && (spec.model == planinference.SimulatorSmidrModel || spec.model == planinference.SimulatorCoderModel) {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(planinference.ErrModelUnavailable))
	}
	var client agent.Client
	if s.cfg.LivePlan != nil {
		client = s.cfg.LivePlan
	}
	if client == nil && liveFlow {
		return "", errors.New("local plan child: live plan is not configured")
	}
	if client == nil {
		client = s.localPlanClient()
	}
	if client == nil {
		return "", errors.New("local plan child: local plan is not configured")
	}
	if err := s.authorizeLocalModel(ctx, spec.model); err != nil {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(err))
	}
	var tools []agent.Tool
	var err error
	if spec.pinned != nil {
		tools, err = s.pinnedLocalFirstTools(ctx, session, *spec.pinned, spec.bound)
	} else {
		tools, err = s.localFirstTurnTools(ctx, session, spec.member, nil)
	}
	if err != nil {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(err))
	}
	defer closeLocalFirstTools(tools)
	history, err := agent.RunTurn(ctx, &agent.LoopDeps{Client: client, Tools: tools}, spec.model, spec.instructions, nil, spec.task)
	if err != nil {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(err))
	}
	text := finalAssistantText(history)
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("local plan child: %s", sanitizeLivePlanReason(planinference.ErrMalformedResponse))
	}
	return text, nil
}
