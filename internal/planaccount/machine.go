package planaccount

import (
	"strings"
	"time"
)

type registration struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	Subject  string `json:"subject"`
	Email    string `json:"email,omitempty"`
}

type tokenSet struct {
	AccessToken       string    `json:"access_token"`
	RefreshToken      string    `json:"refresh_token"`
	IDToken           string    `json:"id_token"`
	TokenType         string    `json:"token_type"`
	ExpiresAt         time.Time `json:"expires_at"`
	EarliestRefreshAt time.Time `json:"earliest_refresh_at,omitempty"`
	Scopes            []string  `json:"scopes"`
}

type persistedState struct {
	Version                 int           `json:"version"`
	HostID                  string        `json:"host_id"`
	Registration            *registration `json:"registration,omitempty"`
	Tokens                  *tokenSet     `json:"tokens,omitempty"`
	PendingTokens           *tokenSet     `json:"pending_tokens,omitempty"`
	QuarantinedRefreshToken string        `json:"quarantined_refresh_token,omitempty"`
}

type accountPhase int

const (
	phaseUnbound accountPhase = iota
	phaseBoundSignedOut
	phaseSignedIn
)

func phaseOf(state persistedState) accountPhase {
	if state.Tokens != nil {
		return phaseSignedIn
	}
	if state.Registration != nil {
		return phaseBoundSignedOut
	}
	return phaseUnbound
}

func canBeginLogin(state persistedState) Code {
	if phaseOf(state) == phaseSignedIn {
		return CodeAlreadySignedIn
	}
	return ""
}

func registrationMatches(bound *registration, candidate registration) Code {
	if bound == nil {
		return ""
	}
	if bound.ClientID != candidate.ClientID {
		return CodeClientMismatch
	}
	if bound.Subject != candidate.Subject {
		return CodeIdentityMismatch
	}
	if bound.Issuer != "" && candidate.Issuer != "" && bound.Issuer != candidate.Issuer {
		return CodeIdentityMismatch
	}
	return ""
}

func cloneRegistration(value *registration) *registration {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneTokenSet(value *tokenSet) *tokenSet {
	if value == nil {
		return nil
	}
	clone := *value
	if value.Scopes != nil {
		clone.Scopes = append([]string(nil), value.Scopes...)
	}
	return &clone
}

func applyLogin(state persistedState, reg registration, tokens *tokenSet) (persistedState, Code) {
	if phaseOf(state) == phaseSignedIn {
		return state, CodeAlreadySignedIn
	}
	if code := registrationMatches(state.Registration, reg); code != "" {
		return state, code
	}
	next := state
	next.Registration = cloneRegistration(&reg)
	next.Tokens = cloneTokenSet(tokens)
	next.PendingTokens = nil
	if tokens != nil {
		next.QuarantinedRefreshToken = ""
	}
	return next, ""
}

func applyRefresh(state persistedState, tokens *tokenSet) (persistedState, Code) {
	if phaseOf(state) != phaseSignedIn {
		return state, CodeNotSignedIn
	}
	if tokens == nil {
		return state, CodeTokenResponseInvalid
	}
	next := state
	next.Tokens = cloneTokenSet(tokens)
	next.PendingTokens = nil
	next.QuarantinedRefreshToken = ""
	return next, ""
}

func applyQuarantine(state persistedState, refreshToken string) (persistedState, Code) {
	if state.Registration == nil {
		return state, CodeNotSignedIn
	}
	if !validTokenText(refreshToken, maxTokenBytes) {
		return state, CodeTokenResponseInvalid
	}
	next := state
	next.Tokens = nil
	next.PendingTokens = nil
	next.QuarantinedRefreshToken = refreshToken
	return next, ""
}

func applyPendingRotation(state persistedState, tokens *tokenSet) (persistedState, Code) {
	if phaseOf(state) != phaseSignedIn {
		return state, CodeNotSignedIn
	}
	if tokens == nil {
		return state, CodeTokenResponseInvalid
	}
	next := state
	next.PendingTokens = cloneTokenSet(tokens)
	return next, ""
}

func applyTokenClear(state persistedState) persistedState {
	next := state
	next.Tokens = nil
	next.PendingTokens = nil
	next.QuarantinedRefreshToken = ""
	return next
}

func validScopeToken(scope string) bool {
	if scope == "" || len(scope) > 128 {
		return false
	}
	for _, r := range scope {
		if r < 33 || r > 126 || r == '"' || r == '\'' || r == ',' || r == '\\' {
			return false
		}
	}
	return true
}

func normalizeScopes(values []string) ([]string, bool) {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		for _, field := range strings.Fields(value) {
			if !validScopeToken(field) || seen[field] {
				continue
			}
			seen[field] = true
			out = append(out, field)
		}
	}
	return out, len(out) > 0
}

func scopesContain(scopes []string, wanted string) bool {
	for _, scope := range scopes {
		if scope == wanted {
			return true
		}
	}
	return false
}

func missingRequiredScopes(scopes []string) []string {
	missing := make([]string, 0)
	for _, wanted := range requiredScopes {
		if !scopesContain(scopes, wanted) {
			missing = append(missing, wanted)
		}
	}
	return missing
}

func scopeFailureCode(scopes []string) Code {
	missing := missingRequiredScopes(scopes)
	if len(missing) == 0 {
		return ""
	}
	if !scopesContain(scopes, planScope) {
		return CodePlanNotEnabled
	}
	return CodeScopeNotGranted
}

func refreshGate(expiresAt time.Time, earliestRefreshAt time.Time) time.Time {
	gate := expiresAt.Add(-refreshSkew)
	if !earliestRefreshAt.IsZero() && earliestRefreshAt.After(gate) {
		return earliestRefreshAt
	}
	return gate
}
