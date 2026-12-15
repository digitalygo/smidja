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
	"time"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/providers/responses"
)

var fixedNow = time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

func activeSession() Session {
	return Session{Present: true, ExpiresAt: fixedNow.Add(time.Hour)}
}

func userMessage(text string) *agent.Message {
	return &agent.Message{User: &agent.UserMessage{Role: string(agent.RoleUser), Content: json.RawMessage(fmt.Sprintf("%q", text))}}
}

func baseRequest() Request {
	return Request{
		Model:    "gpt-5",
		Messages: []*agent.Message{userMessage("hello")},
	}
}

func validSessionProvider() SessionProvider {
	return func(context.Context) (Session, error) { return activeSession(), nil }
}

func sessionProviderFor(session Session) SessionProvider {
	return func(context.Context) (Session, error) { return session, nil }
}

func newAdapterWithProvider(t *testing.T, driver Driver, provider SessionProvider) *Adapter {
	t.Helper()
	a, err := New(driver, []CatalogEntry{{Model: "gpt-5"}}, WithNow(func() time.Time { return fixedNow }), WithSessionProvider(provider))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func newAdapter(t *testing.T, driver Driver) *Adapter {
	t.Helper()
	return newAdapterWithProvider(t, driver, validSessionProvider())
}

type fakeDriver struct {
	calls atomic.Int32
	msg   *agent.AssistantMessage
	err   error
	delta string
}

func (f *fakeDriver) StreamTurn(_ context.Context, _ *agent.TurnRequest, onText func(string), _ func(string)) (*agent.AssistantMessage, error) {
	f.calls.Add(1)
	if onText != nil && f.delta != "" {
		onText(f.delta)
	}
	return f.msg, f.err
}

func (f *fakeDriver) callCount() int {
	return int(f.calls.Load())
}

type classifiedError struct {
	kind Kind
}

func (e classifiedError) Error() string {
	return "classified upstream secret failure"
}

func (e classifiedError) PlanErrorKind() Kind {
	return e.kind
}

func textMessage(text string) *agent.AssistantMessage {
	return &agent.AssistantMessage{
		Role:       string(agent.RoleAssistant),
		Content:    []agent.ContentBlock{{Type: agent.BlockTypeText, Text: text}},
		StopReason: "stop",
		ResponseID: "resp_fake",
		Usage:      agent.Usage{Input: 3, Output: 2, TotalTokens: 5},
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(nil, []CatalogEntry{{Model: "gpt-5"}}, WithSessionProvider(validSessionProvider())); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("nil driver err = %v, want invalid request", err)
	}
	if _, err := New(&fakeDriver{}, nil, WithSessionProvider(validSessionProvider())); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty catalog err = %v, want invalid request", err)
	}
	if _, err := New(&fakeDriver{}, []CatalogEntry{{Model: ""}}, WithSessionProvider(validSessionProvider())); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty model err = %v, want invalid request", err)
	}
	if _, err := New(&fakeDriver{}, []CatalogEntry{{Model: "gpt-5"}, {Model: "gpt-5"}}, WithSessionProvider(validSessionProvider())); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("duplicate model err = %v, want invalid request", err)
	}
	if _, err := New(&fakeDriver{}, []CatalogEntry{{Model: "gpt-5"}}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("missing session provider err = %v, want invalid request", err)
	}
	if _, err := New(&fakeDriver{}, []CatalogEntry{{Model: "gpt-5"}}, WithSessionProvider(nil)); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("nil session provider err = %v, want invalid request", err)
	}
	a, err := New(&fakeDriver{}, []CatalogEntry{{Model: "gpt-5"}}, WithNow(nil), nil, WithSessionProvider(validSessionProvider()))
	if err != nil {
		t.Fatalf("New with nil option: %v", err)
	}
	if a == nil {
		t.Fatal("adapter is nil")
	}
}

func TestTurnTextAndUsageSeparateFromMoney(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("plan ready"), delta: "plan "}
	var deltas []string
	req := baseRequest()
	req.OnText = func(d string) { deltas = append(deltas, d) }
	result, err := newAdapter(t, driver).Turn(context.Background(), req)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if result.Text != "plan ready" {
		t.Errorf("text = %q, want plan ready", result.Text)
	}
	if result.Usage.Input != 3 || result.Usage.Output != 2 || result.Usage.TotalTokens != 5 {
		t.Errorf("usage = %+v, want 3/2/5", result.Usage)
	}
	if result.ResponseID != "resp_fake" || result.RequestedModel != "gpt-5" || result.ObservedModel != "" || result.StopReason != "stop" {
		t.Errorf("result = %+v", result)
	}
	if len(deltas) != 1 || deltas[0] != "plan " {
		t.Errorf("deltas = %v, want [plan ]", deltas)
	}
	if driver.callCount() != 1 {
		t.Errorf("calls = %d, want 1", driver.callCount())
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if strings.Contains(string(encoded), "cost") || strings.Contains(string(encoded), "money") {
		t.Errorf("result json leaks money fields: %s", encoded)
	}
	if !strings.Contains(string(encoded), `"requestedModel":"gpt-5"`) {
		t.Errorf("result json missing requested model: %s", encoded)
	}
	if strings.Contains(string(encoded), `"observedModel"`) {
		t.Errorf("result json reports unobserved model as observed: %s", encoded)
	}
}

func TestTurnSessionFailClosed(t *testing.T) {
	sessions := map[string]Session{
		"absent":   {},
		"expired":  {Present: true, ExpiresAt: fixedNow.Add(-time.Minute)},
		"revoked":  {Present: true, ExpiresAt: fixedNow.Add(time.Hour), Revoked: true},
		"noExpiry": {Present: true},
		"boundary": {Present: true, ExpiresAt: fixedNow},
	}
	for name, session := range sessions {
		t.Run(name, func(t *testing.T) {
			driver := &fakeDriver{msg: textMessage("x")}
			req := baseRequest()
			_, err := newAdapterWithProvider(t, driver, sessionProviderFor(session)).Turn(context.Background(), req)
			if !errors.Is(err, ErrSessionUnavailable) {
				t.Errorf("err = %v, want session unavailable", err)
			}
			var planErr *Error
			if !errors.As(err, &planErr) || planErr.Kind() != KindSessionUnavailable {
				t.Errorf("kind = %v, want session_unavailable", err)
			}
			if driver.callCount() != 0 {
				t.Errorf("calls = %d, want 0", driver.callCount())
			}
		})
	}
}

type ctxKey string

func TestSessionProviderFetchedEachCallAndTransparentContext(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("ok")}
	var calls atomic.Int32
	provider := func(ctx context.Context) (Session, error) {
		n := calls.Add(1)
		if ctx.Value(ctxKey("sentinel")) != "yes" {
			return Session{}, errors.New("missing context")
		}
		if n == 1 {
			return activeSession(), nil
		}
		return Session{Present: true, ExpiresAt: fixedNow.Add(-time.Minute)}, nil
	}
	adapter := newAdapterWithProvider(t, driver, provider)
	ctx := context.WithValue(context.Background(), ctxKey("sentinel"), "yes")
	if _, err := adapter.Turn(ctx, baseRequest()); err != nil {
		t.Fatalf("first Turn: %v", err)
	}
	_, err := adapter.Turn(ctx, baseRequest())
	if !errors.Is(err, ErrSessionUnavailable) {
		t.Errorf("second Turn err = %v, want session unavailable after refresh", err)
	}
	if calls.Load() != 2 {
		t.Errorf("provider calls = %d, want 2 one per Turn", calls.Load())
	}
	if driver.callCount() != 1 {
		t.Errorf("driver calls = %d, want 1", driver.callCount())
	}
}

func TestSessionProviderErrorClassification(t *testing.T) {
	t.Run("opaque", func(t *testing.T) {
		driver := &fakeDriver{msg: textMessage("x")}
		provider := func(context.Context) (Session, error) { return Session{}, errors.New("provider secret failure") }
		_, err := newAdapterWithProvider(t, driver, provider).Turn(context.Background(), baseRequest())
		if !errors.Is(err, ErrSessionUnavailable) {
			t.Errorf("err = %v, want session unavailable", err)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("err leaks provider text: %v", err)
		}
		if driver.callCount() != 0 {
			t.Errorf("driver calls = %d, want 0", driver.callCount())
		}
	})
	t.Run("typed", func(t *testing.T) {
		driver := &fakeDriver{msg: textMessage("x")}
		provider := func(context.Context) (Session, error) { return Session{}, classifiedError{kind: KindModelUnavailable} }
		_, err := newAdapterWithProvider(t, driver, provider).Turn(context.Background(), baseRequest())
		if !errors.Is(err, ErrModelUnavailable) {
			t.Errorf("err = %v, want model unavailable from typed provider error", err)
		}
	})
	t.Run("sentinel", func(t *testing.T) {
		driver := &fakeDriver{msg: textMessage("x")}
		provider := func(context.Context) (Session, error) { return Session{}, ErrModelUnavailable }
		_, err := newAdapterWithProvider(t, driver, provider).Turn(context.Background(), baseRequest())
		if !errors.Is(err, ErrModelUnavailable) {
			t.Errorf("err = %v, want model unavailable from sentinel provider error", err)
		}
	})
	t.Run("bareCancel", func(t *testing.T) {
		driver := &fakeDriver{msg: textMessage("x")}
		provider := func(context.Context) (Session, error) { return Session{}, context.Canceled }
		_, err := newAdapterWithProvider(t, driver, provider).Turn(context.Background(), baseRequest())
		if !errors.Is(err, ErrCancelled) {
			t.Errorf("err = %v, want cancelled", err)
		}
		if driver.callCount() != 0 {
			t.Errorf("driver calls = %d, want 0", driver.callCount())
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		driver := &fakeDriver{msg: textMessage("x")}
		provider := func(ctx context.Context) (Session, error) { return Session{}, ctx.Err() }
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := newAdapterWithProvider(t, driver, provider).Turn(ctx, baseRequest())
		if !errors.Is(err, ErrCancelled) {
			t.Errorf("err = %v, want cancelled", err)
		}
		if driver.callCount() != 0 {
			t.Errorf("driver calls = %d, want 0", driver.callCount())
		}
	})
}

func TestTurnModelUnavailable(t *testing.T) {
	for _, model := range []string{"", "gpt-5 ", "GPT-5", "other-model"} {
		driver := &fakeDriver{msg: textMessage("x")}
		req := baseRequest()
		req.Model = model
		_, err := newAdapter(t, driver).Turn(context.Background(), req)
		if !errors.Is(err, ErrModelUnavailable) {
			t.Errorf("model %q err = %v, want model unavailable", model, err)
		}
		if driver.callCount() != 0 {
			t.Errorf("model %q calls = %d, want 0", model, driver.callCount())
		}
	}
}

func TestTurnInvalidToolsNotDropped(t *testing.T) {
	tools := map[string][]ToolDescriptor{
		"computer":           {{Type: "computer", Name: "view"}},
		"webSearch":          {{Type: "web_search", Name: "search"}},
		"emptyType":          {{Type: "", Name: "read"}},
		"emptyName":          {{Type: "function", Name: ""}},
		"duplicate":          {{Type: "function", Name: "read"}, {Type: "function", Name: "read"}},
		"badParams":          {{Type: "function", Name: "read", Parameters: json.RawMessage("{not-json")}},
		"scalarStringParams": {{Type: "function", Name: "read", Parameters: json.RawMessage(`"path"`)}},
		"scalarNumberParams": {{Type: "function", Name: "read", Parameters: json.RawMessage(`42`)}},
		"scalarArrayParams":  {{Type: "function", Name: "read", Parameters: json.RawMessage(`[]`)}},
		"scalarNullParams":   {{Type: "function", Name: "read", Parameters: json.RawMessage(`null`)}},
		"functionOK2":        {{Type: "function", Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	for name, tt := range tools {
		t.Run(name, func(t *testing.T) {
			driver := &fakeDriver{msg: textMessage("x")}
			req := baseRequest()
			req.Tools = tt
			_, err := newAdapter(t, driver).Turn(context.Background(), req)
			if name == "functionOK2" {
				if err != nil {
					t.Fatalf("valid function tool err: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("err = %v, want invalid request", err)
			}
			if driver.callCount() != 0 {
				t.Errorf("calls = %d, want 0", driver.callCount())
			}
		})
	}
}

func TestTurnInvalidMessagesNotDropped(t *testing.T) {
	bad := map[string][]*agent.Message{
		"empty":                {},
		"nilMessage":           {nil},
		"bothVariants":         {{User: &agent.UserMessage{Content: json.RawMessage(`"hi"`)}, Assistant: textMessage("hi")}},
		"noVariant":            {{}},
		"emptyUser":            {{User: &agent.UserMessage{Content: nil}}},
		"imageBlock":           {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: "image", Text: "x"}}}}},
		"toolNoID":             {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, Name: "read"}}}}},
		"toolNoName":           {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1"}}}}},
		"toolBadArgs":          {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage("oops")}}}}},
		"resultNoCallID":       {{ToolResult: &agent.ToolResultMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "out"}}}}},
		"resultImage":          {{ToolResult: &agent.ToolResultMessage{ToolCallID: "call_1", Content: []agent.ContentBlock{{Type: "image", Text: "x"}}}}},
		"userMalformed":        {{User: &agent.UserMessage{Content: json.RawMessage("not-json")}}},
		"userNumber":           {{User: &agent.UserMessage{Content: json.RawMessage(`42`)}}},
		"userObject":           {{User: &agent.UserMessage{Content: json.RawMessage(`{"type":"text","text":"hi"}`)}}},
		"userNull":             {{User: &agent.UserMessage{Content: json.RawMessage(`null`)}}},
		"userEmptyArray":       {{User: &agent.UserMessage{Content: json.RawMessage(`[]`)}}},
		"userNonTextBlock":     {{User: &agent.UserMessage{Content: json.RawMessage(`[{"type":"image","url":"x"}]`)}}},
		"userMixedBlocks":      {{User: &agent.UserMessage{Content: json.RawMessage(`[{"type":"text","text":"hi"},{"type":"image","url":"x"}]`)}}},
		"userBlockMissingText": {{User: &agent.UserMessage{Content: json.RawMessage(`[{"type":"text"}]`)}}},
		"toolScalarArgs":       {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`"oops"`)}}}}},
		"toolArrayArgs":        {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`[]`)}}}}},
		"toolEmptyCallPart":    {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "|fc_1", Name: "read", Arguments: json.RawMessage(`{}`)}}}}},
		"toolEmptyItemPart":    {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1|", Name: "read", Arguments: json.RawMessage(`{}`)}}}}},
		"duplicateCallIDs": {
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1|fc_1", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1|fc_2", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
		},
		"unknownToolResult":    {{ToolResult: &agent.ToolResultMessage{ToolCallID: "call_9", ToolName: "read", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "out"}}}}},
		"unadvertisedToolCall": {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "unadvertised", Arguments: json.RawMessage(`{}`)}}}}},
		"duplicateToolResult": {
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1|fc_1", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
			{ToolResult: &agent.ToolResultMessage{ToolCallID: "call_1|fc_1", ToolName: "read", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "a"}}}},
			{ToolResult: &agent.ToolResultMessage{ToolCallID: "call_1|fc_1", ToolName: "read", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "b"}}}},
		},
		"mismatchedToolResultName": {
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1|fc_1", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
			{ToolResult: &agent.ToolResultMessage{ToolCallID: "call_1|fc_1", ToolName: "write", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "a"}}}},
		},
	}
	for name, messages := range bad {
		t.Run(name, func(t *testing.T) {
			driver := &fakeDriver{msg: textMessage("x")}
			req := baseRequest()
			req.Messages = messages
			_, err := newAdapter(t, driver).Turn(context.Background(), req)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("err = %v, want invalid request", err)
			}
			if driver.callCount() != 0 {
				t.Errorf("calls = %d, want 0", driver.callCount())
			}
		})
	}
}

func TestTurnInvalidMessagesWithAdvertisedTools(t *testing.T) {
	tools := []ToolDescriptor{{Type: "function", Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	bad := map[string][]*agent.Message{
		"duplicateCallIDs": {
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
		},
		"scalarArgs":    {{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`42`)}}}}},
		"unknownResult": {{ToolResult: &agent.ToolResultMessage{ToolCallID: "call_9", ToolName: "read", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "out"}}}}},
	}
	for name, messages := range bad {
		t.Run(name, func(t *testing.T) {
			driver := &fakeDriver{msg: textMessage("x")}
			req := baseRequest()
			req.Messages = messages
			req.Tools = tools
			_, err := newAdapter(t, driver).Turn(context.Background(), req)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("err = %v, want invalid request", err)
			}
			if driver.callCount() != 0 {
				t.Errorf("calls = %d, want 0", driver.callCount())
			}
		})
	}
}

func TestTurnRejectsCallerSuppliedThinkingSignature(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("x")}
	req := baseRequest()
	req.Messages = []*agent.Message{
		{Assistant: &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeThinking, Thinking: "internal", ThinkingSignature: "opaque-caller-sentinel"}}}},
	}
	_, err := newAdapter(t, driver).Turn(context.Background(), req)
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("err = %v, want invalid request", err)
	}
	if err != nil && strings.Contains(err.Error(), "opaque-caller-sentinel") {
		t.Errorf("err leaks caller signature: %v", err)
	}
	if driver.callCount() != 0 {
		t.Errorf("calls = %d, want 0", driver.callCount())
	}
}

func TestTurnToolResultEmptyToolNameInfersPriorCall(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("done")}
	req := baseRequest()
	req.Tools = []ToolDescriptor{{Type: "function", Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	req.Messages = []*agent.Message{
		{Assistant: &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1|fc_1", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
		{ToolResult: &agent.ToolResultMessage{Role: string(agent.RoleToolResult), ToolCallID: "call_1", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "output"}}}},
	}
	if _, err := newAdapter(t, driver).Turn(context.Background(), req); err != nil {
		t.Fatalf("Turn: %v", err)
	}
}

func TestTurnValidUserBlocksAndToolContinuity(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("done")}
	req := baseRequest()
	req.Tools = []ToolDescriptor{{Type: "function", Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	req.Messages = []*agent.Message{
		{User: &agent.UserMessage{Role: string(agent.RoleUser), Content: json.RawMessage(`[{"type":"text","text":"one"},{"type":"text","text":"two"}]`)}},
		{Assistant: &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1|fc_1", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)}}}},
		{ToolResult: &agent.ToolResultMessage{Role: string(agent.RoleToolResult), ToolCallID: "call_1|fc_1", ToolName: "read", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "output"}}}},
	}
	result, err := newAdapter(t, driver).Turn(context.Background(), req)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if result.Text != "done" {
		t.Errorf("text = %q, want done", result.Text)
	}
	if driver.callCount() != 1 {
		t.Errorf("calls = %d, want 1", driver.callCount())
	}
}

func TestTurnMalformedOutputs(t *testing.T) {
	cases := map[string]*agent.AssistantMessage{
		"nilMessage":        nil,
		"empty":             {StopReason: "stop"},
		"thinkingOnly":      {StopReason: "stop", Content: []agent.ContentBlock{{Type: agent.BlockTypeThinking, Thinking: "hmm"}}},
		"errorStop":         {StopReason: "error", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "x"}}},
		"unknownStop":       {StopReason: "mystery", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "x"}}},
		"unknownBlock":      {StopReason: "stop", Content: []agent.ContentBlock{{Type: "image", Text: "x"}}},
		"toolNoName":        {StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Arguments: json.RawMessage(`{}`)}}},
		"toolNoID":          {StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, Name: "read", Arguments: json.RawMessage(`{}`)}}},
		"toolBadArgs":       {StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage("oops")}}},
		"toolScalarArgs":    {StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`"oops"`)}}},
		"toolArrayArgs":     {StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read", Arguments: json.RawMessage(`[]`)}}},
		"toolEmptyCallPart": {StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "|fc_1", Name: "read", Arguments: json.RawMessage(`{}`)}}},
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			driver := &fakeDriver{msg: msg}
			_, err := newAdapter(t, driver).Turn(context.Background(), baseRequest())
			if !errors.Is(err, ErrMalformedResponse) {
				t.Errorf("err = %v, want malformed response", err)
			}
			if driver.callCount() != 1 {
				t.Errorf("calls = %d, want 1", driver.callCount())
			}
		})
	}
}

func TestTurnLengthMapsToIncompleteResponse(t *testing.T) {
	for _, stop := range []string{"length", "incomplete"} {
		driver := &fakeDriver{msg: &agent.AssistantMessage{StopReason: stop, Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "partial"}}}}
		_, err := newAdapter(t, driver).Turn(context.Background(), baseRequest())
		if !errors.Is(err, ErrIncompleteResponse) {
			t.Errorf("stop %q err = %v, want incomplete response", stop, err)
		}
		if errors.Is(err, ErrPlanExhausted) {
			t.Errorf("stop %q err conflates truncation with plan exhaustion: %v", stop, err)
		}
		var planErr *Error
		if !errors.As(err, &planErr) || planErr.Kind() != KindIncompleteResponse {
			t.Errorf("stop %q kind = %v, want incomplete_response", stop, err)
		}
		if driver.callCount() != 1 {
			t.Errorf("stop %q calls = %d, want 1 no retry", stop, driver.callCount())
		}
	}
}

func TestTurnReturnedToolCallsPrefiltered(t *testing.T) {
	tools := []ToolDescriptor{{Type: "function", Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	t.Run("unadvertised", func(t *testing.T) {
		msg := &agent.AssistantMessage{StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "unadvertised", Arguments: json.RawMessage(`{}`)}}}
		driver := &fakeDriver{msg: msg}
		req := baseRequest()
		req.Tools = tools
		_, err := newAdapter(t, driver).Turn(context.Background(), req)
		if !errors.Is(err, ErrMalformedResponse) {
			t.Errorf("err = %v, want malformed response", err)
		}
	})
	t.Run("duplicate", func(t *testing.T) {
		msg := &agent.AssistantMessage{StopReason: "toolUse", Content: []agent.ContentBlock{
			{Type: agent.BlockTypeToolCall, ID: "call_1|fc_1", Name: "read", Arguments: json.RawMessage(`{}`)},
			{Type: agent.BlockTypeToolCall, ID: "call_1|fc_2", Name: "read", Arguments: json.RawMessage(`{}`)},
		}}
		driver := &fakeDriver{msg: msg}
		req := baseRequest()
		req.Tools = tools
		_, err := newAdapter(t, driver).Turn(context.Background(), req)
		if !errors.Is(err, ErrMalformedResponse) {
			t.Errorf("err = %v, want malformed response", err)
		}
	})
}

func TestTurnToolCallDescriptorAndThinkingIgnored(t *testing.T) {
	msg := &agent.AssistantMessage{
		Role:       string(agent.RoleAssistant),
		StopReason: "toolUse",
		Content: []agent.ContentBlock{
			{Type: agent.BlockTypeThinking, Thinking: "internal"},
			{Type: agent.BlockTypeText, Text: "checking "},
			{Type: agent.BlockTypeToolCall, ID: "call_9|fc_9", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		},
	}
	driver := &fakeDriver{msg: msg}
	req := baseRequest()
	req.Tools = []ToolDescriptor{{Type: "function", Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	result, err := newAdapter(t, driver).Turn(context.Background(), req)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if result.Text != "checking " {
		t.Errorf("text = %q, want checking", result.Text)
	}
	if len(result.ToolCalls) != 1 {
		t.Fatalf("toolCalls = %+v, want one", result.ToolCalls)
	}
	call := result.ToolCalls[0]
	if call.ID != "call_9|fc_9" || call.CallID != "call_9" || call.Name != "read" || string(call.Arguments) != `{"path":"a.go"}` {
		t.Errorf("call = %+v", call)
	}
}

func TestTurnTypedClassifierAndSafeErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"exhausted", classifiedError{kind: KindPlanExhausted}, ErrPlanExhausted},
		{"incomplete", classifiedError{kind: KindIncompleteResponse}, ErrIncompleteResponse},
		{"clientUnavailable", classifiedError{kind: KindClientUnavailable}, ErrClientUnavailable},
		{"malformed", classifiedError{kind: KindMalformedResponse}, ErrMalformedResponse},
		{"sessionRevoked", classifiedError{kind: KindSessionUnavailable}, ErrSessionUnavailable},
		{"modelUnavailable", classifiedError{kind: KindModelUnavailable}, ErrModelUnavailable},
		{"unknownKind", classifiedError{kind: Kind("mystery")}, ErrClientUnavailable},
		{"sentinel", ErrPlanExhausted, ErrPlanExhausted},
		{"contextCanceled", context.Canceled, ErrCancelled},
		{"contextDeadline", context.DeadlineExceeded, ErrCancelled},
		{"opaque", errors.New("upstream secret opaque failure"), ErrClientUnavailable},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			driver := &fakeDriver{err: tt.err}
			_, err := newAdapter(t, driver).Turn(context.Background(), baseRequest())
			if !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("err leaks upstream text: %v", err)
			}
			if driver.callCount() != 1 {
				t.Errorf("calls = %d, want 1 no retry", driver.callCount())
			}
		})
	}
}

type cancelDriver struct {
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (c *cancelDriver) StreamTurn(ctx context.Context, _ *agent.TurnRequest, _ func(string), _ func(string)) (*agent.AssistantMessage, error) {
	c.calls.Add(1)
	c.cancel()
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTurnCancelled(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("x")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newAdapter(t, driver).Turn(ctx, baseRequest())
	if !errors.Is(err, ErrCancelled) || !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled err = %v, want cancelled", err)
	}
	if driver.callCount() != 0 {
		t.Errorf("pre-cancelled calls = %d, want 0", driver.callCount())
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	blocking := &cancelDriver{cancel: cancel2}
	_, err = newAdapter(t, blocking).Turn(ctx2, baseRequest())
	if !errors.Is(err, ErrCancelled) || !errors.Is(err, context.Canceled) {
		t.Errorf("mid-call err = %v, want cancelled", err)
	}
	if blocking.calls.Load() != 1 {
		t.Errorf("mid-call calls = %d, want 1", blocking.calls.Load())
	}

	_, err = newAdapter(t, driver).Turn(nil, baseRequest())
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("nil ctx err = %v, want invalid request", err)
	}
	var nilAdapter *Adapter
	_, err = nilAdapter.Turn(context.Background(), baseRequest())
	if !errors.Is(err, ErrClientUnavailable) {
		t.Errorf("nil adapter err = %v, want client unavailable", err)
	}
}

type cancelAfterDriver struct {
	cancel context.CancelFunc
	msg    *agent.AssistantMessage
}

func (c *cancelAfterDriver) StreamTurn(context.Context, *agent.TurnRequest, func(string), func(string)) (*agent.AssistantMessage, error) {
	c.cancel()
	return c.msg, nil
}

func TestTurnCancelledAfterDriverReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	driver := &cancelAfterDriver{cancel: cancel, msg: textMessage("late")}
	_, err := newAdapter(t, driver).Turn(ctx, baseRequest())
	if !errors.Is(err, ErrCancelled) {
		t.Errorf("err = %v, want cancelled", err)
	}
}

func TestTurnToolCallEmptyArgumentsDefault(t *testing.T) {
	msg := &agent.AssistantMessage{StopReason: "toolUse", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_1", Name: "read"}}}
	driver := &fakeDriver{msg: msg}
	req := baseRequest()
	req.Tools = []ToolDescriptor{{Type: "function", Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	result, err := newAdapter(t, driver).Turn(context.Background(), req)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if len(result.ToolCalls) != 1 || string(result.ToolCalls[0].Arguments) != "{}" || result.ToolCalls[0].CallID != "call_1" {
		t.Errorf("toolCalls = %+v, want default empty object arguments", result.ToolCalls)
	}
}

func TestDescriptorToolNeverExecutes(t *testing.T) {
	tool := descriptorTool{descriptor: ToolDescriptor{Type: "function", Name: "read", Description: "Reads", Parameters: json.RawMessage(`{"type":"object"}`)}}
	if tool.Name() != "read" || tool.Description() != "Reads" || string(tool.Schema()) != `{"type":"object"}` {
		t.Errorf("tool = %s %s %s", tool.Name(), tool.Description(), tool.Schema())
	}
	defaultTool := descriptorTool{descriptor: ToolDescriptor{Name: "read"}}
	if string(defaultTool.Schema()) != `{"type":"object"}` {
		t.Errorf("default schema = %s", defaultTool.Schema())
	}
	result := tool.Exec(context.Background(), json.RawMessage(`{}`))
	if !result.IsError {
		t.Errorf("exec result = %+v, want error result", result)
	}
}

func TestTurnConcurrent(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("ok")}
	adapter := newAdapter(t, driver)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := adapter.Turn(context.Background(), baseRequest())
			if err != nil || result.Text != "ok" {
				t.Errorf("Turn = %+v, %v", result, err)
			}
		}()
	}
	wg.Wait()
	if driver.callCount() != 20 {
		t.Errorf("calls = %d, want 20", driver.callCount())
	}
}

type hermeticTransport struct {
	respond  func(body []byte) *http.Response
	requests int
	bodies   [][]byte
	header   http.Header
}

func (h *hermeticTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Host != "api.openai.com" || req.URL.Path != "/v1/responses" {
		return nil, errors.New("hermetic transport rejected non-public responses request")
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	h.requests++
	h.bodies = append(h.bodies, body)
	h.header = req.Header.Clone()
	resp := h.respond(body)
	resp.Request = req
	return resp, nil
}

func sseResponse(events ...string) *http.Response {
	var b strings.Builder
	for _, event := range events {
		b.WriteString("data: ")
		b.WriteString(event)
		b.WriteString("\n\n")
	}
	body := b.String()
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func upstreamErrorResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        http.StatusText(status),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func hermeticDriver(transport http.RoundTripper) Driver {
	return responses.New(responses.Config{
		BaseURL:    "https://api.openai.com/v1/responses",
		ProviderID: "openai",
		API:        "openai-responses",
		Auth: func(context.Context) (string, error) {
			return "synthetic-test-token", nil
		},
	}, &http.Client{Transport: transport})
}

func TestHermeticTransportRejectsOtherHosts(t *testing.T) {
	transport := &hermeticTransport{respond: func([]byte) *http.Response { return sseResponse() }}
	req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if _, err := transport.RoundTrip(req); err == nil {
		t.Error("other host was not rejected")
	}
	req2, err := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/other", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if _, err := transport.RoundTrip(req2); err == nil {
		t.Error("other path was not rejected")
	}
	if transport.requests != 0 {
		t.Errorf("requests = %d, want 0", transport.requests)
	}
}

func TestTurnPublicResponsesStream(t *testing.T) {
	events := []string{
		`{"type":"response.created","response":{"id":"resp_1"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"","annotations":[]}],"status":"completed"}}`,
		`{"type":"response.output_text.delta","output_index":0,"delta":"Hello"}`,
		`{"type":"response.output_text.delta","output_index":0,"delta":" world"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"Hello world","annotations":[]}],"status":"completed"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":20,"output_tokens":7,"total_tokens":27,"input_tokens_details":{"cached_tokens":4,"cache_write_tokens":2},"output_tokens_details":{"reasoning_tokens":3}},"output":[]}}`,
	}
	transport := &hermeticTransport{respond: func([]byte) *http.Response { return sseResponse(events...) }}
	var deltas []string
	req := baseRequest()
	req.OnText = func(d string) { deltas = append(deltas, d) }
	result, err := newAdapter(t, hermeticDriver(transport)).Turn(context.Background(), req)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if result.Text != "Hello world" || result.ResponseID != "resp_1" {
		t.Errorf("result = %+v", result)
	}
	if result.Usage.Input != 14 || result.Usage.Output != 7 || result.Usage.TotalTokens != 27 || result.Usage.CacheRead != 4 || result.Usage.Reasoning != 3 {
		t.Errorf("usage = %+v, want driver-converted 14/7/27 cache4 reasoning3", result.Usage)
	}
	if strings.Join(deltas, "") != "Hello world" {
		t.Errorf("deltas = %v", deltas)
	}
	if transport.requests != 1 {
		t.Fatalf("requests = %d, want 1", transport.requests)
	}
	if got := transport.header.Get("Authorization"); got != "Bearer synthetic-test-token" {
		t.Errorf("authorization = %q, want synthetic test token", got)
	}
	body := string(transport.bodies[0])
	if !strings.Contains(body, `"model":"gpt-5"`) || !strings.Contains(body, `"stream":true`) {
		t.Errorf("upstream body = %s", body)
	}
}

func TestTurnPublicResponsesFunctionCallAndFollowUp(t *testing.T) {
	callEvents := []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_abc","call_id":"call_1","name":"read","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"path\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"\"main.go\"}"}`,
		`{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{\"path\":\"main.go\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_abc","call_id":"call_1","name":"read","arguments":"{\"path\":\"main.go\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_2","status":"completed","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12},"output":[]}}`,
	}
	doneEvents := []string{
		`{"type":"response.created","response":{"id":"resp_3"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_2","role":"assistant","content":[{"type":"output_text","text":"","annotations":[]}],"status":"completed"}}`,
		`{"type":"response.output_text.delta","output_index":0,"delta":"done after tool"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_2","role":"assistant","content":[{"type":"output_text","text":"done after tool","annotations":[]}],"status":"completed"}}`,
		`{"type":"response.completed","response":{"id":"resp_3","status":"completed","usage":{"input_tokens":15,"output_tokens":3,"total_tokens":18},"output":[]}}`,
	}
	responses := [][]string{callEvents, doneEvents}
	callIndex := 0
	transport := &hermeticTransport{respond: func([]byte) *http.Response {
		events := responses[callIndex]
		callIndex++
		return sseResponse(events...)
	}}
	adapter := newAdapter(t, hermeticDriver(transport))
	req := baseRequest()
	req.Tools = []ToolDescriptor{{Type: "function", Name: "read", Description: "Reads a file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}
	first, err := adapter.Turn(context.Background(), req)
	if err != nil {
		t.Fatalf("first Turn: %v", err)
	}
	if len(first.ToolCalls) != 1 {
		t.Fatalf("toolCalls = %+v, want one descriptor returned without execution", first.ToolCalls)
	}
	call := first.ToolCalls[0]
	if call.ID != "call_1|fc_abc" || call.CallID != "call_1" || call.Name != "read" || string(call.Arguments) != `{"path":"main.go"}` {
		t.Errorf("call = %+v", call)
	}
	if !strings.Contains(string(transport.bodies[0]), `"type":"function"`) {
		t.Errorf("first body missing function tool: %s", transport.bodies[0])
	}

	followUp := baseRequest()
	followUp.Messages = []*agent.Message{
		userMessage("read main.go"),
		{Assistant: &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: []agent.ContentBlock{
			{Type: agent.BlockTypeToolCall, ID: call.ID, Name: call.Name, Arguments: call.Arguments},
		}}},
		{ToolResult: &agent.ToolResultMessage{Role: string(agent.RoleToolResult), ToolCallID: call.ID, ToolName: call.Name, Content: []agent.ContentBlock{
			{Type: agent.BlockTypeText, Text: "fake tool output for main.go"},
		}}},
	}
	followUp.Tools = req.Tools
	second, err := adapter.Turn(context.Background(), followUp)
	if err != nil {
		t.Fatalf("follow-up Turn: %v", err)
	}
	if second.Text != "done after tool" {
		t.Errorf("second text = %q", second.Text)
	}
	if transport.requests != 2 {
		t.Fatalf("requests = %d, want 2 one per Turn", transport.requests)
	}
	secondBody := string(transport.bodies[1])
	if !strings.Contains(secondBody, `"type":"function_call_output"`) || !strings.Contains(secondBody, `"call_id":"call_1"`) || !strings.Contains(secondBody, "fake tool output for main.go") {
		t.Errorf("second body = %s, want same call id and fake tool output", secondBody)
	}
}

func TestTurnPublicResponsesIncompleteTruncation(t *testing.T) {
	events := []string{
		`{"type":"response.created","response":{"id":"resp_x"}}`,
		`{"type":"response.incomplete","response":{"id":"resp_x","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}}`,
	}
	transport := &hermeticTransport{respond: func([]byte) *http.Response { return sseResponse(events...) }}
	_, err := newAdapter(t, hermeticDriver(transport)).Turn(context.Background(), baseRequest())
	if !errors.Is(err, ErrIncompleteResponse) {
		t.Errorf("err = %v, want incomplete response", err)
	}
	if errors.Is(err, ErrPlanExhausted) {
		t.Errorf("err = %v, truncation must not be plan exhaustion", err)
	}
	if transport.requests != 1 {
		t.Errorf("requests = %d, want 1 no retry", transport.requests)
	}
}

func TestTurnPublicResponsesUnavailableAndRevokedSafe(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"unavailable", http.StatusServiceUnavailable, `{"error":{"message":"upstream-secret-body-503","code":"unavailable"}}`},
		{"revoked", http.StatusUnauthorized, `{"error":{"message":"upstream-secret-body-401","code":"revoked"}}`},
		{"exhaustedStatus", http.StatusTooManyRequests, `{"error":{"message":"upstream-secret-body-429","code":"exhausted"}}`},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			transport := &hermeticTransport{respond: func([]byte) *http.Response { return upstreamErrorResponse(tt.status, tt.body) }}
			_, err := newAdapter(t, hermeticDriver(transport)).Turn(context.Background(), baseRequest())
			if err == nil {
				t.Fatal("err = nil, want typed error")
			}
			if !errors.Is(err, ErrClientUnavailable) {
				t.Errorf("err = %v, want client unavailable", err)
			}
			if strings.Contains(err.Error(), "upstream-secret") {
				t.Errorf("err leaks raw upstream body: %v", err)
			}
			if transport.requests != 1 {
				t.Errorf("requests = %d, want 1 no retry or fallback", transport.requests)
			}
		})
	}
}

func TestTurnPublicResponsesMalformedAndIncompleteSafe(t *testing.T) {
	cases := map[string][]string{
		"malformedJSON":    {`not-json-upstream-secret-body`},
		"incompleteStream": {`{"type":"response.created","response":{"id":"resp_1"}}`},
		"failedResponse": {
			`{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"boom","message":"upstream-secret-body-failed"}}}`,
		},
	}
	for name, events := range cases {
		t.Run(name, func(t *testing.T) {
			transport := &hermeticTransport{respond: func([]byte) *http.Response { return sseResponse(events...) }}
			_, err := newAdapter(t, hermeticDriver(transport)).Turn(context.Background(), baseRequest())
			if err == nil {
				t.Fatal("err = nil, want typed error")
			}
			if !errors.Is(err, ErrClientUnavailable) {
				t.Errorf("err = %v, want client unavailable", err)
			}
			if strings.Contains(err.Error(), "upstream-secret") {
				t.Errorf("err leaks raw upstream body: %v", err)
			}
			if transport.requests != 1 {
				t.Errorf("requests = %d, want 1", transport.requests)
			}
		})
	}
}

func TestAuthenticatedDriverAdapterDelegatesAuthorizationWithoutFallback(t *testing.T) {
	driver := &fakeDriver{err: classifiedError{kind: KindSessionUnavailable}}
	adapter, err := NewAuthenticatedDriver(driver, []CatalogEntry{{Model: "tested-model"}})
	if err != nil {
		t.Fatal(err)
	}
	input := Request{Model: "tested-model", Messages: []*agent.Message{userMessage("hello")}}
	if _, err := adapter.Turn(context.Background(), input); err == nil || driver.callCount() != 1 {
		t.Fatalf("expected driver authorization failure: %v", err)
	}
	driver.err = nil
	driver.msg = textMessage("response")
	if result, err := adapter.Turn(context.Background(), input); err != nil || result.Text != "response" {
		t.Fatalf("authenticated model result: %+v %v", result, err)
	}
	if _, err := (&Adapter{driver: driver}).Turn(context.Background(), input); err == nil {
		t.Fatal("unconfigured legacy adapter bypassed authentication")
	}
}

func TestAuthenticatedDriverAdapterKeepsRetiredToolsInHistoryOnly(t *testing.T) {
	driver := &fakeDriver{msg: textMessage("complete")}
	adapter, err := NewAuthenticatedDriver(driver, []CatalogEntry{{Model: "tested-model"}})
	if err != nil {
		t.Fatal(err)
	}
	priorCall := &agent.AssistantMessage{Role: "assistant", Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "call_previous", Name: "retired_write", Arguments: json.RawMessage(`{}`)}}}
	priorResult := &agent.ToolResultMessage{Role: "toolResult", ToolCallID: "call_previous", ToolName: "retired_write", Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "already completed"}}}
	input := Request{Model: "tested-model", Messages: []*agent.Message{userMessage("previous"), {Assistant: priorCall}, {ToolResult: priorResult}, userMessage("next")}}
	if result, err := adapter.Turn(context.Background(), input); err != nil || result.Text != "complete" {
		t.Fatalf("history should not require active tool permission: %+v %v", result, err)
	}
	driver.msg = priorCall
	if _, err := adapter.Turn(context.Background(), input); err == nil {
		t.Fatal("the model was allowed a new call to the retired tool")
	}
	priorResult.ToolCallID = "orphaned"
	if _, err := adapter.Turn(context.Background(), input); err == nil {
		t.Fatal("the adapter accepted a mismatched historic tool result")
	}
}
