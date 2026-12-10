package planaccount

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
	"time"
)

type dependencies struct {
	httpClient       *http.Client
	now              func() time.Time
	sleep            func(context.Context, time.Duration) error
	listen           func(string, string) (net.Listener, error)
	random           func([]byte) (int, error)
	revokeBackoffs   []time.Duration
	lockPollInterval time.Duration
	callbackTimeout  time.Duration
}

const defaultCallbackTimeout = 5 * time.Minute

type LoginConfirmation struct {
	Subject string
	Email   string
}

type LoginConfirmer func(ctx context.Context, confirmation LoginConfirmation) (bool, error)

type Account struct {
	dir       string
	statePath string
	lockPath  string
	deps      *dependencies
	mu        sync.Mutex
}

func defaultDependencies() *dependencies {
	transport := http.DefaultTransport
	clone := transport.(interface {
		Clone() *http.Transport
	}).Clone()
	clone.Proxy = nil
	return &dependencies{
		httpClient: &http.Client{
			Transport: clone,
			Timeout:   tokenRequestTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now:              time.Now,
		sleep:            sleepContext,
		listen:           net.Listen,
		random:           rand.Read,
		revokeBackoffs:   []time.Duration{200 * time.Millisecond, 800 * time.Millisecond},
		lockPollInterval: 10 * time.Millisecond,
		callbackTimeout:  defaultCallbackTimeout,
	}
}

func sleepContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	if ctx == nil {
		<-timer.C
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func normalizeDependencies(deps *dependencies) *dependencies {
	defaults := defaultDependencies()
	if deps == nil {
		return defaults
	}
	if deps.httpClient == nil {
		deps.httpClient = defaults.httpClient
	}
	if deps.now == nil {
		deps.now = defaults.now
	}
	if deps.sleep == nil {
		deps.sleep = defaults.sleep
	}
	if deps.listen == nil {
		deps.listen = defaults.listen
	}
	if deps.random == nil {
		deps.random = defaults.random
	}
	if deps.revokeBackoffs == nil {
		deps.revokeBackoffs = defaults.revokeBackoffs
	}
	if deps.lockPollInterval <= 0 {
		deps.lockPollInterval = defaults.lockPollInterval
	}
	if deps.callbackTimeout <= 0 {
		deps.callbackTimeout = defaults.callbackTimeout
	}
	return deps
}

func New(dir string) (*Account, error) {
	return newAccount(dir, nil)
}

func newAccount(dir string, deps *dependencies) (*Account, error) {
	cleaned, code := cleanStateDir(dir)
	if code != "" {
		return nil, codeError(code)
	}
	if !platformSecureFileOpsAvailable() {
		return nil, codeError(CodeStateInsecure)
	}
	if code := ensurePrivateDir(cleaned); code != "" {
		return nil, codeError(code)
	}
	account := &Account{
		dir:       cleaned,
		statePath: filepath.Join(cleaned, stateFileName),
		lockPath:  filepath.Join(cleaned, lockFileName),
		deps:      normalizeDependencies(deps),
	}
	if _, code := account.readState(false); code == "" {
		return account, nil
	}
	lock, code := acquireCrossProcessLock(context.Background(), account.lockPath, account.deps.lockPollInterval)
	if code != "" {
		return nil, codeError(code)
	}
	_, code = account.loadOrCreateState()
	lock.release()
	if code != "" {
		return nil, codeError(code)
	}
	return account, nil
}

func (a *Account) SignedIn() bool {
	if a == nil || a.dir == "" || a.statePath == "" {
		return false
	}
	state, code := a.readState(false)
	return code == "" && phaseOf(state) == phaseSignedIn
}

func (a *Account) Login(ctx context.Context, openBrowser func(string) error) error {
	return a.login(ctx, openBrowser, nil)
}

func (a *Account) LoginWithConfirmation(ctx context.Context, openBrowser func(string) error, confirm LoginConfirmer) error {
	return a.login(ctx, openBrowser, confirm)
}

func (a *Account) login(ctx context.Context, openBrowser func(string) error, confirm LoginConfirmer) error {
	if a == nil || ctx == nil || openBrowser == nil {
		return codeError(CodeInvalidArgument)
	}
	if ctx.Err() != nil {
		return codeError(CodeCancelled)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	lock, code := acquireCrossProcessLock(ctx, a.lockPath, a.deps.lockPollInterval)
	if code != "" {
		return codeError(code)
	}
	defer lock.release()
	state, code := a.readState(true)
	if code != "" {
		return codeError(code)
	}
	if loginCode := canBeginLogin(state); loginCode != "" {
		return codeError(loginCode)
	}
	if _, code := a.fetchDiscovery(ctx, false); code != "" {
		return codeError(code)
	}
	authClientID := dynamicClientID
	knownClientID := ""
	if state.Registration != nil {
		authClientID = state.Registration.ClientID
		knownClientID = state.Registration.ClientID
	}
	for attempt := 0; attempt < 2; attempt++ {
		isRegistration := authClientID == dynamicClientID
		err, issuedClientID, invalidGrant := a.loginAttempt(ctx, state, authClientID, knownClientID, isRegistration, openBrowser, confirm)
		if err == nil {
			return nil
		}
		if invalidGrant && attempt == 0 && validClientID(issuedClientID) {
			authClientID = issuedClientID
			knownClientID = issuedClientID
			continue
		}
		return err
	}
	return codeError(CodeTokenExchangeFailed)
}

func (a *Account) loginAttempt(ctx context.Context, snapshot persistedState, authClientID string, knownClientID string, isRegistration bool, openBrowser func(string) error, confirm LoginConfirmer) (error, string, bool) {
	stateValue, err := randomToken(a.deps.random, 32)
	if err != nil {
		return codeError(CodeTemporaryFailure), "", false
	}
	nonce, err := randomToken(a.deps.random, 32)
	if err != nil {
		return codeError(CodeTemporaryFailure), "", false
	}
	verifier, err := randomToken(a.deps.random, 32)
	if err != nil {
		return codeError(CodeTemporaryFailure), "", false
	}
	listener, err := a.deps.listen("tcp", "127.0.0.1:0")
	if err != nil {
		if ctx.Err() != nil {
			return codeError(CodeCancelled), "", false
		}
		return codeError(CodeTemporaryFailure), "", false
	}
	redirectURI, code := loopbackRedirectURI(listener)
	if code != "" {
		listener.Close()
		return codeError(code), "", false
	}
	pending := pendingLogin{
		State:                 stateValue,
		Nonce:                 nonce,
		Verifier:              verifier,
		RedirectURI:           redirectURI,
		KnownClientID:         knownClientID,
		RequireCallbackClient: authClientID == dynamicClientID,
		Bound:                 cloneRegistration(snapshot.Registration),
	}
	outcomes := make(chan callbackOutcome, 1)
	server := startCallbackServer(listener, pending, outcomes)
	defer shutdownCallbackServer(server)
	authorizeURL := buildAuthorizeURL(pending, authClientID, snapshot.HostID, snapshot.Registration, isRegistration)
	if err := openBrowser(authorizeURL); err != nil {
		if ctx.Err() != nil {
			return codeError(CodeCancelled), "", false
		}
		return codeError(CodeBrowserOpenFailed), "", false
	}
	var outcome callbackOutcome
	callbackTimer := time.NewTimer(a.deps.callbackTimeout)
	select {
	case outcome = <-outcomes:
		callbackTimer.Stop()
	case <-ctx.Done():
		callbackTimer.Stop()
		return codeError(CodeCancelled), "", false
	case <-callbackTimer.C:
		return codeError(CodeLoginTimeout), "", false
	}
	if !outcome.OK {
		return codeError(outcome.Code), "", false
	}
	issuedClientID := outcome.IssuedClientID
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", issuedClientID)
	form.Set("code", outcome.AuthorizationCode)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", redirectURI)
	form.Set("resource", resourceURI)
	tokenResult := a.postToken(ctx, form)
	if tokenResult.Code != "" {
		if tokenResult.InvalidGrant {
			return codeError(CodeTokenExchangeFailed), issuedClientID, true
		}
		if tokenResult.Code == CodeCancelled {
			return codeError(CodeCancelled), "", false
		}
		if tokenResult.Code == CodeTokenResponseInvalid {
			return codeError(tokenResult.Code), "", false
		}
		return codeError(CodeTokenExchangeFailed), "", false
	}
	receivedAt := nowUTC(a.deps)
	tokens, code := a.tokenSetFromResponse(tokenResult.Token, receivedAt, true, "", nil)
	if code != "" {
		return codeError(code), "", false
	}
	claims, code := a.validateIDToken(ctx, tokens.IDToken, pending.Nonce, issuedClientID)
	if code != "" {
		return codeError(code), "", false
	}
	candidate := registration{
		Issuer:   issuer,
		ClientID: issuedClientID,
		Subject:  claims.Subject,
		Email:    claims.verifiedEmail(),
	}
	if code := registrationMatches(snapshot.Registration, candidate); code != "" {
		return codeError(code), "", false
	}
	if snapshot.Registration == nil {
		if confirm == nil {
			return codeError(CodeConfirmationRequired), "", false
		}
		confirmed, confirmErr := confirm(ctx, LoginConfirmation{Subject: claims.Subject, Email: claims.verifiedEmail()})
		if confirmErr != nil {
			if ctx.Err() != nil || errors.Is(confirmErr, context.Canceled) || errors.Is(confirmErr, context.DeadlineExceeded) {
				return codeError(CodeCancelled), "", false
			}
			return codeError(CodeConfirmationRequired), "", false
		}
		if !confirmed {
			return codeError(CodeConfirmationDeclined), "", false
		}
	}
	if scopeCode := scopeFailureCode(tokens.Scopes); scopeCode != "" {
		next, applyCode := applyLogin(snapshot, candidate, nil)
		if applyCode != "" {
			return codeError(applyCode), "", false
		}
		if writeCode := a.writeState(next); writeCode != "" {
			return codeError(writeCode), "", false
		}
		return codeError(scopeCode), "", false
	}
	next, applyCode := applyLogin(snapshot, candidate, tokens)
	if applyCode != "" {
		return codeError(applyCode), "", false
	}
	if writeCode := a.writeState(next); writeCode != "" {
		return codeError(writeCode), "", false
	}
	return nil, "", false
}

func (a *Account) AccessToken(ctx context.Context) (string, error) {
	if a == nil || ctx == nil {
		return "", codeError(CodeInvalidArgument)
	}
	if ctx.Err() != nil {
		return "", codeError(CodeCancelled)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	lock, code := acquireCrossProcessLock(ctx, a.lockPath, a.deps.lockPollInterval)
	if code != "" {
		return "", codeError(code)
	}
	defer lock.release()
	state, code := a.readState(true)
	if code != "" {
		return "", codeError(code)
	}
	if state.QuarantinedRefreshToken != "" {
		return "", codeError(CodeNotSignedIn)
	}
	if phaseOf(state) != phaseSignedIn || state.Registration == nil || state.Tokens == nil {
		return "", codeError(CodeNotSignedIn)
	}
	if state.PendingTokens != nil {
		pending := state.PendingTokens
		claims, validateCode := a.validateIDToken(ctx, pending.IDToken, "", state.Registration.ClientID)
		if validateCode == CodeJWKSUnavailable {
			return "", codeError(CodeJWKSUnavailable)
		}
		if validateCode == CodeCancelled {
			return "", codeError(CodeCancelled)
		}
		if validateCode != "" {
			if err := a.quarantineRefresh(state, pending.RefreshToken); err != nil {
				return "", err
			}
			return "", codeError(validateCode)
		}
		if claims.Subject != state.Registration.Subject {
			if err := a.quarantineRefresh(state, pending.RefreshToken); err != nil {
				return "", err
			}
			return "", codeError(CodeIdentityMismatch)
		}
		if scopeCode := scopeFailureCode(pending.Scopes); scopeCode != "" {
			if err := a.quarantineRefresh(state, pending.RefreshToken); err != nil {
				return "", err
			}
			return "", codeError(scopeCode)
		}
		if email := claims.verifiedEmail(); email != "" {
			state.Registration.Email = email
		}
		next, applyCode := applyRefresh(state, pending)
		if applyCode != "" {
			return "", codeError(applyCode)
		}
		if writeCode := a.writeState(next); writeCode != "" {
			return "", codeError(writeCode)
		}
		state = next
	}
	now := nowUTC(a.deps)
	if now.Before(state.Tokens.ExpiresAt.Add(-refreshSkew)) {
		return state.Tokens.AccessToken, nil
	}
	if !state.Tokens.EarliestRefreshAt.IsZero() && now.Before(state.Tokens.EarliestRefreshAt) {
		return "", codeError(CodeRefreshNotYetAvailable)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", state.Registration.ClientID)
	form.Set("refresh_token", state.Tokens.RefreshToken)
	form.Set("resource", resourceURI)
	tokenResult := a.postToken(ctx, form)
	if tokenResult.Code != "" {
		if tokenResult.Code == CodeCancelled {
			return "", codeError(CodeCancelled)
		}
		if tokenResult.OAuthCode == "invalid_client" {
			return "", codeError(CodeInvalidClient)
		}
		if isTerminalRefreshCode(tokenResult.OAuthCode) {
			next := applyTokenClear(state)
			if writeCode := a.writeState(next); writeCode != "" {
				return "", codeError(writeCode)
			}
			return "", codeError(CodeRefreshTokenUnusable)
		}
		if tokenResult.Code == CodeTokenResponseInvalid {
			if tokenResult.RecoveredRefreshToken != "" && tokenResult.RecoveredRefreshToken != state.Tokens.RefreshToken {
				if err := a.quarantineRefresh(state, tokenResult.RecoveredRefreshToken); err != nil {
					return "", err
				}
			}
			return "", codeError(CodeTokenResponseInvalid)
		}
		if tokenResult.Status == 0 && tokenResult.OAuthCode == "" {
			return "", codeError(CodeTemporaryFailure)
		}
		return "", codeError(CodeTemporaryFailure)
	}
	receivedAt := nowUTC(a.deps)
	suppliedIDToken := tokenResult.Token.IDTokenPresent
	tokens, code := a.tokenSetFromResponse(tokenResult.Token, receivedAt, false, state.Tokens.IDToken, state.Tokens.Scopes)
	if code != "" {
		if presentInvalidIDToken(tokenResult.Token) {
			if validTokenText(tokenResult.Token.RefreshToken, maxTokenBytes) {
				if err := a.quarantineRefresh(state, tokenResult.Token.RefreshToken); err != nil {
					return "", err
				}
			}
			return "", codeError(CodeIDTokenInvalid)
		}
		if validTokenText(tokenResult.Token.RefreshToken, maxTokenBytes) && tokenResult.Token.RefreshToken != state.Tokens.RefreshToken {
			if err := a.quarantineRefresh(state, tokenResult.Token.RefreshToken); err != nil {
				return "", err
			}
		}
		return "", codeError(code)
	}
	if scopeCode := scopeFailureCode(tokens.Scopes); scopeCode != "" {
		if err := a.quarantineRefresh(state, tokens.RefreshToken); err != nil {
			return "", err
		}
		return "", codeError(scopeCode)
	}
	if suppliedIDToken {
		claims, validateCode := a.validateIDToken(ctx, tokens.IDToken, "", state.Registration.ClientID)
		if validateCode == CodeJWKSUnavailable || validateCode == CodeCancelled {
			next, applyCode := applyPendingRotation(state, tokens)
			if applyCode != "" {
				return "", codeError(applyCode)
			}
			if writeCode := a.writeState(next); writeCode != "" {
				return "", codeError(writeCode)
			}
			return "", codeError(validateCode)
		}
		if validateCode != "" {
			if err := a.quarantineRefresh(state, tokens.RefreshToken); err != nil {
				return "", err
			}
			return "", codeError(validateCode)
		}
		if claims.Subject != state.Registration.Subject {
			if err := a.quarantineRefresh(state, tokens.RefreshToken); err != nil {
				return "", err
			}
			return "", codeError(CodeIdentityMismatch)
		}
		if email := claims.verifiedEmail(); email != "" {
			state.Registration.Email = email
		}
	}
	next, applyCode := applyRefresh(state, tokens)
	if applyCode != "" {
		return "", codeError(applyCode)
	}
	if writeCode := a.writeState(next); writeCode != "" {
		return "", codeError(writeCode)
	}
	return tokens.AccessToken, nil
}

func (a *Account) quarantineRefresh(state persistedState, refreshToken string) error {
	next, code := applyQuarantine(state, refreshToken)
	if code != "" {
		return codeError(code)
	}
	if writeCode := a.writeState(next); writeCode != "" {
		return codeError(writeCode)
	}
	return nil
}

func (a *Account) Logout(ctx context.Context) error {
	if a == nil || ctx == nil {
		return codeError(CodeInvalidArgument)
	}
	if ctx.Err() != nil {
		return codeError(CodeCancelled)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	lock, code := acquireCrossProcessLock(ctx, a.lockPath, a.deps.lockPollInterval)
	if code != "" {
		return codeError(code)
	}
	defer lock.release()
	state, code := a.readState(true)
	if code != "" {
		return codeError(code)
	}
	refreshToken := state.QuarantinedRefreshToken
	if refreshToken == "" {
		if phaseOf(state) != phaseSignedIn || state.Registration == nil || state.Tokens == nil {
			return nil
		}
		refreshToken = state.Tokens.RefreshToken
		if state.PendingTokens != nil && state.PendingTokens.RefreshToken != "" {
			refreshToken = state.PendingTokens.RefreshToken
		}
	}
	if state.Registration == nil {
		return nil
	}
	clientID := state.Registration.ClientID
	confirmed := a.revokeWithRetries(ctx, refreshToken, clientID)
	next := applyTokenClear(state)
	if writeCode := a.writeState(next); writeCode != "" {
		return codeError(writeCode)
	}
	if !confirmed {
		return codeError(CodeRevocationUnconfirmed)
	}
	return nil
}

func (a *Account) revokeWithRetries(ctx context.Context, refreshToken string, clientID string) bool {
	attempts := len(a.deps.revokeBackoffs) + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := a.deps.sleep(ctx, a.deps.revokeBackoffs[attempt-1]); err != nil {
				return false
			}
		}
		discovery, code := a.fetchDiscovery(ctx, true)
		if code != "" {
			if code == CodeCancelled || ctx.Err() != nil {
				return false
			}
			if code == CodeEndpointInvalid {
				return false
			}
			continue
		}
		confirmed, retryable, _ := a.revokeOnce(ctx, discovery.RevocationEndpoint, refreshToken, clientID)
		if confirmed {
			return true
		}
		if !retryable {
			return false
		}
	}
	return false
}
