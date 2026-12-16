package envai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/planinference"
)

const ClientInferenceRelayFeature = "client_inference_relay"

const clientInferenceSimulationFeature = "smidja_client_inference_simulation"

const maxClientInferenceWorkers = 8

var ErrClientInferenceHandshake = errors.New("envai client inference handshake rejected")
var ErrClientInferenceRejected = errors.New("envai client inference rejected")

func isStableClientInferenceCode(code string) bool {
	switch planinference.Kind(code) {
	case planinference.KindSessionUnavailable, planinference.KindModelUnavailable, planinference.KindPlanExhausted, planinference.KindIncompleteResponse, planinference.KindClientUnavailable, planinference.KindMalformedResponse, planinference.KindCancelled, planinference.KindInvalidRequest:
		return true
	}
	return false
}

type ClientInferenceInput struct {
	ClientTools []string
	Live        bool
	TurnProof   string
	OnClose     func()
	Message     string
	RootSource  string
	RootModel   string
}

type clientInferenceBegin struct {
	ClientTools []string `json:"client_tools,omitempty"`
	TurnProof   string   `json:"turn_proof,omitempty"`
	Type        string   `json:"type"`
	Mode        string   `json:"mode"`
	Message     string   `json:"message"`
	RootSource  string   `json:"root_source"`
	RootModel   string   `json:"root_model,omitempty"`
}

type clientInferenceDelta struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Delta string `json:"delta"`
}

type clientInferenceToolCallFrame struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type clientInferenceResult struct {
	Type         string                         `json:"type"`
	ID           string                         `json:"id"`
	Text         string                         `json:"text"`
	ToolCalls    []clientInferenceToolCallFrame `json:"tool_calls"`
	InputTokens  int64                          `json:"input_tokens"`
	OutputTokens int64                          `json:"output_tokens"`
}

type clientInferenceError struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Code string `json:"code"`
}

type clientInferenceServerFrame struct {
	Type     string                   `json:"type"`
	TurnID   string                   `json:"turn_id"`
	ID       string                   `json:"id"`
	Code     string                   `json:"code"`
	Model    string                   `json:"model"`
	Messages []clientInferenceMessage `json:"messages"`
	Tools    []clientInferenceTool    `json:"tools"`
}

type clientInferenceMessage struct {
	Role       string                      `json:"role"`
	Content    json.RawMessage             `json:"content"`
	ToolCalls  []clientInferenceToolCallIn `json:"tool_calls"`
	ToolCallID string                      `json:"tool_call_id"`
}

type clientInferenceToolCallIn struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type clientInferenceTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

func (c *Client) StartClientInference(ctx context.Context, chatID string, input ClientInferenceInput, adapter *planinference.Adapter) (Turn, error) {
	var result Turn
	if ctx == nil {
		return result, errors.New("envai client inference requires a context")
	}
	if adapter == nil {
		return result, errors.New("envai client inference requires a plan inference adapter")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	chat, err := identifier(chatID)
	if err != nil {
		return result, err
	}
	if input.Message == "" {
		return result, errors.New("envai client inference message is required")
	}
	if input.RootSource != "project" && input.RootSource != "chatgpt_plan" {
		return result, errors.New("envai client inference root source must be project or chatgpt_plan")
	}
	if !input.Live && (input.TurnProof != "" || len(input.ClientTools) != 0) {
		return result, errors.New("turn proof is not supported for simulation")
	}
	if input.Live && (input.RootSource != "chatgpt_plan" || input.RootModel == "" || !validTurnProof(input.TurnProof)) {
		return result, errors.New("live client inference requires an exact local model and a turn proof")
	}
	if input.RootModel != "" {
		if err := ValidateTurnModel(input.RootModel); err != nil {
			return result, err
		}
	}
	wsURL, err := c.clientInferenceURL(chat)
	if err != nil {
		return result, err
	}
	mode, feature := "simulation", clientInferenceSimulationFeature
	if input.Live {
		mode, feature = "live", ClientInferenceRelayFeature
		wsURL += "-live"
		if err := c.validateInferenceOrigin(wsURL, "live relay"); err != nil {
			return result, err
		}
	} else if c.simulatorDeviceToken != "" {
		if err := ValidateSimulatorDeviceToken(c.simulatorDeviceToken); err != nil {
			return result, err
		}
		if c.simulatorDeviceToken == c.apiKey {
			return result, errors.New("simulator device token must differ from Envai API key")
		}
		if err := c.validateSimulatorDeviceOrigin(wsURL); err != nil {
			return result, err
		}
	}
	if err := c.RequireFeatures(ctx, feature); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+c.apiKey)
	headers.Set("X-Envai-Contract-Version", ContractVersion)
	headers.Set("X-Envai-Extensions", "native-tasks-v1")
	if !input.Live && c.simulatorDeviceToken != "" {
		headers.Set("X-Envai-Simulator-Device", c.simulatorDeviceToken)
	}
	dialer := &websocket.Dialer{Proxy: nil, HandshakeTimeout: 15 * time.Second, ReadBufferSize: 4096, WriteBufferSize: 4096}
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		if resp != nil {
			if resp.Body != nil {
				resp.Body.Close()
			}
			if verifyHandshakeProtocol(resp) != nil {
				return result, ErrContractMismatch
			}
			return result, ErrClientInferenceHandshake
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("envai client inference handshake outcome may be unknown")
	}
	if verifyHandshakeProtocol(resp) != nil {
		conn.Close()
		return result, ErrContractMismatch
	}
	session := newClientInferenceSession(ctx, conn, adapter, input.Live, input.OnClose)
	begin := clientInferenceBegin{Type: "begin", Mode: mode, TurnProof: input.TurnProof, ClientTools: input.ClientTools, Message: input.Message, RootSource: input.RootSource, RootModel: input.RootModel}
	if err := session.writeJSON(begin); err != nil {
		session.close()
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("envai client inference begin outcome may be unknown")
	}
	for {
		frame, err := session.readFrame()
		if err != nil {
			session.close()
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			return result, err
		}
		switch frame.Type {
		case "accepted":
			if frame.TurnID == "" {
				session.close()
				return result, errors.New("envai client inference accepted response has no turn ID; outcome unknown")
			}
			go session.serve()
			return Turn{Status: "accepted", TurnID: frame.TurnID}, nil
		case "error":
			session.close()
			if frame.Code == "" {
				return result, errors.New("envai client inference rejected without a code")
			}
			if isStableClientInferenceCode(frame.Code) {
				return result, &APIError{Code: frame.Code, Message: "envai client inference rejected"}
			}
			return result, ErrClientInferenceRejected
		default:
			session.close()
			return result, errors.New("envai client inference unexpected frame before accepted")
		}
	}
}

func verifyHandshakeProtocol(resp *http.Response) error {
	if resp == nil {
		return nil
	}
	for _, header := range []string{"X-Envai-Contract-Version", "X-Envai-Protocol-Version"} {
		values := resp.Header.Values(header)
		if len(values) == 1 && values[0] != ContractVersion {
			return ErrContractMismatch
		}
		if len(values) > 1 {
			return ErrContractMismatch
		}
	}
	return nil
}

func handshakeErrorPayload(resp *http.Response) (string, string) {
	if resp == nil || resp.Body == nil {
		return "", ""
	}
	defer resp.Body.Close()
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	data := make([]byte, 0, 1024)
	buf := make([]byte, 1024)
	for len(data) < 65536 {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
		}
		if err != nil {
			break
		}
	}
	if len(data) == 0 {
		return "", ""
	}
	if json.Unmarshal(data, &payload) != nil {
		return "", ""
	}
	if payload.Code == "" {
		payload.Code = payload.Error.Code
	}
	if payload.Message == "" {
		payload.Message = payload.Error.Message
	}
	return payload.Code, payload.Message
}

func (c *Client) clientInferenceURL(chat string) (string, error) {
	parsed, err := url.Parse(c.baseURL)
	if err != nil {
		return "", errors.New("envai base URL is invalid")
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	default:
		return "", errors.New("envai base URL must be an absolute HTTP(S) URL without path, credentials, query, or fragment")
	}
	return parsed.Scheme + "://" + parsed.Host + "/api/v1/atp/v3/chats/" + chat + "/client-inference", nil
}

func (c *Client) validateSimulatorDeviceOrigin(wsURL string) error {
	return c.validateInferenceOrigin(wsURL, "simulator device token")
}

func (c *Client) validateInferenceOrigin(wsURL, label string) error {
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Host == "" || base.User != nil {
		return errors.New(label + " requires a configured secure Envai origin")
	}
	target, err := url.Parse(wsURL)
	if err != nil || !strings.EqualFold(target.Host, base.Host) {
		return errors.New(label + " requires the configured Envai origin")
	}
	switch {
	case base.Scheme == "https" && target.Scheme == "wss":
		return nil
	case base.Scheme == "http" && target.Scheme == "ws":
		hostname := target.Hostname()
		ip := net.ParseIP(hostname)
		if strings.EqualFold(hostname, "localhost") || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return errors.New(label + " requires a configured secure Envai origin")
}

type clientInferenceSession struct {
	ctx       context.Context
	cancel    context.CancelFunc
	conn      *websocket.Conn
	adapter   *planinference.Adapter
	writeMu   sync.Mutex
	mu        sync.Mutex
	cancels   map[string]context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
	live      bool
	onClose   func()
	slots     chan struct{}
}

func newClientInferenceSession(ctx context.Context, conn *websocket.Conn, adapter *planinference.Adapter, live bool, onClose func()) *clientInferenceSession {
	conn.SetReadLimit(maximumResponseBytes)
	sessionCtx, cancel := context.WithCancel(ctx)
	session := &clientInferenceSession{ctx: sessionCtx, cancel: cancel, conn: conn, adapter: adapter, cancels: map[string]context.CancelFunc{}, done: make(chan struct{}), slots: make(chan struct{}, maxClientInferenceWorkers)}
	session.live, session.onClose = live, onClose
	go func() {
		select {
		case <-sessionCtx.Done():
			session.close()
		case <-session.done:
		}
	}()
	return session
}

func (s *clientInferenceSession) close() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.conn.Close()
		if s.cancel != nil {
			s.cancel()
		}
		s.cancelAll()
		if s.onClose != nil {
			s.onClose()
		}
	})
}

func (s *clientInferenceSession) cancelAll() {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.cancels))
	for _, cancel := range s.cancels {
		cancels = append(cancels, cancel)
	}
	s.cancels = map[string]context.CancelFunc{}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *clientInferenceSession) writeJSON(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	defer s.conn.SetWriteDeadline(time.Time{})
	return s.conn.WriteMessage(websocket.TextMessage, data)
}

func (s *clientInferenceSession) readFrame() (clientInferenceServerFrame, error) {
	var frame clientInferenceServerFrame
	messageType, raw, err := s.conn.ReadMessage()
	if err != nil {
		return frame, err
	}
	if messageType != websocket.TextMessage {
		return frame, errors.New("envai client inference frame must be a text message")
	}
	if len(raw) > maximumResponseBytes {
		return frame, errors.New("envai client inference frame exceeds supported size")
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return frame, fmt.Errorf("invalid envai client inference JSON: %w", err)
	}
	if frame.Type == "" {
		return frame, errors.New("envai client inference frame has no type")
	}
	return frame, nil
}

func (s *clientInferenceSession) serve() {
	defer s.wg.Wait()
	defer s.close()
	defer s.cancelAll()
	for {
		frame, err := s.readFrame()
		if err != nil {
			return
		}
		if s.ctx.Err() != nil {
			return
		}
		switch frame.Type {
		case "infer":
			if frame.ID == "" || frame.Model == "" {
				continue
			}
			select {
			case s.slots <- struct{}{}:
			default:
				return
			}
			s.wg.Add(1)
			go func(infer clientInferenceServerFrame) {
				defer s.wg.Done()
				defer func() { <-s.slots }()
				s.handleInfer(infer)
			}(frame)
		case "cancel":
			if frame.ID == "" {
				continue
			}
			s.mu.Lock()
			cancel, ok := s.cancels[frame.ID]
			s.mu.Unlock()
			if ok && cancel != nil {
				cancel()
			}
		case "error":
			s.cancelAll()
		default:
			return
		}
	}
}

func (s *clientInferenceSession) handleInfer(frame clientInferenceServerFrame) {
	requestCtx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
	if _, exists := s.cancels[frame.ID]; exists {
		s.mu.Unlock()
		cancel()
		_ = s.writeJSON(clientInferenceError{Type: "error", ID: frame.ID, Code: string(planinference.KindInvalidRequest)})
		return
	}
	s.cancels[frame.ID] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if current, ok := s.cancels[frame.ID]; ok && current != nil {
			delete(s.cancels, frame.ID)
		}
		s.mu.Unlock()
		cancel()
	}()
	request, err := convertClientInferenceRequest(frame)
	if err != nil {
		_ = s.writeJSON(clientInferenceError{Type: "error", ID: frame.ID, Code: string(planinference.KindInvalidRequest)})
		return
	}
	if requestCtx.Err() != nil {
		_ = s.writeJSON(clientInferenceError{Type: "error", ID: frame.ID, Code: string(planinference.KindCancelled)})
		return
	}
	sendDelta := func(delta string) {
		if requestCtx.Err() == nil && delta != "" {
			_ = s.writeJSON(clientInferenceDelta{Type: "delta", ID: frame.ID, Delta: delta})
		}
	}
	request.OnText = sendDelta
	if s.live {
		batcher := clientInferenceDeltaBatcher{send: sendDelta}
		request.OnText = batcher.add
		s.finishInfer(requestCtx, frame, request, batcher.flush)
		return
	}
	s.finishInfer(requestCtx, frame, request, func() {})
}

func (s *clientInferenceSession) finishInfer(requestCtx context.Context, frame clientInferenceServerFrame, request planinference.Request, flushDeltas func()) {
	result, err := s.adapter.Turn(requestCtx, request)
	flushDeltas()
	if err != nil {
		code := planinference.KindClientUnavailable
		var planErr *planinference.Error
		if errors.As(err, &planErr) && planErr != nil {
			switch planErr.Kind() {
			case planinference.KindSessionUnavailable, planinference.KindModelUnavailable, planinference.KindPlanExhausted, planinference.KindIncompleteResponse, planinference.KindClientUnavailable, planinference.KindMalformedResponse, planinference.KindCancelled, planinference.KindInvalidRequest:
				code = planErr.Kind()
			}
		} else if requestCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			code = planinference.KindCancelled
		}
		_ = s.writeJSON(clientInferenceError{Type: "error", ID: frame.ID, Code: string(code)})
		return
	}
	if requestCtx.Err() != nil {
		_ = s.writeJSON(clientInferenceError{Type: "error", ID: frame.ID, Code: string(planinference.KindCancelled)})
		return
	}
	if !s.live {
		result.ToolCalls = rewriteDelegateToolCalls(result.ToolCalls, parseDelegateRoster(request.System))
	}
	toolCalls := make([]clientInferenceToolCallFrame, 0, len(result.ToolCalls))
	for _, call := range result.ToolCalls {
		arguments := call.Arguments
		if len(bytes.TrimSpace(arguments)) == 0 {
			arguments = json.RawMessage(`{}`)
		}
		if s.live {
			arguments, _ = json.Marshal(string(arguments))
		}
		toolCalls = append(toolCalls, clientInferenceToolCallFrame{ID: call.ID, Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...)})
	}
	frameOut := clientInferenceResult{Type: "result", ID: frame.ID, Text: result.Text, ToolCalls: toolCalls, InputTokens: result.Usage.Input, OutputTokens: result.Usage.Output}
	_ = s.writeJSON(frameOut)
}

func convertClientInferenceRequest(frame clientInferenceServerFrame) (planinference.Request, error) {
	var request planinference.Request
	request.Model = frame.Model
	var systemParts []string
	var messages []*agent.Message
	for _, incoming := range frame.Messages {
		switch incoming.Role {
		case "system":
			if len(incoming.ToolCalls) != 0 || incoming.ToolCallID != "" {
				return request, errors.New("system message must not carry tool calls")
			}
			text, err := clientInferenceContentText(incoming.Content)
			if err != nil {
				return request, err
			}
			systemParts = append(systemParts, text)
		case "user":
			if len(incoming.ToolCalls) != 0 || incoming.ToolCallID != "" {
				return request, errors.New("user message must not carry tool calls")
			}
			text, err := clientInferenceContentText(incoming.Content)
			if err != nil {
				return request, err
			}
			encoded, err := json.Marshal(text)
			if err != nil {
				return request, err
			}
			messages = append(messages, &agent.Message{User: &agent.UserMessage{Role: string(agent.RoleUser), Content: encoded}})
		case "assistant":
			if incoming.ToolCallID != "" {
				return request, errors.New("assistant message must not carry a tool result ID")
			}
			blocks, err := clientInferenceAssistantBlocks(incoming)
			if err != nil {
				return request, err
			}
			messages = append(messages, &agent.Message{Assistant: &agent.AssistantMessage{Role: string(agent.RoleAssistant), Content: blocks}})
		case "tool":
			if incoming.ToolCallID == "" || len(incoming.ToolCalls) != 0 {
				return request, errors.New("tool message requires a tool call ID and no tool calls")
			}
			text, err := clientInferenceContentText(incoming.Content)
			if err != nil {
				return request, err
			}
			messages = append(messages, &agent.Message{ToolResult: &agent.ToolResultMessage{Role: string(agent.RoleToolResult), ToolCallID: incoming.ToolCallID, Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: text}}}})
		default:
			return request, errors.New("unknown envai client inference message role")
		}
	}
	request.System = strings.Join(systemParts, "\n\n")
	request.Messages = messages
	tools := make([]planinference.ToolDescriptor, 0, len(frame.Tools))
	for _, tool := range frame.Tools {
		if tool.Name == "" {
			return request, errors.New("envai client inference tool has no name")
		}
		var parameters json.RawMessage
		if len(tool.Parameters) != 0 {
			parameters = append(json.RawMessage(nil), tool.Parameters...)
		}
		tools = append(tools, planinference.ToolDescriptor{Type: "function", Name: tool.Name, Description: tool.Description, Parameters: parameters})
	}
	request.Tools = tools
	return request, nil
}

func clientInferenceAssistantBlocks(incoming clientInferenceMessage) ([]agent.ContentBlock, error) {
	text, err := clientInferenceContentText(incoming.Content)
	if err != nil {
		return nil, err
	}
	var blocks []agent.ContentBlock
	if text != "" {
		blocks = append(blocks, agent.ContentBlock{Type: agent.BlockTypeText, Text: text})
	}
	for _, call := range incoming.ToolCalls {
		if call.ID == "" || call.Name == "" {
			return nil, errors.New("envai client inference tool call requires an ID and name")
		}
		arguments, err := clientInferenceArguments(call.Arguments)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, agent.ContentBlock{Type: agent.BlockTypeToolCall, ID: call.ID, Name: call.Name, Arguments: arguments})
	}
	return blocks, nil
}

func clientInferenceContentText(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", errors.New("envai client inference message has no content")
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", errors.New("envai client inference message has malformed text content")
		}
		return text, nil
	case '[':
		var parts []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", errors.New("envai client inference message has malformed content parts")
		}
		if len(parts) == 0 {
			return "", errors.New("envai client inference message has no content")
		}
		var combined strings.Builder
		for _, part := range parts {
			if part.Type != "text" || part.Text == nil {
				return "", errors.New("envai client inference message has unsupported content")
			}
			combined.WriteString(*part.Text)
		}
		return combined.String(), nil
	default:
		return "", errors.New("envai client inference message has unsupported content")
	}
}

func validDelegateAgentName(name string) bool {
	if name == "" || name != strings.TrimSpace(name) || len(name) > 255 {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func parseDelegateRoster(system string) map[string]string {
	marker := "Use this mapping for delegation:"
	index := strings.LastIndex(system, marker)
	if index < 0 {
		return nil
	}
	rest := strings.TrimSpace(system[index+len(marker):])
	if rest == "" {
		return nil
	}
	var raw []struct {
		Role      string `json:"role"`
		AgentName string `json:"agent_name"`
	}
	if err := json.NewDecoder(strings.NewReader(rest)).Decode(&raw); err != nil || len(raw) == 0 {
		return nil
	}
	roster := make(map[string]string, len(raw))
	for _, entry := range raw {
		if entry.Role == "" || !validDelegateAgentName(entry.AgentName) {
			return nil
		}
		if _, exists := roster[entry.Role]; exists {
			return nil
		}
		roster[entry.Role] = entry.AgentName
	}
	return roster
}

func rewriteDelegateToolCalls(calls []planinference.ToolCall, roster map[string]string) []planinference.ToolCall {
	if len(roster) == 0 {
		return calls
	}
	out := make([]planinference.ToolCall, len(calls))
	copy(out, calls)
	for index, call := range out {
		if call.Name != planinference.SimulatorDelegateTool {
			continue
		}
		trimmed := bytes.TrimSpace(call.Arguments)
		if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
			continue
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
			continue
		}
		rawRole, ok := object["subagent_type"]
		if !ok {
			continue
		}
		var role string
		if err := json.Unmarshal(rawRole, &role); err != nil || role == "" {
			continue
		}
		agentName, ok := roster[role]
		if !ok || !validDelegateAgentName(agentName) {
			continue
		}
		encoded, err := json.Marshal(agentName)
		if err != nil {
			continue
		}
		object["subagent_type"] = encoded
		rewritten, err := json.Marshal(object)
		if err != nil || !json.Valid(rewritten) {
			continue
		}
		out[index].Arguments = rewritten
	}
	return out
}

func clientInferenceArguments(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("envai client inference tool call has malformed arguments")
	}
	switch trimmed[0] {
	case '"':
		var encoded string
		if err := json.Unmarshal(trimmed, &encoded); err != nil {
			return nil, errors.New("envai client inference tool call has malformed arguments")
		}
		inner := bytes.TrimSpace([]byte(encoded))
		if len(inner) == 0 || inner[0] != '{' || !json.Valid(inner) {
			return nil, errors.New("envai client inference tool call has malformed arguments")
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(inner, &object); err != nil || object == nil {
			return nil, errors.New("envai client inference tool call has malformed arguments")
		}
		return append(json.RawMessage(nil), inner...), nil
	case '{':
		if !json.Valid(trimmed) {
			return nil, errors.New("envai client inference tool call has malformed arguments")
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
			return nil, errors.New("envai client inference tool call has malformed arguments")
		}
		return append(json.RawMessage(nil), trimmed...), nil
	default:
		return nil, errors.New("envai client inference tool call has malformed arguments")
	}
}
