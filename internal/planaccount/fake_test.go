package planaccount

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeRevocationEndpoint = issuer + "/api/accounts/oauth/revoke"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

var (
	testKeyOnce  sync.Once
	testKey      *rsa.PrivateKey
	testKey2Once sync.Once
	testKey2     *rsa.PrivateKey
)

func signingKey() *rsa.PrivateKey {
	testKeyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		testKey = key
	})
	return testKey
}

func wrongSigningKey() *rsa.PrivateKey {
	testKey2Once.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		testKey2 = key
	})
	return testKey2
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(duration)
}

func (c *testClock) Set(value time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = value
}

type fakeOpenAI struct {
	clock *testClock
	key   *rsa.PrivateKey
	kid   string

	issuedClient string
	subject      string
	email        string
	grantedScope string
	refreshScope string
	expiresIn    int64
	tokenType    string

	discoveryOverrides    map[string]string
	discoveryStatus       int
	jwksStatus            int
	discoveryRedirect     bool
	revokeEndpoint        string
	exchangeError         string
	exchangeErrors        []string
	exchangeStatus        int
	refreshError          string
	refreshStatus         int
	refreshSubject        string
	refreshIDTokenMode    string
	refreshMalformedField string
	omitRefreshIDToken    bool
	earliestFor           func(generation int, now time.Time) *time.Time
	signWithWrongKey      bool
	idTokenClaimsOverride func(claims map[string]any, generation int, grant string)

	revokeStatuses []int
	revokeBlock    chan struct{}
	revokeStarted  chan struct{}
	refreshBlock   chan struct{}
	refreshStarted chan struct{}
	browserBlock   chan struct{}
	browserStarted chan struct{}
	callbackMode   string

	mu             sync.Mutex
	authorize      []url.Values
	tokenForms     []url.Values
	revokeForms    []url.Values
	requestURLs    []string
	sleeps         []time.Duration
	generation     int
	currentRefresh string
	pendingNonce   string
	pendingSubject string
	boundSubject   string
}

func newFakeOpenAI(clock *testClock) *fakeOpenAI {
	return &fakeOpenAI{
		clock:          clock,
		key:            signingKey(),
		kid:            "test-key-1",
		issuedClient:   "oaiapp_testclient",
		subject:        "user-1",
		email:          "user@example.com",
		grantedScope:   requestedScope,
		expiresIn:      3600,
		tokenType:      "Bearer",
		revokeEndpoint: fakeRevocationEndpoint,
	}
}

func (f *fakeOpenAI) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.requestURLs = append(f.requestURLs, req.URL.String())
	f.mu.Unlock()
	if req.URL.Scheme != "https" || req.URL.Host != "auth.openai.com" {
		return nil, fmt.Errorf("unexpected request url %s", req.URL.String())
	}
	switch req.URL.String() {
	case discoveryEndpoint:
		return f.discoveryResponse(req), nil
	case jwksEndpoint:
		return f.jwksResponse(req), nil
	case tokenEndpoint:
		return f.tokenResponse(req)
	case f.revokeEndpoint:
		return f.revokeResponse(req)
	default:
		if req.URL.String() == "https://evil.example/discovery" {
			return nil, errors.New("redirect target was contacted")
		}
		return nil, fmt.Errorf("unexpected endpoint %s", req.URL.String())
	}
}

func jsonResponse(req *http.Request, status int, value any) *http.Response {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	header := make(http.Header)
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(data)),
		ContentLength: int64(len(data)),
		Request:       req,
	}
}

func emptyResponse(req *http.Request, status int) *http.Response {
	header := make(http.Header)
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader("")),
		ContentLength: 0,
		Request:       req,
	}
}

func (f *fakeOpenAI) discoveryResponse(req *http.Request) *http.Response {
	if f.discoveryRedirect {
		resp := emptyResponse(req, http.StatusFound)
		resp.Header.Set("Location", "https://evil.example/discovery")
		return resp
	}
	if f.discoveryStatus != 0 {
		return jsonResponse(req, f.discoveryStatus, map[string]string{"error": "temporary"})
	}
	doc := map[string]string{
		"issuer":                 issuer,
		"authorization_endpoint": authorizationEndpoint,
		"token_endpoint":         tokenEndpoint,
		"jwks_uri":               jwksEndpoint,
		"revocation_endpoint":    f.revokeEndpoint,
	}
	for key, value := range f.discoveryOverrides {
		if value == "" {
			delete(doc, key)
		} else {
			doc[key] = value
		}
	}
	return jsonResponse(req, http.StatusOK, doc)
}

func (f *fakeOpenAI) jwksResponse(req *http.Request) *http.Response {
	if f.jwksStatus != 0 {
		return jsonResponse(req, f.jwksStatus, map[string]string{"error": "temporary"})
	}
	public := f.key.Public().(*rsa.PublicKey)
	n := base64.RawURLEncoding.EncodeToString(public.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes())
	doc := map[string]any{
		"keys": []map[string]any{{
			"kid": f.kid,
			"kty": "RSA",
			"alg": "RS256",
			"use": "sig",
			"n":   n,
			"e":   e,
		}},
	}
	return jsonResponse(req, http.StatusOK, doc)
}

func signClaims(key *rsa.PrivateKey, kid string, claims map[string]any) string {
	header := map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		panic(err)
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(payloadBytes)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func (f *fakeOpenAI) makeIDTokenLocked(audience string, nonce string, subject string, generation int, grant string) string {
	now := f.clock.Now()
	claims := map[string]any{
		"iss":            issuer,
		"aud":            audience,
		"sub":            subject,
		"exp":            now.Add(time.Hour).Unix(),
		"iat":            now.Unix(),
		"email":          f.email,
		"email_verified": true,
	}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	if f.idTokenClaimsOverride != nil {
		f.idTokenClaimsOverride(claims, generation, grant)
	}
	key := f.key
	if f.signWithWrongKey {
		key = wrongSigningKey()
	}
	return signClaims(key, f.kid, claims)
}

func readForm(req *http.Request) url.Values {
	if req.Body == nil {
		return url.Values{}
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		panic(err)
	}
	values, err := url.ParseQuery(string(data))
	if err != nil {
		panic(err)
	}
	return values
}

func (f *fakeOpenAI) tokenResponse(req *http.Request) (*http.Response, error) {
	form := readForm(req)
	f.mu.Lock()
	f.tokenForms = append(f.tokenForms, form)
	f.mu.Unlock()
	grant := form.Get("grant_type")
	if grant == "refresh_token" {
		if f.refreshStarted != nil {
			select {
			case f.refreshStarted <- struct{}{}:
			default:
			}
		}
		if f.refreshBlock != nil {
			<-f.refreshBlock
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if grant == "authorization_code" {
		if form.Get("client_id") == dynamicClientID || form.Get("client_id") == "" {
			return jsonResponse(req, 400, map[string]string{"error": "invalid_request"}), nil
		}
		exchangeCode := f.exchangeError
		if len(f.exchangeErrors) > 0 {
			exchangeCode = f.exchangeErrors[0]
			f.exchangeErrors = f.exchangeErrors[1:]
		}
		if exchangeCode != "" {
			status := f.exchangeStatus
			if status == 0 {
				status = 400
			}
			return jsonResponse(req, status, map[string]string{"error": exchangeCode}), nil
		}
		f.generation++
		f.boundSubject = f.pendingSubject
		if f.boundSubject == "" {
			f.boundSubject = f.subject
		}
		f.currentRefresh = fmt.Sprintf("refresh-gen-%d", f.generation)
		subject := f.pendingSubject
		if subject == "" {
			subject = f.subject
		}
		idToken := f.makeIDTokenLocked(form.Get("client_id"), f.pendingNonce, subject, f.generation, grant)
		resp := f.tokenBodyLocked(f.generation, idToken, f.grantedScope)
		return jsonResponse(req, 200, resp), nil
	}
	if grant == "refresh_token" {
		if f.refreshError != "" {
			status := f.refreshStatus
			if status == 0 {
				status = 400
			}
			return jsonResponse(req, status, map[string]string{"error": f.refreshError}), nil
		}
		if form.Get("refresh_token") != f.currentRefresh {
			return jsonResponse(req, 400, map[string]string{"error": "invalid_grant"}), nil
		}
		if form.Get("scope") != "" {
			return jsonResponse(req, 400, map[string]string{"error": "invalid_scope"}), nil
		}
		f.generation++
		f.currentRefresh = fmt.Sprintf("refresh-gen-%d", f.generation)
		subject := f.boundSubject
		if f.refreshSubject != "" {
			subject = f.refreshSubject
		}
		if subject == "" {
			subject = f.subject
		}
		idToken := ""
		if !f.omitRefreshIDToken {
			idToken = f.makeIDTokenLocked(form.Get("client_id"), "", subject, f.generation, grant)
		}
		scope := f.refreshScope
		if scope == "" {
			scope = f.grantedScope
		}
		body := f.tokenBodyLocked(f.generation, idToken, scope)
		switch f.refreshIDTokenMode {
		case "null":
			body["id_token"] = nil
		case "empty":
			body["id_token"] = ""
		case "malformed":
			body["id_token"] = "not-a-jwt"
		case "space":
			body["id_token"] = "has space"
		case "number":
			body["id_token"] = 123
		}
		switch f.refreshMalformedField {
		case "expires_in_string":
			body["expires_in"] = "3600"
		case "access_token_number":
			body["access_token"] = 123
		case "token_type_number":
			body["token_type"] = 123
		case "scope_array":
			body["scope"] = []string{requestedScope}
		case "earliest_refresh_at_object":
			body["earliest_refresh_at"] = map[string]any{"at": 123}
		case "same_refresh_expires_in_string":
			body["expires_in"] = "3600"
			body["refresh_token"] = form.Get("refresh_token")
		case "refresh_token_number":
			body["refresh_token"] = 123
		}
		return jsonResponse(req, 200, body), nil
	}
	return jsonResponse(req, 400, map[string]string{"error": "unsupported_grant_type"}), nil
}

func (f *fakeOpenAI) tokenBodyLocked(generation int, idToken string, scope string) map[string]any {
	now := f.clock.Now()
	body := map[string]any{
		"access_token":  fmt.Sprintf("access-gen-%d", generation),
		"refresh_token": fmt.Sprintf("refresh-gen-%d", generation),
		"token_type":    f.tokenType,
		"expires_in":    f.expiresIn,
		"scope":         scope,
	}
	if idToken != "" {
		body["id_token"] = idToken
	}
	if f.earliestFor != nil {
		if earliest := f.earliestFor(generation, now); earliest != nil {
			body["earliest_refresh_at"] = earliest.Unix()
		}
	}
	return body
}

func (f *fakeOpenAI) revokeResponse(req *http.Request) (*http.Response, error) {
	form := readForm(req)
	f.mu.Lock()
	f.revokeForms = append(f.revokeForms, form)
	f.mu.Unlock()
	if f.revokeStarted != nil {
		select {
		case f.revokeStarted <- struct{}{}:
		default:
		}
	}
	if f.revokeBlock != nil {
		<-f.revokeBlock
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	status := http.StatusOK
	if len(f.revokeStatuses) > 0 {
		status = f.revokeStatuses[0]
		f.revokeStatuses = f.revokeStatuses[1:]
	}
	return emptyResponse(req, status), nil
}

func (f *fakeOpenAI) openBrowser(authURL string) error {
	if f.browserStarted != nil {
		select {
		case f.browserStarted <- struct{}{}:
		default:
		}
	}
	if f.browserBlock != nil {
		<-f.browserBlock
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		return err
	}
	query := parsed.Query()
	f.mu.Lock()
	f.authorize = append(f.authorize, query)
	f.pendingNonce = query.Get("nonce")
	f.pendingSubject = f.subject
	f.mu.Unlock()
	redirectURI := query.Get("redirect_uri")
	params := url.Values{}
	switch f.callbackMode {
	case "access_denied":
		params.Set("error", "access_denied")
		params.Set("state", query.Get("state"))
	case "other_error":
		params.Set("error", "server_error")
		params.Set("state", query.Get("state"))
	case "wrong_state":
		params.Set("code", "auth-code-1")
		params.Set("state", "wrong-state")
		params.Set("client_id", f.issuedClient)
	case "omit_client":
		params.Set("code", "auth-code-1")
		params.Set("state", query.Get("state"))
	case "wrong_client":
		params.Set("code", "auth-code-1")
		params.Set("state", query.Get("state"))
		params.Set("client_id", "oaiapp_otherclient")
	default:
		params.Set("code", "auth-code-1")
		params.Set("state", query.Get("state"))
		if query.Get("client_id") == dynamicClientID {
			params.Set("client_id", f.issuedClient)
		}
	}
	send := func(values url.Values) error {
		target := redirectURI + "?" + values.Encode()
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get(target)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	switch f.callbackMode {
	case "wrong_state_then_correct":
		stray := url.Values{}
		stray.Set("code", "stray-code")
		stray.Set("state", "wrong-state")
		stray.Set("client_id", f.issuedClient)
		if err := send(stray); err != nil {
			return err
		}
	case "missing_state_then_correct":
		stray := url.Values{}
		stray.Set("code", "stray-code")
		stray.Set("client_id", f.issuedClient)
		if err := send(stray); err != nil {
			return err
		}
	case "wrong_state_access_denied_then_correct":
		stray := url.Values{}
		stray.Set("error", "access_denied")
		stray.Set("state", "wrong-state")
		if err := send(stray); err != nil {
			return err
		}
	}
	return send(params)
}

func (f *fakeOpenAI) counts() (authorize int, token int, revoke int, requests int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.authorize), len(f.tokenForms), len(f.revokeForms), len(f.requestURLs)
}

func (f *fakeOpenAI) lastAuthorize() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.authorize) == 0 {
		return url.Values{}
	}
	return f.authorize[len(f.authorize)-1]
}

func (f *fakeOpenAI) authorizeAt(index int) url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authorize[index]
}

func (f *fakeOpenAI) tokenFormAt(index int) url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenForms[index]
}

func (f *fakeOpenAI) revokeFormAt(index int) url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revokeForms[index]
}

func (f *fakeOpenAI) sleepDurations() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.sleeps...)
}

func (f *fakeOpenAI) generationValue() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.generation
}

func configureTestAccount(account *Account, fake *fakeOpenAI, clock *testClock) {
	account.deps.httpClient = &http.Client{Transport: fake}
	account.deps.now = clock.Now
	account.deps.sleep = func(ctx context.Context, d time.Duration) error {
		fake.mu.Lock()
		fake.sleeps = append(fake.sleeps, d)
		fake.mu.Unlock()
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	account.deps.revokeBackoffs = []time.Duration{0, 0}
	account.deps.lockPollInterval = time.Millisecond
}

func newTestAccount(t *testing.T) (*Account, *fakeOpenAI, *testClock, string) {
	t.Helper()
	clock := &testClock{t: time.Unix(1700000000, 0).UTC()}
	fake := newFakeOpenAI(clock)
	dir := t.TempDir() + string('/') + "plan-account"
	account, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	configureTestAccount(account, fake, clock)
	return account, fake, clock, dir
}

func newTestAccountInDir(t *testing.T, dir string, fake *fakeOpenAI, clock *testClock) *Account {
	t.Helper()
	account, err := New(dir)
	if err != nil {
		t.Fatalf("New existing dir: %v", err)
	}
	configureTestAccount(account, fake, clock)
	return account
}

func alwaysConfirm() LoginConfirmer {
	return func(context.Context, LoginConfirmation) (bool, error) {
		return true, nil
	}
}

func mustLogin(t *testing.T, account *Account, fake *fakeOpenAI) {
	t.Helper()
	if err := account.LoginWithConfirmation(context.Background(), fake.openBrowser, alwaysConfirm()); err != nil {
		t.Fatalf("Login: %v", err)
	}
}

func readPersisted(t *testing.T, account *Account) persistedState {
	t.Helper()
	state, code := account.readState(false)
	if code != "" {
		t.Fatalf("read persisted state code=%s", code)
	}
	return state
}

func requireCode(t *testing.T, err error, want Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %s, got nil", want)
	}
	if got := CodeOf(err); got != want {
		t.Fatalf("error code = %s (%v), want %s", got, err, want)
	}
}
