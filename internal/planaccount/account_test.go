package planaccount

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewEstablishesStableHostIDBeforeLogin(t *testing.T) {
	account, fake, clock, dir := newTestAccount(t)
	if account.SignedIn() {
		t.Fatal("new account must not be signed in")
	}
	state := readPersisted(t, account)
	if !validHostID(state.HostID) || !strings.HasPrefix(state.HostID, "urn:uuid:") {
		t.Fatalf("host id = %q", state.HostID)
	}
	if state.Registration != nil || state.Tokens != nil {
		t.Fatalf("initial state = %+v", state)
	}
	authorizeCount, tokenCount, _, requestCount := fake.counts()
	if authorizeCount != 0 || tokenCount != 0 || requestCount != 0 {
		t.Fatal("New must not contact OpenAI endpoints")
	}
	info, err := os.Stat(account.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %o", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %o", dirInfo.Mode().Perm())
	}
	second := newTestAccountInDir(t, dir, fake, clock)
	if got := readPersisted(t, second).HostID; got != state.HostID {
		t.Fatalf("second host id = %q, want %q", got, state.HostID)
	}
}

func TestLoginRegistrationFlowAndFreshAccessToken(t *testing.T) {
	account, fake, clock, dir := newTestAccount(t)
	mustLogin(t, account, fake)
	if !account.SignedIn() {
		t.Fatal("account must be signed in after login")
	}
	authQuery := fake.lastAuthorize()
	if authQuery.Get("client_id") != dynamicClientID {
		t.Fatalf("authorize client_id = %q", authQuery.Get("client_id"))
	}
	if authQuery.Get("agent_name_hint") != "Smidja" {
		t.Fatalf("agent_name_hint = %q", authQuery.Get("agent_name_hint"))
	}
	if authQuery.Get("ext_agent_host_id") != readPersisted(t, account).HostID {
		t.Fatal("authorize host id does not match persisted host id")
	}
	if authQuery.Get("scope") != requestedScope {
		t.Fatalf("scope = %q", authQuery.Get("scope"))
	}
	if authQuery.Get("resource") != resourceURI || authQuery.Get("response_type") != "code" {
		t.Fatalf("authorize query = %v", authQuery)
	}
	if authQuery.Has("id_token_hint") {
		t.Fatal("first registration must not send id_token_hint")
	}
	redirectURI := authQuery.Get("redirect_uri")
	parsedRedirect, err := url.Parse(redirectURI)
	if err != nil {
		t.Fatal(err)
	}
	if parsedRedirect.Scheme != "http" || parsedRedirect.Hostname() != "127.0.0.1" || parsedRedirect.Path != "/auth/callback" {
		t.Fatalf("redirect_uri = %q", redirectURI)
	}
	tokenForm := fake.tokenFormAt(0)
	if tokenForm.Get("grant_type") != "authorization_code" || tokenForm.Get("client_id") != fake.issuedClient {
		t.Fatalf("token form = %v", tokenForm)
	}
	if tokenForm.Get("redirect_uri") != redirectURI || tokenForm.Get("resource") != resourceURI {
		t.Fatalf("token form redirect/resource = %v", tokenForm)
	}
	digest := sha256.Sum256([]byte(tokenForm.Get("code_verifier")))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	if challenge != authQuery.Get("code_challenge") || authQuery.Get("code_challenge_method") != "S256" {
		t.Fatal("PKCE challenge does not match verifier")
	}
	state := readPersisted(t, account)
	if state.Registration == nil || state.Registration.ClientID != fake.issuedClient || state.Registration.Subject != "user-1" {
		t.Fatalf("registration = %+v", state.Registration)
	}
	if state.Tokens == nil || state.Tokens.AccessToken != "access-gen-1" || state.Tokens.RefreshToken != "refresh-gen-1" {
		t.Fatalf("tokens = %+v", state.Tokens)
	}
	if scopeFailureCode(state.Tokens.Scopes) != "" {
		t.Fatalf("persisted scopes = %v", state.Tokens.Scopes)
	}
	_, tokenCountBefore, _, _ := fake.counts()
	token, err := account.AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "access-gen-1" {
		t.Fatalf("access token = %q", token)
	}
	_, tokenCountAfter, _, _ := fake.counts()
	if tokenCountAfter != tokenCountBefore {
		t.Fatal("fresh access token must not call token endpoint")
	}
	second := newTestAccountInDir(t, dir, fake, clock)
	if !second.SignedIn() {
		t.Fatal("second instance must observe signed-in state")
	}
	secondToken, err := second.AccessToken(context.Background())
	if err != nil || secondToken != "access-gen-1" {
		t.Fatalf("second access token = %q err=%v", secondToken, err)
	}
}

func TestAccessTokenBeforeLoginReturnsBoundedCodeWithoutNetwork(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	_, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeNotSignedIn)
	if _, _, _, requests := fake.counts(); requests != 0 {
		t.Fatalf("requests = %d", requests)
	}
}

func TestLoginWhileSignedInDoesNotOpenBrowserOrSwitch(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	fake.subject = "user-2"
	before := readPersisted(t, account)
	err := account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeAlreadySignedIn)
	authorizeCount, _, _, _ := fake.counts()
	if authorizeCount != 1 {
		t.Fatalf("authorize count = %d", authorizeCount)
	}
	after := readPersisted(t, account)
	if after.Registration.Subject != before.Registration.Subject || after.Tokens.AccessToken != before.Tokens.AccessToken {
		t.Fatal("signed-in login attempt changed state")
	}
}

func TestFirstLoginWithoutConfirmerFailsClosed(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	before, _ := json.Marshal(readPersisted(t, account))
	err := account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeConfirmationRequired)
	if account.SignedIn() {
		t.Fatal("unconfirmed first login must not sign in")
	}
	state := readPersisted(t, account)
	if state.Registration != nil || state.Tokens != nil {
		t.Fatalf("unconfirmed first login persisted state %+v", state)
	}
	after, _ := json.Marshal(state)
	if string(before) != string(after) {
		t.Fatal("unconfirmed first login changed persisted state")
	}
}

func TestFirstLoginDeclinedConfirmationPersistsNothing(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	var got LoginConfirmation
	calls := 0
	confirm := func(_ context.Context, confirmation LoginConfirmation) (bool, error) {
		calls++
		got = confirmation
		return false, nil
	}
	err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, confirm)
	requireCode(t, err, CodeConfirmationDeclined)
	if calls != 1 || got.Subject != "user-1" || got.Email != "user@example.com" {
		t.Fatalf("confirmation calls=%d info=%+v", calls, got)
	}
	state := readPersisted(t, account)
	if state.Registration != nil || state.Tokens != nil || account.SignedIn() {
		t.Fatalf("declined first login persisted state %+v", state)
	}
}

func TestFirstLoginOnlyDisplaysExplicitlyVerifiedEmail(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(map[string]any)
		wantEmail string
		wantCode  Code
	}{
		{name: "verified true", mutate: func(map[string]any) {}, wantEmail: "user@example.com", wantCode: CodeConfirmationDeclined},
		{name: "verified false", mutate: func(c map[string]any) { c["email_verified"] = false }, wantEmail: "", wantCode: CodeConfirmationDeclined},
		{name: "verified missing", mutate: func(c map[string]any) { delete(c, "email_verified") }, wantEmail: "", wantCode: CodeConfirmationDeclined},
		{name: "verified malformed email", mutate: func(c map[string]any) { c["email"] = "not-an-email" }, wantEmail: "", wantCode: CodeConfirmationDeclined},
		{name: "verified string", mutate: func(c map[string]any) { c["email_verified"] = "true" }, wantEmail: "", wantCode: CodeIDTokenInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, fake, _, _ := newTestAccount(t)
			fake.idTokenClaimsOverride = func(claims map[string]any, _ int, _ string) { tc.mutate(claims) }
			var got LoginConfirmation
			calls := 0
			confirm := func(_ context.Context, confirmation LoginConfirmation) (bool, error) {
				calls++
				got = confirmation
				return false, nil
			}
			err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, confirm)
			requireCode(t, err, tc.wantCode)
			if tc.wantCode == CodeIDTokenInvalid {
				if calls != 0 {
					t.Fatal("invalid ID token reached confirmer")
				}
			} else if calls != 1 || got.Subject != "user-1" || got.Email != tc.wantEmail {
				t.Fatalf("calls=%d confirmation=%+v", calls, got)
			}
			if readPersisted(t, account).Registration != nil || readPersisted(t, account).Tokens != nil {
				t.Fatal("declined or invalid first login persisted state")
			}
		})
	}
}

func TestLoginWithUnverifiedEmailRegistersSubjectWithoutEmail(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.idTokenClaimsOverride = func(claims map[string]any, _ int, _ string) {
		claims["email"] = "attacker@example.com"
		claims["email_verified"] = false
	}
	mustLogin(t, account, fake)
	state := readPersisted(t, account)
	if state.Registration == nil || state.Registration.Subject != "user-1" || state.Registration.Email != "" {
		t.Fatalf("unverified email registration=%+v", state.Registration)
	}
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := account.Login(context.Background(), fake.openBrowser); err != nil {
		t.Fatal(err)
	}
	authQuery := fake.lastAuthorize()
	if authQuery.Has("login_hint") {
		t.Fatalf("unverified email reused as login_hint=%q", authQuery.Get("login_hint"))
	}
	if authQuery.Get("client_id") != fake.issuedClient {
		t.Fatalf("returning authorize client_id=%q", authQuery.Get("client_id"))
	}
}

func TestFirstLoginConfirmerErrorFailsClosedWithoutLeak(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	confirm := func(context.Context, LoginConfirmation) (bool, error) {
		return false, errors.New("terminal exploded SECRET-VALUE")
	}
	err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, confirm)
	requireCode(t, err, CodeConfirmationRequired)
	if strings.Contains(err.Error(), "SECRET-VALUE") {
		t.Fatalf("confirmer error leaked through account error: %v", err)
	}
	if account.SignedIn() || readPersisted(t, account).Tokens != nil {
		t.Fatal("failed confirmation persisted tokens")
	}
}

func TestReturningLoginDoesNotInvokeConfirmer(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	confirm := func(context.Context, LoginConfirmation) (bool, error) {
		calls++
		return false, errors.New("must not be consulted")
	}
	if err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, confirm); err != nil {
		t.Fatalf("returning login with confirmer: %v", err)
	}
	if calls != 0 {
		t.Fatalf("returning login invoked confirmer %d times", calls)
	}
	if !account.SignedIn() {
		t.Fatal("returning login must sign in against the bound identity")
	}
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := account.Login(context.Background(), fake.openBrowser); err != nil {
		t.Fatalf("returning login without confirmer: %v", err)
	}
	if !account.SignedIn() {
		t.Fatal("plain returning login must sign in")
	}
}

func TestRefreshRotatesTokensAtomicallyAndReusesNewest(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600*time.Second - 30*time.Second)
	token, err := account.AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "access-gen-2" {
		t.Fatalf("refreshed token = %q", token)
	}
	state := readPersisted(t, account)
	if state.Tokens.AccessToken != "access-gen-2" || state.Tokens.RefreshToken != "refresh-gen-2" {
		t.Fatalf("rotated tokens = %+v", state.Tokens)
	}
	refreshForm := fake.tokenFormAt(1)
	if refreshForm.Get("grant_type") != "refresh_token" || refreshForm.Get("refresh_token") != "refresh-gen-1" || refreshForm.Get("client_id") != fake.issuedClient {
		t.Fatalf("refresh form = %v", refreshForm)
	}
	if refreshForm.Has("scope") {
		t.Fatalf("refresh form must omit scope, got %v", refreshForm)
	}
	clock.Advance(3600*time.Second - 30*time.Second)
	token, err = account.AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "access-gen-3" {
		t.Fatalf("second refreshed token = %q", token)
	}
	if got := fake.tokenFormAt(2).Get("refresh_token"); got != "refresh-gen-2" {
		t.Fatalf("second refresh presented %q", got)
	}
}

func TestEarliestRefreshGateBlocksExpiredTokenUntilGate(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	fake.earliestFor = func(generation int, now time.Time) *time.Time {
		if generation == 1 {
			value := now.Add(3900 * time.Second)
			return &value
		}
		value := now.Add(60 * time.Second)
		return &value
	}
	mustLogin(t, account, fake)
	clock.Advance(3610 * time.Second)
	_, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeRefreshNotYetAvailable)
	_, tokenCount, _, _ := fake.counts()
	if tokenCount != 1 {
		t.Fatalf("token calls before gate = %d", tokenCount)
	}
	if !account.SignedIn() {
		t.Fatal("gate refusal must preserve signed-in tokens")
	}
	clock.Advance(300 * time.Second)
	token, err := account.AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "access-gen-2" {
		t.Fatalf("token after gate = %q", token)
	}
	gate := refreshGate(time.Unix(100, 0), time.Unix(30, 0))
	if !gate.Equal(time.Unix(40, 0)) {
		t.Fatalf("refreshGate expiry skew = %v", gate)
	}
	gate = refreshGate(time.Unix(100, 0), time.Unix(80, 0))
	if !gate.Equal(time.Unix(80, 0)) {
		t.Fatalf("refreshGate earliest = %v", gate)
	}
}

func TestTerminalRefreshClearsTokensRetainsBindingAndNextLoginChecksIdentity(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.refreshError = "invalid_grant"
	fake.refreshStatus = 400
	_, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeRefreshTokenUnusable)
	state := readPersisted(t, account)
	if state.Tokens != nil || state.Registration == nil || state.Registration.Subject != "user-1" {
		t.Fatalf("state after terminal refresh = %+v", state)
	}
	if account.SignedIn() {
		t.Fatal("terminal refresh must sign out locally")
	}
	fake.refreshError = ""
	fake.subject = "user-2"
	err = account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeIdentityMismatch)
	authQuery := fake.lastAuthorize()
	if authQuery.Get("client_id") != fake.issuedClient || authQuery.Has("agent_name_hint") {
		t.Fatalf("returning authorize = %v", authQuery)
	}
	if authQuery.Get("login_hint") != "user@example.com" {
		t.Fatalf("returning login_hint = %q", authQuery.Get("login_hint"))
	}
	state = readPersisted(t, account)
	if state.Registration.Subject != "user-1" || state.Tokens != nil {
		t.Fatalf("mismatch login changed binding = %+v", state)
	}
	fake.subject = "user-1"
	mustLogin(t, account, fake)
	if !account.SignedIn() {
		t.Fatal("same identity login after terminal refresh must succeed")
	}
}

func TestRefreshTemporaryAndInvalidClientPreserveTokens(t *testing.T) {
	cases := []struct {
		name      string
		oauthCode string
		status    int
		want      Code
	}{
		{"temporary unavailable", "temporarily_unavailable", 503, CodeTemporaryFailure},
		{"invalid client", "invalid_client", 401, CodeInvalidClient},
		{"unknown oauth error", "server_error", 500, CodeTemporaryFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account, fake, clock, _ := newTestAccount(t)
			mustLogin(t, account, fake)
			clock.Advance(3600 * time.Second)
			fake.refreshError = tc.oauthCode
			fake.refreshStatus = tc.status
			_, err := account.AccessToken(context.Background())
			requireCode(t, err, tc.want)
			state := readPersisted(t, account)
			if state.Tokens == nil || state.Tokens.RefreshToken != "refresh-gen-1" {
				t.Fatalf("tokens preserved = %+v", state.Tokens)
			}
			fake.refreshError = ""
			token, err := account.AccessToken(context.Background())
			if err != nil || token != "access-gen-2" {
				t.Fatalf("retry after clearing fake error token=%q err=%v", token, err)
			}
		})
	}
}

func TestLoginScopeFailureRetainsValidatedBindingWithoutTokens(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.grantedScope = "openid profile email offline_access resource.invoke"
	err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm())
	requireCode(t, err, CodePlanNotEnabled)
	state := readPersisted(t, account)
	if state.Tokens != nil || state.Registration == nil || state.Registration.ClientID != fake.issuedClient {
		t.Fatalf("scope failure state = %+v", state)
	}
	if account.SignedIn() {
		t.Fatal("missing plan scope must not sign in")
	}
	fake.grantedScope = requestedScope
	mustLogin(t, account, fake)
	authQuery := fake.lastAuthorize()
	if authQuery.Get("client_id") != fake.issuedClient || authQuery.Has("agent_name_hint") {
		t.Fatalf("retry authorize = %v", authQuery)
	}
}

func TestLoginMissingNonPlanScopeReturnsScopeNotGranted(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.grantedScope = "openid profile offline_access resource.invoke chatgpt.tokens.use.direct"
	err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm())
	requireCode(t, err, CodeScopeNotGranted)
	if readPersisted(t, account).Tokens != nil {
		t.Fatal("scope failure must not persist tokens")
	}
}

func TestLogoutRevokesNewestRefreshTokenClearsTokensRetainsBinding(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	token, err := account.AccessToken(context.Background())
	if err != nil || token != "access-gen-2" {
		t.Fatalf("pre-logout refresh token=%q err=%v", token, err)
	}
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	revokeForm := fake.revokeFormAt(0)
	if revokeForm.Get("token") != "refresh-gen-2" || revokeForm.Get("token_type_hint") != "refresh_token" || revokeForm.Get("client_id") != fake.issuedClient {
		t.Fatalf("revoke form = %v", revokeForm)
	}
	state := readPersisted(t, account)
	if state.Tokens != nil || state.Registration == nil || state.Registration.Subject != "user-1" {
		t.Fatalf("logout state = %+v", state)
	}
	if _, err := account.AccessToken(context.Background()); CodeOf(err) != CodeNotSignedIn {
		t.Fatalf("after logout access code=%s err=%v", CodeOf(err), err)
	}
	_, _, revokeCountBefore, _ := fake.counts()
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _, revokeCountAfter, _ := fake.counts()
	if revokeCountAfter != revokeCountBefore {
		t.Fatal("second logout must be a no-op without network")
	}
}

func TestLogoutRetriesRevocationThenSucceeds(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	fake.revokeStatuses = []int{500, 503, 200}
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(fake.sleepDurations()); got != 2 {
		t.Fatalf("revocation retry sleeps = %d (%v)", got, fake.sleepDurations())
	}
	if account.SignedIn() {
		t.Fatal("successful logout must clear tokens")
	}
}

func TestLogoutUnconfirmedRevocationStillClearsLocalTokens(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	fake.revokeStatuses = []int{500, 500, 500, 500}
	err := account.Logout(context.Background())
	requireCode(t, err, CodeRevocationUnconfirmed)
	_, _, revokeCount, _ := fake.counts()
	if revokeCount != 3 {
		t.Fatalf("revoke attempts = %d", revokeCount)
	}
	if account.SignedIn() {
		t.Fatal("unconfirmed revocation must still clear local tokens")
	}
	state := readPersisted(t, account)
	if state.Registration == nil || state.Tokens != nil {
		t.Fatalf("state = %+v", state)
	}
}

func mustPendingRotation(t *testing.T, account *Account, fake *fakeOpenAI, clock *testClock) {
	t.Helper()
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.jwksStatus = 503
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeJWKSUnavailable)
	if token != "" {
		t.Fatalf("pending rotation returned unvalidated token %q", token)
	}
	state := readPersisted(t, account)
	if state.PendingTokens == nil || state.PendingTokens.RefreshToken != "refresh-gen-2" || state.Tokens.RefreshToken != "refresh-gen-1" {
		t.Fatalf("pending rotation state=%+v", state)
	}
}

func TestLogoutRevokesPendingRotationNewestWithoutInference(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustPendingRotation(t, account, fake, clock)
	fake.jwksStatus = 0
	_, tokenCountBefore, _, _ := fake.counts()
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	revokeForm := fake.revokeFormAt(0)
	if revokeForm.Get("token") != "refresh-gen-2" || revokeForm.Get("token_type_hint") != "refresh_token" || revokeForm.Get("client_id") != fake.issuedClient {
		t.Fatalf("pending logout revoke form = %v", revokeForm)
	}
	_, tokenCountAfter, _, _ := fake.counts()
	if tokenCountAfter != tokenCountBefore {
		t.Fatal("logout must not exchange or promote pending tokens for inference")
	}
	state := readPersisted(t, account)
	if state.Tokens != nil || state.PendingTokens != nil || state.Registration == nil || state.Registration.Subject != "user-1" {
		t.Fatalf("pending logout state = %+v", state)
	}
	if account.SignedIn() {
		t.Fatal("pending logout must clear signed-in state")
	}
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeNotSignedIn)
	if token != "" {
		t.Fatalf("post-logout access returned pending token %q", token)
	}
	_, tokenCountFinal, _, _ := fake.counts()
	if tokenCountFinal != tokenCountBefore {
		t.Fatal("post-logout access called token endpoint")
	}
}

func TestLogoutPendingRotationUnconfirmedClearsBoth(t *testing.T) {
	t.Run("revoke failures", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustPendingRotation(t, account, fake, clock)
		fake.revokeStatuses = []int{500, 500, 500}
		err := account.Logout(context.Background())
		requireCode(t, err, CodeRevocationUnconfirmed)
		_, _, revokeCount, _ := fake.counts()
		if revokeCount != 3 {
			t.Fatalf("pending revoke attempts = %d", revokeCount)
		}
		for index := 0; index < revokeCount; index++ {
			if got := fake.revokeFormAt(index).Get("token"); got != "refresh-gen-2" {
				t.Fatalf("pending revoke attempt %d presented %q", index, got)
			}
		}
		state := readPersisted(t, account)
		if state.Tokens != nil || state.PendingTokens != nil || state.Registration == nil {
			t.Fatalf("unconfirmed pending logout state = %+v", state)
		}
	})
	t.Run("discovery invalid", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustPendingRotation(t, account, fake, clock)
		fake.discoveryOverrides = map[string]string{"revocation_endpoint": ""}
		err := account.Logout(context.Background())
		requireCode(t, err, CodeRevocationUnconfirmed)
		if _, _, revokeCount, _ := fake.counts(); revokeCount != 0 {
			t.Fatalf("invalid discovery pending revoke attempts = %d", revokeCount)
		}
		state := readPersisted(t, account)
		if state.Tokens != nil || state.PendingTokens != nil || state.Registration == nil {
			t.Fatalf("invalid discovery pending logout state = %+v", state)
		}
	})
}

func TestLogoutBoundSignedOutAndUnboundAreNoops(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.grantedScope = "openid profile email offline_access resource.invoke"
	err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm())
	requireCode(t, err, CodePlanNotEnabled)
	if readPersisted(t, account).Registration == nil || readPersisted(t, account).Tokens != nil {
		t.Fatalf("bound signed-out state = %+v", readPersisted(t, account))
	}
	authorizeBefore, tokenBefore, revokeBefore, requestsBefore := fake.counts()
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	authorizeAfter, tokenAfter, revokeAfter, requestsAfter := fake.counts()
	if authorizeAfter != authorizeBefore || tokenAfter != tokenBefore || revokeAfter != revokeBefore || requestsAfter != requestsBefore {
		t.Fatal("bound signed-out logout made network calls")
	}
	if readPersisted(t, account).Registration == nil {
		t.Fatal("bound signed-out logout dropped registration")
	}
	unbound, unboundFake, _, _ := newTestAccount(t)
	if err := unbound.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, _, requests := unboundFake.counts(); requests != 0 {
		t.Fatal("unbound logout made network calls")
	}
}

func TestInvalidArgumentsAndCancelledContext(t *testing.T) {
	if _, err := New(""); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("empty dir code=%s err=%v", CodeOf(err), err)
	}
	account, fake, _, _ := newTestAccount(t)
	if err := account.Login(nil, fake.openBrowser); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("nil ctx code=%s", CodeOf(err))
	}
	if err := account.Login(context.Background(), nil); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("nil browser code=%s", CodeOf(err))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := account.Login(ctx, fake.openBrowser); CodeOf(err) != CodeCancelled {
		t.Fatalf("cancelled login code=%s", CodeOf(err))
	}
	if _, err := account.AccessToken(ctx); CodeOf(err) != CodeCancelled {
		t.Fatalf("cancelled access code=%s", CodeOf(err))
	}
	if err := account.Logout(ctx); CodeOf(err) != CodeCancelled {
		t.Fatalf("cancelled logout code=%s", CodeOf(err))
	}
	if _, _, _, requests := fake.counts(); requests != 0 {
		t.Fatalf("cancelled calls made requests=%d", requests)
	}
}

func TestStateFileContainsNoTokensAfterLogoutAndNoPlaintextInErrors(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(account.dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "refresh-gen-1") || strings.Contains(string(data), "access-gen-1") {
		t.Fatal("logout state retains token plaintext")
	}
}
