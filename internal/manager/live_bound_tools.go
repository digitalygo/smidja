package manager

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/machinetools"
)

type liveBoundGrant struct {
	op    *localFirstBoundToolOperation
	proof string
}

type liveBoundAuthority struct {
	sessionID string
	requestID string
	chatID    string
	turnID    string
	proof     string
	proofHash [sha256.Size]byte
	op        *localFirstBoundToolOperation
	ctx       context.Context
	revoked   bool
}

func newLiveBoundProof() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", errors.New("turn proof generation failed")
	}
	return hex.EncodeToString(raw), nil
}

func liveBoundProofHash(proof string) [sha256.Size]byte {
	return sha256.Sum256([]byte(proof))
}

func (s *Server) newLiveBoundAuthority(sessionID, requestID string, ctx context.Context) (*liveBoundAuthority, error) {
	proof, err := newLiveBoundProof()
	if err != nil {
		return nil, err
	}
	return &liveBoundAuthority{sessionID: sessionID, requestID: requestID, proof: proof, proofHash: liveBoundProofHash(proof), ctx: ctx}, nil
}

func (s *Server) activateLiveBoundAuthority(authority *liveBoundAuthority, chatID, turnID string, op *localFirstBoundToolOperation) bool {
	if authority == nil || chatID == "" || turnID == "" || op == nil || op.pinnedWorkspace() == nil || !op.bindTurnProof(authority.proof) {
		return false
	}
	s.mu.Lock()
	if authority.revoked {
		s.mu.Unlock()
		return false
	}
	if authority.ctx != nil && authority.ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	authority.chatID = chatID
	authority.turnID = turnID
	authority.op = op
	if s.liveBoundTurns == nil {
		s.liveBoundTurns = map[string]*liveBoundAuthority{}
	}
	key := authority.sessionID + ":" + authority.requestID
	var replaced *localFirstBoundToolOperation
	if previous, ok := s.liveBoundTurns[key]; ok && previous != nil && previous != authority {
		previous.revoked = true
		replaced = previous.op
	}
	s.liveBoundTurns[key] = authority
	s.mu.Unlock()
	if replaced != nil && replaced != op {
		replaced.revokeTurnProof()
	}
	return true
}

func (s *Server) clearLiveBoundAuthority(sessionID, requestID string) {
	if sessionID == "" || requestID == "" {
		return
	}
	s.mu.Lock()
	key := sessionID + ":" + requestID
	var op *localFirstBoundToolOperation
	if authority, ok := s.liveBoundTurns[key]; ok && authority != nil {
		authority.revoked = true
		op = authority.op
		delete(s.liveBoundTurns, key)
	}
	s.mu.Unlock()
	if op != nil {
		op.revokeTurnProof()
	}
}

func (s *Server) clearLiveBoundAuthoritiesForSession(sessionID string) {
	s.mu.Lock()
	ops := []*localFirstBoundToolOperation{}
	for key, authority := range s.liveBoundTurns {
		if authority == nil || authority.sessionID != sessionID {
			continue
		}
		authority.revoked = true
		if authority.op != nil {
			ops = append(ops, authority.op)
		}
		delete(s.liveBoundTurns, key)
	}
	s.mu.Unlock()
	for _, op := range ops {
		op.revokeTurnProof()
	}
}

func (s *Server) resolveLiveBoundAuthority(chatID, turnID string) *liveBoundGrant {
	return s.resolveLiveBoundAuthorityForSession("", chatID, turnID)
}

func (s *Server) resolveLiveBoundAuthorityForSession(sessionID, chatID, turnID string) *liveBoundGrant {
	if chatID == "" || turnID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, authority := range s.liveBoundTurns {
		if authority == nil || authority.revoked || authority.chatID != chatID || authority.turnID != turnID || authority.op == nil || authority.proof == "" {
			continue
		}
		if sessionID != "" && authority.sessionID != sessionID {
			continue
		}
		if authority.ctx != nil && authority.ctx.Err() != nil {
			continue
		}
		if authority.op.chatID != chatID || authority.op.turnID != turnID || !authority.op.turnProofBound() || authority.op.pinnedWorkspace() == nil {
			continue
		}
		candidate := liveBoundProofHash(authority.proof)
		if subtle.ConstantTimeCompare(candidate[:], authority.proofHash[:]) != 1 {
			continue
		}
		return &liveBoundGrant{op: authority.op, proof: authority.proof}
	}
	return nil
}

func (authority *liveBoundAuthority) matchesProof(proof string) bool {
	if authority == nil || proof == "" {
		return false
	}
	candidate := liveBoundProofHash(proof)
	return subtle.ConstantTimeCompare(candidate[:], authority.proofHash[:]) == 1
}

func (grant *liveBoundGrant) execute(ctx context.Context, request envai.ToolRequest) machinetools.Result {
	if grant == nil || grant.op == nil {
		return machinetools.Result{Error: "tool is not approved for this live turn"}
	}
	encoded, isError := grant.op.execute(ctx, request)
	var result machinetools.Result
	if err := json.Unmarshal([]byte(encoded), &result); err != nil {
		return machinetools.Result{Error: "tool result could not be encoded"}
	}
	if isError {
		result.OK = false
	}
	return result
}

func (s *Server) livePlanEnabled() bool {
	return s.cfg.LivePlan != nil
}

func (s *Server) liveManagerGateActive() bool {
	return s.livePlanEnabled() || s.localFirstConfigured()
}

func liveBoundToolAllowed(binding ToolBinding, grant *liveBoundGrant) bool {
	if grant == nil || grant.op == nil || binding.ClientID != "" || !teamsRelayAllowsLocalTool(binding.Name, grant.op.allowRelayWrite) {
		return false
	}
	if !grant.op.turnProofBound() || grant.op.pinnedWorkspace() == nil {
		return false
	}
	return localFirstPolicyAllows(grant.op.policy, binding.Name)
}

func (s *Server) liveBoundGrantFor(chatID, turnID string) *liveBoundGrant {
	return s.resolveLiveBoundAuthority(chatID, turnID)
}

func (s *Server) liveBoundGrantForSession(sessionID, chatID, turnID string) *liveBoundGrant {
	return s.resolveLiveBoundAuthorityForSession(sessionID, chatID, turnID)
}

func (s *Server) rejectLiveBoundTool(ctx context.Context, remote toolRemote, event envai.Event, request envai.ToolRequest) error {
	encoded, err := json.Marshal(machinetools.Result{Error: "tool is not approved for this live turn"})
	if err != nil {
		return errors.New("tool rejection could not be encoded")
	}
	submitErr := remote.SubmitToolOutput(ctx, event.ChatID, request.CallID, string(encoded), true)
	if submitErr != nil {
		var apiErr *envai.APIError
		if errors.As(submitErr, &apiErr) && apiErr.Status == 409 && apiErr.Code == "tool_already_resolved" {
			return nil
		}
		return submitErr
	}
	return nil
}
