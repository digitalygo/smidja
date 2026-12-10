package planinference

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/agent"
)

func TestLiveStreamUserBlocksReasoningContentAndDoneWithoutAdded(t *testing.T) {
	events := []string{
		`{"type":"response.in_progress","response":{"id":"resp_var","model":"` + liveTestModel + `"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_var","summary":[]}}`,
		`{"type":"response.reasoning_text.delta","output_index":0,"delta":"raw"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_var","content":[{"type":"reasoning_text","text":"raw thought"}]}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_var","role":"assistant","content":[{"type":"output_text","text":"block answer","annotations":[]}]}}`,
		`{"type":"response.completed","response":{"id":"resp_var","status":"completed","model":"` + liveTestModel + `","output":[]}}`,
	}
	client, mock := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(events...)), nil
	}))
	req := &agent.TurnRequest{
		Model: liveTestModel,
		Messages: []*agent.Message{{User: &agent.UserMessage{
			Role:    string(agent.RoleUser),
			Content: json.RawMessage(`[{"type":"text","text":"one"},{"type":"text","text":"two"}]`),
		}}},
	}
	var thinking []string
	msg, err := client.StreamTurn(context.Background(), req, nil, func(d string) { thinking = append(thinking, d) })
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	if len(thinking) != 1 || thinking[0] != "raw" {
		t.Errorf("thinking deltas = %v", thinking)
	}
	if len(msg.Content) != 2 || msg.Content[0].Thinking != "raw thought" || msg.Content[1].Text != "block answer" {
		t.Fatalf("content = %+v", msg.Content)
	}
	post := mock.captured()[1]
	var top map[string]any
	if err := json.Unmarshal(post.Body, &top); err != nil {
		t.Fatalf("decode POST body: %v", err)
	}
	rawInput, _ := json.Marshal(top["input"])
	var input []liveInputProbe
	if err := json.Unmarshal(rawInput, &input); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	if len(input) != 1 || len(input[0].Content) != 2 || input[0].Content[0].Text != "one" || input[0].Content[1].Text != "two" {
		t.Fatalf("input = %+v", input)
	}
}

func TestLiveStreamRefusalDelta(t *testing.T) {
	events := []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_ref","content":[{"type":"refusal","refusal":""}]}}`,
		`{"type":"response.refusal.delta","output_index":0,"delta":"cannot help"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_ref","content":[{"type":"refusal","refusal":"cannot help"}]}}`,
		`{"type":"response.completed","response":{"id":"resp_ref","status":"completed","model":"` + liveTestModel + `","output":[]}}`,
	}
	client, _ := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(events...)), nil
	}))
	msg, err := client.StreamTurn(context.Background(), liveSimpleTurn(), nil, nil)
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	if len(msg.Content) != 1 || msg.Content[0].Text != "cannot help" {
		t.Fatalf("content = %+v", msg.Content)
	}
}

func TestLiveStreamBareToolCallID(t *testing.T) {
	events := []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_bare","name":"calculator","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"expression\":\"5+5\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_bare","name":"calculator","arguments":"{\"expression\":\"5+5\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_bare","status":"completed","model":"` + liveTestModel + `","output":[]}}`,
	}
	client, _ := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(events...)), nil
	}))
	req := liveSimpleTurn()
	req.Tools = []agent.Tool{liveCalculatorTool()}
	msg, err := client.StreamTurn(context.Background(), req, nil, nil)
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	if len(msg.Content) != 1 || msg.Content[0].ID != "call_bare" || string(msg.Content[0].Arguments) != `{"expression":"5+5"}` {
		t.Fatalf("content = %+v", msg.Content)
	}
}

func TestLiveStreamAdditionalErrorBranches(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   Kind
	}{
		{"completed unknown status", http.StatusOK, liveSSE(`{"type":"response.completed","response":{"id":"r","status":"exploded","model":"` + liveTestModel + `"}}`), KindMalformedResponse},
		{"failed without error", http.StatusOK, liveSSE(`{"type":"response.failed","response":{"id":"r","status":"failed"}}`), KindClientUnavailable},
		{"nested stream error revoked", http.StatusOK, liveSSE(`{"type":"error","error":{"code":"token_revoked","message":"` + liveTestSecret + `"}}`), KindSessionUnavailable},
		{"http route not supported", http.StatusForbidden, `{"error":{"code":"subscription_sharing_route_not_supported","message":"route"}}`, KindClientUnavailable},
		{"http chatpass scope", http.StatusForbidden, `{"error":{"code":"chatpass_v2_scope_not_authorized","message":"scope"}}`, KindSessionUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			body := tc.body
			client, mock := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
				contentType := "application/json"
				if status == http.StatusOK {
					contentType = "text/event-stream"
				}
				return liveMockResponse(req, status, contentType, body), nil
			}))
			msg, err := client.StreamTurn(context.Background(), liveSimpleTurn(), nil, nil)
			if msg != nil {
				t.Errorf("msg = %+v, want nil", msg)
			}
			requireLiveKind(t, err, tc.want)
			if got := mock.count(http.MethodPost, "/v1/responses"); got != 1 {
				t.Errorf("POST count = %d, want 1", got)
			}
		})
	}
}

func TestLiveCatalogErrorCodeFallbacks(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   Kind
	}{
		{"numeric code falls back to status", http.StatusBadRequest, `{"error":{"code":123,"message":"bad"}}`, KindInvalidRequest},
		{"forbidden detail falls back", http.StatusForbidden, `{"detail":"no admission"}`, KindClientUnavailable},
		{"invalid code chars fall back to quota status", http.StatusTooManyRequests, `{"error":{"code":"bad code!","message":"slow"}}`, KindPlanExhausted},
		{"long code falls back to session status", http.StatusUnauthorized, `{"error":{"code":"` + strings.Repeat("a", 129) + `","message":"expired"}}`, KindSessionUnavailable},
		{"rate limit code", http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"slow"}}`, KindPlanExhausted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
				return liveMockResponse(req, tc.status, "application/json", tc.body), nil
			})
			_, err := client.Catalog(context.Background())
			requireLiveKind(t, err, tc.want)
		})
	}
}

func TestLiveHelperBranches(t *testing.T) {
	client := NewLiveClient(func(context.Context) (string, error) { return liveTestToken, nil })
	client.httpClient = nil
	httpClient := client.liveHTTPClient()
	if httpClient == nil || httpClient.CheckRedirect == nil {
		t.Fatal("liveHTTPClient must install redirect refusal")
	}
	if err := httpClient.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Errorf("CheckRedirect err = %v, want ErrUseLastResponse", err)
	}

	for _, rawURL := range []string{
		"http://api.openai.com/v1/models",
		"https://evil.example/v1/models",
		"https://api.openai.com/v1/models?redirect=evil",
		"https://api.openai.com/v1/unknown",
		"https://user@api.openai.com/v1/models",
	} {
		if _, err := newLiveRequest(context.Background(), http.MethodGet, rawURL, liveTestToken, nil); err == nil {
			t.Errorf("newLiveRequest(%q) succeeded, want error", rawURL)
		}
	}
	req, err := newLiveRequest(context.Background(), http.MethodGet, liveModelsURL, liveTestToken, nil)
	if err != nil {
		t.Fatalf("newLiveRequest valid: %v", err)
	}
	if req.Header.Get("Authorization") != "Bearer "+liveTestToken {
		t.Errorf("Authorization = %q", req.Header.Get("Authorization"))
	}
	if validLiveModelID("bad\nmodel") {
		t.Errorf("validLiveModelID accepted a control character")
	}
	if validLiveModelID(strings.Repeat("a", 513)) {
		t.Errorf("validLiveModelID accepted an overlong model")
	}
}

func TestLiveNilAndCancelledTokenBranches(t *testing.T) {
	var nilClient *LiveClient
	_, err := nilClient.Catalog(context.Background())
	requireLiveKind(t, err, KindSessionUnavailable)

	live := NewLiveClient(func(context.Context) (string, error) { return liveTestToken, nil })
	_, err = live.Catalog(nil)
	requireLiveKind(t, err, KindInvalidRequest)
	_, err = live.StreamTurn(nil, liveSimpleTurn(), nil, nil)
	requireLiveKind(t, err, KindInvalidRequest)

	cancelledToken := NewLiveClient(func(context.Context) (string, error) { return "", context.Canceled })
	_, err = cancelledToken.Catalog(context.Background())
	requireLiveKind(t, err, KindCancelled)
}
