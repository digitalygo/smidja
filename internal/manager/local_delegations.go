package manager

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/localworkspace"
	"github.com/digitalygo/smidja/internal/managerstate"
)

const localDelegationAssignTimeout = 15 * time.Minute

type localDelegationRemote interface {
	StartLocalDelegations(ctx context.Context, chatID string, begin envai.LocalDelegationBegin, handler envai.LocalDelegationAssignHandler) (envai.Turn, error)
}

type localDelegationMemberSnapshot struct {
	logicalName  string
	wireName     string
	agentID      string
	source       string
	model        string
	instructions string
	tools        []string
}

type localDelegationTurnRef struct {
	chatID string
	turnID string
}

func (s *Server) markLocalDelegationTurn(sessionID, requestID, chatID, turnID string) {
	if sessionID == "" || requestID == "" || chatID == "" || turnID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.localDelegationTurns == nil {
		s.localDelegationTurns = map[string]localDelegationTurnRef{}
	}
	s.localDelegationTurns[sessionID+":"+requestID] = localDelegationTurnRef{chatID: chatID, turnID: turnID}
}

func (s *Server) isLocalDelegationTurn(chatID, turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ref := range s.localDelegationTurns {
		if ref.chatID == chatID && ref.turnID == turnID {
			return true
		}
	}
	return false
}

func (s *Server) isLocalDelegationSessionTurn(session managerstate.Session) bool {
	if session.Turn == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.localDelegationTurns[session.ID+":"+session.Turn.RequestID]
	return ok
}

func (s *Server) clearLocalDelegationTurn(sessionID, requestID string) {
	s.mu.Lock()
	delete(s.localDelegationTurns, sessionID+":"+requestID)
	s.mu.Unlock()
	s.clearLiveBoundAuthority(sessionID, requestID)
}

type localDelegationSnapshot struct {
	byAgent   map[string]localDelegationMemberSnapshot
	members   []envai.LocalDelegationMember
	rootTools []string
	bound     *localworkspace.Workspace
}

func (s *localDelegationSnapshot) beginMembers() []envai.LocalDelegationMember {
	return append([]envai.LocalDelegationMember(nil), s.members...)
}

func validLocalDelegationDefinitionName(name string) bool {
	if name == "" || name != strings.TrimSpace(name) || len(name) > 255 {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func (s *Server) resolveLocalDelegationSnapshot(ctx context.Context) (*localDelegationSnapshot, bool, error) {
	if s.cfg.LocalFirstTeam == "" || s.cfg.LocalWorkspace == "" {
		return nil, false, nil
	}
	bound, err := s.openLocalFirstWorkspace(true)
	if err != nil {
		return nil, false, errors.New("local workspace is unavailable")
	}
	retained := false
	defer func() {
		if !retained {
			bound.Close()
		}
	}()
	roster, err := s.localFirstRosterAt(ctx, bound.RootPath())
	if err != nil {
		return nil, false, err
	}
	manifest, err := s.loadLocalFirstManifest()
	if err != nil {
		return nil, false, err
	}
	declaredLocal := map[string]bool{}
	for _, agent := range manifest.Agents {
		if agent.Name == roster.RootName {
			continue
		}
		if isLocalPlanSource(agent.ModelSource) {
			declaredLocal[agent.Name] = true
		}
	}
	localMembers := []localFirstMemberRecord{}
	for _, member := range roster.Members {
		if isLocalPlanSource(member.Source) {
			localMembers = append(localMembers, member)
		}
	}
	if len(declaredLocal) == 0 && len(localMembers) == 0 {
		return nil, false, nil
	}
	if s.cfg.LivePlan == nil {
		return nil, false, errors.New("local delegations require an explicitly configured live plan client")
	}
	teamsAgents, _, teamsAvailable, err := s.loadLocalFirstTeams(ctx)
	if err != nil {
		return nil, false, err
	}
	if !teamsAvailable {
		return nil, false, errors.New("local delegations require exact Teams definition metadata")
	}
	for name := range declaredLocal {
		found := false
		for _, member := range localMembers {
			if member.Name == name {
				found = true
				break
			}
		}
		if !found {
			return nil, false, errors.New("local delegation declared member has no exact Teams definition")
		}
	}
	snapshot := &localDelegationSnapshot{byAgent: map[string]localDelegationMemberSnapshot{}, rootTools: append([]string(nil), roster.RootTools...), bound: bound}
	for _, member := range localMembers {
		if member.AgentID == "" || !validLocalDelegationDefinitionName(member.WireName) {
			return nil, false, errors.New("local delegation member has no exact Teams definition name")
		}
		var record *localFirstTeamsAgent
		for index := range teamsAgents {
			if teamsAgents[index].AgentID == member.AgentID {
				record = &teamsAgents[index]
				break
			}
		}
		if record == nil || !record.Valid || !isLocalPlanSource(record.Source) || !localPlanSourcesEquivalent(record.Source, member.Source) || record.Model != member.Model || record.Name != member.WireName {
			return nil, false, errors.New("local delegation member definition does not match the trusted roster")
		}
		if err := s.authorizeLocalModel(ctx, member.Model); err != nil {
			return nil, false, errors.New("local delegation model is not authorized by the live plan catalog")
		}
		if _, exists := snapshot.byAgent[record.Name]; exists {
			return nil, false, errors.New("local delegation definition names must be unique")
		}
		snapshot.byAgent[record.Name] = localDelegationMemberSnapshot{
			logicalName:  member.Name,
			wireName:     record.Name,
			agentID:      member.AgentID,
			source:       canonicalLocalFirstSource(member.Source),
			model:        member.Model,
			instructions: member.Instructions,
			tools:        append([]string(nil), member.Tools...),
		}
		snapshot.members = append(snapshot.members, envai.LocalDelegationMember{Agent: record.Name, Model: member.Model})
	}
	if len(snapshot.byAgent) == 0 {
		return nil, false, errors.New("local delegation members have no exact Teams definition names")
	}
	retained = true
	return snapshot, true, nil
}

func (s *Server) startLocalDelegationTurn(session managerstate.Session, requestID, message string, snapshot *localDelegationSnapshot) (envai.Turn, error) {
	var result envai.Turn
	if snapshot == nil {
		return result, errors.New("local delegation snapshot is required")
	}
	if snapshot.bound == nil {
		return result, errors.New("local workspace is unavailable")
	}
	workspaceTransferred := false
	defer func() {
		if !workspaceTransferred {
			snapshot.bound.Close()
		}
	}()
	remote, ok := s.cfg.Remote.(localDelegationRemote)
	if !ok {
		return result, errors.New("local delegations are unavailable on this Envai remote")
	}
	model := ""
	if session.Turn != nil {
		model = session.Turn.Model
	}
	planCtx, _ := s.planTurnContext(session.ID, requestID)
	authority, authorityErr := s.newLiveBoundAuthority(session.ID, requestID, planCtx)
	if authorityErr != nil {
		s.cancelPlanTurn(session.ID, requestID)
		return result, authorityErr
	}
	handler := func(ctx context.Context, assign envai.LocalDelegationAssign) bool {
		return s.handleLocalDelegationAssign(ctx, session, snapshot, assign)
	}
	begin := envai.LocalDelegationBegin{Message: message, Model: model, Members: snapshot.beginMembers(), TurnProof: authority.proof}
	if s.cfg.LocalDelegationShareFinalResult {
		begin.FinalResult = func(ctx context.Context, assign envai.LocalDelegationAssign) (string, bool) {
			return s.runLocalDelegationAssign(ctx, session, snapshot, assign)
		}
	}
	begin.OnClose = func() {
		s.mu.Lock()
		if authority != nil {
			authority.revoked = true
		}
		s.mu.Unlock()
		s.clearLocalDelegationTurn(session.ID, requestID)
	}
	turn, err := remote.StartLocalDelegations(planCtx, session.ChatID, begin, handler)
	if err != nil {
		s.clearLocalDelegationTurn(session.ID, requestID)
		s.cancelPlanTurn(session.ID, requestID)
		return result, err
	}
	operation := newLocalFirstBoundToolOperationWithWorkspace(s, session.ChatID, turn.TurnID, snapshot.bound, snapshot.rootTools, "")
	workspaceTransferred = true
	if !s.activateLiveBoundAuthority(authority, session.ChatID, turn.TurnID, operation) {
		operation.revokeTurnProof()
		s.clearLocalDelegationTurn(session.ID, requestID)
		s.cancelPlanTurn(session.ID, requestID)
		return result, errors.New("local delegation turn authority is unavailable")
	}
	s.markLocalDelegationTurn(session.ID, requestID, session.ChatID, turn.TurnID)
	return turn, nil
}

func (s *Server) handleLocalDelegationAssign(ctx context.Context, session managerstate.Session, snapshot *localDelegationSnapshot, assign envai.LocalDelegationAssign) bool {
	_, completed := s.runLocalDelegationAssign(ctx, session, snapshot, assign)
	return completed
}

func (s *Server) runLocalDelegationAssign(ctx context.Context, session managerstate.Session, snapshot *localDelegationSnapshot, assign envai.LocalDelegationAssign) (string, bool) {
	if ctx == nil || snapshot == nil || snapshot.bound == nil {
		return "", false
	}
	member, ok := snapshot.byAgent[assign.Agent]
	if !ok {
		return "", false
	}
	if assign.Model == "" || assign.Model != member.model {
		return "", false
	}
	if strings.TrimSpace(assign.Task) == "" || len(assign.Task) > localFirstMaxArgsBytes {
		return "", false
	}
	if localFirstDepth(ctx) >= localFirstMaxDepth {
		return "", false
	}
	childCtx, cancel := context.WithTimeout(ctx, localDelegationAssignTimeout)
	defer cancel()
	member.tools = withoutLocalFirstBashTools(member.tools)
	output, err := s.runLocalFirstChildPinnedWorkspace(withLocalFirstDepth(childCtx, localFirstDepth(ctx)+1), session, member, assign.Task, snapshot.bound)
	if err != nil {
		return "", false
	}
	if strings.TrimSpace(output) == "" {
		return "", false
	}
	requestID := ""
	if session.Turn != nil {
		requestID = session.Turn.RequestID
	}
	if err := s.recordLocalChildResult(session, requestID, member, output); err != nil {
		return "", false
	}
	return output, true
}
