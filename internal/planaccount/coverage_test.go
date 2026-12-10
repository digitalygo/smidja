package planaccount

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestErrorCodesIsAndNilReceivers(t *testing.T) {
	var nilError *Error
	if nilError.Error() != "planaccount: " {
		t.Fatalf("nil error string=%q", nilError.Error())
	}
	if ErrCancelled.Error() != "planaccount: cancelled" {
		t.Fatalf("cancelled string=%q", ErrCancelled.Error())
	}
	if !errors.Is(ErrCancelled, context.Canceled) || !errors.Is(ErrCancelled, context.DeadlineExceeded) {
		t.Fatal("cancelled error must match context errors")
	}
	if !errors.Is(ErrCancelled, ErrCancelled) || errors.Is(ErrCancelled, ErrNotSignedIn) {
		t.Fatal("coded error Is mismatch")
	}
	other := &Error{Code: CodeCancelled}
	if !errors.Is(ErrCancelled, other) {
		t.Fatal("coded error must match same code in a different value")
	}
	if CodeOf(nil) != "" || CodeOf(context.Canceled) != CodeCancelled || CodeOf(fmt.Errorf("wrap: %w", ErrPlanNotEnabled)) != CodePlanNotEnabled || CodeOf(errors.New("plain")) != "" {
		t.Fatal("CodeOf mappings incorrect")
	}
	var nilAccount *Account
	if nilAccount.SignedIn() {
		t.Fatal("nil account signed in")
	}
	if err := nilAccount.Login(context.Background(), func(string) error { return nil }); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("nil login code=%s", CodeOf(err))
	}
	if _, err := nilAccount.AccessToken(context.Background()); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("nil access code=%s", CodeOf(err))
	}
	if err := nilAccount.Logout(context.Background()); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("nil logout code=%s", CodeOf(err))
	}
	empty := &Account{}
	if empty.SignedIn() {
		t.Fatal("empty account signed in")
	}
}

func TestSleepContextAndDependenciesNormalization(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepContext(cancelled, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("zero sleep cancelled err=%v", err)
	}
	if err := sleepContext(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := sleepContext(nil, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := sleepContext(cancelled, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("hour sleep cancelled err=%v", err)
	}
	defaults := normalizeDependencies(nil)
	if defaults.httpClient == nil || defaults.now == nil || defaults.sleep == nil || defaults.listen == nil || defaults.random == nil || len(defaults.revokeBackoffs) == 0 || defaults.lockPollInterval <= 0 {
		t.Fatalf("defaults=%+v", defaults)
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := defaults.httpClient.CheckRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("default redirect err=%v", err)
	}
	filled := normalizeDependencies(&dependencies{})
	if filled.httpClient == nil || filled.now == nil || filled.sleep == nil || filled.listen == nil || filled.random == nil {
		t.Fatalf("filled=%+v", filled)
	}
	customNow := func() time.Time { return time.Unix(42, 0) }
	custom := normalizeDependencies(&dependencies{now: customNow, lockPollInterval: time.Second})
	if custom.now().Unix() != 42 || custom.lockPollInterval != time.Second {
		t.Fatal("custom dependencies not preserved")
	}
}

func TestNewWithFailingRandomSource(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plan-account")
	_, err := newAccount(dir, &dependencies{
		random: func([]byte) (int, error) { return 0, errors.New("random unavailable") },
	})
	requireCode(t, err, CodeTemporaryFailure)
}

func TestMachineHelpersDirectBranches(t *testing.T) {
	bound := modelRegistration("oaiapp_bound", "user-1")
	if code := registrationMatches(bound, registration{Issuer: issuer, ClientID: "oaiapp_other", Subject: "user-1"}); code != CodeClientMismatch {
		t.Fatalf("client mismatch code=%s", code)
	}
	if code := registrationMatches(bound, registration{Issuer: issuer, ClientID: "oaiapp_bound", Subject: "user-2"}); code != CodeIdentityMismatch {
		t.Fatalf("subject mismatch code=%s", code)
	}
	if code := registrationMatches(bound, registration{Issuer: "https://evil.example", ClientID: "oaiapp_bound", Subject: "user-1"}); code != CodeIdentityMismatch {
		t.Fatalf("issuer mismatch code=%s", code)
	}
	signedState := persistedState{Version: stateVersion, HostID: "urn:uuid:123e4567-e89b-42d3-a456-426614174000", Registration: bound, Tokens: modelTokens(1)}
	if _, code := applyLogin(signedState, *bound, modelTokens(2)); code != CodeAlreadySignedIn {
		t.Fatalf("applyLogin signed code=%s", code)
	}
	if _, code := applyRefresh(persistedState{}, modelTokens(1)); code != CodeNotSignedIn {
		t.Fatalf("applyRefresh empty code=%s", code)
	}
	if _, code := applyRefresh(signedState, nil); code != CodeTokenResponseInvalid {
		t.Fatalf("applyRefresh nil code=%s", code)
	}
	if validScopeToken("") || validScopeToken("bad scope") || validScopeToken("bad\"scope") || validScopeToken("bad'scope") || validScopeToken("bad,scope") || validScopeToken("bad\\scope") || validScopeToken(strings.Repeat("a", 129)) {
		t.Fatal("invalid scope token accepted")
	}
	if !validScopeToken("chatgpt.tokens.use.direct") {
		t.Fatal("valid scope token rejected")
	}
	scopes, ok := normalizeScopes([]string{"openid openid", "bad,scope profile", ""})
	if !ok || fmt.Sprint(scopes) != "[openid profile]" {
		t.Fatalf("normalize scopes=%v ok=%v", scopes, ok)
	}
	if _, ok := normalizeScopes([]string{"", "  "}); ok {
		t.Fatal("empty scopes normalized as valid")
	}
}

func TestCrossProcessLockDirectBranches(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "test.lock")
	if _, code := acquireCrossProcessLock(nil, lockPath, time.Millisecond); code != CodeInvalidArgument {
		t.Fatalf("nil ctx lock code=%s", code)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, code := acquireCrossProcessLock(cancelled, lockPath, time.Millisecond); code != CodeCancelled {
		t.Fatalf("cancelled lock code=%s", code)
	}
	first, code := acquireCrossProcessLock(context.Background(), lockPath, 0)
	if code != "" || first == nil {
		t.Fatalf("first lock code=%s first=%v", code, first)
	}
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer timeoutCancel()
	if _, code := acquireCrossProcessLock(timeoutCtx, lockPath, time.Millisecond); code != CodeCancelled {
		t.Fatalf("contended lock code=%s", code)
	}
	first.release()
	first.release()
	var nilLock *crossProcessLock
	nilLock.release()
	second, code := acquireCrossProcessLock(context.Background(), lockPath, time.Millisecond)
	if code != "" {
		t.Fatalf("second lock code=%s", code)
	}
	second.release()
	if err := syncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("syncDir on missing directory succeeded")
	}
	if err := syncDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestStoreValidationBranches(t *testing.T) {
	for _, dir := range []string{"   ", ".", string(filepath.Separator)} {
		if _, code := cleanStateDir(dir); code != CodeInvalidArgument {
			t.Fatalf("cleanStateDir(%q)=%s", dir, code)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if _, code := cleanStateDir(home); code != CodeInvalidArgument {
			t.Fatalf("cleanStateDir(home)=%s", code)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := ensurePrivateDir(filepath.Join(file, "child")); code != CodeStateInsecure {
		t.Fatalf("ensure under file code=%s", code)
	}
	loose := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if code := verifyPrivateDir(loose); code != CodeStateInsecure {
		t.Fatalf("verify loose code=%s", code)
	}
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"oaiapp_ok", true},
		{"", false},
		{dynamicClientID, false},
		{"has space", false},
		{" leading", false},
		{"bad\nvalue", false},
		{strings.Repeat("a", 257), false},
	} {
		if got := validClientID(tc.value); got != tc.valid {
			t.Fatalf("validClientID(%q)=%v want %v", tc.value, got, tc.valid)
		}
	}
	if _, err := randomToken(func([]byte) (int, error) { return 0, errors.New("no random") }, 4); err == nil {
		t.Fatal("randomToken must propagate source failure")
	}
}

func TestValidEmailBranches(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"", true},
		{"user@example.com", true},
		{strings.Repeat("a", 251) + "@b.c", false},
		{"not-an-email", false},
		{"has space@example.com", false},
		{"<user@example.com>", false},
		{"user\x1b@example.com", false},
		{"user\t@example.com", false},
		{"user@example.com\u0085", false},
		{" user@example.com", false},
		{"user@example.com ", false},
	} {
		if got := validEmail(tc.value); got != tc.valid {
			t.Fatalf("validEmail(%q)=%v want %v", tc.value, got, tc.valid)
		}
	}
	if got := storedEmail("user\x1b@example.com"); got != "" {
		t.Fatalf("storedEmail with control = %q", got)
	}
}

func TestValidatePersistedStateCorruptTokenBranches(t *testing.T) {
	base := func() persistedState {
		state := persistedState{
			Version:      stateVersion,
			HostID:       "urn:uuid:123e4567-e89b-42d3-a456-426614174000",
			Registration: modelRegistration("oaiapp_bound", "user-1"),
			Tokens:       modelTokens(1),
		}
		return state
	}
	mutations := []func(*persistedState){
		func(s *persistedState) { s.Tokens.AccessToken = "" },
		func(s *persistedState) { s.Tokens.AccessToken = strings.Repeat("a", maxTokenBytes+1) },
		func(s *persistedState) { s.Tokens.RefreshToken = "" },
		func(s *persistedState) { s.Tokens.IDToken = strings.Repeat("a", maxIDTokenBytes+1) },
		func(s *persistedState) { s.Tokens.TokenType = "MAC" },
		func(s *persistedState) { s.Tokens.ExpiresAt = time.Time{} },
		func(s *persistedState) { s.Tokens.Scopes = nil },
		func(s *persistedState) { s.Tokens.Scopes = []string{"openid", "bad scope"} },
		func(s *persistedState) { s.Tokens.Scopes = append(s.Tokens.Scopes, "openid") },
		func(s *persistedState) { s.Registration.Subject = " " },
		func(s *persistedState) { s.Registration.Email = "not-an-email" },
		func(s *persistedState) { s.Registration.ClientID = dynamicClientID },
	}
	for index, mutate := range mutations {
		state := base()
		mutate(&state)
		if code := validatePersistedState(state); code != CodeStateCorrupt {
			t.Fatalf("mutation %d code=%s", index, code)
		}
	}
	if code := validatePersistedState(base()); code != "" {
		t.Fatalf("valid state code=%s", code)
	}
}

func TestMissingStateFileAndDirectWriteValidation(t *testing.T) {
	account, _, _, _ := newTestAccount(t)
	if err := os.Remove(account.statePath); err != nil {
		t.Fatal(err)
	}
	if _, code := account.readState(false); code != CodeStateCorrupt {
		t.Fatalf("missing state read code=%s", code)
	}
	if account.SignedIn() {
		t.Fatal("missing state signed in")
	}
	if code := account.writeState(persistedState{}); code != CodeStateCorrupt {
		t.Fatalf("write invalid code=%s", code)
	}
	recreated, err := New(account.dir)
	if err != nil {
		t.Fatal(err)
	}
	if !validHostID(readPersisted(t, recreated).HostID) {
		t.Fatal("recreated state has no host id")
	}
}

func TestNewRejectsStatePathDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plan-account")
	if err := os.MkdirAll(filepath.Join(dir, stateFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := New(dir)
	requireCode(t, err, CodeStateInsecure)
}

func TestDoOfficialDirectGuardsAndTransportFailures(t *testing.T) {
	account, _, _, _ := newTestAccount(t)
	if _, code := account.doOfficial(nil, http.MethodGet, discoveryEndpoint, "", nil); code != CodeInvalidArgument {
		t.Fatalf("nil ctx code=%s", code)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, code := account.doOfficial(cancelled, http.MethodGet, discoveryEndpoint, "", nil); code != CodeCancelled {
		t.Fatalf("cancelled code=%s", code)
	}
	if _, code := account.doOfficial(context.Background(), http.MethodGet, "https://evil.example/x", "", nil); code != CodeEndpointInvalid {
		t.Fatalf("evil endpoint code=%s", code)
	}
	account.deps.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
	if _, code := account.doOfficial(context.Background(), http.MethodGet, discoveryEndpoint, "", nil); code != CodeTemporaryFailure {
		t.Fatalf("transport failure code=%s", code)
	}
	account.deps.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := strings.Repeat("x", maxHTTPResponseBytes+1)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: req}, nil
	})}
	result, code := account.doOfficial(context.Background(), http.MethodGet, discoveryEndpoint, "", nil)
	if code != CodeTemporaryFailure || result.Status != 200 {
		t.Fatalf("oversized result=%+v code=%s", result, code)
	}
}

func TestDiscoveryFailureModes(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.discoveryStatus = 503
	err := account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeDiscoveryUnavailable)

	account2, fake2, _, _ := newTestAccount(t)
	fake2.discoveryOverrides = map[string]string{"revocation_endpoint": "https://evil.example/revoke"}
	err = account2.Login(context.Background(), fake2.openBrowser)
	requireCode(t, err, CodeEndpointInvalid)

	account3, fake3, _, _ := newTestAccount(t)
	realTransport := fake3
	_ = realTransport
	account3.deps.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == discoveryEndpoint {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{broken")), Request: req}, nil
		}
		return fake3.RoundTrip(req)
	})}
	err = account3.Login(context.Background(), fake3.openBrowser)
	requireCode(t, err, CodeDiscoveryUnavailable)
}

func TestTokenSetFromResponseBranches(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	expires := int64(3600)
	base := tokenResponse{
		AccessToken: "access", RefreshToken: "refresh", IDToken: "id-token", TokenType: "bearer", ExpiresIn: &expires, Scope: requestedScope,
	}
	got, code := func() (*tokenSet, Code) {
		account, _, _, _ := newTestAccount(t)
		return account.tokenSetFromResponse(base, now, true, "", nil)
	}()
	if code != "" || got.AccessToken != "access" || got.TokenType != "Bearer" {
		t.Fatalf("base tokenSet=%+v code=%s", got, code)
	}
	account, _, _, _ := newTestAccount(t)
	cases := []func(*tokenResponse){
		func(r *tokenResponse) { r.AccessToken = "" },
		func(r *tokenResponse) { r.AccessToken = "has space" },
		func(r *tokenResponse) { r.RefreshToken = "" },
		func(r *tokenResponse) { r.TokenType = "MAC" },
		func(r *tokenResponse) { r.ExpiresIn = nil },
		func(r *tokenResponse) { r.IDToken = "" },
		func(r *tokenResponse) { r.IDToken = "has space" },
		func(r *tokenResponse) { r.Scope = "\"bad\"" },
	}
	for index, mutate := range cases {
		response := base
		mutate(&response)
		if _, code := account.tokenSetFromResponse(response, now, true, "", nil); code != CodeTokenResponseInvalid {
			t.Fatalf("case %d code=%s", index, code)
		}
	}
	response := base
	response.IDToken = ""
	response.Scope = ""
	fallbackScopes, _ := normalizeScopes([]string{requestedScope})
	got, code = account.tokenSetFromResponse(response, now, false, "fallback-id", fallbackScopes)
	if code != "" || got.IDToken != "fallback-id" || scopeFailureCode(got.Scopes) != "" {
		t.Fatalf("fallback tokenSet=%+v code=%s", got, code)
	}
	if _, code := account.tokenSetFromResponse(response, now, false, "fallback-id", nil); code != CodeTokenResponseInvalid {
		t.Fatalf("no scopes code=%s", code)
	}
	earliest := flexibleTime{Value: now.Add(time.Minute)}
	response = base
	response.EarliestRefreshAt = &earliest
	got, code = account.tokenSetFromResponse(response, now, true, "", nil)
	if code != "" || !got.EarliestRefreshAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("earliest tokenSet=%+v code=%s", got, code)
	}
}

func TestFlexibleTimeAndOAuthParsingBranches(t *testing.T) {
	var nullTime flexibleTime
	if err := json.Unmarshal([]byte(`null`), &nullTime); err != nil || !nullTime.Value.IsZero() {
		t.Fatalf("null=%v err=%v", nullTime.Value, err)
	}
	var negative flexibleTime
	if err := json.Unmarshal([]byte(`-1.5`), &negative); err != nil || negative.Value.Unix() != -2 {
		t.Fatalf("negative=%v err=%v", negative.Value, err)
	}
	var numericText flexibleTime
	if err := json.Unmarshal([]byte(`"1700000000"`), &numericText); err != nil || numericText.Value.Unix() != 1700000000 {
		t.Fatalf("numeric text=%v err=%v", numericText.Value, err)
	}
	for _, raw := range []string{`"not-a-time"`, `[]`, `true`, `"unterminated`} {
		var value flexibleTime
		if err := json.Unmarshal([]byte(raw), &value); err == nil {
			t.Fatalf("invalid flexible time %s accepted as %v", raw, value.Value)
		}
	}
	if got := parseOAuthErrorCode([]byte(`{"error":{"error":"invalid_client"}}`)); got != "invalid_client" {
		t.Fatalf("object error field=%q", got)
	}
	if got := parseOAuthErrorCode([]byte(`{"error":123}`)); got != "" {
		t.Fatalf("numeric error=%q", got)
	}
	if got := parseOAuthErrorCode(nil); got != "" {
		t.Fatalf("empty error=%q", got)
	}
	var millisTime flexibleTime
	if err := json.Unmarshal([]byte(`1700000000000`), &millisTime); err != nil || millisTime.Value.Unix() != 1700000000 {
		t.Fatalf("millis=%v err=%v", millisTime.Value, err)
	}
	var naiveTime flexibleTime
	if err := json.Unmarshal([]byte(`"2023-11-14T22:13:20"`), &naiveTime); err != nil || naiveTime.Value.Unix() != 1700000000 {
		t.Fatalf("naive=%v err=%v", naiveTime.Value, err)
	}
	if boundedOAuthCode("valid-code_1.x") != "valid-code_1.x" || boundedOAuthCode("bad/code") != "" || boundedOAuthCode(strings.Repeat("a", 129)) != "" {
		t.Fatal("bounded oauth code validation incorrect")
	}
}

type stubListener struct {
	addr net.Addr
}

func (l stubListener) Accept() (net.Conn, error) { return nil, errors.New("stub") }
func (l stubListener) Close() error              { return nil }
func (l stubListener) Addr() net.Addr            { return l.addr }

func TestLoopbackRedirectURIRejectsNonLoopbackListener(t *testing.T) {
	udpAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}
	if _, code := loopbackRedirectURI(stubListener{addr: udpAddr}); code != CodeTemporaryFailure {
		t.Fatalf("udp listener code=%s", code)
	}
	if _, code := loopbackRedirectURI(stubListener{addr: nil}); code != CodeTemporaryFailure {
		t.Fatalf("nil addr code=%s", code)
	}
	shutdownCallbackServer(nil)
}

func TestRevokeOnceDirectBranches(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	confirmed, retryable, code := account.revokeOnce(cancelled, fakeRevocationEndpoint, "refresh", "client")
	if confirmed || retryable || code != CodeCancelled {
		t.Fatalf("cancelled revoke=%v/%v/%s", confirmed, retryable, code)
	}
	confirmed, retryable, _ = account.revokeOnce(context.Background(), "https://evil.example/revoke", "refresh", "client")
	if confirmed || !retryable {
		t.Fatalf("endpoint guarded revoke=%v/%v", confirmed, retryable)
	}
	fake.revokeStatuses = []int{400}
	confirmed, retryable, _ = account.revokeOnce(context.Background(), fakeRevocationEndpoint, "refresh", "client")
	if confirmed || retryable {
		t.Fatalf("400 revoke=%v/%v", confirmed, retryable)
	}
	fake.revokeStatuses = []int{429}
	confirmed, retryable, _ = account.revokeOnce(context.Background(), fakeRevocationEndpoint, "refresh", "client")
	if confirmed || !retryable {
		t.Fatalf("429 revoke=%v/%v", confirmed, retryable)
	}
}

func TestLoginSetupFailures(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	account.deps.listen = func(string, string) (net.Listener, error) {
		return nil, errors.New("listen failed")
	}
	requireCode(t, account.Login(context.Background(), fake.openBrowser), CodeTemporaryFailure)
	if readPersisted(t, account).Tokens != nil {
		t.Fatal("listener failure persisted tokens")
	}

	account2, fake2, _, _ := newTestAccount(t)
	calls := 0
	account2.deps.random = func(data []byte) (int, error) {
		calls++
		if calls == 2 {
			return 0, errors.New("random failed")
		}
		return len(data), nil
	}
	requireCode(t, account2.Login(context.Background(), fake2.openBrowser), CodeTemporaryFailure)

	account3, _, _, _ := newTestAccount(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := account3.Login(ctx, func(string) error {
		cancel()
		return nil
	})
	requireCode(t, err, CodeCancelled)
}

func TestRefreshIDTokenAndScopeFailuresQuarantineRotatedRefresh(t *testing.T) {
	t.Run("identity mismatch", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustLogin(t, account, fake)
		clock.Advance(3600 * time.Second)
		fake.refreshSubject = "user-2"
		token, err := account.AccessToken(context.Background())
		requireCode(t, err, CodeIdentityMismatch)
		if token != "" {
			t.Fatalf("identity mismatch refresh returned token %q", token)
		}
		assertQuarantined(t, account, "refresh-gen-2")
	})
	t.Run("invalid signature", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustLogin(t, account, fake)
		clock.Advance(3600 * time.Second)
		fake.signWithWrongKey = true
		token, err := account.AccessToken(context.Background())
		requireCode(t, err, CodeIDTokenInvalid)
		if token != "" {
			t.Fatalf("invalidly signed refresh returned token %q", token)
		}
		assertQuarantined(t, account, "refresh-gen-2")
	})
	t.Run("scope missing", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustLogin(t, account, fake)
		clock.Advance(3600 * time.Second)
		fake.refreshScope = "openid profile email offline_access resource.invoke"
		_, err := account.AccessToken(context.Background())
		requireCode(t, err, CodePlanNotEnabled)
		assertQuarantined(t, account, "refresh-gen-2")
	})
}

func TestRefreshOmittedIDTokenActivatesBoundAndMalformedWithholds(t *testing.T) {
	t.Run("omitted id token", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustLogin(t, account, fake)
		oldIDToken := readPersisted(t, account).Tokens.IDToken
		clock.Advance(3600 * time.Second)
		fake.omitRefreshIDToken = true
		fake.jwksStatus = 503
		token, err := account.AccessToken(context.Background())
		if err != nil || token != "access-gen-2" {
			t.Fatalf("omitted ID token refresh token=%q err=%v", token, err)
		}
		persisted := readPersisted(t, account)
		if persisted.Tokens.AccessToken != "access-gen-2" || persisted.Tokens.RefreshToken != "refresh-gen-2" || persisted.Tokens.IDToken != oldIDToken {
			t.Fatalf("omitted ID token refresh persisted tokens %+v", persisted.Tokens)
		}
		if persisted.PendingTokens != nil {
			t.Fatal("omitted ID token refresh stored pending tokens")
		}
		if persisted.Registration.Subject != "user-1" || persisted.Registration.Email != "user@example.com" || persisted.Registration.ClientID != fake.issuedClient {
			t.Fatalf("omitted ID token refresh changed registration %+v", persisted.Registration)
		}
		clock.Advance(3600 * time.Second)
		token, err = account.AccessToken(context.Background())
		if err != nil || token != "access-gen-3" {
			t.Fatalf("second omitted ID token refresh token=%q err=%v", token, err)
		}
		if got := fake.tokenFormAt(2).Get("refresh_token"); got != "refresh-gen-2" {
			t.Fatalf("second omitted ID token refresh presented %q", got)
		}
		if err := account.Logout(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-3" {
			t.Fatalf("logout after omitted ID token refresh revoked %q", got)
		}
	})
	t.Run("malformed token response", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustLogin(t, account, fake)
		clock.Advance(3600 * time.Second)
		fake.tokenType = ""
		token, err := account.AccessToken(context.Background())
		requireCode(t, err, CodeTokenResponseInvalid)
		if token != "" {
			t.Fatalf("malformed refresh returned %q", token)
		}
		assertQuarantined(t, account, "refresh-gen-2")
	})
}

func TestRefreshOmittedIDTokenScopeFailureDoesNotActivate(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.omitRefreshIDToken = true
	fake.refreshScope = "openid profile email offline_access resource.invoke"
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodePlanNotEnabled)
	if token != "" {
		t.Fatalf("scope-failed omitted ID token refresh returned %q", token)
	}
	assertQuarantined(t, account, "refresh-gen-2")
}

func TestRefreshSuppliedUnverifiedEmailKeepsVerifiedRegistrationEmail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"explicitly false", func(claims map[string]any) { claims["email_verified"] = false }},
		{"missing", func(claims map[string]any) { delete(claims, "email_verified") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, fake, clock, _ := newTestAccount(t)
			mustLogin(t, account, fake)
			clock.Advance(3600 * time.Second)
			fake.idTokenClaimsOverride = func(claims map[string]any, _ int, grant string) {
				if grant != "refresh_token" {
					return
				}
				claims["email"] = "attacker@example.com"
				tc.mutate(claims)
			}
			token, err := account.AccessToken(context.Background())
			if err != nil || token != "access-gen-2" {
				t.Fatalf("unverified email refresh token=%q err=%v", token, err)
			}
			persisted := readPersisted(t, account)
			if persisted.Registration.Email != "user@example.com" || persisted.Registration.Subject != "user-1" {
				t.Fatalf("unverified email refresh changed registration %+v", persisted.Registration)
			}
		})
	}
}

func TestRefreshSuppliedInvalidIDTokenNeverReusesIdentity(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.idTokenClaimsOverride = func(claims map[string]any, _ int, grant string) {
		if grant == "refresh_token" {
			claims["aud"] = "oaiapp_other"
		}
	}
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeIDTokenInvalid)
	if token != "" {
		t.Fatalf("invalid supplied ID token refresh returned %q", token)
	}
	assertQuarantined(t, account, "refresh-gen-2")
	persisted := readPersisted(t, account)
	if persisted.Registration.Email != "user@example.com" || persisted.Registration.Subject != "user-1" {
		t.Fatalf("invalid supplied ID token refresh changed registration %+v", persisted.Registration)
	}
}

func TestRefreshTokenEndpointNetworkOutagePreservesPendingAndRecovers(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	account.deps.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == tokenEndpoint {
			return nil, errors.New("dial failed SECRET-VALUE")
		}
		return fake.RoundTrip(req)
	})}
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeTemporaryFailure)
	if token != "" || strings.Contains(err.Error(), "SECRET-VALUE") {
		t.Fatalf("network outage refresh token=%q err=%v", token, err)
	}
	persisted := readPersisted(t, account)
	if persisted.Tokens.RefreshToken != "refresh-gen-1" || persisted.PendingTokens != nil {
		t.Fatalf("network outage refresh changed persisted state %+v", persisted)
	}
	account.deps.httpClient = &http.Client{Transport: fake}
	token, err = account.AccessToken(context.Background())
	if err != nil || token != "access-gen-2" {
		t.Fatalf("refresh after outage token=%q err=%v", token, err)
	}
}

func TestPendingPromotionWithUnverifiedEmailKeepsVerifiedRegistrationEmail(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.idTokenClaimsOverride = func(claims map[string]any, _ int, grant string) {
		if grant != "refresh_token" {
			return
		}
		claims["email"] = "attacker@example.com"
		claims["email_verified"] = false
	}
	fake.jwksStatus = 503
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeJWKSUnavailable)
	if token != "" || readPersisted(t, account).PendingTokens == nil {
		t.Fatalf("unverified email rotation token=%q must be pending", token)
	}
	fake.jwksStatus = 0
	token, err = account.AccessToken(context.Background())
	if err != nil || token != "access-gen-2" {
		t.Fatalf("pending promotion token=%q err=%v", token, err)
	}
	persisted := readPersisted(t, account)
	if persisted.Registration.Email != "user@example.com" || persisted.Registration.Subject != "user-1" || persisted.PendingTokens != nil {
		t.Fatalf("pending promotion state=%+v", persisted)
	}
}

func TestLogoutDiscoveryFailuresClearLocalTokens(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	fake.discoveryOverrides = map[string]string{"revocation_endpoint": ""}
	err := account.Logout(context.Background())
	requireCode(t, err, CodeRevocationUnconfirmed)
	if _, _, revokeCount, _ := fake.counts(); revokeCount != 0 {
		t.Fatalf("invalid revocation endpoint attempts=%d", revokeCount)
	}
	if account.SignedIn() {
		t.Fatal("invalid revocation endpoint must still clear local tokens")
	}

	account2, fake2, _, _ := newTestAccount(t)
	mustLogin(t, account2, fake2)
	fake2.discoveryStatus = 503
	err = account2.Logout(context.Background())
	requireCode(t, err, CodeRevocationUnconfirmed)
	if _, _, revokeCount, _ := fake2.counts(); revokeCount != 0 {
		t.Fatalf("discovery failure revoke attempts=%d", revokeCount)
	}
	if len(fake2.sleepDurations()) != 2 {
		t.Fatalf("discovery retry sleeps=%v", fake2.sleepDurations())
	}
	if account2.SignedIn() {
		t.Fatal("discovery failure must still clear local tokens")
	}
}

func TestLogoutSleepCancellationStillClearsLocalTokens(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	fake.revokeStatuses = []int{500, 200}
	account.deps.sleep = func(ctx context.Context, d time.Duration) error {
		return context.Canceled
	}
	err := account.Logout(context.Background())
	requireCode(t, err, CodeRevocationUnconfirmed)
	if account.SignedIn() {
		t.Fatal("cancelled retry must still clear local tokens")
	}
}

func validTestJWK() jwk {
	publicKey := signingKey().Public().(*rsa.PublicKey)
	return jwk{
		KID: "test-key-1",
		KTY: "RSA",
		Alg: "RS256",
		Use: "sig",
		N:   encodeBig(publicKey.N),
		E:   encodeBig(big.NewInt(int64(publicKey.E))),
	}
}

func encodeBig(value *big.Int) string {
	return base64.RawURLEncoding.EncodeToString(value.Bytes())
}

func TestParseRSAJWKAndSelectKeyBranches(t *testing.T) {
	valid := validTestJWK()
	if _, code := parseRSAJWK(valid); code != "" {
		t.Fatalf("valid jwk code=%s", code)
	}
	mutations := []func(*jwk){
		func(k *jwk) { k.KTY = "EC" },
		func(k *jwk) { k.Alg = "HS256" },
		func(k *jwk) { k.Use = "enc" },
		func(k *jwk) { k.KeyOps = []string{"sign"} },
		func(k *jwk) { k.N = "%%%" },
		func(k *jwk) { k.N = encodeBig(big.NewInt(12345)) },
		func(k *jwk) { k.E = "%%%" },
		func(k *jwk) { k.E = encodeBig(big.NewInt(2)) },
		func(k *jwk) { k.E = encodeBig(big.NewInt(4)) },
		func(k *jwk) { k.E = base64.RawURLEncoding.EncodeToString([]byte{1, 2, 3, 4, 5}) },
	}
	for index, mutate := range mutations {
		candidate := valid
		mutate(&candidate)
		if _, code := parseRSAJWK(candidate); code != CodeIDTokenInvalid {
			t.Fatalf("mutation %d code=%s", index, code)
		}
	}
	candidate := valid
	candidate.KeyOps = []string{"verify"}
	if _, code := parseRSAJWK(candidate); code != "" {
		t.Fatalf("verify key_ops code=%s", code)
	}
	if _, code := selectSigningKey([]jwk{valid, valid}, valid.KID); code != CodeIDTokenInvalid {
		t.Fatalf("duplicate kid code=%s", code)
	}
	if _, code := selectSigningKey([]jwk{valid}, "missing"); code != CodeIDTokenInvalid {
		t.Fatalf("missing kid code=%s", code)
	}
	invalid := valid
	invalid.KTY = "EC"
	if _, code := selectSigningKey([]jwk{invalid}, valid.KID); code != CodeIDTokenInvalid {
		t.Fatalf("invalid selected key code=%s", code)
	}
	if _, ok := decodeBase64URLSegment(""); ok {
		t.Fatal("empty segment accepted")
	}
	if _, ok := decodeBase64URLSegment("%%%"); ok {
		t.Fatal("invalid segment accepted")
	}
	if audienceMatches(nil, "client") || audienceMatches(json.RawMessage(`123`), "client") || audienceMatches(json.RawMessage(`[123]`), "client") {
		t.Fatal("invalid audience accepted")
	}
	if subtleCompare("abc", "ab") != 0 || subtleCompare("abc", "abd") != 0 || subtleCompare("abc", "abc") != 1 {
		t.Fatal("subtleCompare incorrect")
	}
}

func TestRefreshWithholdsRotatedTokensWhenJWKSUnavailableAndStoresPending(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	oldIDToken := readPersisted(t, account).Tokens.IDToken
	clock.Advance(3600 * time.Second)
	fake.jwksStatus = 503
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeJWKSUnavailable)
	if token != "" {
		t.Fatalf("jwks outage refresh returned unvalidated token %q", token)
	}
	state := readPersisted(t, account)
	if state.Tokens.AccessToken != "access-gen-1" || state.Tokens.RefreshToken != "refresh-gen-1" || state.Tokens.IDToken != oldIDToken {
		t.Fatalf("jwks outage refresh activated rotated tokens %+v", state.Tokens)
	}
	if state.PendingTokens == nil || state.PendingTokens.AccessToken != "access-gen-2" || state.PendingTokens.RefreshToken != "refresh-gen-2" || state.PendingTokens.IDToken == oldIDToken {
		t.Fatalf("jwks outage refresh pending=%+v", state.PendingTokens)
	}
	_, tokenCount, _, _ := fake.counts()
	if tokenCount != 2 {
		t.Fatalf("token calls=%d, want exchange plus one refresh", tokenCount)
	}
	token, err = account.AccessToken(context.Background())
	requireCode(t, err, CodeJWKSUnavailable)
	if token != "" {
		t.Fatalf("pending retry during jwks outage returned %q", token)
	}
	_, tokenCount, _, _ = fake.counts()
	if tokenCount != 2 {
		t.Fatalf("pending retry during jwks outage made token calls=%d", tokenCount)
	}
	fake.jwksStatus = 0
	token, err = account.AccessToken(context.Background())
	if err != nil || token != "access-gen-2" {
		t.Fatalf("recovery promotion token=%q err=%v", token, err)
	}
	_, tokenCount, _, _ = fake.counts()
	if tokenCount != 2 {
		t.Fatalf("pending promotion made token calls=%d, want validated pending reuse", tokenCount)
	}
	state = readPersisted(t, account)
	if state.Tokens.AccessToken != "access-gen-2" || state.Tokens.RefreshToken != "refresh-gen-2" || state.PendingTokens != nil {
		t.Fatalf("promoted state=%+v", state)
	}
	if state.Tokens.IDToken == oldIDToken {
		t.Fatal("promoted refresh must replace retained ID token")
	}
}

func TestPendingPromotionFailuresQuarantineNewestRefresh(t *testing.T) {
	t.Run("wrong subject", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustLogin(t, account, fake)
		clock.Advance(3600 * time.Second)
		fake.refreshSubject = "user-2"
		fake.jwksStatus = 503
		if token, err := account.AccessToken(context.Background()); token != "" || CodeOf(err) != CodeJWKSUnavailable {
			t.Fatalf("outage token=%q err=%v", token, err)
		}
		if readPersisted(t, account).PendingTokens == nil {
			t.Fatal("wrong-subject rotation must be pending during outage")
		}
		fake.jwksStatus = 0
		token, err := account.AccessToken(context.Background())
		requireCode(t, err, CodeIdentityMismatch)
		if token != "" {
			t.Fatalf("wrong-subject pending promotion returned %q", token)
		}
		assertQuarantined(t, account, "refresh-gen-2")
	})
	t.Run("invalid signature", func(t *testing.T) {
		account, fake, clock, _ := newTestAccount(t)
		mustLogin(t, account, fake)
		clock.Advance(3600 * time.Second)
		fake.signWithWrongKey = true
		fake.jwksStatus = 503
		if token, err := account.AccessToken(context.Background()); token != "" || CodeOf(err) != CodeJWKSUnavailable {
			t.Fatalf("outage token=%q err=%v", token, err)
		}
		fake.jwksStatus = 0
		token, err := account.AccessToken(context.Background())
		requireCode(t, err, CodeIDTokenInvalid)
		if token != "" {
			t.Fatalf("invalid pending promotion returned %q", token)
		}
		assertQuarantined(t, account, "refresh-gen-2")
	})
}

func TestPendingRotationStateTransitions(t *testing.T) {
	bound := &registration{Issuer: issuer, ClientID: "oaiapp_testclient", Subject: "user-1", Email: "user@example.com"}
	signed := persistedState{Version: stateVersion, HostID: "urn:uuid:123e4567-e89b-12d3-a456-426614174000", Registration: bound, Tokens: modelTokens(1)}
	pending, code := applyPendingRotation(signed, modelTokens(2))
	if code != "" {
		t.Fatalf("applyPendingRotation code=%s", code)
	}
	if pending.Tokens.RefreshToken != "refresh-gen-1" || pending.PendingTokens == nil || pending.PendingTokens.RefreshToken != "refresh-gen-2" {
		t.Fatalf("pending state=%+v", pending)
	}
	if code := validatePersistedState(pending); code != "" {
		t.Fatalf("pending state code=%s", code)
	}
	promoted, code := applyRefresh(pending, pending.PendingTokens)
	if code != "" || promoted.PendingTokens != nil || promoted.Tokens.RefreshToken != "refresh-gen-2" {
		t.Fatalf("promoted=%+v code=%s", promoted, code)
	}
	cleared := applyTokenClear(pending)
	if cleared.Tokens != nil || cleared.PendingTokens != nil || cleared.Registration == nil {
		t.Fatalf("cleared=%+v", cleared)
	}
	orphan := persistedState{Version: stateVersion, HostID: signed.HostID, Registration: bound, PendingTokens: modelTokens(1)}
	if code := validatePersistedState(orphan); code != CodeStateCorrupt {
		t.Fatalf("pending without active code=%s", code)
	}
	if _, code := applyPendingRotation(persistedState{}, modelTokens(1)); code != CodeNotSignedIn {
		t.Fatalf("pending on signed-out code=%s", code)
	}
	if _, code := applyPendingRotation(signed, nil); code != CodeTokenResponseInvalid {
		t.Fatalf("pending nil tokens code=%s", code)
	}
}

func TestLoginJWKSUnavailableDoesNotPersistRegistration(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.jwksStatus = 503
	err := account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeJWKSUnavailable)
	state := readPersisted(t, account)
	if state.Registration != nil || state.Tokens != nil {
		t.Fatalf("state=%+v", state)
	}
}
