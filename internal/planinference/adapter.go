package planinference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
)

type Driver interface {
	StreamTurn(ctx context.Context, req *agent.TurnRequest, onText func(string), onThinking func(string)) (*agent.AssistantMessage, error)
}

type CatalogEntry struct {
	Model       string
	DisplayName string
}

type Session struct {
	Present   bool
	ExpiresAt time.Time
	Revoked   bool
}

type SessionProvider func(ctx context.Context) (Session, error)

type ToolDescriptor struct {
	Type        string
	Name        string
	Description string
	Parameters  json.RawMessage
}

type ToolCall struct {
	ID        string
	CallID    string
	Name      string
	Arguments json.RawMessage
}

type Usage struct {
	Input       int64 `json:"input"`
	Output      int64 `json:"output"`
	CacheRead   int64 `json:"cacheRead"`
	CacheWrite  int64 `json:"cacheWrite"`
	Reasoning   int64 `json:"reasoning"`
	TotalTokens int64 `json:"totalTokens"`
}

type Request struct {
	Model    string
	System   string
	Messages []*agent.Message
	Tools    []ToolDescriptor
	OnText   func(string)
}

type Result struct {
	Text           string     `json:"text"`
	ToolCalls      []ToolCall `json:"toolCalls"`
	Usage          Usage      `json:"usage"`
	ResponseID     string     `json:"responseId"`
	RequestedModel string     `json:"requestedModel"`
	ObservedModel  string     `json:"observedModel,omitempty"`
	StopReason     string     `json:"stopReason"`
}

type Adapter struct {
	driver              Driver
	models              map[string]struct{}
	now                 func() time.Time
	sessionProvider     SessionProvider
	authenticatedDriver bool
}

type Option func(*Adapter)

func WithNow(now func() time.Time) Option {
	return func(a *Adapter) {
		if now != nil {
			a.now = now
		}
	}
}

func WithSessionProvider(provider SessionProvider) Option {
	return func(a *Adapter) {
		a.sessionProvider = provider
	}
}

func New(driver Driver, catalog []CatalogEntry, opts ...Option) (*Adapter, error) {
	if driver == nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	if len(catalog) == 0 {
		return nil, &Error{kind: KindInvalidRequest}
	}
	models := make(map[string]struct{}, len(catalog))
	for _, entry := range catalog {
		if entry.Model == "" {
			return nil, &Error{kind: KindInvalidRequest}
		}
		if _, exists := models[entry.Model]; exists {
			return nil, &Error{kind: KindInvalidRequest}
		}
		models[entry.Model] = struct{}{}
	}
	a := &Adapter{driver: driver, models: models, now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	if a.sessionProvider == nil && !a.authenticatedDriver {
		return nil, &Error{kind: KindInvalidRequest}
	}
	return a, nil
}

func NewAuthenticatedDriver(driver Driver, catalog []CatalogEntry) (*Adapter, error) {
	return New(driver, catalog, func(a *Adapter) { a.authenticatedDriver = true })
}

type relayHistoryContextKey struct{}

func historyToolPolicy(ctx context.Context, advertised map[string]struct{}) map[string]struct{} {
	if ctx.Value(relayHistoryContextKey{}) == true {
		return nil
	}
	return advertised
}

func (a *Adapter) Turn(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		return Result{}, &Error{kind: KindInvalidRequest}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, &Error{kind: KindCancelled}
	}
	if a == nil || a.driver == nil {
		return Result{}, &Error{kind: KindClientUnavailable}
	}
	if !a.authenticatedDriver {
		if a.sessionProvider == nil {
			return Result{}, &Error{kind: KindSessionUnavailable}
		}
		session, err := a.sessionProvider(ctx)
		if err != nil {
			return Result{}, classifySessionError(ctx, err)
		}
		if err := ctx.Err(); err != nil {
			return Result{}, &Error{kind: KindCancelled}
		}
		if !validSession(session, a.now()) {
			return Result{}, &Error{kind: KindSessionUnavailable}
		}
	}
	if _, ok := a.models[req.Model]; !ok {
		return Result{}, &Error{kind: KindModelUnavailable}
	}
	advertised, err := validateTools(req.Tools)
	if err != nil {
		return Result{}, err
	}
	if a.authenticatedDriver {
		ctx = context.WithValue(ctx, relayHistoryContextKey{}, true)
	}
	if err := validateMessages(req.Messages, historyToolPolicy(ctx, advertised)); err != nil {
		return Result{}, err
	}
	turnReq := &agent.TurnRequest{
		Model:    req.Model,
		System:   req.System,
		Messages: req.Messages,
		Tools:    descriptorTools(req.Tools),
	}
	msg, err := a.driver.StreamTurn(ctx, turnReq, req.OnText, nil)
	if err != nil {
		return Result{}, classifyError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, &Error{kind: KindCancelled}
	}
	if msg == nil {
		return Result{}, &Error{kind: KindMalformedResponse}
	}
	return buildResult(msg, req.Model, advertised)
}

func classifySessionError(ctx context.Context, err error) *Error {
	if ctx != nil && ctx.Err() != nil {
		return &Error{kind: KindCancelled}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &Error{kind: KindCancelled}
	}
	var target *Error
	if errors.As(err, &target) && knownKind(target.Kind()) {
		return &Error{kind: target.Kind()}
	}
	var classifier ErrorClassifier
	if errors.As(err, &classifier) {
		if kind := classifier.PlanErrorKind(); knownKind(kind) {
			return &Error{kind: kind}
		}
	}
	return &Error{kind: KindSessionUnavailable}
}

func validSession(session Session, now time.Time) bool {
	return session.Present && !session.Revoked && !session.ExpiresAt.IsZero() && now.Before(session.ExpiresAt)
}

func validateMessages(messages []*agent.Message, advertised map[string]struct{}) error {
	if len(messages) == 0 {
		return &Error{kind: KindInvalidRequest}
	}
	toolCalls := make(map[string]string)
	toolResults := make(map[string]struct{})
	for _, message := range messages {
		if message == nil {
			return &Error{kind: KindInvalidRequest}
		}
		variants := 0
		if message.User != nil {
			variants++
			if err := validateUserContent(message.User.Content); err != nil {
				return err
			}
		}
		if message.Assistant != nil {
			variants++
			if err := validateAssistant(message.Assistant, advertised, toolCalls); err != nil {
				return err
			}
		}
		if message.ToolResult != nil {
			variants++
			if err := validateToolResult(message.ToolResult, advertised, toolCalls, toolResults); err != nil {
				return err
			}
		}
		if variants != 1 {
			return &Error{kind: KindInvalidRequest}
		}
	}
	return nil
}

func validateUserContent(content json.RawMessage) error {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		return &Error{kind: KindInvalidRequest}
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return &Error{kind: KindInvalidRequest}
		}
		return nil
	case '[':
		var blocks []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return &Error{kind: KindInvalidRequest}
		}
		if len(blocks) == 0 {
			return &Error{kind: KindInvalidRequest}
		}
		for _, block := range blocks {
			if block.Type != agent.BlockTypeText || block.Text == nil {
				return &Error{kind: KindInvalidRequest}
			}
		}
		return nil
	default:
		return &Error{kind: KindInvalidRequest}
	}
}

func validateAssistant(message *agent.AssistantMessage, advertised map[string]struct{}, toolCalls map[string]string) error {
	for _, block := range message.Content {
		switch block.Type {
		case agent.BlockTypeText:
		case agent.BlockTypeThinking:
			if block.ThinkingSignature != "" {
				return &Error{kind: KindInvalidRequest}
			}
		case agent.BlockTypeToolCall:
			if block.Name == "" {
				return &Error{kind: KindInvalidRequest}
			}
			callID, ok := normalizeCallID(block.ID)
			if !ok {
				return &Error{kind: KindInvalidRequest}
			}
			if _, exists := toolCalls[callID]; exists {
				return &Error{kind: KindInvalidRequest}
			}
			if _, ok := advertised[block.Name]; advertised != nil && !ok {
				return &Error{kind: KindInvalidRequest}
			}
			if len(block.Arguments) > 0 && !isJSONObject(block.Arguments) {
				return &Error{kind: KindInvalidRequest}
			}
			toolCalls[callID] = block.Name
		default:
			return &Error{kind: KindInvalidRequest}
		}
	}
	return nil
}

func validateToolResult(message *agent.ToolResultMessage, advertised map[string]struct{}, toolCalls map[string]string, toolResults map[string]struct{}) error {
	callID, ok := normalizeCallID(message.ToolCallID)
	if !ok {
		return &Error{kind: KindInvalidRequest}
	}
	callName, exists := toolCalls[callID]
	if !exists {
		return &Error{kind: KindInvalidRequest}
	}
	if _, exists := toolResults[callID]; exists {
		return &Error{kind: KindInvalidRequest}
	}
	if message.ToolName != "" {
		if message.ToolName != callName {
			return &Error{kind: KindInvalidRequest}
		}
		if _, ok := advertised[message.ToolName]; advertised != nil && !ok {
			return &Error{kind: KindInvalidRequest}
		}
	}
	for _, block := range message.Content {
		if block.Type != agent.BlockTypeText {
			return &Error{kind: KindInvalidRequest}
		}
	}
	toolResults[callID] = struct{}{}
	return nil
}

func normalizeCallID(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	callID, itemID, found := strings.Cut(id, "|")
	if found {
		if callID == "" || itemID == "" {
			return "", false
		}
		return callID, true
	}
	return id, true
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	if !json.Valid(trimmed) {
		return false
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
		return false
	}
	return true
}

func validateTools(tools []ToolDescriptor) (map[string]struct{}, error) {
	seen := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if tool.Type != "function" || tool.Name == "" {
			return nil, &Error{kind: KindInvalidRequest}
		}
		if _, exists := seen[tool.Name]; exists {
			return nil, &Error{kind: KindInvalidRequest}
		}
		seen[tool.Name] = struct{}{}
		if len(tool.Parameters) > 0 && !isJSONObject(tool.Parameters) {
			return nil, &Error{kind: KindInvalidRequest}
		}
	}
	return seen, nil
}

func descriptorTools(tools []ToolDescriptor) []agent.Tool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]agent.Tool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, descriptorTool{descriptor: tool})
	}
	return out
}

type descriptorTool struct {
	descriptor ToolDescriptor
}

func (t descriptorTool) Name() string {
	return t.descriptor.Name
}

func (t descriptorTool) Description() string {
	return t.descriptor.Description
}

func (t descriptorTool) Schema() json.RawMessage {
	if len(t.descriptor.Parameters) > 0 {
		return t.descriptor.Parameters
	}
	return json.RawMessage(`{"type":"object"}`)
}

func (t descriptorTool) Exec(_ context.Context, _ json.RawMessage) agent.Result {
	return agent.ErrorResult("planinference: tool execution is not available")
}

func buildResult(msg *agent.AssistantMessage, model string, advertised map[string]struct{}) (Result, error) {
	switch msg.StopReason {
	case "", "stop", "toolUse":
	case "length", "incomplete":
		return Result{}, &Error{kind: KindIncompleteResponse}
	case "error":
		return Result{}, &Error{kind: KindMalformedResponse}
	default:
		return Result{}, &Error{kind: KindMalformedResponse}
	}
	var text strings.Builder
	var toolCalls []ToolCall
	seenCalls := make(map[string]struct{})
	for _, block := range msg.Content {
		switch block.Type {
		case agent.BlockTypeText:
			text.WriteString(block.Text)
		case agent.BlockTypeThinking:
		case agent.BlockTypeToolCall:
			call, err := buildToolCall(block)
			if err != nil {
				return Result{}, err
			}
			if _, ok := advertised[call.Name]; !ok {
				return Result{}, &Error{kind: KindMalformedResponse}
			}
			if _, exists := seenCalls[call.CallID]; exists {
				return Result{}, &Error{kind: KindMalformedResponse}
			}
			seenCalls[call.CallID] = struct{}{}
			toolCalls = append(toolCalls, call)
		default:
			return Result{}, &Error{kind: KindMalformedResponse}
		}
	}
	if text.Len() == 0 && len(toolCalls) == 0 {
		return Result{}, &Error{kind: KindMalformedResponse}
	}
	return Result{
		Text:           text.String(),
		ToolCalls:      toolCalls,
		Usage:          actualUsage(msg.Usage),
		ResponseID:     msg.ResponseID,
		RequestedModel: model,
		StopReason:     msg.StopReason,
	}, nil
}

func buildToolCall(block agent.ContentBlock) (ToolCall, error) {
	if block.Name == "" {
		return ToolCall{}, &Error{kind: KindMalformedResponse}
	}
	callID, ok := normalizeCallID(block.ID)
	if !ok {
		return ToolCall{}, &Error{kind: KindMalformedResponse}
	}
	arguments := block.Arguments
	if len(arguments) == 0 {
		arguments = json.RawMessage(`{}`)
	}
	if !isJSONObject(arguments) {
		return ToolCall{}, &Error{kind: KindMalformedResponse}
	}
	return ToolCall{
		ID:        block.ID,
		CallID:    callID,
		Name:      block.Name,
		Arguments: arguments,
	}, nil
}

func actualUsage(usage agent.Usage) Usage {
	return Usage{
		Input:       usage.Input,
		Output:      usage.Output,
		CacheRead:   usage.CacheRead,
		CacheWrite:  usage.CacheWrite,
		Reasoning:   usage.Reasoning,
		TotalTokens: usage.TotalTokens,
	}
}
