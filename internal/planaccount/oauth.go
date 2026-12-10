package planaccount

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	issuer                = "https://auth.openai.com"
	authorizationEndpoint = issuer + "/api/accounts/authorize"
	tokenEndpoint         = issuer + "/api/accounts/oauth/token"
	discoveryEndpoint     = issuer + "/.well-known/openid-configuration"
	jwksEndpoint          = issuer + "/.well-known/jwks.json"
	resourceURI           = "https://api.openai.com/v1"
	dynamicClientID       = "dynamic_agent_client"
	agentNameHint         = "Smidja"
	callbackPath          = "/auth/callback"
	planScope             = "chatgpt.tokens.use.direct"
	offlineScope          = "offline_access"
	maxHTTPResponseBytes  = 1 << 20
	maxCallbackCodeBytes  = 4096
	tokenRequestTimeout   = 15 * time.Second
)

var requiredScopes = []string{"openid", "profile", "email", "offline_access", "resource.invoke", "chatgpt.tokens.use.direct"}

const requestedScope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"

const refreshSkew = 60 * time.Second

func encodeBase64URL(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func parseOfficialURL(raw string) (*url.URL, bool) {
	if raw == "" || len(raw) > 2048 || strings.TrimSpace(raw) != raw {
		return nil, false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "auth.openai.com" || parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" || parsed.RawQuery != "" {
		return nil, false
	}
	if parsed.Port() != "" {
		return nil, false
	}
	return parsed, true
}

func validateExactEndpoint(raw string, expected string) bool {
	if raw != expected {
		return false
	}
	_, ok := parseOfficialURL(raw)
	return ok
}

func validateRevocationEndpoint(raw string) bool {
	parsed, ok := parseOfficialURL(raw)
	return ok && parsed.Path != "" && parsed.Path != "/"
}

func validateHTTPRequestURL(raw string) bool {
	_, ok := parseOfficialURL(raw)
	return ok
}

type discovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	RevocationEndpoint    string `json:"revocation_endpoint"`
}

func (d discovery) validate(requireRevocation bool) Code {
	if d.Issuer != issuer || !validateExactEndpoint(d.AuthorizationEndpoint, authorizationEndpoint) || !validateExactEndpoint(d.TokenEndpoint, tokenEndpoint) || !validateExactEndpoint(d.JWKSURI, jwksEndpoint) {
		return CodeEndpointInvalid
	}
	if requireRevocation {
		if !validateRevocationEndpoint(d.RevocationEndpoint) {
			return CodeEndpointInvalid
		}
	} else if d.RevocationEndpoint != "" && !validateRevocationEndpoint(d.RevocationEndpoint) {
		return CodeEndpointInvalid
	}
	return ""
}

type httpResult struct {
	Status int
	Body   []byte
}

func (a *Account) doOfficial(ctx context.Context, method string, endpoint string, contentType string, body []byte) (httpResult, Code) {
	if ctx == nil {
		return httpResult{}, CodeInvalidArgument
	}
	if ctx.Err() != nil {
		return httpResult{}, CodeCancelled
	}
	if !validateHTTPRequestURL(endpoint) {
		return httpResult{}, CodeEndpointInvalid
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return httpResult{}, CodeEndpointInvalid
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "smidja-planaccount")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	client := *a.deps.httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return httpResult{}, CodeCancelled
		}
		return httpResult{}, CodeTemporaryFailure
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return httpResult{}, CodeCancelled
		}
		return httpResult{}, CodeTemporaryFailure
	}
	if len(data) > maxHTTPResponseBytes {
		return httpResult{Status: response.StatusCode}, CodeTemporaryFailure
	}
	return httpResult{Status: response.StatusCode, Body: data}, ""
}

func (a *Account) fetchDiscovery(ctx context.Context, requireRevocation bool) (discovery, Code) {
	result, code := a.doOfficial(ctx, http.MethodGet, discoveryEndpoint, "", nil)
	if code != "" {
		if code == CodeTemporaryFailure {
			return discovery{}, CodeDiscoveryUnavailable
		}
		return discovery{}, code
	}
	if result.Status != http.StatusOK {
		return discovery{}, CodeDiscoveryUnavailable
	}
	var doc discovery
	decoder := json.NewDecoder(bytes.NewReader(result.Body))
	if err := decoder.Decode(&doc); err != nil {
		return discovery{}, CodeDiscoveryUnavailable
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return discovery{}, CodeDiscoveryUnavailable
	}
	if code := doc.validate(requireRevocation); code != "" {
		return discovery{}, code
	}
	return doc, ""
}

type flexibleTime struct {
	Value time.Time
}

func (t *flexibleTime) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			t.Value = parsed.UTC()
			return nil
		}
		if parsed, err := time.Parse("2006-01-02T15:04:05.999999999", text); err == nil {
			t.Value = parsed.UTC()
			return nil
		}
		number, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return err
		}
		t.Value = timeFromUnixNumber(number)
		return nil
	}
	var number float64
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	t.Value = timeFromUnixNumber(number)
	return nil
}

func timeFromUnixNumber(number float64) time.Time {
	if number >= 1e11 || number <= -1e11 {
		number /= 1000
	}
	seconds := int64(number)
	nanos := int64((number - float64(seconds)) * 1e9)
	if number < 0 && nanos != 0 {
		seconds--
		nanos += 1e9
	}
	return time.Unix(seconds, nanos).UTC()
}

type tokenResponse struct {
	AccessToken       string        `json:"access_token"`
	RefreshToken      string        `json:"refresh_token"`
	IDToken           string        `json:"id_token"`
	IDTokenPresent    bool          `json:"-"`
	IDTokenMalformed  bool          `json:"-"`
	TokenType         string        `json:"token_type"`
	ExpiresIn         *int64        `json:"expires_in"`
	Scope             string        `json:"scope"`
	EarliestRefreshAt *flexibleTime `json:"earliest_refresh_at"`
}

func (t *tokenResponse) UnmarshalJSON(data []byte) error {
	var raw struct {
		AccessToken       string          `json:"access_token"`
		RefreshToken      string          `json:"refresh_token"`
		IDToken           json.RawMessage `json:"id_token"`
		TokenType         string          `json:"token_type"`
		ExpiresIn         *int64          `json:"expires_in"`
		Scope             string          `json:"scope"`
		EarliestRefreshAt *flexibleTime   `json:"earliest_refresh_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*t = tokenResponse{
		AccessToken:       raw.AccessToken,
		RefreshToken:      raw.RefreshToken,
		TokenType:         raw.TokenType,
		ExpiresIn:         raw.ExpiresIn,
		Scope:             raw.Scope,
		EarliestRefreshAt: raw.EarliestRefreshAt,
	}
	if raw.IDToken == nil {
		return nil
	}
	t.IDTokenPresent = true
	if string(raw.IDToken) == "null" {
		t.IDTokenMalformed = true
		return nil
	}
	var idToken string
	if err := json.Unmarshal(raw.IDToken, &idToken); err != nil {
		t.IDTokenMalformed = true
		return nil
	}
	t.IDToken = idToken
	return nil
}

func presentInvalidIDToken(response tokenResponse) bool {
	if !response.IDTokenPresent && !response.IDTokenMalformed {
		return false
	}
	return response.IDTokenMalformed || !validTokenText(response.IDToken, maxIDTokenBytes)
}

func parseOAuthErrorCode(body []byte) string {
	if len(body) == 0 || len(body) > maxHTTPResponseBytes {
		return ""
	}
	var raw struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || len(raw.Error) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw.Error, &text); err == nil {
		return boundedOAuthCode(text)
	}
	var object struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw.Error, &object); err != nil {
		return ""
	}
	if object.Code != "" {
		return boundedOAuthCode(object.Code)
	}
	return boundedOAuthCode(object.Error)
}

func boundedOAuthCode(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 128 {
		return ""
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.' {
			return ""
		}
	}
	return value
}

type tokenHTTPResult struct {
	Token                 tokenResponse
	RecoveredRefreshToken string
	Status                int
	OAuthCode             string
	Code                  Code
	InvalidGrant          bool
}

func (a *Account) postToken(ctx context.Context, form url.Values) tokenHTTPResult {
	body := []byte(form.Encode())
	result, code := a.doOfficial(ctx, http.MethodPost, tokenEndpoint, "application/x-www-form-urlencoded", body)
	if code != "" {
		return tokenHTTPResult{Code: code}
	}
	if result.Status != http.StatusOK {
		oauthCode := parseOAuthErrorCode(result.Body)
		return tokenHTTPResult{Status: result.Status, OAuthCode: oauthCode, Code: CodeTokenExchangeFailed, InvalidGrant: oauthCode == "invalid_grant"}
	}
	var token tokenResponse
	decoder := json.NewDecoder(bytes.NewReader(result.Body))
	if err := decoder.Decode(&token); err != nil {
		return tokenHTTPResult{Status: result.Status, Code: CodeTokenResponseInvalid, RecoveredRefreshToken: extractRefreshToken(result.Body)}
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return tokenHTTPResult{Status: result.Status, Code: CodeTokenResponseInvalid}
	}
	return tokenHTTPResult{Token: token, Status: result.Status}
}

func extractRefreshToken(body []byte) string {
	if len(body) == 0 || len(body) > maxHTTPResponseBytes {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var raw struct {
		RefreshToken json.RawMessage `json:"refresh_token"`
	}
	if err := decoder.Decode(&raw); err != nil {
		return ""
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return ""
	}
	var refreshToken string
	if err := json.Unmarshal(raw.RefreshToken, &refreshToken); err != nil || !validTokenText(refreshToken, maxTokenBytes) {
		return ""
	}
	return refreshToken
}

func validTokenText(value string, maxLen int) bool {
	if value == "" || len(value) > maxLen || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r <= 32 || r == 127 {
			return false
		}
	}
	return true
}

func tokenExpiry(receivedAt time.Time, expiresIn *int64) (time.Time, Code) {
	if expiresIn == nil || *expiresIn <= 0 || *expiresIn > 7*24*60*60 {
		return time.Time{}, CodeTokenResponseInvalid
	}
	return receivedAt.Add(time.Duration(*expiresIn) * time.Second).UTC(), ""
}

func (a *Account) tokenSetFromResponse(response tokenResponse, receivedAt time.Time, requireIDToken bool, fallbackIDToken string, fallbackScopes []string) (*tokenSet, Code) {
	if !validTokenText(response.AccessToken, maxTokenBytes) || !validTokenText(response.RefreshToken, maxTokenBytes) {
		return nil, CodeTokenResponseInvalid
	}
	if !strings.EqualFold(response.TokenType, "Bearer") {
		return nil, CodeTokenResponseInvalid
	}
	expiresAt, code := tokenExpiry(receivedAt, response.ExpiresIn)
	if code != "" {
		return nil, code
	}
	idToken := response.IDToken
	if response.IDTokenMalformed {
		return nil, CodeTokenResponseInvalid
	}
	if idToken == "" && !response.IDTokenPresent {
		if requireIDToken {
			return nil, CodeTokenResponseInvalid
		}
		idToken = fallbackIDToken
	}
	if !validTokenText(idToken, maxIDTokenBytes) {
		return nil, CodeTokenResponseInvalid
	}
	scopes := fallbackScopes
	if strings.TrimSpace(response.Scope) != "" {
		parsed, ok := normalizeScopes(strings.Fields(response.Scope))
		if !ok {
			return nil, CodeTokenResponseInvalid
		}
		scopes = parsed
	}
	if scopes == nil {
		return nil, CodeTokenResponseInvalid
	}
	earliest := time.Time{}
	if response.EarliestRefreshAt != nil {
		earliest = response.EarliestRefreshAt.Value
	}
	return &tokenSet{
		AccessToken:       response.AccessToken,
		RefreshToken:      response.RefreshToken,
		IDToken:           idToken,
		TokenType:         "Bearer",
		ExpiresAt:         expiresAt,
		EarliestRefreshAt: earliest,
		Scopes:            append([]string(nil), scopes...),
	}, ""
}

func isTerminalRefreshCode(oauthCode string) bool {
	switch oauthCode {
	case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
		return true
	default:
		return false
	}
}

func (a *Account) revokeOnce(ctx context.Context, revocationEndpoint string, refreshToken string, clientID string) (confirmed bool, retryable bool, code Code) {
	form := url.Values{}
	form.Set("token", refreshToken)
	form.Set("token_type_hint", "refresh_token")
	form.Set("client_id", clientID)
	result, code := a.doOfficial(ctx, http.MethodPost, revocationEndpoint, "application/x-www-form-urlencoded", []byte(form.Encode()))
	if code != "" {
		if code == CodeCancelled {
			return false, false, code
		}
		return false, true, code
	}
	if result.Status == http.StatusOK {
		return true, false, ""
	}
	if result.Status == http.StatusTooManyRequests || result.Status >= 500 {
		return false, true, CodeTemporaryFailure
	}
	return false, false, CodeTemporaryFailure
}

type pendingLogin struct {
	State                 string
	Nonce                 string
	Verifier              string
	RedirectURI           string
	KnownClientID         string
	RequireCallbackClient bool
	Bound                 *registration
}

type callbackOutcome struct {
	OK                bool
	Code              Code
	AuthorizationCode string
	IssuedClientID    string
	Ignore            bool
}

func evaluateCallback(query url.Values, pending pendingLogin) callbackOutcome {
	stateValues, present := query["state"]
	if !present || len(stateValues) != 1 || stateValues[0] == "" || subtle.ConstantTimeCompare([]byte(stateValues[0]), []byte(pending.State)) != 1 {
		return callbackOutcome{Code: CodeStateMismatch, Ignore: true}
	}
	for _, values := range query {
		if len(values) != 1 {
			return callbackOutcome{Code: CodeInvalidCallback}
		}
	}
	errorValues, hasError := query["error"]
	if hasError {
		if len(errorValues) != 1 || errorValues[0] == "" {
			return callbackOutcome{Code: CodeInvalidCallback}
		}
		if _, hasCode := query["code"]; hasCode {
			return callbackOutcome{Code: CodeInvalidCallback}
		}
		if errorValues[0] == "access_denied" {
			return callbackOutcome{Code: CodeAccessDenied}
		}
		return callbackOutcome{Code: CodeAuthorizationFailed}
	}
	codeValues, present := query["code"]
	if !present || len(codeValues) != 1 || !validTokenText(codeValues[0], maxCallbackCodeBytes) {
		return callbackOutcome{Code: CodeInvalidCallback}
	}
	issuedClientID := pending.KnownClientID
	if clientValues, present := query["client_id"]; present {
		if len(clientValues) != 1 || !validClientID(clientValues[0]) {
			return callbackOutcome{Code: CodeInvalidCallback}
		}
		if pending.KnownClientID != "" && clientValues[0] != pending.KnownClientID {
			return callbackOutcome{Code: CodeClientMismatch}
		}
		if pending.Bound != nil && clientValues[0] != pending.Bound.ClientID {
			return callbackOutcome{Code: CodeClientMismatch}
		}
		issuedClientID = clientValues[0]
	} else if pending.RequireCallbackClient {
		return callbackOutcome{Code: CodeRegistrationIncomplete}
	}
	if !validClientID(issuedClientID) {
		return callbackOutcome{Code: CodeRegistrationIncomplete}
	}
	return callbackOutcome{OK: true, AuthorizationCode: codeValues[0], IssuedClientID: issuedClientID}
}

func buildAuthorizeURL(pending pendingLogin, authClientID string, hostID string, bound *registration, isRegistration bool) string {
	query := url.Values{}
	query.Set("response_type", "code")
	query.Set("client_id", authClientID)
	if isRegistration {
		query.Set("agent_name_hint", agentNameHint)
	}
	query.Set("ext_agent_host_id", hostID)
	if bound != nil && bound.Email != "" {
		query.Set("login_hint", bound.Email)
	}
	query.Set("redirect_uri", pending.RedirectURI)
	query.Set("scope", requestedScope)
	query.Set("resource", resourceURI)
	query.Set("state", pending.State)
	query.Set("nonce", pending.Nonce)
	query.Set("code_challenge_method", "S256")
	query.Set("code_challenge", pendingVerifierChallenge(pending.Verifier))
	return authorizationEndpoint + "?" + query.Encode()
}

func pendingVerifierChallenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return encodeBase64URL(digest[:])
}

func loopbackRedirectURI(listener net.Listener) (string, Code) {
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || address.IP == nil || address.IP.String() != "127.0.0.1" || address.Port <= 0 {
		return "", CodeTemporaryFailure
	}
	return fmt.Sprintf("http://127.0.0.1:%d%s", address.Port, callbackPath), ""
}

func startCallbackServer(listener net.Listener, pending pendingLogin, outcomes chan<- callbackOutcome) *http.Server {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeCallbackResponse(w, http.StatusMethodNotAllowed, false)
			return
		}
		if r.URL == nil || r.URL.Path != callbackPath {
			writeCallbackResponse(w, http.StatusNotFound, false)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		var outcome callbackOutcome
		if err != nil {
			outcome = callbackOutcome{Code: CodeInvalidCallback, Ignore: true}
		} else {
			outcome = evaluateCallback(query, pending)
		}
		status := http.StatusOK
		if !outcome.OK {
			status = http.StatusBadRequest
			if outcome.Code == CodeAccessDenied {
				status = http.StatusForbidden
			}
		}
		writeCallbackResponse(w, status, outcome.OK)
		if outcome.Ignore {
			return
		}
		select {
		case outcomes <- outcome:
		default:
		}
	})
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = server.Serve(listener)
	}()
	return server
}

func writeCallbackResponse(w http.ResponseWriter, status int, success bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if success {
		_, _ = io.WriteString(w, "Authentication completed. You can close this window.\n")
	} else {
		_, _ = io.WriteString(w, "Authentication could not be completed. You can close this window.\n")
	}
}

func shutdownCallbackServer(server *http.Server) {
	if server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		_ = server.Close()
	}
}
