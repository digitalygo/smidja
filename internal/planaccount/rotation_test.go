package planaccount

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func assertQuarantined(t *testing.T, account *Account, wantRefresh string) {
	t.Helper()
	state := readPersisted(t, account)
	if state.Tokens != nil || state.PendingTokens != nil {
		t.Fatalf("quarantined state retained active or pending tokens: %+v", state)
	}
	if state.QuarantinedRefreshToken != wantRefresh {
		t.Fatalf("quarantined refresh = %q, want %q", state.QuarantinedRefreshToken, wantRefresh)
	}
	if state.Registration == nil || state.Registration.Subject != "user-1" || state.Registration.ClientID != "oaiapp_testclient" {
		t.Fatalf("quarantined state registration = %+v", state.Registration)
	}
	if account.SignedIn() {
		t.Fatal("quarantined state must not report signed-in")
	}
}

func assertAllCredentialsCleared(t *testing.T, account *Account) {
	t.Helper()
	state := readPersisted(t, account)
	if state.Tokens != nil || state.PendingTokens != nil || state.QuarantinedRefreshToken != "" {
		t.Fatalf("credentials retained after clear: %+v", state)
	}
	if state.Registration == nil {
		t.Fatal("credential clear dropped registration")
	}
}

func TestTokenResponseIDTokenPresenceDistinguishesOmittedNullAndMalformed(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantValue  string
		wantPreset bool
		wantBad    bool
	}{
		{name: "omitted", body: `{"access_token":"a","refresh_token":"r"}`, wantValue: ""},
		{name: "null", body: `{"access_token":"a","refresh_token":"r","id_token":null}`, wantPreset: true, wantBad: true},
		{name: "empty", body: `{"access_token":"a","refresh_token":"r","id_token":""}`, wantPreset: true},
		{name: "number", body: `{"access_token":"a","refresh_token":"r","id_token":123}`, wantPreset: true, wantBad: true},
		{name: "object", body: `{"access_token":"a","refresh_token":"r","id_token":{}}`, wantPreset: true, wantBad: true},
		{name: "string", body: `{"access_token":"a","refresh_token":"r","id_token":"x.y.z"}`, wantValue: "x.y.z", wantPreset: true},
	}
	now := time.Unix(1700000000, 0).UTC()
	expires := int64(3600)
	fallbackScopes, _ := normalizeScopes([]string{requestedScope})
	account, _, _, _ := newTestAccount(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var response tokenResponse
			if err := json.Unmarshal([]byte(tc.body), &response); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if response.IDToken != tc.wantValue || response.IDTokenPresent != tc.wantPreset || response.IDTokenMalformed != tc.wantBad {
				t.Fatalf("decoded id token value=%q present=%v malformed=%v", response.IDToken, response.IDTokenPresent, response.IDTokenMalformed)
			}
			response.TokenType = "Bearer"
			response.ExpiresIn = &expires
			response.Scope = requestedScope
			got, code := account.tokenSetFromResponse(response, now, false, "fallback-id", fallbackScopes)
			if tc.wantPreset {
				if tc.wantBad || tc.wantValue == "" {
					if code != CodeTokenResponseInvalid {
						t.Fatalf("present invalid id token code=%s got=%+v", code, got)
					}
					return
				}
				if code != "" || got.IDToken != tc.wantValue {
					t.Fatalf("present valid id token got=%+v code=%s", got, code)
				}
				return
			}
			if code != "" || got.IDToken != "fallback-id" {
				t.Fatalf("omitted id token fallback got=%+v code=%s", got, code)
			}
			if presentInvalidIDToken(response) {
				t.Fatal("omitted id token reported present-invalid")
			}
		})
	}
	for _, response := range []tokenResponse{
		{IDTokenPresent: true, IDTokenMalformed: true},
		{IDTokenPresent: true},
		{IDTokenPresent: true, IDToken: "has space"},
	} {
		if !presentInvalidIDToken(response) {
			t.Fatalf("present invalid response %+v not detected", response)
		}
	}
}

func TestRefreshPresentInvalidIDTokenQuarantinesRotatedRefresh(t *testing.T) {
	for _, mode := range []string{"null", "empty", "malformed", "space", "number"} {
		t.Run(mode, func(t *testing.T) {
			account, fake, clock, _ := newTestAccount(t)
			mustLogin(t, account, fake)
			clock.Advance(3600 * time.Second)
			fake.refreshIDTokenMode = mode
			token, err := account.AccessToken(context.Background())
			requireCode(t, err, CodeIDTokenInvalid)
			if token != "" {
				t.Fatalf("present invalid id token returned access token %q", token)
			}
			assertQuarantined(t, account, "refresh-gen-2")
			_, tokenCountBefore, _, _ := fake.counts()
			token, err = account.AccessToken(context.Background())
			requireCode(t, err, CodeNotSignedIn)
			if token != "" {
				t.Fatalf("quarantined access returned token %q", token)
			}
			_, tokenCountAfter, _, _ := fake.counts()
			if tokenCountAfter != tokenCountBefore {
				t.Fatal("quarantined access reissued the spent refresh token")
			}
			if err := account.Logout(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-2" {
				t.Fatalf("quarantined logout revoked %q, want refresh-gen-2", got)
			}
			assertAllCredentialsCleared(t, account)
			_, _, revokeCountBefore, _ := fake.counts()
			if err := account.Logout(context.Background()); err != nil {
				t.Fatal(err)
			}
			_, _, revokeCountAfter, _ := fake.counts()
			if revokeCountAfter != revokeCountBefore {
				t.Fatal("logout after quarantine clear repeated revocation")
			}
		})
	}
}

func TestRefreshOmittedIDTokenActivatesWhilePresentEmptyDoesNot(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	oldIDToken := readPersisted(t, account).Tokens.IDToken
	clock.Advance(3600 * time.Second)
	fake.omitRefreshIDToken = true
	token, err := account.AccessToken(context.Background())
	if err != nil || token != "access-gen-2" {
		t.Fatalf("omitted id token refresh token=%q err=%v", token, err)
	}
	state := readPersisted(t, account)
	if state.Tokens == nil || state.Tokens.IDToken != oldIDToken || state.QuarantinedRefreshToken != "" || state.PendingTokens != nil {
		t.Fatalf("omitted id token state=%+v", state)
	}
	if !account.SignedIn() {
		t.Fatal("omitted id token refresh must activate")
	}
}

func TestRefreshCancelledAfterExchangeRetainsPendingForLogout(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	account.deps.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == jwksEndpoint {
			cancel()
			return nil, req.Context().Err()
		}
		return fake.RoundTrip(req)
	})}
	token, err := account.AccessToken(ctx)
	requireCode(t, err, CodeCancelled)
	if token != "" {
		t.Fatalf("cancelled after exchange returned token %q", token)
	}
	if strings.Contains(err.Error(), "refresh-gen-2") || strings.Contains(err.Error(), "access-gen-2") || strings.Contains(err.Error(), "refresh-gen-1") {
		t.Fatalf("cancelled error leaked a credential: %v", err)
	}
	state := readPersisted(t, account)
	if state.PendingTokens == nil || state.PendingTokens.RefreshToken != "refresh-gen-2" {
		t.Fatalf("cancelled after exchange pending=%+v", state.PendingTokens)
	}
	if state.Tokens == nil || state.Tokens.RefreshToken != "refresh-gen-1" || state.QuarantinedRefreshToken != "" {
		t.Fatalf("cancelled after exchange active state=%+v", state)
	}
	account.deps.httpClient = &http.Client{Transport: fake}
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-2" {
		t.Fatalf("cancelled rotation logout revoked %q, want refresh-gen-2", got)
	}
	assertAllCredentialsCleared(t, account)
}

func TestRefreshPendingDefinitiveFailuresQuarantineNewest(t *testing.T) {
	cases := []struct {
		name       string
		definitive func(fake *fakeOpenAI)
		want       Code
	}{
		{
			name:       "invalid signature",
			definitive: func(fake *fakeOpenAI) { fake.signWithWrongKey = true },
			want:       CodeIDTokenInvalid,
		},
		{
			name:       "wrong subject",
			definitive: func(fake *fakeOpenAI) { fake.refreshSubject = "user-2" },
			want:       CodeIdentityMismatch,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account, fake, clock, _ := newTestAccount(t)
			mustLogin(t, account, fake)
			clock.Advance(3600 * time.Second)
			tc.definitive(fake)
			fake.jwksStatus = 503
			if token, err := account.AccessToken(context.Background()); token != "" || CodeOf(err) != CodeJWKSUnavailable {
				t.Fatalf("outage token=%q err=%v", token, err)
			}
			if readPersisted(t, account).PendingTokens == nil {
				t.Fatal("definitive rotation must be pending during outage")
			}
			fake.jwksStatus = 0
			token, err := account.AccessToken(context.Background())
			requireCode(t, err, tc.want)
			if token != "" {
				t.Fatalf("definitive pending promotion returned token %q", token)
			}
			assertQuarantined(t, account, "refresh-gen-2")
			_, tokenCountBefore, _, _ := fake.counts()
			token, err = account.AccessToken(context.Background())
			requireCode(t, err, CodeNotSignedIn)
			if token != "" {
				t.Fatalf("quarantined pending access returned token %q", token)
			}
			_, tokenCountAfter, _, _ := fake.counts()
			if tokenCountAfter != tokenCountBefore {
				t.Fatal("definitive pending failure reissued a spent refresh token")
			}
			if err := account.Logout(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-2" {
				t.Fatalf("definitive pending logout revoked %q, want refresh-gen-2", got)
			}
			assertAllCredentialsCleared(t, account)
		})
	}
}

func TestRefreshScopeFailureDuringJWKSOutageQuarantinesWithoutPending(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.refreshScope = "openid profile email offline_access resource.invoke"
	fake.jwksStatus = 503
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodePlanNotEnabled)
	if token != "" {
		t.Fatalf("scope failure during outage returned token %q", token)
	}
	assertQuarantined(t, account, "refresh-gen-2")
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-2" {
		t.Fatalf("scope failure logout revoked %q, want refresh-gen-2", got)
	}
	assertAllCredentialsCleared(t, account)
}

func TestRefreshImmediateSubjectMismatchQuarantinesAndRequiresSignIn(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.refreshSubject = "user-2"
	token, err := account.AccessToken(context.Background())
	requireCode(t, err, CodeIdentityMismatch)
	if token != "" {
		t.Fatalf("subject mismatch returned token %q", token)
	}
	assertQuarantined(t, account, "refresh-gen-2")
	_, tokenCountBefore, _, _ := fake.counts()
	if _, err := account.AccessToken(context.Background()); CodeOf(err) != CodeNotSignedIn {
		t.Fatalf("quarantined access code=%s err=%v", CodeOf(err), err)
	}
	_, tokenCountAfter, _, _ := fake.counts()
	if tokenCountAfter != tokenCountBefore {
		t.Fatal("subject mismatch quarantined state reissued the spent refresh token")
	}
	fake.refreshSubject = ""
	mustLogin(t, account, fake)
	if !account.SignedIn() {
		t.Fatal("re-sign-in after quarantine must succeed")
	}
	state := readPersisted(t, account)
	if state.QuarantinedRefreshToken != "" || state.Tokens == nil || state.Tokens.RefreshToken != "refresh-gen-3" {
		t.Fatalf("re-sign-in state=%+v", state)
	}
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-3" {
		t.Fatalf("re-sign-in logout revoked %q, want refresh-gen-3", got)
	}
	assertAllCredentialsCleared(t, account)
}

func TestQuarantinedLogoutUnconfirmedClearsAllCredentials(t *testing.T) {
	account, fake, clock, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	clock.Advance(3600 * time.Second)
	fake.refreshSubject = "user-2"
	if _, err := account.AccessToken(context.Background()); CodeOf(err) != CodeIdentityMismatch {
		t.Fatalf("setup mismatch code=%s err=%v", CodeOf(err), err)
	}
	assertQuarantined(t, account, "refresh-gen-2")
	fake.revokeStatuses = []int{500, 500, 500}
	err := account.Logout(context.Background())
	requireCode(t, err, CodeRevocationUnconfirmed)
	_, _, revokeCountBefore, _ := fake.counts()
	if revokeCountBefore != 3 {
		t.Fatalf("quarantined revoke attempts=%d", revokeCountBefore)
	}
	for index := 0; index < revokeCountBefore; index++ {
		if got := fake.revokeFormAt(index).Get("token"); got != "refresh-gen-2" {
			t.Fatalf("quarantined revoke attempt %d presented %q", index, got)
		}
	}
	assertAllCredentialsCleared(t, account)
	if err := account.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _, revokeCountAfter, _ := fake.counts()
	if revokeCountAfter != revokeCountBefore {
		t.Fatal("second quarantined logout repeated revocation")
	}
}

func TestQuarantineStateTransitionsAndValidation(t *testing.T) {
	bound := &registration{Issuer: issuer, ClientID: "oaiapp_testclient", Subject: "user-1", Email: "user@example.com"}
	signed := persistedState{Version: stateVersion, HostID: "urn:uuid:123e4567-e89b-12d3-a456-426614174000", Registration: bound, Tokens: modelTokens(1), PendingTokens: modelTokens(2)}
	quarantined, code := applyQuarantine(signed, "refresh-gen-2")
	if code != "" {
		t.Fatalf("applyQuarantine code=%s", code)
	}
	if quarantined.Tokens != nil || quarantined.PendingTokens != nil || quarantined.QuarantinedRefreshToken != "refresh-gen-2" {
		t.Fatalf("quarantined=%+v", quarantined)
	}
	if code := validatePersistedState(quarantined); code != "" {
		t.Fatalf("quarantined state code=%s", code)
	}
	if phaseOf(quarantined) != phaseBoundSignedOut || canBeginLogin(quarantined) != "" {
		t.Fatal("quarantined state must be inactive but able to begin sign-in")
	}
	if _, code := applyQuarantine(persistedState{Version: stateVersion, HostID: signed.HostID}, "refresh-gen-2"); code != CodeNotSignedIn {
		t.Fatalf("quarantine without registration code=%s", code)
	}
	if _, code := applyQuarantine(signed, "has space"); code != CodeTokenResponseInvalid {
		t.Fatalf("quarantine invalid refresh code=%s", code)
	}
	mixed := quarantined
	mixed.Tokens = modelTokens(1)
	if code := validatePersistedState(mixed); code != CodeStateCorrupt {
		t.Fatalf("quarantine with active tokens code=%s", code)
	}
	orphan := quarantined
	orphan.Registration = nil
	if code := validatePersistedState(orphan); code != CodeStateCorrupt {
		t.Fatalf("quarantine without registration state code=%s", code)
	}
	badText := quarantined
	badText.QuarantinedRefreshToken = "has space"
	if code := validatePersistedState(badText); code != CodeStateCorrupt {
		t.Fatalf("quarantine invalid text state code=%s", code)
	}
	activated, code := applyLogin(quarantined, *bound, modelTokens(3))
	if code != "" || activated.QuarantinedRefreshToken != "" || activated.Tokens == nil || activated.Tokens.RefreshToken != "refresh-gen-3" {
		t.Fatalf("login activation from quarantine=%+v code=%s", activated, code)
	}
	boundOnly, code := applyLogin(quarantined, *bound, nil)
	if code != "" || boundOnly.QuarantinedRefreshToken != "refresh-gen-2" || boundOnly.Tokens != nil {
		t.Fatalf("tokenless login from quarantine=%+v code=%s", boundOnly, code)
	}
	cleared := applyTokenClear(quarantined)
	if cleared.QuarantinedRefreshToken != "" || cleared.Tokens != nil || cleared.PendingTokens != nil || cleared.Registration == nil {
		t.Fatalf("cleared quarantine=%+v", cleared)
	}
}

func TestRefreshMalformedOtherFieldQuarantinesRotatedRefresh(t *testing.T) {
	for _, mode := range []string{"expires_in_string", "access_token_number", "token_type_number", "scope_array", "earliest_refresh_at_object"} {
		t.Run(mode, func(t *testing.T) {
			account, fake, clock, _ := newTestAccount(t)
			mustLogin(t, account, fake)
			clock.Advance(3600 * time.Second)
			fake.refreshMalformedField = mode
			token, err := account.AccessToken(context.Background())
			requireCode(t, err, CodeTokenResponseInvalid)
			if token != "" {
				t.Fatalf("malformed other field returned access token %q", token)
			}
			if strings.Contains(err.Error(), "refresh-gen-2") || strings.Contains(err.Error(), "access-gen-2") || strings.Contains(err.Error(), "3600") {
				t.Fatalf("malformed other field error leaked response content: %v", err)
			}
			if got := fake.generationValue(); got != 2 {
				t.Fatalf("fake generation=%d, want rotated generation 2", got)
			}
			assertQuarantined(t, account, "refresh-gen-2")
			_, tokenCountBefore, _, _ := fake.counts()
			token, err = account.AccessToken(context.Background())
			requireCode(t, err, CodeNotSignedIn)
			if token != "" {
				t.Fatalf("quarantined access returned token %q", token)
			}
			_, tokenCountAfter, _, _ := fake.counts()
			if tokenCountAfter != tokenCountBefore {
				t.Fatal("quarantined access reissued the spent refresh token")
			}
			if err := account.Logout(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := fake.revokeFormAt(0).Get("token"); got != "refresh-gen-2" {
				t.Fatalf("quarantined logout revoked %q, want refresh-gen-2", got)
			}
			assertAllCredentialsCleared(t, account)
			_, _, revokeCountBefore, _ := fake.counts()
			if err := account.Logout(context.Background()); err != nil {
				t.Fatal(err)
			}
			_, _, revokeCountAfter, _ := fake.counts()
			if revokeCountAfter != revokeCountBefore {
				t.Fatal("logout after malformed-field quarantine repeated revocation")
			}
		})
	}
}

func TestRefreshMalformedResponseWithoutRotatedRefreshRetainsCurrentTokens(t *testing.T) {
	for _, mode := range []string{"same_refresh_expires_in_string", "refresh_token_number"} {
		t.Run(mode, func(t *testing.T) {
			account, fake, clock, _ := newTestAccount(t)
			mustLogin(t, account, fake)
			clock.Advance(3600 * time.Second)
			fake.refreshMalformedField = mode
			token, err := account.AccessToken(context.Background())
			requireCode(t, err, CodeTokenResponseInvalid)
			if token != "" {
				t.Fatalf("malformed response returned access token %q", token)
			}
			state := readPersisted(t, account)
			if state.Tokens == nil || state.Tokens.AccessToken != "access-gen-1" || state.Tokens.RefreshToken != "refresh-gen-1" || state.PendingTokens != nil || state.QuarantinedRefreshToken != "" {
				t.Fatalf("malformed response without rotated refresh changed tokens %+v", state)
			}
			if !account.SignedIn() {
				t.Fatal("malformed response without rotated refresh must retain sign-in")
			}
		})
	}
}
