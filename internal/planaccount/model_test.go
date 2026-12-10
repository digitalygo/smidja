package planaccount

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

type modelState struct {
	Persisted         persistedState
	Generation        int
	RevokedGeneration int
}

type modelAction int

const (
	modelLoginSame modelAction = iota
	modelLoginDifferentSubject
	modelLoginDifferentClient
	modelLoginScopeMissing
	modelRefreshSuccess
	modelRefreshTerminal
	modelRefreshTemporary
	modelLogoutConfirmed
	modelLogoutUnconfirmed
	modelAccessFresh
	modelRefreshQuarantine
)

var modelActionNames = []string{
	"login_same",
	"login_different_subject",
	"login_different_client",
	"login_scope_missing",
	"refresh_success",
	"refresh_terminal",
	"refresh_temporary",
	"logout_confirmed",
	"logout_unconfirmed",
	"access_fresh",
	"refresh_quarantine",
}

func modelRegistration(clientID string, subject string) *registration {
	return &registration{Issuer: issuer, ClientID: clientID, Subject: subject, Email: "user@example.com"}
}

func modelTokens(generation int) *tokenSet {
	scopes, _ := normalizeScopes([]string{requestedScope})
	return &tokenSet{
		AccessToken:  fmt.Sprintf("access-gen-%d", generation),
		RefreshToken: fmt.Sprintf("refresh-gen-%d", generation),
		IDToken:      fmt.Sprintf("id-gen-%d", generation),
		TokenType:    "Bearer",
		ExpiresAt:    time.Unix(1700003600, 0).UTC(),
		Scopes:       scopes,
	}
}

func initialModelStates() map[string]modelState {
	hostID := "urn:uuid:123e4567-e89b-42d3-a456-426614174000"
	bound := persistedState{Version: stateVersion, HostID: hostID, Registration: modelRegistration("oaiapp_bound", "user-1")}
	signed := bound
	signed.Registration = modelRegistration("oaiapp_bound", "user-1")
	signed.Tokens = modelTokens(1)
	return map[string]modelState{
		"unbound": {Persisted: persistedState{Version: stateVersion, HostID: hostID}},
		"bound":   {Persisted: bound},
		"signed":  {Persisted: signed, Generation: 1},
	}
}

func modelCandidate(state persistedState, differentSubject bool, differentClient bool) registration {
	clientID := "oaiapp_bound"
	subject := "user-1"
	if state.Registration != nil {
		clientID = state.Registration.ClientID
		subject = state.Registration.Subject
	}
	if differentSubject {
		if subject == "user-2" {
			subject = "user-1"
		} else {
			subject = "user-2"
		}
	}
	if differentClient {
		if clientID == "oaiapp_other" {
			clientID = "oaiapp_bound"
		} else {
			clientID = "oaiapp_other"
		}
	}
	return registration{Issuer: issuer, ClientID: clientID, Subject: subject, Email: "user@example.com"}
}

func applyModelAction(current modelState, action modelAction) (modelState, Code) {
	next := current
	state := current.Persisted
	switch action {
	case modelLoginSame, modelLoginDifferentSubject, modelLoginDifferentClient, modelLoginScopeMissing:
		if code := canBeginLogin(state); code != "" {
			return next, code
		}
		candidate := modelCandidate(state, action == modelLoginDifferentSubject, action == modelLoginDifferentClient)
		if action == modelLoginScopeMissing {
			tokens := modelTokens(current.Generation + 1)
			tokens.Scopes = []string{"openid", "profile", "email", "offline_access", "resource.invoke"}
			if code := scopeFailureCode(tokens.Scopes); code != CodePlanNotEnabled {
				return next, code
			}
			updated, code := applyLogin(state, candidate, nil)
			next.Persisted = updated
			return next, code
		}
		if code := registrationMatches(state.Registration, candidate); code != "" {
			return next, code
		}
		next.Generation = current.Generation + 1
		updated, code := applyLogin(state, candidate, modelTokens(next.Generation))
		next.Persisted = updated
		return next, code
	case modelRefreshSuccess:
		if phaseOf(state) != phaseSignedIn {
			return next, CodeNotSignedIn
		}
		next.Generation = current.Generation + 1
		updated, code := applyRefresh(state, modelTokens(next.Generation))
		next.Persisted = updated
		return next, code
	case modelRefreshTerminal:
		if phaseOf(state) != phaseSignedIn {
			return next, CodeNotSignedIn
		}
		next.Persisted = applyTokenClear(state)
		return next, CodeRefreshTokenUnusable
	case modelRefreshTemporary:
		if phaseOf(state) != phaseSignedIn {
			return next, CodeNotSignedIn
		}
		return next, CodeTemporaryFailure
	case modelRefreshQuarantine:
		if phaseOf(state) != phaseSignedIn {
			return next, CodeNotSignedIn
		}
		next.Generation = current.Generation + 1
		updated, code := applyQuarantine(state, modelTokens(next.Generation).RefreshToken)
		if code != "" {
			return next, code
		}
		next.Persisted = updated
		return next, CodeIDTokenInvalid
	case modelLogoutConfirmed:
		if phaseOf(state) == phaseSignedIn || state.QuarantinedRefreshToken != "" {
			next.RevokedGeneration = current.Generation
		}
		next.Persisted = applyTokenClear(state)
		return next, ""
	case modelLogoutUnconfirmed:
		hadCredential := phaseOf(state) == phaseSignedIn || state.QuarantinedRefreshToken != ""
		if hadCredential {
			next.RevokedGeneration = current.Generation
		}
		next.Persisted = applyTokenClear(state)
		if hadCredential {
			return next, CodeRevocationUnconfirmed
		}
		return next, ""
	case modelAccessFresh:
		if phaseOf(state) != phaseSignedIn {
			return next, CodeNotSignedIn
		}
		return next, ""
	default:
		return next, CodeInvalidArgument
	}
}

func tokenGeneration(value string) int {
	index := strings.LastIndex(value, "-gen-")
	if index < 0 {
		return -1
	}
	generation, err := strconv.Atoi(value[index+len("-gen-"):])
	if err != nil {
		return -1
	}
	return generation
}

func assertModelInvariants(t *testing.T, current modelState, action modelAction, next modelState, outcome Code, path []modelAction) {
	t.Helper()
	fail := func(message string) {
		names := make([]string, len(path))
		for i, item := range path {
			names[i] = modelActionNames[item]
		}
		t.Fatalf("invariant failed after %s: %s (outcome=%s current=%+v next=%+v)", strings.Join(names, ","), message, outcome, current, next)
	}
	if current.Persisted.Registration != nil {
		if next.Persisted.Registration == nil {
			fail("bound registration disappeared")
		}
		if next.Persisted.Registration.ClientID != current.Persisted.Registration.ClientID {
			fail("bound client changed")
		}
		if next.Persisted.Registration.Subject != current.Persisted.Registration.Subject {
			fail("bound subject changed")
		}
		if next.Persisted.Registration.Issuer != current.Persisted.Registration.Issuer {
			fail("bound issuer changed")
		}
	}
	if next.Persisted.PendingTokens != nil && next.Persisted.Tokens == nil {
		fail("pending tokens without active tokens")
	}
	if next.Persisted.QuarantinedRefreshToken != "" {
		if next.Persisted.Tokens != nil || next.Persisted.PendingTokens != nil {
			fail("quarantined refresh with active or pending tokens")
		}
		if next.Persisted.Registration == nil {
			fail("quarantined refresh without registration")
		}
		if tokenGeneration(next.Persisted.QuarantinedRefreshToken) != next.Generation {
			fail("quarantined refresh generation mixing")
		}
		if next.RevokedGeneration != 0 && next.Generation == next.RevokedGeneration {
			fail("revoked generation quarantined")
		}
	}
	if next.Persisted.Tokens != nil {
		if next.Persisted.Registration == nil {
			fail("tokens without registration")
		}
		accessGen := tokenGeneration(next.Persisted.Tokens.AccessToken)
		refreshGen := tokenGeneration(next.Persisted.Tokens.RefreshToken)
		idGen := tokenGeneration(next.Persisted.Tokens.IDToken)
		if accessGen != next.Generation || refreshGen != next.Generation || idGen != next.Generation {
			fail("token generation mixing")
		}
		if next.RevokedGeneration != 0 && next.Generation == next.RevokedGeneration {
			fail("revoked generation resurrected")
		}
	}
	if current.Persisted.Tokens == nil && next.Persisted.Tokens != nil {
		if action != modelLoginSame && current.Persisted.Registration != nil {
			fail("tokens created without successful same-identity login")
		}
	}
	switch action {
	case modelLoginDifferentSubject, modelLoginDifferentClient:
		if current.Persisted.Registration != nil && !reflect.DeepEqual(current.Persisted, next.Persisted) {
			fail("mismatched login mutated bound state")
		}
	case modelLoginScopeMissing:
		if phaseOf(current.Persisted) != phaseSignedIn && next.Persisted.Tokens != nil {
			fail("scope-missing login persisted tokens")
		}
	case modelRefreshSuccess:
		if phaseOf(current.Persisted) == phaseSignedIn {
			if next.Generation != current.Generation+1 {
				fail("refresh did not rotate generation by one")
			}
			if outcome != "" {
				fail("successful refresh returned an error code")
			}
		} else if !reflect.DeepEqual(current.Persisted, next.Persisted) {
			fail("refresh from signed-out mutated state")
		}
	case modelRefreshQuarantine:
		if phaseOf(current.Persisted) == phaseSignedIn {
			if next.Generation != current.Generation+1 {
				fail("quarantining refresh did not rotate generation by one")
			}
			if outcome != CodeIDTokenInvalid {
				fail("quarantining refresh outcome was not id_token_invalid")
			}
			if next.Persisted.Tokens != nil || next.Persisted.PendingTokens != nil {
				fail("quarantining refresh retained active or pending tokens")
			}
		} else if !reflect.DeepEqual(current.Persisted, next.Persisted) {
			fail("quarantine from signed-out mutated state")
		}
	case modelRefreshTerminal:
		if phaseOf(current.Persisted) == phaseSignedIn {
			if next.Persisted.Tokens != nil || next.Persisted.PendingTokens != nil || next.Persisted.QuarantinedRefreshToken != "" {
				fail("terminal transition retained tokens")
			}
		} else if !reflect.DeepEqual(current.Persisted, next.Persisted) {
			fail("terminal refresh from signed-out mutated state")
		}
	case modelLogoutConfirmed, modelLogoutUnconfirmed:
		if next.Persisted.Tokens != nil || next.Persisted.PendingTokens != nil || next.Persisted.QuarantinedRefreshToken != "" {
			fail("logout transition retained tokens")
		}
	case modelRefreshTemporary, modelAccessFresh:
		if !reflect.DeepEqual(current.Persisted, next.Persisted) {
			fail("non-mutating action changed persisted state")
		}
	}
}

func TestBoundedModelBindingRefreshLogoutInterleavings(t *testing.T) {
	const maxDepth = 6
	var explored int
	var walk func(current modelState, depth int, path []modelAction)
	walk = func(current modelState, depth int, path []modelAction) {
		if depth == maxDepth {
			return
		}
		for actionValue := range modelActionNames {
			action := modelAction(actionValue)
			next, outcome := applyModelAction(current, action)
			nextPath := append(append([]modelAction(nil), path...), action)
			assertModelInvariants(t, current, action, next, outcome, nextPath)
			explored++
			walk(next, depth+1, nextPath)
		}
	}
	for name, initial := range initialModelStates() {
		before := explored
		walk(initial, 0, nil)
		if explored == before {
			t.Fatalf("initial state %s explored no transitions", name)
		}
	}
	t.Logf("bounded model explored %d transitions to depth %d", explored, maxDepth)
	if explored < 3000000 {
		t.Fatalf("explored transitions = %d, expected exhaustive depth-%d coverage", explored, maxDepth)
	}
}

func waitForSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func assertNoSignalWithin(t *testing.T, signal <-chan struct{}, duration time.Duration, description string) {
	t.Helper()
	select {
	case <-signal:
		t.Fatalf("unexpected signal for %s", description)
	case <-time.After(duration):
	}
}

type accessResult struct {
	token string
	err   error
}

func TestConformanceRefreshBeforeLogoutRevokesRotatedToken(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.refreshStarted = make(chan struct{}, 1)
	fake.refreshBlock = make(chan struct{})
	fake.revokeStarted = make(chan struct{}, 1)
	refreshResult := make(chan accessResult, 1)
	go func() {
		token, err := account.AccessToken(context.Background())
		refreshResult <- accessResult{token: token, err: err}
	}()
	waitForSignal(t, fake.refreshStarted, "refresh to reach token endpoint")
	logoutResult := make(chan error, 1)
	go func() {
		logoutResult <- account.Logout(context.Background())
	}()
	assertNoSignalWithin(t, fake.revokeStarted, 40*time.Millisecond, "revocation while refresh holds the lock")
	close(fake.refreshBlock)
	select {
	case result := <-refreshResult:
		if result.err != nil || result.token != "access-gen-2" {
			t.Fatalf("refresh result token=%q err=%v", result.token, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for refresh")
	}
	select {
	case err := <-logoutResult:
		if err != nil {
			t.Fatalf("logout err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for logout")
	}
	if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-2" {
		t.Fatalf("logout revoked %q, want newest refresh-gen-2", got)
	}
	state := readPersisted(t, account)
	if state.Tokens != nil || state.Registration == nil {
		t.Fatalf("final state=%+v", state)
	}
}

func TestConformanceLogoutBeforeRefreshPreventsResurrection(t *testing.T) {
	account, fake, clock, dir := newTestAccount(t)
	other := newTestAccountInDir(t, dir, fake, clock)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.revokeStarted = make(chan struct{}, 1)
	fake.revokeBlock = make(chan struct{})
	logoutResult := make(chan error, 1)
	go func() {
		logoutResult <- account.Logout(context.Background())
	}()
	waitForSignal(t, fake.revokeStarted, "logout to reach revocation endpoint")
	accessResultCh := make(chan accessResult, 1)
	go func() {
		token, err := other.AccessToken(context.Background())
		accessResultCh <- accessResult{token: token, err: err}
	}()
	select {
	case result := <-accessResultCh:
		t.Fatalf("access completed during logout token=%q err=%v", result.token, result.err)
	case <-time.After(40 * time.Millisecond):
	}
	_, tokenCountBeforeRelease, _, _ := fake.counts()
	close(fake.revokeBlock)
	select {
	case err := <-logoutResult:
		if err != nil {
			t.Fatalf("logout err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for logout")
	}
	select {
	case result := <-accessResultCh:
		if result.token != "" {
			t.Fatalf("post-logout access returned token %q", result.token)
		}
		requireCode(t, result.err, CodeNotSignedIn)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-logout access")
	}
	_, tokenCountAfter, _, _ := fake.counts()
	if tokenCountAfter != tokenCountBeforeRelease {
		t.Fatal("post-logout access called token endpoint")
	}
	if readPersisted(t, account).Tokens != nil {
		t.Fatal("refresh resurrected tokens after logout")
	}
}

func TestConformancePendingLogoutSerializesAndPreventsInference(t *testing.T) {
	account, fake, clock, dir := newTestAccount(t)
	other := newTestAccountInDir(t, dir, fake, clock)
	mustPendingRotation(t, account, fake, clock)
	fake.jwksStatus = 0
	_, tokenCountBefore, _, _ := fake.counts()
	fake.revokeStarted = make(chan struct{}, 1)
	fake.revokeBlock = make(chan struct{})
	logoutResult := make(chan error, 1)
	go func() {
		logoutResult <- account.Logout(context.Background())
	}()
	waitForSignal(t, fake.revokeStarted, "pending logout to reach revocation endpoint")
	accessResultCh := make(chan accessResult, 1)
	go func() {
		token, err := other.AccessToken(context.Background())
		accessResultCh <- accessResult{token: token, err: err}
	}()
	select {
	case result := <-accessResultCh:
		t.Fatalf("access completed during pending logout token=%q err=%v", result.token, result.err)
	case <-time.After(40 * time.Millisecond):
	}
	close(fake.revokeBlock)
	select {
	case err := <-logoutResult:
		if err != nil {
			t.Fatalf("pending logout err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pending logout")
	}
	if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-2" {
		t.Fatalf("pending logout revoked %q, want refresh-gen-2", got)
	}
	select {
	case result := <-accessResultCh:
		if result.token != "" {
			t.Fatalf("post-pending-logout access returned token %q", result.token)
		}
		requireCode(t, result.err, CodeNotSignedIn)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-logout access")
	}
	_, tokenCountAfter, _, _ := fake.counts()
	if tokenCountAfter != tokenCountBefore {
		t.Fatal("pending logout or post-logout access called token endpoint")
	}
	state := readPersisted(t, account)
	if state.Tokens != nil || state.PendingTokens != nil || state.Registration == nil {
		t.Fatalf("final state=%+v", state)
	}
}

func TestConformanceConcurrentRefreshSharesRotatedGeneration(t *testing.T) {
	account, fake, clock, dir := newTestAccount(t)
	other := newTestAccountInDir(t, dir, fake, clock)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.refreshStarted = make(chan struct{}, 1)
	fake.refreshBlock = make(chan struct{})
	first := make(chan accessResult, 1)
	second := make(chan accessResult, 1)
	go func() {
		token, err := account.AccessToken(context.Background())
		first <- accessResult{token: token, err: err}
	}()
	waitForSignal(t, fake.refreshStarted, "first refresh to reach token endpoint")
	go func() {
		token, err := other.AccessToken(context.Background())
		second <- accessResult{token: token, err: err}
	}()
	assertNoSignalWithin(t, fake.refreshStarted, 40*time.Millisecond, "second refresh while first holds the lock")
	close(fake.refreshBlock)
	for index, resultCh := range []chan accessResult{first, second} {
		select {
		case result := <-resultCh:
			if result.err != nil || result.token != "access-gen-2" {
				t.Fatalf("result %d token=%q err=%v", index, result.token, result.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for refresh result %d", index)
		}
	}
	_, tokenCount, _, _ := fake.counts()
	if tokenCount != 2 {
		t.Fatalf("token calls=%d, want exchange plus one refresh", tokenCount)
	}
}

func TestConformanceLoginBeforeLogoutSerializesAtValidationBoundary(t *testing.T) {
	account, fake, clock, dir := newTestAccount(t)
	other := newTestAccountInDir(t, dir, fake, clock)
	fake.browserStarted = make(chan struct{}, 1)
	fake.browserBlock = make(chan struct{})
	loginResult := make(chan error, 1)
	go func() {
		loginResult <- account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm())
	}()
	waitForSignal(t, fake.browserStarted, "login browser opener")
	logoutResult := make(chan error, 1)
	go func() {
		logoutResult <- other.Logout(context.Background())
	}()
	select {
	case err := <-logoutResult:
		t.Fatalf("logout completed during login err=%v", err)
	case <-time.After(40 * time.Millisecond):
	}
	if account.SignedIn() {
		t.Fatal("unvalidated login attempt must not report signed-in")
	}
	close(fake.browserBlock)
	select {
	case err := <-loginResult:
		if err != nil {
			t.Fatalf("login err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for login")
	}
	select {
	case err := <-logoutResult:
		if err != nil {
			t.Fatalf("queued logout err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for queued logout")
	}
	if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-1" {
		t.Fatalf("queued logout revoked %q", got)
	}
	state := readPersisted(t, account)
	if state.Tokens != nil || state.Registration == nil || state.Registration.Subject != "user-1" {
		t.Fatalf("final state=%+v", state)
	}
}
