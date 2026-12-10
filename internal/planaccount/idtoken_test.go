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
	"io"
	"net/http"
	"testing"
	"time"
)

func validClaims(clock *testClock, nonce string) map[string]any {
	now := clock.Now()
	return map[string]any{
		"iss":            issuer,
		"aud":            "oaiapp_testclient",
		"sub":            "user-1",
		"exp":            now.Add(time.Hour).Unix(),
		"iat":            now.Unix(),
		"nonce":          nonce,
		"email":          "user@example.com",
		"email_verified": true,
	}
}

func signRawToken(key *rsa.PrivateKey, kid string, header map[string]any, claims map[string]any) string {
	headerBytes, err := json.Marshal(header)
	if err != nil {
		panic(err)
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	input := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(payloadBytes)
	digest := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func TestValidateIDTokenAcceptsCorrectTokenAndAudienceList(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	claims := validClaims(fake.clock, "nonce-1")
	token := signClaims(fake.key, fake.kid, claims)
	got, code := account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient")
	if code != "" || got.Subject != "user-1" || got.Email != "user@example.com" {
		t.Fatalf("got=%+v code=%s", got, code)
	}
	claims["aud"] = []string{"other", "oaiapp_testclient"}
	token = signClaims(fake.key, fake.kid, claims)
	got, code = account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient")
	if code != "" || got.Subject != "user-1" {
		t.Fatalf("audience list got=%+v code=%s", got, code)
	}
}

func TestValidateIDTokenRejectsClaimAndSignatureFailures(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	makeClaims := func(mut func(map[string]any)) map[string]any {
		claims := validClaims(fake.clock, "nonce-1")
		mut(claims)
		return claims
	}
	cases := []struct {
		name  string
		token string
	}{
		{"wrong issuer", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { c["iss"] = "https://evil.example" }))},
		{"wrong audience", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { c["aud"] = "oaiapp_other" }))},
		{"expired beyond leeway", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) {
			now := fake.clock.Now()
			c["iat"] = now.Add(-2 * time.Hour).Unix()
			c["exp"] = now.Add(-time.Minute).Unix()
		}))},
		{"future issued", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) {
			c["iat"] = fake.clock.Now().Add(time.Hour).Unix()
		}))},
		{"wrong nonce", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { c["nonce"] = "wrong" }))},
		{"missing nonce", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { delete(c, "nonce") }))},
		{"missing subject", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { delete(c, "sub") }))},
		{"blank subject", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { c["sub"] = "  " }))},
		{"subject with escape", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { c["sub"] = "user\x1b[31m1" }))},
		{"subject with newline", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { c["sub"] = "user\n1" }))},
		{"subject with interior space", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { c["sub"] = "user 1" }))},
		{"missing exp", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { delete(c, "exp") }))},
		{"missing iat", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) { delete(c, "iat") }))},
		{"future nbf", signClaims(fake.key, fake.kid, makeClaims(func(c map[string]any) {
			c["nbf"] = fake.clock.Now().Add(time.Hour).Unix()
		}))},
		{"wrong signing key", signClaims(wrongSigningKey(), fake.kid, validClaims(fake.clock, "nonce-1"))},
		{"unknown kid", signClaims(fake.key, "unknown-key", validClaims(fake.clock, "nonce-1"))},
		{"tampered payload", func() string {
			token := signClaims(fake.key, fake.kid, validClaims(fake.clock, "nonce-1"))
			parts := splitToken(token)
			parts[1] = base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://auth.openai.com","aud":"oaiapp_testclient","sub":"attacker","iat":1700000000,"exp":1999999999,"nonce":"nonce-1"}`))
			return parts[0] + "." + parts[1] + "." + parts[2]
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, code := account.validateIDToken(context.Background(), tc.token, "nonce-1", "oaiapp_testclient")
			if code != CodeIDTokenInvalid {
				t.Fatalf("code=%s token=%s", code, tc.token)
			}
		})
	}
}

func splitToken(token string) []string {
	out := []string{}
	start := 0
	for i, r := range token {
		if r == '.' {
			out = append(out, token[start:i])
			start = i + 1
		}
	}
	out = append(out, token[start:])
	return out
}

func TestValidateIDTokenRejectsBadHeaders(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	claims := validClaims(fake.clock, "nonce-1")
	headers := []map[string]any{
		{"alg": "none", "kid": fake.kid, "typ": "JWT"},
		{"alg": "HS256", "kid": fake.kid, "typ": "JWT"},
		{"alg": "RS256", "kid": "", "typ": "JWT"},
		{"alg": "RS256", "kid": fake.kid, "typ": "logout+jwt"},
		{"alg": "RS256", "kid": fake.kid, "typ": "JWT", "jku": "https://evil.example/jwks"},
		{"alg": "RS256", "kid": fake.kid, "typ": "JWT", "x5u": "https://evil.example/cert"},
		{"alg": "RS256", "kid": fake.kid, "typ": "JWT", "jwk": map[string]any{"kty": "RSA"}},
		{"alg": "RS256", "kid": fake.kid, "typ": "JWT", "crit": []string{"exp"}},
	}
	for i, header := range headers {
		token := signRawToken(fake.key, fake.kid, header, claims)
		_, code := account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient")
		if code != CodeIDTokenInvalid {
			t.Fatalf("header %d code=%s token=%s", i, code, token)
		}
	}
	if _, code := account.validateIDToken(context.Background(), "not-a-jwt", "nonce-1", "oaiapp_testclient"); code != CodeIDTokenInvalid {
		t.Fatalf("malformed code=%s", code)
	}
	if _, code := account.validateIDToken(context.Background(), "", "nonce-1", "oaiapp_testclient"); code != CodeIDTokenInvalid {
		t.Fatalf("empty code=%s", code)
	}
}

func TestValidateIDTokenRefreshModeSkipsNonceRequirement(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	claims := validClaims(fake.clock, "")
	delete(claims, "nonce")
	token := signClaims(fake.key, fake.kid, claims)
	got, code := account.validateIDToken(context.Background(), token, "", "oaiapp_testclient")
	if code != "" || got.Subject != "user-1" {
		t.Fatalf("got=%+v code=%s", got, code)
	}
}

func TestValidateIDTokenEmailVerifiedOnlyExposesVerifiedEmail(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	for _, tc := range []struct {
		name     string
		mutate   func(map[string]any)
		verified bool
		want     string
	}{
		{"explicit true", func(map[string]any) {}, true, "user@example.com"},
		{"explicit false", func(c map[string]any) { c["email_verified"] = false }, false, ""},
		{"missing", func(c map[string]any) { delete(c, "email_verified") }, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := validClaims(fake.clock, "nonce-1")
			tc.mutate(claims)
			token := signClaims(fake.key, fake.kid, claims)
			got, code := account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient")
			if code != "" || got.EmailVerified != tc.verified || got.verifiedEmail() != tc.want {
				t.Fatalf("got=%+v verified=%v code=%s", got, got.verifiedEmail(), code)
			}
		})
	}
}

func TestLoginRejectsWrongSignedIDTokenAndDoesNotPersist(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	fake.signWithWrongKey = true
	err := account.Login(context.Background(), fake.openBrowser)
	requireCode(t, err, CodeIDTokenInvalid)
	if readPersisted(t, account).Tokens != nil || readPersisted(t, account).Registration != nil {
		t.Fatal("invalid ID token persisted state")
	}
}

func TestValidateIDTokenRejectsMalformedClaimTypes(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mutations := []func(map[string]any){
		func(c map[string]any) { c["email"] = 123 },
		func(c map[string]any) { c["email_verified"] = "yes" },
		func(c map[string]any) { c["sid"] = " " },
		func(c map[string]any) { c["sid"] = 123 },
		func(c map[string]any) { c["nbf"] = "soon" },
		func(c map[string]any) { c["aud"] = 123 },
		func(c map[string]any) { c["aud"] = []any{123} },
		func(c map[string]any) { c["exp"] = "soon" },
		func(c map[string]any) { c["iat"] = []any{} },
		func(c map[string]any) { c["sub"] = 123 },
		func(c map[string]any) { c["iss"] = 123 },
	}
	for index, mutate := range mutations {
		claims := validClaims(fake.clock, "nonce-1")
		mutate(claims)
		token := signClaims(fake.key, fake.kid, claims)
		_, code := account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient")
		if code != CodeIDTokenInvalid {
			t.Fatalf("mutation %d code=%s", index, code)
		}
	}
}

func TestValidateIDTokenAcceptsAbsentTypAndEmail(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	claims := validClaims(fake.clock, "nonce-1")
	delete(claims, "email")
	delete(claims, "email_verified")
	header := map[string]any{"alg": "RS256", "kid": fake.kid}
	token := signRawToken(fake.key, fake.kid, header, claims)
	got, code := account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient")
	if code != "" || got.Subject != "user-1" || got.Email != "" {
		t.Fatalf("got=%+v code=%s", got, code)
	}
}

func TestValidateIDTokenRejectsBadSegmentsAndTrailingPayload(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	valid := signClaims(fake.key, fake.kid, validClaims(fake.clock, "nonce-1"))
	parts := splitToken(valid)
	tokens := []string{
		"a.b",
		"a.b.c.d",
		"%%%.e30.%%%",
		parts[0] + "." + parts[1] + ".",
		"." + parts[1] + "." + parts[2],
		parts[0] + ".." + parts[2],
	}
	for index, token := range tokens {
		if _, code := account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient"); code != CodeIDTokenInvalid {
			t.Fatalf("token %d code=%s", index, code)
		}
	}
	headerBytes, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": fake.kid, "typ": "JWT"})
	claims := validClaims(fake.clock, "nonce-1")
	payloadBytes, _ := json.Marshal(claims)
	payloadBytes = append(payloadBytes, []byte("{}")...)
	input := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(payloadBytes)
	digest := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPKCS1v15(rand.Reader, fake.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	trailing := input + "." + base64.RawURLEncoding.EncodeToString(signature)
	if _, code := account.validateIDToken(context.Background(), trailing, "nonce-1", "oaiapp_testclient"); code != CodeIDTokenInvalid {
		t.Fatalf("trailing payload code=%s", code)
	}
}

func TestValidateIDTokenJWKSFetchFailures(t *testing.T) {
	_, fake, _, _ := newTestAccount(t)
	token := signClaims(fake.key, fake.kid, validClaims(fake.clock, "nonce-1"))
	validJWK := validTestJWK()
	cases := []struct {
		name      string
		transport roundTripFunc
		want      Code
	}{
		{
			name: "network error",
			transport: func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("dial failed")
			},
			want: CodeJWKSUnavailable,
		},
		{
			name: "status failure",
			transport: func(req *http.Request) (*http.Response, error) {
				return textTestResponse(req, 503, `{}`), nil
			},
			want: CodeJWKSUnavailable,
		},
		{
			name: "malformed",
			transport: func(req *http.Request) (*http.Response, error) {
				return textTestResponse(req, 200, `{broken`), nil
			},
			want: CodeJWKSUnavailable,
		},
		{
			name: "empty keys",
			transport: func(req *http.Request) (*http.Response, error) {
				return textTestResponse(req, 200, `{"keys":[]}`), nil
			},
			want: CodeJWKSUnavailable,
		},
		{
			name: "duplicate kid",
			transport: func(req *http.Request) (*http.Response, error) {
				body, _ := json.Marshal(map[string]any{"keys": []jwk{validJWK, validJWK}})
				return bytesTestResponse(req, 200, body), nil
			},
			want: CodeIDTokenInvalid,
		},
		{
			name: "invalid selected key type",
			transport: func(req *http.Request) (*http.Response, error) {
				bad := validJWK
				bad.KTY = "EC"
				body, _ := json.Marshal(map[string]any{"keys": []jwk{bad}})
				return bytesTestResponse(req, 200, body), nil
			},
			want: CodeIDTokenInvalid,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account, _, _, _ := newTestAccount(t)
			account.deps.httpClient = &http.Client{Transport: tc.transport}
			_, code := account.validateIDToken(context.Background(), token, "nonce-1", "oaiapp_testclient")
			if code != tc.want {
				t.Fatalf("code=%s want=%s", code, tc.want)
			}
		})
	}
}

func textTestResponse(req *http.Request, status int, body string) *http.Response {
	return bytesTestResponse(req, status, []byte(body))
}

func bytesTestResponse(req *http.Request, status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        make(http.Header),
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}
