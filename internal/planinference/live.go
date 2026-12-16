package planinference

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/digitalygo/smidja/internal/agent"
)

const (
	liveModelsURL            = "https://api.openai.com/v1/models"
	liveResponsesURL         = "https://api.openai.com/v1/responses"
	liveMaxCatalogBytes      = 1 << 20
	liveMaxErrorBytes        = 64 << 10
	liveMaxTokenBytes        = 16 << 10
	liveMaxModelBytes        = 512
	liveMaxDisplayNameBytes  = 256
	liveMaxToolNameBytes     = 128
	liveMaxErrorCodeBytes    = 128
	liveEmptyToolOutput      = "(no tool output)"
	liveDefaultToolSchema    = `{"type":"object"}`
	liveStreamAPI            = "openai-responses"
	liveStreamProvider       = "openai"
	liveAdditionalToolsRole  = "developer"
	liveMaxSSELineBytes      = 8 * 1024 * 1024
	liveCatalogVisibility    = "list"
	liveFunctionCallItemType = "function_call"
)

type LiveClient struct {
	accessToken func(context.Context) (string, error)
	httpClient  *http.Client
}

var _ Driver = (*LiveClient)(nil)

var _ agent.Client = (*LiveClient)(nil)

func NewLiveClient(accessToken func(context.Context) (string, error)) *LiveClient {
	return &LiveClient{
		accessToken: accessToken,
		httpClient:  &http.Client{CheckRedirect: liveCheckRedirect},
	}
}

func liveCheckRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *LiveClient) Catalog(ctx context.Context) ([]CatalogEntry, error) {
	if ctx == nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	if err := ctx.Err(); err != nil {
		return nil, &Error{kind: KindCancelled}
	}
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	return c.catalog(ctx, token)
}

func (c *LiveClient) StreamTurn(ctx context.Context, req *agent.TurnRequest, onText func(string), onThinking func(string)) (*agent.AssistantMessage, error) {
	if ctx == nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	if err := ctx.Err(); err != nil {
		return nil, &Error{kind: KindCancelled}
	}
	if req == nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	descriptors, err := liveToolDescriptors(req.Tools)
	if err != nil {
		return nil, err
	}
	advertised, err := validateTools(descriptors)
	if err != nil {
		return nil, err
	}
	if err := validateMessages(req.Messages, historyToolPolicy(ctx, advertised)); err != nil {
		return nil, err
	}
	payload, err := buildLivePayload(req, descriptors)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, &Error{kind: KindCancelled}
	}
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	catalog, err := c.catalog(ctx, token)
	if err != nil {
		return nil, err
	}
	if !liveCatalogContains(catalog, req.Model) {
		return nil, &Error{kind: KindModelUnavailable}
	}
	httpReq, err := newLiveRequest(ctx, http.MethodPost, liveResponsesURL, token, payload)
	if err != nil {
		return nil, &Error{kind: KindClientUnavailable}
	}
	resp, err := c.do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &Error{kind: KindCancelled}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, &Error{kind: KindCancelled}
		}
		return nil, &Error{kind: KindClientUnavailable}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &Error{kind: liveHTTPErrorKind(resp.StatusCode, liveResponseErrorCode(resp))}
	}
	return readLiveStream(ctx, resp.Body, req.Model, advertised, onText, onThinking)
}

func (c *LiveClient) token(ctx context.Context) (string, error) {
	if c == nil || c.accessToken == nil {
		return "", &Error{kind: KindSessionUnavailable}
	}
	token, err := c.accessToken(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", &Error{kind: KindCancelled}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", &Error{kind: KindCancelled}
		}
		return "", &Error{kind: KindSessionUnavailable}
	}
	if !validLiveToken(token) {
		return "", &Error{kind: KindSessionUnavailable}
	}
	return token, nil
}

func validLiveToken(token string) bool {
	if token == "" || len(token) > liveMaxTokenBytes || token != strings.TrimSpace(token) {
		return false
	}
	for _, r := range token {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func (c *LiveClient) catalog(ctx context.Context, token string) ([]CatalogEntry, error) {
	httpReq, err := newLiveRequest(ctx, http.MethodGet, liveModelsURL, token, nil)
	if err != nil {
		return nil, &Error{kind: KindClientUnavailable}
	}
	resp, err := c.do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &Error{kind: KindCancelled}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, &Error{kind: KindCancelled}
		}
		return nil, &Error{kind: KindClientUnavailable}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &Error{kind: liveHTTPErrorKind(resp.StatusCode, liveResponseErrorCode(resp))}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, liveMaxCatalogBytes+1))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, &Error{kind: KindCancelled}
	}
	if err != nil || len(body) > liveMaxCatalogBytes {
		return nil, &Error{kind: KindMalformedResponse}
	}
	entries, err := parseLiveCatalog(body)
	if err != nil {
		return nil, err
	}
	return entries, nil
}

func (c *LiveClient) do(req *http.Request) (*http.Response, error) {
	return c.liveHTTPClient().Do(req)
}

func (c *LiveClient) liveHTTPClient() *http.Client {
	if c != nil && c.httpClient != nil {
		cloned := *c.httpClient
		cloned.CheckRedirect = liveCheckRedirect
		return &cloned
	}
	return &http.Client{CheckRedirect: liveCheckRedirect}
}

func newLiveRequest(ctx context.Context, method string, rawURL string, token string, body []byte) (*http.Request, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "https" || parsed.Host != "api.openai.com" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("invalid live endpoint")
	}
	if parsed.Path != "/v1/models" && parsed.Path != "/v1/responses" {
		return nil, errors.New("invalid live endpoint")
	}
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, parsed.String(), reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

type liveCatalogEntry struct {
	Slug        string `json:"slug"`
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Visibility  string `json:"visibility"`
}

func parseLiveCatalog(body []byte) ([]CatalogEntry, error) {
	var wrapper struct {
		Models []liveCatalogEntry `json:"models"`
		Data   []liveCatalogEntry `json:"data"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, &Error{kind: KindMalformedResponse}
	}
	if wrapper.Models == nil && wrapper.Data == nil {
		return nil, &Error{kind: KindMalformedResponse}
	}
	rawEntries := wrapper.Models
	if rawEntries == nil {
		rawEntries = wrapper.Data
	}
	entries := []CatalogEntry{}
	seen := make(map[string]struct{}, len(rawEntries))
	for _, entry := range rawEntries {
		if entry.Visibility != liveCatalogVisibility {
			continue
		}
		model := entry.Slug
		if model == "" {
			model = entry.ID
		}
		if !validLiveModelID(model) {
			continue
		}
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		entries = append(entries, CatalogEntry{Model: model, DisplayName: validLiveDisplayName(entry.DisplayName)})
	}
	return entries, nil
}

func validLiveDisplayName(displayName string) string {
	if len(displayName) > liveMaxDisplayNameBytes {
		return ""
	}
	trimmed := strings.TrimSpace(displayName)
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return trimmed
}

func validLiveModelID(model string) bool {
	if model == "" || len(model) > liveMaxModelBytes || model != strings.TrimSpace(model) {
		return false
	}
	for _, r := range model {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func liveCatalogContains(catalog []CatalogEntry, model string) bool {
	for _, entry := range catalog {
		if entry.Model == model {
			return true
		}
	}
	return false
}

func liveResponseErrorCode(resp *http.Response) string {
	body, err := io.ReadAll(io.LimitReader(resp.Body, liveMaxErrorBytes))
	if err != nil {
		return ""
	}
	return liveErrorCode(body)
}

func liveErrorCode(body []byte) string {
	var envelope struct {
		Error *struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
		Code json.RawMessage `json:"code"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	raw := envelope.Code
	if envelope.Error != nil && len(envelope.Error.Code) > 0 {
		raw = envelope.Error.Code
	}
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var code string
	if err := json.Unmarshal(raw, &code); err != nil {
		return ""
	}
	if len(code) > liveMaxErrorCodeBytes {
		return ""
	}
	for _, r := range code {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return ""
	}
	return code
}

func liveHTTPErrorKind(status int, code string) Kind {
	if kind, ok := liveErrorCodeKind(code); ok {
		return kind
	}
	switch status {
	case http.StatusBadRequest:
		return KindInvalidRequest
	case http.StatusUnauthorized:
		return KindSessionUnavailable
	case http.StatusTooManyRequests:
		return KindPlanExhausted
	default:
		return KindClientUnavailable
	}
}

func liveStreamErrorKind(code string) Kind {
	if kind, ok := liveErrorCodeKind(code); ok {
		return kind
	}
	return KindClientUnavailable
}

func liveErrorCodeKind(code string) (Kind, bool) {
	switch code {
	case "subscription_sharing_usage_limit_exceeded", "subscription_sharing_usage_unavailable", "insufficient_quota", "rate_limit_exceeded":
		return KindPlanExhausted, true
	case "subscription_sharing_invalid_user", "subscription_sharing_user_not_eligible", "chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context", "invalid_api_key", "invalid_token", "token_revoked", "token_expired":
		return KindSessionUnavailable, true
	case "subscription_sharing_unsupported_capability":
		return KindInvalidRequest, true
	case "subscription_sharing_route_not_supported", "subscription_sharing_user_unavailable":
		return KindClientUnavailable, true
	case "model_not_found", "invalid_model", "model_unavailable":
		return KindModelUnavailable, true
	default:
		return "", false
	}
}
