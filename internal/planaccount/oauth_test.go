package planaccount

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestEvaluateCallbackStateErrorAndClientRules(t *testing.T) {
	bound := &registration{Issuer: issuer, ClientID: "oaiapp_bound", Subject: "user-1"}
	cases := []struct {
		name       string
		query      url.Values
		pending    pendingLogin
		wantOK     bool
		want       Code
		wantIgnore bool
	}{
		{
			name:    "new registration success",
			query:   url.Values{"code": {"c1"}, "state": {"s1"}, "client_id": {"oaiapp_new"}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			wantOK:  true,
		},
		{
			name:    "returning success without client",
			query:   url.Values{"code": {"c1"}, "state": {"s1"}},
			pending: pendingLogin{State: "s1", KnownClientID: "oaiapp_bound", Bound: bound},
			wantOK:  true,
		},
		{
			name:       "state mismatch wins over access denied",
			query:      url.Values{"error": {"access_denied"}, "state": {"wrong"}},
			pending:    pendingLogin{State: "s1", RequireCallbackClient: true},
			want:       CodeStateMismatch,
			wantIgnore: true,
		},
		{
			name:       "missing state ignored",
			query:      url.Values{"code": {"c1"}, "client_id": {"oaiapp_new"}},
			pending:    pendingLogin{State: "s1", RequireCallbackClient: true},
			want:       CodeStateMismatch,
			wantIgnore: true,
		},
		{
			name:       "empty state ignored",
			query:      url.Values{"code": {"c1"}, "state": {""}, "client_id": {"oaiapp_new"}},
			pending:    pendingLogin{State: "s1", RequireCallbackClient: true},
			want:       CodeStateMismatch,
			wantIgnore: true,
		},
		{
			name:    "correct state duplicate code terminates",
			query:   url.Values{"code": {"c1", "c2"}, "state": {"s1"}, "client_id": {"oaiapp_new"}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			want:    CodeInvalidCallback,
		},
		{
			name:    "access denied",
			query:   url.Values{"error": {"access_denied"}, "state": {"s1"}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			want:    CodeAccessDenied,
		},
		{
			name:    "other authorization error",
			query:   url.Values{"error": {"server_error"}, "state": {"s1"}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			want:    CodeAuthorizationFailed,
		},
		{
			name:    "error and code together",
			query:   url.Values{"error": {"server_error"}, "code": {"c1"}, "state": {"s1"}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			want:    CodeInvalidCallback,
		},
		{
			name:       "duplicate state ignored",
			query:      url.Values{"code": {"c1"}, "state": {"s1", "s1"}},
			pending:    pendingLogin{State: "s1", RequireCallbackClient: true},
			want:       CodeStateMismatch,
			wantIgnore: true,
		},
		{
			name:    "missing code",
			query:   url.Values{"state": {"s1"}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			want:    CodeInvalidCallback,
		},
		{
			name:    "registration without issued client",
			query:   url.Values{"code": {"c1"}, "state": {"s1"}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			want:    CodeRegistrationIncomplete,
		},
		{
			name:    "registration with dynamic client rejected",
			query:   url.Values{"code": {"c1"}, "state": {"s1"}, "client_id": {dynamicClientID}},
			pending: pendingLogin{State: "s1", RequireCallbackClient: true},
			want:    CodeInvalidCallback,
		},
		{
			name:    "returning different client",
			query:   url.Values{"code": {"c1"}, "state": {"s1"}, "client_id": {"oaiapp_other"}},
			pending: pendingLogin{State: "s1", KnownClientID: "oaiapp_bound", Bound: bound},
			want:    CodeClientMismatch,
		},
		{
			name:    "retry known client without callback client",
			query:   url.Values{"code": {"c1"}, "state": {"s1"}},
			pending: pendingLogin{State: "s1", KnownClientID: "oaiapp_issued"},
			wantOK:  true,
		},
		{
			name:    "retry different callback client",
			query:   url.Values{"code": {"c1"}, "state": {"s1"}, "client_id": {"oaiapp_other"}},
			pending: pendingLogin{State: "s1", KnownClientID: "oaiapp_issued"},
			want:    CodeClientMismatch,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome := evaluateCallback(tc.query, tc.pending)
			if outcome.OK != tc.wantOK || outcome.Code != tc.want || outcome.Ignore != tc.wantIgnore {
				t.Fatalf("outcome = %+v, want ok=%v code=%s ignore=%v", outcome, tc.wantOK, tc.want, tc.wantIgnore)
			}
			if tc.wantOK && outcome.IssuedClientID == dynamicClientID {
				t.Fatal("issued client must never be dynamic")
			}
		})
	}
}

func TestLoginCallbackModesDoNotExchangeOrMutateState(t *testing.T) {
	cases := []struct {
		mode string
		want Code
	}{
		{"access_denied", CodeAccessDenied},
		{"other_error", CodeAuthorizationFailed},
		{"omit_client", CodeRegistrationIncomplete},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			account, fake, _, _ := newTestAccount(t)
			fake.callbackMode = tc.mode
			before, _ := json.Marshal(readPersisted(t, account))
			err := account.Login(context.Background(), fake.openBrowser)
			requireCode(t, err, tc.want)
			_, tokenCount, _, _ := fake.counts()
			if tokenCount != 0 {
				t.Fatalf("token calls = %d", tokenCount)
			}
			after, _ := json.Marshal(readPersisted(t, account))
			if string(before) != string(after) {
				t.Fatal("failed callback changed persisted state")
			}
		})
	}
}

func TestLoginIgnoresStrayCallbacksUntilLegitimateCallback(t *testing.T) {
	for _, mode := range []string{"wrong_state_then_correct", "missing_state_then_correct", "wrong_state_access_denied_then_correct"} {
		t.Run(mode, func(t *testing.T) {
			account, fake, _, _ := newTestAccount(t)
			fake.callbackMode = mode
			if err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm()); err != nil {
				t.Fatalf("login with stray callbacks: %v", err)
			}
			if !account.SignedIn() {
				t.Fatal("login must complete after ignored stray callbacks")
			}
			_, tokenCount, _, _ := fake.counts()
			if tokenCount != 1 {
				t.Fatalf("token calls = %d, want only the legitimate exchange", tokenCount)
			}
		})
	}
}

func TestLoginWrongStateOnlyCallbackTimesOutWithoutPersisting(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	account.deps.callbackTimeout = 100 * time.Millisecond
	fake.callbackMode = "wrong_state"
	before, _ := json.Marshal(readPersisted(t, account))
	err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm())
	requireCode(t, err, CodeLoginTimeout)
	_, tokenCount, _, _ := fake.counts()
	if tokenCount != 0 {
		t.Fatalf("token calls = %d", tokenCount)
	}
	after, _ := json.Marshal(readPersisted(t, account))
	if string(before) != string(after) {
		t.Fatal("timed out stray callback changed persisted state")
	}
}

func TestLoginCorrectStateProviderDenialTerminates(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.callbackMode = "access_denied"
	err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm())
	requireCode(t, err, CodeAccessDenied)
	_, tokenCount, _, _ := fake.counts()
	if tokenCount != 0 {
		t.Fatal("correct-state denial must not reach token endpoint")
	}
	if readPersisted(t, account).Tokens != nil {
		t.Fatal("correct-state denial persisted tokens")
	}
}

func TestLoginBrowserErrorIsBoundedAndDoesNotLeak(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	err := account.Login(context.Background(), func(string) error {
		return errors.New("failed to open https://example.invalid/?token=SECRET")
	})
	requireCode(t, err, CodeBrowserOpenFailed)
	if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "example.invalid") {
		t.Fatalf("world-facing error leaked opener detail: %v", err)
	}
	_ = fake
}

func TestCallbackServerIgnoresWrongPathAndMethodBeforeRealCallback(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	openBrowser := func(auth string) error {
		parsed, err := url.Parse(auth)
		if err != nil {
			return err
		}
		redirect := parsed.Query().Get("redirect_uri")
		parsedRedirect, err := url.Parse(redirect)
		if err != nil {
			return err
		}
		wrongPath := (&url.URL{Scheme: parsedRedirect.Scheme, Host: parsedRedirect.Host, Path: "/other"}).String()
		resp, err := http.Get(wrongPath)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("wrong path status=%d", resp.StatusCode)
		}
		req, err := http.NewRequest(http.MethodPost, redirect, strings.NewReader("x"))
		if err != nil {
			return err
		}
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("wrong method status=%d", resp.StatusCode)
		}
		return fake.openBrowser(auth)
	}
	if err := account.LoginWithConfirmation(context.Background(), openBrowser, alwaysConfirm()); err != nil {
		t.Fatal(err)
	}
	if !account.SignedIn() {
		t.Fatal("login must complete after ignored stray requests")
	}
}

func TestDiscoveryEndpointMismatchBlocksLoginBeforeBrowser(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.discoveryOverrides = map[string]string{
		"token_endpoint": "https://evil.example/token",
	}
	browserCalled := false
	err := account.Login(context.Background(), func(string) error {
		browserCalled = true
		return nil
	})
	requireCode(t, err, CodeEndpointInvalid)
	if browserCalled {
		t.Fatal("browser opened despite invalid discovery")
	}
}

func TestDiscoveryRedirectIsNotFollowed(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.discoveryRedirect = true
	err := account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeDiscoveryUnavailable)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, requestURL := range fake.requestURLs {
		if strings.Contains(requestURL, "evil.example") {
			t.Fatalf("redirect target contacted: %s", requestURL)
		}
	}
	if len(fake.requestURLs) != 1 {
		t.Fatalf("requests = %v", fake.requestURLs)
	}
}

func TestOfficialEndpointValidation(t *testing.T) {
	valid := []string{issuer, authorizationEndpoint, tokenEndpoint, discoveryEndpoint, jwksEndpoint}
	for _, value := range valid {
		if !validateHTTPRequestURL(value) {
			t.Fatalf("valid endpoint rejected: %s", value)
		}
	}
	invalid := []string{
		"http://auth.openai.com/token",
		"https://auth.openai.com.evil.example/token",
		"https://evil-auth.openai.com/token",
		"https://user@auth.openai.com/token",
		"https://auth.openai.com/token#fragment",
		"https://auth.openai.com:8443/token",
		"https://auth.openai.com/token?x=1",
		" https://auth.openai.com/token",
		"",
	}
	for _, value := range invalid {
		if validateHTTPRequestURL(value) {
			t.Fatalf("invalid endpoint accepted: %q", value)
		}
	}
	if !validateRevocationEndpoint("https://auth.openai.com/api/accounts/oauth/revoke") {
		t.Fatal("official revocation endpoint rejected")
	}
	if validateRevocationEndpoint("https://auth.openai.com/") {
		t.Fatal("root revocation endpoint accepted")
	}
}

func TestExchangeInvalidGrantRetriesOnceWithIssuedClient(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.exchangeErrors = []string{"invalid_grant"}
	if err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm()); err != nil {
		t.Fatal(err)
	}
	authorizeCount, tokenCount, _, _ := fake.counts()
	if authorizeCount != 2 || tokenCount != 2 {
		t.Fatalf("authorize/token counts = %d/%d", authorizeCount, tokenCount)
	}
	first := fake.authorizeAt(0)
	second := fake.authorizeAt(1)
	if first.Get("client_id") != dynamicClientID || first.Get("agent_name_hint") != "Smidja" {
		t.Fatalf("first authorize = %v", first)
	}
	if second.Get("client_id") != fake.issuedClient || second.Has("agent_name_hint") {
		t.Fatalf("retry authorize = %v", second)
	}
	if second.Get("state") == first.Get("state") || second.Get("nonce") == first.Get("nonce") {
		t.Fatal("retry must use fresh state and nonce")
	}
	if fake.tokenFormAt(1).Get("client_id") != fake.issuedClient {
		t.Fatalf("retry token form = %v", fake.tokenFormAt(1))
	}
}

func TestLoginMalformedTokenResponsesDoNotPersistTokens(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(fake *fakeOpenAI)
	}{
		{"wrong token type", func(fake *fakeOpenAI) { fake.tokenType = "MAC" }},
		{"missing token type", func(fake *fakeOpenAI) { fake.tokenType = "" }},
		{"zero expiry", func(fake *fakeOpenAI) { fake.expiresIn = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account, fake, _, _ := newTestAccount(t)
			tc.mutate(fake)
			err := account.Login(context.Background(), fake.openBrowser)
			requireCode(t, err, CodeTokenResponseInvalid)
			if readPersisted(t, account).Tokens != nil {
				t.Fatal("malformed token response persisted tokens")
			}
		})
	}
}

func TestOAuthErrorCodeParsingIsBounded(t *testing.T) {
	if got := parseOAuthErrorCode([]byte(`{"error":"invalid_grant"}`)); got != "invalid_grant" {
		t.Fatalf("string error = %q", got)
	}
	if got := parseOAuthErrorCode([]byte(`{"error":{"code":"refresh_token_reused"}}`)); got != "refresh_token_reused" {
		t.Fatalf("object error = %q", got)
	}
	if got := parseOAuthErrorCode([]byte(`{"error":"bad\nsecret"}`)); got != "" {
		t.Fatalf("unbounded error accepted = %q", got)
	}
	if got := parseOAuthErrorCode([]byte(`not json`)); got != "" {
		t.Fatalf("invalid json error = %q", got)
	}
}

func TestExtractRefreshTokenFromInvalidTokenResponse(t *testing.T) {
	tooLongToken := strings.Repeat("r", maxTokenBytes+1)
	oversized := `{"refresh_token":"refresh-gen-2","pad":"` + strings.Repeat("x", maxHTTPResponseBytes) + `"}`
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "expires in string", body: `{"access_token":"access-gen-2","refresh_token":"refresh-gen-2","token_type":"Bearer","expires_in":"3600","scope":"openid"}`, want: "refresh-gen-2"},
		{name: "access token number", body: `{"access_token":123,"refresh_token":"refresh-gen-2","expires_in":3600}`, want: "refresh-gen-2"},
		{name: "scope array", body: `{"refresh_token":"refresh-gen-2","scope":["openid"],"expires_in":3600}`, want: "refresh-gen-2"},
		{name: "missing refresh token", body: `{"access_token":"access-gen-2","expires_in":"3600"}`},
		{name: "refresh token number", body: `{"refresh_token":123,"expires_in":"3600"}`},
		{name: "refresh token null", body: `{"refresh_token":null,"expires_in":"3600"}`},
		{name: "refresh token empty", body: `{"refresh_token":"","expires_in":"3600"}`},
		{name: "refresh token space", body: `{"refresh_token":"has space","expires_in":"3600"}`},
		{name: "refresh token too long", body: `{"refresh_token":"` + tooLongToken + `","expires_in":"3600"}`},
		{name: "truncated", body: `{"refresh_token":"refresh-gen-2","expires_in":"3600"`},
		{name: "trailing garbage", body: `{"refresh_token":"refresh-gen-2","expires_in":"3600"} garbage`},
		{name: "second value", body: `{"refresh_token":"refresh-gen-2","expires_in":"3600"}{}`},
		{name: "top level array", body: `[{"refresh_token":"refresh-gen-2"}]`},
		{name: "top level null", body: `null`},
		{name: "plain text", body: `refresh_token=refresh-gen-2`},
		{name: "empty", body: ""},
		{name: "oversized", body: oversized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractRefreshToken([]byte(tc.body)); got != tc.want {
				t.Fatalf("extractRefreshToken = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFlexibleTimeAcceptsUnixAndRFC3339(t *testing.T) {
	var numeric flexibleTime
	if err := json.Unmarshal([]byte(`1700000000`), &numeric); err != nil {
		t.Fatal(err)
	}
	if numeric.Value.Unix() != 1700000000 {
		t.Fatalf("numeric = %v", numeric.Value)
	}
	var text flexibleTime
	if err := json.Unmarshal([]byte(`"2023-11-14T22:13:20Z"`), &text); err != nil {
		t.Fatal(err)
	}
	if text.Value.Unix() != 1700000000 {
		t.Fatalf("rfc3339 = %v", text.Value)
	}
}

func TestTokenExpiryBounds(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	zero := int64(0)
	if _, code := tokenExpiry(now, &zero); code != CodeTokenResponseInvalid {
		t.Fatalf("zero expiry code=%s", code)
	}
	huge := int64(8 * 24 * 3600)
	if _, code := tokenExpiry(now, &huge); code != CodeTokenResponseInvalid {
		t.Fatalf("huge expiry code=%s", code)
	}
	valid := int64(3600)
	got, code := tokenExpiry(now, &valid)
	if code != "" || !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("valid expiry got=%v code=%s", got, code)
	}
}

func TestReturningLoginWithDifferentCallbackClientIsRejectedBeforeExchange(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, tokenCountBefore, _, _ := fake.counts()
	fake.callbackMode = "wrong_client"
	err := account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeClientMismatch)
	_, tokenCountAfter, _, _ := fake.counts()
	if tokenCountAfter != tokenCountBefore {
		t.Fatal("client mismatch must not reach token endpoint")
	}
	state := readPersisted(t, account)
	if state.Registration.ClientID != fake.issuedClient || state.Tokens != nil {
		t.Fatalf("state = %+v", state)
	}
}
