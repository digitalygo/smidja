package planinference

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
)

func liveTextEvents(text string) []string {
	return []string{
		`{"type":"response.created","response":{"id":"resp_live_1","model":"` + liveTestModel + `"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"","annotations":[]}]}}`,
		fmt.Sprintf(`{"type":"response.output_text.delta","output_index":0,"delta":%s}`, liveQuote(text)),
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":` + liveQuote(text) + `,"annotations":[]}]}}`,
		`{"type":"response.completed","response":{"id":"resp_live_1","status":"completed","model":"` + liveTestModel + `","usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25,"input_tokens_details":{"cached_tokens":4,"cache_write_tokens":2},"output_tokens_details":{"reasoning_tokens":3}},"output":[]}}`,
	}
}

func liveToolCallEvents(name string, namespace string, callID string, itemID string, arguments string) []string {
	ns := ""
	if namespace != "" {
		ns = `,"namespace":` + liveQuote(namespace)
	}
	return []string{
		`{"type":"response.created","response":{"id":"resp_tool_1","model":"` + liveTestModel + `"}}`,
		fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":%s,"call_id":%s,"name":%s%s,"arguments":""}}`, liveQuote(itemID), liveQuote(callID), liveQuote(name), ns),
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":` + liveQuote(arguments) + `}`,
		fmt.Sprintf(`{"type":"response.function_call_arguments.done","output_index":0,"arguments":%s}`, liveQuote(arguments)),
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":%s,"call_id":%s,"name":%s%s,"arguments":%s}}`, liveQuote(itemID), liveQuote(callID), liveQuote(name), ns, liveQuote(arguments)),
		`{"type":"response.completed","response":{"id":"resp_tool_1","status":"completed","model":"` + liveTestModel + `","usage":{"input_tokens":11,"output_tokens":4,"total_tokens":15},"output":[]}}`,
	}
}

type liveInputProbe struct {
	Type      string `json:"type"`
	Role      string `json:"role"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Output    string `json:"output"`
	Namespace string `json:"namespace"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Tools []map[string]any `json:"tools"`
}

func TestLiveStreamTurnRequestShapeAndText(t *testing.T) {
	tool := liveCalculatorTool()
	client, mock := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(liveTextEvents("final answer")...)), nil
	}))

	prior := &agent.AssistantMessage{
		Role: string(agent.RoleAssistant),
		Content: []agent.ContentBlock{
			{Type: agent.BlockTypeThinking, Thinking: "private reasoning sentinel"},
			{Type: agent.BlockTypeText, Text: "calculating"},
			{Type: agent.BlockTypeToolCall, ID: "call_prior|fc_prior", Name: "calculator", Arguments: json.RawMessage(`{"expression":"1+1"}`)},
		},
	}
	req := &agent.TurnRequest{
		Model:  liveTestModel,
		System: "system instructions sentinel",
		Messages: []*agent.Message{
			userMessage("first question"),
			{Assistant: prior},
			{ToolResult: &agent.ToolResultMessage{
				Role:       string(agent.RoleToolResult),
				ToolCallID: "call_prior|fc_prior",
				ToolName:   "calculator",
				Content:    []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "calc=2"}},
			}},
			userMessage("follow up"),
		},
		Tools: []agent.Tool{tool},
	}

	var textDeltas []string
	msg, err := client.StreamTurn(context.Background(), req, func(delta string) { textDeltas = append(textDeltas, delta) }, nil)
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	if msg == nil || len(msg.Content) != 1 || msg.Content[0].Text != "final answer" {
		t.Fatalf("msg = %+v", msg)
	}
	if len(textDeltas) != 1 || textDeltas[0] != "final answer" {
		t.Errorf("text deltas = %v", textDeltas)
	}
	if msg.Model != liveTestModel || msg.Provider != liveStreamProvider || msg.API != liveStreamAPI || msg.ResponseID != "resp_live_1" || msg.StopReason != "stop" {
		t.Errorf("msg identity = %+v", msg)
	}
	if msg.Usage.Input != 14 || msg.Usage.Output != 5 || msg.Usage.CacheRead != 4 || msg.Usage.CacheWrite != 2 || msg.Usage.Reasoning != 3 || msg.Usage.TotalTokens != 25 {
		t.Errorf("usage = %+v", msg.Usage)
	}

	if got := mock.count(http.MethodGet, "/v1/models"); got != 1 {
		t.Errorf("GET count = %d, want 1", got)
	}
	if got := mock.count(http.MethodPost, "/v1/responses"); got != 1 {
		t.Fatalf("POST count = %d, want 1", got)
	}
	post := mock.captured()[1]
	if post.URL != liveResponsesURL {
		t.Errorf("POST URL = %s, want %s", post.URL, liveResponsesURL)
	}
	if got := post.Header.Get("Authorization"); got != "Bearer "+liveTestToken {
		t.Errorf("POST Authorization = %q", got)
	}
	if strings.Contains(string(post.Body), "private reasoning sentinel") {
		t.Errorf("POST body replays dropped thinking text")
	}
	if strings.Contains(post.URL, liveTestToken) {
		t.Errorf("POST URL contains token")
	}

	var top map[string]any
	if err := json.Unmarshal(post.Body, &top); err != nil {
		t.Fatalf("decode POST body: %v", err)
	}
	wantKeys := map[string]bool{"model": true, "instructions": true, "input": true, "stream": true, "store": true}
	if len(top) != len(wantKeys) {
		t.Fatalf("top-level keys = %v, want exactly %v", top, wantKeys)
	}
	for key := range top {
		if !wantKeys[key] {
			t.Errorf("unexpected top-level key %q", key)
		}
	}
	for _, forbidden := range []string{"background", "conversation", "max_output_tokens", "max_tool_calls", "metadata", "moderation", "multi_agent", "prompt", "prompt_cache_retention", "safety_identifier", "temperature", "top_logprobs", "top_p", "truncation", "user", "previous_response_id", "tools", "include", "text", "tool_choice", "parallel_tool_calls"} {
		if _, exists := top[forbidden]; exists {
			t.Errorf("forbidden top-level field %q present", forbidden)
		}
	}
	if top["model"] != liveTestModel || top["stream"] != true || top["store"] != false || top["instructions"] != "system instructions sentinel" {
		t.Errorf("top-level values = %v", top)
	}

	var input []liveInputProbe
	rawInput, _ := json.Marshal(top["input"])
	if err := json.Unmarshal(rawInput, &input); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	if len(input) != 6 {
		t.Fatalf("input len = %d, want 6: %+v", len(input), input)
	}
	if input[0].Type != "additional_tools" || input[0].Role != "developer" {
		t.Fatalf("input[0] = %+v, want additional_tools developer", input[0])
	}
	if len(input[0].Tools) != 1 {
		t.Fatalf("additional_tools = %+v", input[0].Tools)
	}
	added := input[0].Tools[0]
	if added["type"] != "function" || added["name"] != "calculator" || added["description"] != "Calculates an expression" {
		t.Errorf("additional tool = %v", added)
	}
	if _, exists := added["strict"]; exists {
		t.Errorf("additional tool strict field = %v, want omitted", added["strict"])
	}
	params, _ := json.Marshal(added["parameters"])
	var wantParams any
	if err := json.Unmarshal(tool.schema, &wantParams); err != nil {
		t.Fatalf("decode expected parameters: %v", err)
	}
	wantParamsJSON, _ := json.Marshal(wantParams)
	if string(params) != string(wantParamsJSON) {
		t.Errorf("parameters = %s, want %s", params, wantParamsJSON)
	}
	if input[1].Role != "user" || len(input[1].Content) != 1 || input[1].Content[0].Type != "input_text" || input[1].Content[0].Text != "first question" {
		t.Errorf("input[1] = %+v", input[1])
	}
	if input[2].Role != "assistant" || len(input[2].Content) != 1 || input[2].Content[0].Type != "output_text" || input[2].Content[0].Text != "calculating" {
		t.Errorf("input[2] = %+v", input[2])
	}
	if input[3].Type != "function_call" || input[3].ID != "fc_prior" || input[3].CallID != "call_prior" || input[3].Name != "calculator" || input[3].Arguments != `{"expression":"1+1"}` || input[3].Namespace != "" {
		t.Errorf("input[3] = %+v", input[3])
	}
	if input[4].Type != "function_call_output" || input[4].CallID != "call_prior" || input[4].Output != "calc=2" {
		t.Errorf("input[4] = %+v", input[4])
	}
	if input[5].Role != "user" || len(input[5].Content) != 1 || input[5].Content[0].Text != "follow up" {
		t.Errorf("input[5] = %+v", input[5])
	}
	for _, item := range input {
		if item.Role == "system" {
			t.Errorf("system role input item present: %+v", item)
		}
	}
}

func TestLiveStreamTurnUnknownModelDoesNotPost(t *testing.T) {
	client, mock := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(liveTextEvents("never")...)), nil
	}))
	req := liveSimpleTurn()
	req.Model = "gpt-not-authorized"
	_, err := client.StreamTurn(context.Background(), req, nil, nil)
	requireLiveKind(t, err, KindModelUnavailable)
	if got := mock.count(http.MethodPost, "/v1/responses"); got != 0 {
		t.Errorf("POST count = %d, want 0", got)
	}
	if got := mock.count(http.MethodGet, "/v1/models"); got != 1 {
		t.Errorf("GET count = %d, want 1", got)
	}
}

func TestLiveStreamTurnValidationDoesNoNetwork(t *testing.T) {
	tool := liveCalculatorTool()
	cases := []struct {
		name string
		req  *agent.TurnRequest
	}{
		{"nil request", nil},
		{"no messages", &agent.TurnRequest{Model: liveTestModel}},
		{"invalid tool name", &agent.TurnRequest{Model: liveTestModel, Messages: []*agent.Message{userMessage("hi")}, Tools: []agent.Tool{&liveStubTool{name: "bad.name", schema: json.RawMessage(`{"type":"object"}`)}}}},
		{"invalid tool schema", &agent.TurnRequest{Model: liveTestModel, Messages: []*agent.Message{userMessage("hi")}, Tools: []agent.Tool{&liveStubTool{name: "calculator", schema: json.RawMessage(`[]`)}}}},
		{"nil tool", &agent.TurnRequest{Model: liveTestModel, Messages: []*agent.Message{userMessage("hi")}, Tools: []agent.Tool{nil}}},
		{"duplicate tool", &agent.TurnRequest{Model: liveTestModel, Messages: []*agent.Message{userMessage("hi")}, Tools: []agent.Tool{tool, tool}}},
		{"tool result without call", &agent.TurnRequest{Model: liveTestModel, Messages: []*agent.Message{userMessage("hi"), {ToolResult: &agent.ToolResultMessage{Role: string(agent.RoleToolResult), ToolCallID: "call_missing", ToolName: "calculator", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "x"}}}}}, Tools: []agent.Tool{tool}}},
		{"thinking signature history", &agent.TurnRequest{Model: liveTestModel, Messages: []*agent.Message{userMessage("hi"), {Assistant: &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeThinking, Thinking: "t", ThinkingSignature: "sig"}}}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, mock := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
				return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(liveTextEvents("never")...)), nil
			}))
			_, err := client.StreamTurn(context.Background(), tc.req, nil, nil)
			requireLiveKind(t, err, KindInvalidRequest)
			if len(mock.captured()) != 0 {
				t.Errorf("requests = %d, want 0", len(mock.captured()))
			}
		})
	}
}

func TestLiveStreamThinkingDeltas(t *testing.T) {
	events := []string{
		`{"type":"response.created","response":{"id":"resp_think","model":"` + liveTestModel + `"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":""}]}}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"thinking "}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"hard"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking hard"}]}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"","annotations":[]}]}}`,
		`{"type":"response.output_text.delta","output_index":1,"delta":"answer"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"answer","annotations":[]}]}}`,
		`{"type":"response.completed","response":{"id":"resp_think","status":"completed","model":"` + liveTestModel + `","output":[]}}`,
	}
	client, _ := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(events...)), nil
	}))
	var thinking []string
	var text []string
	msg, err := client.StreamTurn(context.Background(), liveSimpleTurn(), func(d string) { text = append(text, d) }, func(d string) { thinking = append(thinking, d) })
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	if len(thinking) != 2 || thinking[0] != "thinking " || thinking[1] != "hard" {
		t.Errorf("thinking deltas = %v", thinking)
	}
	if len(text) != 1 || text[0] != "answer" {
		t.Errorf("text deltas = %v", text)
	}
	if len(msg.Content) != 2 || msg.Content[0].Type != agent.BlockTypeThinking || msg.Content[0].Thinking != "thinking hard" || msg.Content[0].ThinkingSignature != "" || msg.Content[1].Text != "answer" {
		t.Fatalf("content = %+v", msg.Content)
	}
}

func TestLiveStreamFunctionCallWithoutItemDone(t *testing.T) {
	events := []string{
		`{"type":"response.created","response":{"id":"resp_fc","model":"` + liveTestModel + `"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_9","call_id":"call_9","name":"calculator","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"expression\":\"2+2\"}"}`,
		`{"type":"response.completed","response":{"id":"resp_fc","status":"completed","model":"` + liveTestModel + `","output":[]}}`,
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
	if msg.StopReason != "toolUse" || len(msg.Content) != 1 {
		t.Fatalf("msg = %+v", msg)
	}
	block := msg.Content[0]
	if block.Type != agent.BlockTypeToolCall || block.ID != "call_9|fc_9" || block.Name != "calculator" || string(block.Arguments) != `{"expression":"2+2"}` {
		t.Errorf("block = %+v", block)
	}
}

func TestLiveStreamErrorsAreSafeAndNotResubmitted(t *testing.T) {
	tool := liveCalculatorTool()
	cases := []struct {
		name   string
		status int
		body   string
		tools  []agent.Tool
		want   Kind
	}{
		{"http usage limit", http.StatusTooManyRequests, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"` + liveTestSecret + `"}}`, nil, KindPlanExhausted},
		{"http revoked", http.StatusUnauthorized, `{"error":{"code":"subscription_sharing_invalid_user","message":"` + liveTestSecret + `"}}`, nil, KindSessionUnavailable},
		{"http unsupported capability", http.StatusBadRequest, `{"error":{"code":"subscription_sharing_unsupported_capability","param":"tools","message":"no"}}`, nil, KindInvalidRequest},
		{"http unknown model", http.StatusBadRequest, `{"error":{"code":"model_not_found","message":"missing"}}`, nil, KindModelUnavailable},
		{"http server detail", http.StatusInternalServerError, `{"detail":"` + liveTestSecret + `"}`, nil, KindClientUnavailable},
		{"stream failed quota", http.StatusOK, liveSSE(`{"type":"response.failed","response":{"id":"r1","status":"failed","error":{"code":"subscription_sharing_usage_limit_exceeded","message":"` + liveTestSecret + `"}}}`), nil, KindPlanExhausted},
		{"stream failed revoked", http.StatusOK, liveSSE(`{"type":"response.failed","response":{"id":"r2","status":"failed","error":{"code":"subscription_sharing_invalid_user","message":"revoked"}}}`), nil, KindSessionUnavailable},
		{"stream error usage unavailable", http.StatusOK, liveSSE(`{"type":"error","code":"subscription_sharing_usage_unavailable","message":"later"}`), nil, KindPlanExhausted},
		{"stream incomplete event", http.StatusOK, liveSSE(`{"type":"response.incomplete","response":{"id":"r3","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`), nil, KindIncompleteResponse},
		{"completed incomplete status", http.StatusOK, liveSSE(`{"type":"response.completed","response":{"id":"r4","status":"incomplete","model":"` + liveTestModel + `","incomplete_details":{"reason":"max_output_tokens"}}}`), nil, KindIncompleteResponse},
		{"completed failed status quota", http.StatusOK, liveSSE(`{"type":"response.completed","response":{"id":"r5","status":"failed","model":"` + liveTestModel + `","error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`), nil, KindPlanExhausted},
		{"eof without completed", http.StatusOK, liveSSE(liveTextEvents("partial")[:3]...), nil, KindMalformedResponse},
		{"malformed sse json", http.StatusOK, "data: {not-json}\n\n", nil, KindMalformedResponse},
		{"completed no content", http.StatusOK, liveSSE(`{"type":"response.created","response":{"id":"r6"}}`, `{"type":"response.completed","response":{"id":"r6","status":"completed","model":"`+liveTestModel+`","output":[]}}`), nil, KindMalformedResponse},
		{"reasoning only", http.StatusOK, liveSSE(
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"only thinking"}]}}`,
			`{"type":"response.completed","response":{"id":"r7","status":"completed","model":"`+liveTestModel+`","output":[]}}`,
		), nil, KindMalformedResponse},
		{"unadvertised tool", http.StatusOK, liveSSE(liveToolCallEvents("unknown_tool", "", "call_x", "fc_x", `{}`)...), []agent.Tool{tool}, KindMalformedResponse},
		{"namespaced tool rejected", http.StatusOK, liveSSE(liveToolCallEvents("calculator", "other", "call_x", "fc_x", `{"expression":"1+1"}`)...), []agent.Tool{tool}, KindMalformedResponse},
		{"invalid tool arguments", http.StatusOK, liveSSE(liveToolCallEvents("calculator", "", "call_x", "fc_x", `not-json`)...), []agent.Tool{tool}, KindMalformedResponse},
		{"completed model mismatch", http.StatusOK, liveSSE(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"","annotations":[]}]}}`, `{"type":"response.output_text.delta","output_index":0,"delta":"hi"}`, `{"type":"response.completed","response":{"id":"r8","status":"completed","model":"gpt-other","output":[]}}`), nil, KindMalformedResponse},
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
			req := liveSimpleTurn()
			req.Tools = tc.tools
			msg, err := client.StreamTurn(context.Background(), req, nil, nil)
			if msg != nil {
				t.Errorf("msg = %+v, want nil", msg)
			}
			requireLiveKind(t, err, tc.want)
			if got := mock.count(http.MethodPost, "/v1/responses"); got != 1 {
				t.Errorf("POST count = %d, want exactly 1 with no resubmit", got)
			}
		})
	}
}

type liveBlockingBody struct {
	ctx    context.Context
	chunks [][]byte
	index  int
}

func (b *liveBlockingBody) Read(p []byte) (int, error) {
	if b.index < len(b.chunks) {
		n := copy(p, b.chunks[b.index])
		b.index++
		return n, nil
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *liveBlockingBody) Close() error { return nil }

func TestLiveStreamCancelDuringStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstChunk := liveSSE(liveTextEvents("partial")[:3]...)
	mock := &liveMockTransport{handler: liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       &liveBlockingBody{ctx: req.Context(), chunks: [][]byte{[]byte(firstChunk)}},
			Request:    req,
		}, nil
	})}
	client := NewLiveClient(func(context.Context) (string, error) { return liveTestToken, nil })
	client.httpClient = &http.Client{Transport: mock, CheckRedirect: liveCheckRedirect}

	msg, err := client.StreamTurn(ctx, liveSimpleTurn(), func(string) { cancel() }, nil)
	if msg != nil {
		t.Errorf("msg = %+v, want nil", msg)
	}
	requireLiveKind(t, err, KindCancelled)
}

func TestLiveStreamTurnCancelledBeforeRequest(t *testing.T) {
	client, mock := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(liveTextEvents("never")...)), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.StreamTurn(ctx, liveSimpleTurn(), nil, nil)
	requireLiveKind(t, err, KindCancelled)
	if len(mock.captured()) != 0 {
		t.Errorf("requests = %d, want 0", len(mock.captured()))
	}
}

func TestLiveAgentLoopOrderedToolCallFlow(t *testing.T) {
	tool := liveCalculatorTool()
	postCount := 0
	client, mock := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		postCount++
		if postCount == 1 {
			events := liveToolCallEvents("calculator", "", "call_loop", "fc_loop", `{"expression":"1+1"}`)
			return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(events...)), nil
		}
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(liveTextEvents("The answer is 2.")...)), nil
	}))

	history, err := agent.RunTurn(context.Background(), &agent.LoopDeps{
		Client: client,
		Tools:  []agent.Tool{tool},
	}, liveTestModel, "be helpful", nil, "what is 1+1")
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if tool.calls.Load() != 1 {
		t.Fatalf("tool calls = %d, want 1", tool.calls.Load())
	}
	args, _ := tool.args.Load().(json.RawMessage)
	if string(args) != `{"expression":"1+1"}` {
		t.Errorf("tool args = %s", args)
	}
	if len(history) != 4 {
		t.Fatalf("history len = %d, want user assistant toolresult assistant: %+v", len(history), history)
	}
	if history[0].User == nil || history[1].Assistant == nil || history[2].ToolResult == nil || history[3].Assistant == nil {
		t.Fatalf("history order wrong")
	}
	assistant := history[1].Assistant
	if len(assistant.Content) != 1 || assistant.Content[0].Type != agent.BlockTypeToolCall || assistant.Content[0].ID != "call_loop|fc_loop" || assistant.Content[0].Name != "calculator" {
		t.Fatalf("assistant tool call = %+v", assistant)
	}
	result := history[2].ToolResult
	if result.ToolCallID != "call_loop|fc_loop" || result.ToolName != "calculator" || len(result.Content) != 1 || result.Content[0].Text != "calc=2" {
		t.Fatalf("tool result = %+v", result)
	}
	finalText := history[3].Assistant.Content
	if len(finalText) != 1 || finalText[0].Text != "The answer is 2." {
		t.Fatalf("final = %+v", finalText)
	}
	if postCount != 2 {
		t.Fatalf("POST count handler = %d, want 2", postCount)
	}
	if got := mock.count(http.MethodGet, "/v1/models"); got != 2 {
		t.Errorf("GET count = %d, want a fresh catalog check per turn", got)
	}
	requests := mock.captured()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want GET POST GET POST", len(requests))
	}
	var secondInput []liveInputProbe
	var secondTop map[string]any
	if err := json.Unmarshal(requests[3].Body, &secondTop); err != nil {
		t.Fatalf("decode second POST: %v", err)
	}
	rawInput, _ := json.Marshal(secondTop["input"])
	if err := json.Unmarshal(rawInput, &secondInput); err != nil {
		t.Fatalf("decode second input: %v", err)
	}
	callIndex := -1
	outputIndex := -1
	for i, item := range secondInput {
		if item.Type == "function_call" {
			callIndex = i
			if item.CallID != "call_loop" || item.ID != "fc_loop" || item.Name != "calculator" || item.Arguments != `{"expression":"1+1"}` {
				t.Errorf("second function_call = %+v", item)
			}
		}
		if item.Type == "function_call_output" {
			outputIndex = i
			if item.CallID != "call_loop" || item.Output != "calc=2" {
				t.Errorf("second function_call_output = %+v", item)
			}
		}
	}
	if callIndex < 0 || outputIndex < 0 || callIndex > outputIndex {
		t.Fatalf("second input order call=%d output=%d items=%+v", callIndex, outputIndex, secondInput)
	}
	if _, exists := secondTop["previous_response_id"]; exists {
		t.Errorf("second POST must carry explicit history only")
	}
}

func TestLiveAdapterTurnToolCall(t *testing.T) {
	client, _ := liveTestClient(liveHandler(func(req *http.Request, _ []byte) (*http.Response, error) {
		return liveMockResponse(req, http.StatusOK, "text/event-stream", liveSSE(liveToolCallEvents("calculator", "", "call_ad", "fc_ad", `{"expression":"3+4"}`)...)), nil
	}))
	adapter, err := New(client, []CatalogEntry{{Model: liveTestModel}}, WithSessionProvider(validSessionProvider()), WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("New adapter: %v", err)
	}
	result, err := adapter.Turn(context.Background(), Request{
		Model:    liveTestModel,
		Messages: []*agent.Message{userMessage("compute")},
		Tools: []ToolDescriptor{{
			Type:        "function",
			Name:        "calculator",
			Description: "Calculates",
			Parameters:  json.RawMessage(`{"type":"object"}`),
		}},
	})
	if err != nil {
		t.Fatalf("adapter Turn: %v", err)
	}
	if len(result.ToolCalls) != 1 {
		t.Fatalf("result = %+v", result)
	}
	call := result.ToolCalls[0]
	if call.CallID != "call_ad" || call.ID != "call_ad|fc_ad" || call.Name != "calculator" || string(call.Arguments) != `{"expression":"3+4"}` {
		t.Errorf("call = %+v", call)
	}
	if result.ResponseID != "resp_tool_1" || result.RequestedModel != liveTestModel {
		t.Errorf("result identity = %+v", result)
	}
}

func TestLiveStreamUsesNoSecretsInErrorsFromTransport(t *testing.T) {
	client, mock := liveTestClient(func(req *http.Request, _ []byte) (*http.Response, error) {
		return nil, fmt.Errorf("dial failed authorization=Bearer %s prompt=%s %s", liveTestToken, "prompt-secret", liveTestSecret)
	})
	_, err := client.StreamTurn(context.Background(), liveSimpleTurn(), nil, nil)
	requireLiveKind(t, err, KindClientUnavailable)
	if strings.Contains(err.Error(), "prompt-secret") {
		t.Fatalf("err leaks prompt: %v", err)
	}
	if mock.count(http.MethodPost, "/v1/responses") != 0 {
		t.Errorf("POST must not happen when catalog transport fails")
	}
}
