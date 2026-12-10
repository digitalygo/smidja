package planinference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/digitalygo/smidja/internal/agent"
)

const liveTestToken = "live-test-token-sentinel"
const liveTestModel = "gpt-live-test"
const liveTestSecret = "upstream-secret-sentinel"

type liveCapturedRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   []byte
}

type liveMockTransport struct {
	mu       sync.Mutex
	requests []liveCapturedRequest
	handler  func(*http.Request, []byte) (*http.Response, error)
}

func (m *liveMockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	m.mu.Lock()
	m.requests = append(m.requests, liveCapturedRequest{
		Method: req.Method,
		URL:    req.URL.String(),
		Header: req.Header.Clone(),
		Body:   append([]byte(nil), body...),
	})
	m.mu.Unlock()
	return m.handler(req, body)
}

func (m *liveMockTransport) captured() []liveCapturedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]liveCapturedRequest(nil), m.requests...)
}

func (m *liveMockTransport) count(method string, path string) int {
	count := 0
	for _, req := range m.captured() {
		if req.Method == method && strings.Contains(req.URL, path) {
			count++
		}
	}
	return count
}

func liveMockResponse(req *http.Request, status int, contentType string, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": []string{contentType}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

func liveTestClient(handler func(*http.Request, []byte) (*http.Response, error)) (*LiveClient, *liveMockTransport) {
	mock := &liveMockTransport{handler: handler}
	client := NewLiveClient(func(context.Context) (string, error) {
		return liveTestToken, nil
	})
	client.httpClient = &http.Client{Transport: mock, CheckRedirect: liveCheckRedirect}
	return client, mock
}

func liveCatalogBody(models ...string) string {
	var builder strings.Builder
	builder.WriteString(`{"models":[`)
	for i, model := range models {
		if i > 0 {
			builder.WriteString(",")
		}
		fmt.Fprintf(&builder, `{"slug":%q,"id":%q,"display_name":%q,"visibility":"list"}`, model, model, model)
	}
	builder.WriteString(`]}`)
	return builder.String()
}

func liveHandler(post func(*http.Request, []byte) (*http.Response, error)) func(*http.Request, []byte) (*http.Response, error) {
	return func(req *http.Request, body []byte) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/v1/models" {
			return liveMockResponse(req, http.StatusOK, "application/json", liveCatalogBody(liveTestModel)), nil
		}
		if req.Method == http.MethodPost && req.URL.Path == "/v1/responses" {
			return post(req, body)
		}
		return liveMockResponse(req, http.StatusNotFound, "application/json", `{"error":{"code":"route_not_found","message":"unexpected"}}`), nil
	}
}

func liveQuote(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func liveSSE(events ...string) string {
	var builder strings.Builder
	for _, event := range events {
		builder.WriteString("data: ")
		builder.WriteString(event)
		builder.WriteString("\n\n")
	}
	return builder.String()
}

type liveStubTool struct {
	name   string
	desc   string
	schema json.RawMessage
	result agent.Result
	calls  atomic.Int32
	args   atomic.Value
}

func (t *liveStubTool) Name() string            { return t.name }
func (t *liveStubTool) Description() string     { return t.desc }
func (t *liveStubTool) Schema() json.RawMessage { return t.schema }
func (t *liveStubTool) Exec(_ context.Context, args json.RawMessage) agent.Result {
	t.calls.Add(1)
	t.args.Store(append(json.RawMessage(nil), args...))
	if len(t.result.Content) > 0 {
		return t.result
	}
	return agent.TextResult("stub result")
}

func liveCalculatorTool() *liveStubTool {
	return &liveStubTool{
		name:   "calculator",
		desc:   "Calculates an expression",
		schema: json.RawMessage(`{"type":"object","properties":{"expression":{"type":"string"}},"required":["expression"]}`),
		result: agent.TextResult("calc=2"),
	}
}

func liveSimpleTurn() *agent.TurnRequest {
	return &agent.TurnRequest{
		Model:    liveTestModel,
		Messages: []*agent.Message{userMessage("hello")},
	}
}

func requireLiveKind(t *testing.T, err error, want Kind) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want kind %s", want)
	}
	if !errors.Is(err, &Error{kind: want}) {
		t.Fatalf("err = %v, want kind %s", err, want)
	}
	if strings.Contains(err.Error(), liveTestToken) || strings.Contains(err.Error(), liveTestSecret) {
		t.Fatalf("err leaks secret material: %v", err)
	}
}

func TestLiveCatalogExactVisibilityOrderAndDuplicates(t *testing.T) {
	body := `{"models":[` +
		`{"slug":"gpt-live-test","id":"gpt-live-test","display_name":"Live","visibility":"list"},` +
		`{"slug":"gpt-hidden","display_name":"Hidden","visibility":"hide"},` +
		`{"slug":"gpt-ambiguous","id":"different-id","display_name":"Ambiguous Model","visibility":"list"},` +
		`{"id":"gpt-id-only","visibility":"list"},` +
		`{"slug":" gpt-padded ","visibility":"list"},` +
		`{"slug":"gpt-live-test","visibility":"list"},` +
		`{"slug":"gpt-second","id":"gpt-second","visibility":"list"},` +
		`{"slug":"gpt-unlisted","visibility":""},` +
		`{"slug":"","id":"","visibility":"list"}` +
		`]}`
	client, mock := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "application/json", body), nil
	})

	entries, err := client.Catalog(context.Background())
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	want := []string{"gpt-live-test", "gpt-ambiguous", "gpt-id-only", "gpt-second"}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v, want %v", entries, want)
	}
	for i, model := range want {
		if entries[i].Model != model {
			t.Errorf("entries[%d] = %q, want %q", i, entries[i].Model, model)
		}
		if entries[i].Model == "different-id" {
			t.Errorf("entries[%d] leaked the internal id as the model", i)
		}
	}
	if entries[0].DisplayName != "Live" || entries[1].DisplayName != "Ambiguous Model" || entries[2].DisplayName != "" || entries[3].DisplayName != "" {
		t.Fatalf("display names = %+v", entries)
	}
	requests := mock.captured()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodGet || req.URL != liveModelsURL {
		t.Errorf("request = %s %s, want GET %s", req.Method, req.URL, liveModelsURL)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+liveTestToken {
		t.Errorf("Authorization header = %q", got)
	}
	if len(req.Body) != 0 {
		t.Errorf("GET body = %q, want empty", req.Body)
	}
}

func TestLiveCatalogDataFallbackRequiresVisibility(t *testing.T) {
	body := `{"data":[{"id":"gpt-data-one","visibility":"list"},{"id":"gpt-data-hidden","visibility":"hide"},{"id":"gpt-data-unmarked"},{"slug":"gpt-data-three","id":"internal-three","display_name":"Data Three","visibility":"list"}]}`
	client, _ := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "application/json", body), nil
	})
	entries, err := client.Catalog(context.Background())
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(entries) != 2 || entries[0].Model != "gpt-data-one" || entries[1].Model != "gpt-data-three" {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].DisplayName != "" || entries[1].DisplayName != "Data Three" {
		t.Fatalf("display names = %+v", entries)
	}
}

func TestLiveCatalogDisplayNameValidation(t *testing.T) {
	overlong := strings.Repeat("x", 257)
	body := `{"models":[` +
		`{"slug":"gpt-padded-name","display_name":"  GPT Padded  ","visibility":"list"},` +
		`{"slug":"gpt-newline-name","display_name":"GPT\nInjected","visibility":"list"},` +
		`{"slug":"gpt-tab-name","display_name":"GPT\tName","visibility":"list"},` +
		`{"slug":"gpt-overlong-name","display_name":` + liveQuote(overlong) + `,"visibility":"list"}` +
		`]}`
	client, _ := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "application/json", body), nil
	})
	entries, err := client.Catalog(context.Background())
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].DisplayName != "GPT Padded" {
		t.Fatalf("padded display name = %q", entries[0].DisplayName)
	}
	for _, entry := range entries[1:] {
		if entry.DisplayName != "" {
			t.Fatalf("unsafe display name kept for %q: %q", entry.Model, entry.DisplayName)
		}
	}
}

func TestLiveCatalogTokenFailures(t *testing.T) {
	cases := []struct {
		name  string
		token func(context.Context) (string, error)
	}{
		{"nil provider", nil},
		{"provider error", func(context.Context) (string, error) { return "", errors.New("token source " + liveTestSecret) }},
		{"empty token", func(context.Context) (string, error) { return "", nil }},
		{"newline token", func(context.Context) (string, error) { return "bad\ntoken", nil }},
		{"padded token", func(context.Context) (string, error) { return " token ", nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &liveMockTransport{handler: func(req *http.Request, _ []byte) (*http.Response, error) {
				return liveMockResponse(req, http.StatusOK, "application/json", liveCatalogBody(liveTestModel)), nil
			}}
			client := NewLiveClient(tc.token)
			client.httpClient = &http.Client{Transport: mock, CheckRedirect: liveCheckRedirect}
			_, err := client.Catalog(context.Background())
			requireLiveKind(t, err, KindSessionUnavailable)
			if got := mock.count(http.MethodGet, "/v1/models"); got != 0 {
				t.Errorf("GET count = %d, want 0", got)
			}
		})
	}
}

func TestLiveCatalogHTTPAndShapeErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   Kind
	}{
		{"revoked detail", http.StatusUnauthorized, `{"detail":"` + liveTestSecret + `"}`, KindSessionUnavailable},
		{"invalid user code", http.StatusUnauthorized, `{"error":{"code":"subscription_sharing_invalid_user","message":"` + liveTestSecret + `"}}`, KindSessionUnavailable},
		{"usage limit", http.StatusTooManyRequests, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"quota"}}`, KindPlanExhausted},
		{"usage unavailable", http.StatusServiceUnavailable, `{"error":{"code":"subscription_sharing_usage_unavailable","message":"later"}}`, KindPlanExhausted},
		{"not eligible", http.StatusForbidden, `{"error":{"code":"subscription_sharing_user_not_eligible","message":"no"}}`, KindSessionUnavailable},
		{"malformed json", http.StatusOK, `{"models":`, KindMalformedResponse},
		{"missing models", http.StatusOK, `{"object":"list"}`, KindMalformedResponse},
		{"server error secret", http.StatusInternalServerError, `{"detail":"` + liveTestSecret + `"}`, KindClientUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, mock := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
				return liveMockResponse(req, tc.status, "application/json", tc.body), nil
			})
			_, err := client.Catalog(context.Background())
			requireLiveKind(t, err, tc.want)
			if got := mock.count(http.MethodGet, "/v1/models"); got != 1 {
				t.Errorf("GET count = %d, want 1 with no resubmit", got)
			}
		})
	}
}

func TestLiveCatalogRedirectIsNotFollowed(t *testing.T) {
	client, mock := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
		resp := liveMockResponse(req, http.StatusFound, "application/json", "")
		resp.Header.Set("Location", "https://evil.example/steal")
		return resp, nil
	})
	_, err := client.Catalog(context.Background())
	requireLiveKind(t, err, KindClientUnavailable)
	requests := mock.captured()
	if len(requests) != 1 || requests[0].URL != liveModelsURL {
		t.Fatalf("requests = %+v, want one request to the hardcoded origin", requests)
	}
}

func TestLiveCatalogCancelledContext(t *testing.T) {
	client, mock := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "application/json", liveCatalogBody(liveTestModel)), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.Catalog(ctx)
	requireLiveKind(t, err, KindCancelled)
	if len(mock.captured()) != 0 {
		t.Errorf("requests = %d, want 0", len(mock.captured()))
	}
}

func TestLiveCatalogDeadlineDuringRequest(t *testing.T) {
	mock := &liveMockTransport{handler: func(req *http.Request, _ []byte) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewLiveClient(func(context.Context) (string, error) {
		cancel()
		return liveTestToken, nil
	})
	client.httpClient = &http.Client{Transport: mock, CheckRedirect: liveCheckRedirect}
	_, err := client.Catalog(ctx)
	requireLiveKind(t, err, KindCancelled)
}
