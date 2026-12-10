package planaccount

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
	"unicode"
)

const (
	maxIDTokenSize     = 64 << 10
	idTokenClockLeeway = 5 * time.Second
)

type jwk struct {
	KID       string         `json:"kid"`
	KTY       string         `json:"kty"`
	Alg       string         `json:"alg"`
	Use       string         `json:"use"`
	KeyOps    []string       `json:"key_ops"`
	N         string         `json:"n"`
	E         string         `json:"e"`
	PublicKey *rsa.PublicKey `json:"-"`
}

type jwksDocument struct {
	Keys []jwk `json:"keys"`
}

type idTokenClaims struct {
	Subject       string
	Email         string
	EmailVerified bool
}

func (c idTokenClaims) verifiedEmail() string {
	if !c.EmailVerified {
		return ""
	}
	return storedEmail(c.Email)
}

func (a *Account) fetchJWKS(ctx context.Context) ([]jwk, Code) {
	result, code := a.doOfficial(ctx, http.MethodGet, jwksEndpoint, "", nil)
	if code != "" {
		if code == CodeTemporaryFailure {
			return nil, CodeJWKSUnavailable
		}
		return nil, code
	}
	if result.Status != http.StatusOK {
		return nil, CodeJWKSUnavailable
	}
	var doc jwksDocument
	decoder := json.NewDecoder(bytes.NewReader(result.Body))
	if err := decoder.Decode(&doc); err != nil {
		return nil, CodeJWKSUnavailable
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, CodeJWKSUnavailable
	}
	if len(doc.Keys) == 0 {
		return nil, CodeJWKSUnavailable
	}
	return doc.Keys, ""
}

func decodeBase64URLSegment(value string) ([]byte, bool) {
	if value == "" {
		return nil, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return decoded, err == nil
}

func parseRSAJWK(key jwk) (*rsa.PublicKey, Code) {
	if key.KTY != "RSA" || (key.Alg != "" && key.Alg != "RS256") || (key.Use != "" && key.Use != "sig") {
		return nil, CodeIDTokenInvalid
	}
	for _, op := range key.KeyOps {
		if op == "verify" {
			goto verifyAllowed
		}
	}
	if len(key.KeyOps) > 0 {
		return nil, CodeIDTokenInvalid
	}
verifyAllowed:
	nBytes, ok := decodeBase64URLSegment(key.N)
	if !ok || len(nBytes) == 0 || len(nBytes) > 1024 {
		return nil, CodeIDTokenInvalid
	}
	eBytes, ok := decodeBase64URLSegment(key.E)
	if !ok || len(eBytes) == 0 || len(eBytes) > 4 {
		return nil, CodeIDTokenInvalid
	}
	exponentBig := new(big.Int).SetBytes(eBytes)
	if !exponentBig.IsInt64() {
		return nil, CodeIDTokenInvalid
	}
	exponent := exponentBig.Int64()
	modulus := new(big.Int).SetBytes(nBytes)
	if modulus.BitLen() < 2048 || modulus.BitLen() > 8192 || exponent < 3 || exponent > 2147483647 || exponent%2 == 0 {
		return nil, CodeIDTokenInvalid
	}
	return &rsa.PublicKey{N: modulus, E: int(exponent)}, ""
}

func selectSigningKey(keys []jwk, kid string) (*rsa.PublicKey, Code) {
	var selected *rsa.PublicKey
	for _, key := range keys {
		if key.KID != kid {
			continue
		}
		if selected != nil {
			return nil, CodeIDTokenInvalid
		}
		publicKey, code := parseRSAJWK(key)
		if code != "" {
			return nil, code
		}
		selected = publicKey
	}
	if selected == nil {
		return nil, CodeIDTokenInvalid
	}
	return selected, ""
}

func decodeJSONString(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func decodeJSONNumber(raw json.RawMessage) (int64, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Int64()
	return parsed, err == nil
}

func decodeJSONBool(raw json.RawMessage) (bool, bool) {
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	return value, true
}

func (a *Account) validateIDToken(ctx context.Context, rawToken string, expectedNonce string, expectedAudience string) (idTokenClaims, Code) {
	if len(rawToken) == 0 || len(rawToken) > maxIDTokenSize || strings.TrimSpace(rawToken) != rawToken {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	headerBytes, ok := decodeBase64URLSegment(parts[0])
	if !ok {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	payloadBytes, ok := decodeBase64URLSegment(parts[1])
	if !ok {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	signature, ok := decodeBase64URLSegment(parts[2])
	if !ok || len(signature) == 0 {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	for _, forbidden := range []string{"jku", "x5u", "jwk", "x5c", "crit"} {
		if _, present := header[forbidden]; present {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
	}
	alg, ok := decodeJSONString(header["alg"])
	if !ok || alg != "RS256" {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	kid, ok := decodeJSONString(header["kid"])
	if !ok || kid == "" || strings.TrimSpace(kid) != kid {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	if rawTyp, present := header["typ"]; present {
		typ, ok := decodeJSONString(rawTyp)
		if !ok || !strings.EqualFold(typ, "JWT") {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
	}
	keys, code := a.fetchJWKS(ctx)
	if code != "" {
		return idTokenClaims{}, code
	}
	publicKey, code := selectSigningKey(keys, kid)
	if code != "" {
		return idTokenClaims{}, code
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(publicKey, crypto.SHA256, digest[:], signature); err != nil {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(payloadBytes))
	var claims map[string]json.RawMessage
	if err := decoder.Decode(&claims); err != nil {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	issuerValue, ok := decodeJSONString(claims["iss"])
	if !ok || issuerValue != issuer {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	if !audienceMatches(claims["aud"], expectedAudience) {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	subject, ok := decodeJSONString(claims["sub"])
	if !ok || subject == "" || strings.TrimSpace(subject) != subject || len(subject) > 1024 || !validSubjectText(subject) {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	expiresSeconds, ok := decodeJSONNumber(claims["exp"])
	if !ok {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	issuedSeconds, ok := decodeJSONNumber(claims["iat"])
	if !ok {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	now := nowUTC(a.deps)
	expiresAt := time.Unix(expiresSeconds, 0).UTC()
	issuedAt := time.Unix(issuedSeconds, 0).UTC()
	if !expiresAt.After(issuedAt) || issuedAt.After(now.Add(idTokenClockLeeway)) || !now.Before(expiresAt.Add(idTokenClockLeeway)) {
		return idTokenClaims{}, CodeIDTokenInvalid
	}
	if rawNBF, present := claims["nbf"]; present {
		notBeforeSeconds, ok := decodeJSONNumber(rawNBF)
		if !ok || time.Unix(notBeforeSeconds, 0).UTC().After(now.Add(idTokenClockLeeway)) {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
	}
	nonceValue, hasNonce := claims["nonce"]
	if expectedNonce != "" {
		nonce, ok := decodeJSONString(nonceValue)
		if !hasNonce || !ok || subtleCompare(nonce, expectedNonce) != 1 {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
	} else if hasNonce {
		if _, ok := decodeJSONString(nonceValue); !ok {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
	}
	email := ""
	if rawEmail, present := claims["email"]; present {
		value, ok := decodeJSONString(rawEmail)
		if !ok {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
		email = value
	}
	emailVerified := false
	if rawVerified, present := claims["email_verified"]; present {
		value, ok := decodeJSONBool(rawVerified)
		if !ok {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
		emailVerified = value
	}
	if rawSID, present := claims["sid"]; present {
		sid, ok := decodeJSONString(rawSID)
		if !ok || strings.TrimSpace(sid) == "" {
			return idTokenClaims{}, CodeIDTokenInvalid
		}
	}
	return idTokenClaims{Subject: subject, Email: email, EmailVerified: emailVerified}, ""
}

func validSubjectText(subject string) bool {
	for _, r := range subject {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func audienceMatches(raw json.RawMessage, expected string) bool {
	if len(raw) == 0 || expected == "" {
		return false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == expected
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return false
	}
	for _, audience := range many {
		if audience == expected {
			return true
		}
	}
	return false
}

func subtleCompare(a string, b string) int {
	if len(a) != len(b) {
		return 0
	}
	result := 0
	for i := 0; i < len(a); i++ {
		result |= int(a[i] ^ b[i])
	}
	if result == 0 {
		return 1
	}
	return 0
}
