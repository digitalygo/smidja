package envai

import (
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
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const LocalFirstDelegationsFeature = "local_first_delegations"

const maxLocalDelegationWorkers = 4
const maxLocalDelegationFrames = 256
const maxLocalDelegationMembers = 64
const maxLocalDelegationTaskBytes = 1 << 20
const maxLocalDelegationMessageBytes = 1 << 20
const maxLocalDelegationIDBytes = 128
const maxLocalDelegationResultBytes = 60000
const localDelegationFrameLimit = (1 << 20) + (64 << 10)

var ErrLocalDelegationHandshake = errors.New("envai local delegation handshake rejected")
var ErrLocalDelegationRejected = errors.New("envai local delegation rejected")

type LocalDelegationMember struct {
	Agent string `json:"agent"`
	Model string `json:"model"`
}

type LocalDelegationBegin struct {
	Message     string                                                      `json:"message"`
	Model       string                                                      `json:"model,omitempty"`
	Members     []LocalDelegationMember                                     `json:"members"`
	TurnProof   string                                                      `json:"turn_proof,omitempty"`
	OnClose     func()                                                      `json:"-"`
	FinalResult func(context.Context, LocalDelegationAssign) (string, bool) `json:"-"`
}

type LocalDelegationAssign struct {
	ID    string
	Agent string
	Model string
	Task  string
}

type LocalDelegationAssignHandler func(ctx context.Context, assign LocalDelegationAssign) bool

type localDelegationBeginFrame struct {
	Type             string                  `json:"type"`
	Message          string                  `json:"message"`
	Model            string                  `json:"model,omitempty"`
	Members          []LocalDelegationMember `json:"members"`
	TurnProof        string                  `json:"turn_proof,omitempty"`
	ShareFinalResult bool                    `json:"share_final_result,omitempty"`
}

type localDelegationDoneFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status string `json:"status"`
	Result string `json:"result,omitempty"`
}

type localDelegationServerFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	TurnID string `json:"turn_id"`
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Task   string `json:"task"`
	Code   string `json:"code"`
}

func validLocalDelegationID(id string) bool {
	if id == "" || len(id) > maxLocalDelegationIDBytes {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= 0x20 || id[i] == 0x7f {
			return false
		}
	}
	return true
}

func (c *Client) StartLocalDelegations(ctx context.Context, chatID string, begin LocalDelegationBegin, handler LocalDelegationAssignHandler) (Turn, error) {
	var result Turn
	if ctx == nil {
		return result, errors.New("envai local delegations require a context")
	}
	if handler == nil {
		return result, errors.New("envai local delegations require an assign handler")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	chat, err := identifier(chatID)
	if err != nil {
		return result, err
	}
	if err := validateLocalDelegationBegin(begin); err != nil {
		return result, err
	}
	wsURL, err := c.localDelegationURL(chat)
	if err != nil {
		return result, err
	}
	if err := c.RequireFeatures(ctx, LocalFirstDelegationsFeature); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+c.apiKey)
	headers.Set("X-Envai-Contract-Version", ContractVersion)
	headers.Set("X-Envai-Extensions", "native-tasks-v1")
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
			return result, ErrLocalDelegationHandshake
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("envai local delegation handshake outcome may be unknown")
	}
	if verifyHandshakeProtocol(resp) != nil {
		conn.Close()
		return result, ErrContractMismatch
	}
	session := newLocalDelegationSession(ctx, conn, handler)
	session.onClose = begin.OnClose
	session.finalResult = begin.FinalResult
	frame := localDelegationBeginFrame{Type: "begin", Message: begin.Message, Model: begin.Model, Members: append([]LocalDelegationMember(nil), begin.Members...), TurnProof: begin.TurnProof, ShareFinalResult: begin.FinalResult != nil}
	if err := session.writeJSON(frame); err != nil {
		session.close()
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("envai local delegation begin outcome may be unknown")
	}
	serverFrame, err := session.readFrame()
	if err != nil {
		session.close()
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, err
	}
	switch serverFrame.Type {
	case "accepted":
		if !validLocalDelegationID(serverFrame.TurnID) {
			session.close()
			return result, errors.New("envai local delegation accepted response has no valid turn ID; outcome unknown")
		}
		go session.serve()
		return Turn{Status: "accepted", TurnID: serverFrame.TurnID}, nil
	case "error":
		session.close()
		if serverFrame.Code == "" || len(serverFrame.Code) > 128 {
			return result, errors.New("envai local delegation rejected without a valid code")
		}
		return result, &APIError{Code: serverFrame.Code, Message: "envai local delegation rejected"}
	default:
		session.close()
		return result, errors.New("envai local delegation unexpected frame before accepted; outcome unknown")
	}
}

func validTurnProof(proof string) bool {
	if len(proof) < 32 || len(proof) > 256 {
		return false
	}
	for i := 0; i < len(proof); i++ {
		if proof[i] <= 0x20 || proof[i] == 0x7f {
			return false
		}
	}
	return true
}

func validateLocalDelegationBegin(begin LocalDelegationBegin) error {
	if begin.FinalResult != nil && begin.TurnProof == "" {
		return errors.New("envai local delegation final results require a turn proof")
	}
	if begin.TurnProof != "" && !validTurnProof(begin.TurnProof) {
		return errors.New("envai local delegation turn proof is invalid")
	}
	if begin.Message == "" || len(begin.Message) > maxLocalDelegationMessageBytes {
		return errors.New("envai local delegation message is required and bounded")
	}
	if begin.Model != "" {
		if err := ValidateTurnModel(begin.Model); err != nil {
			return err
		}
	}
	if len(begin.Members) == 0 || len(begin.Members) > maxLocalDelegationMembers {
		return errors.New("envai local delegation members are required and bounded")
	}
	seen := map[string]bool{}
	for _, member := range begin.Members {
		if !validDelegateAgentName(member.Agent) {
			return errors.New("envai local delegation member agent name is invalid")
		}
		if err := ValidateTurnModel(member.Model); err != nil {
			return err
		}
		if seen[member.Agent] {
			return errors.New("envai local delegation member agents must be unique")
		}
		seen[member.Agent] = true
	}
	return nil
}

func (c *Client) localDelegationURL(chat string) (string, error) {
	parsed, err := url.Parse(c.baseURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("envai base URL is invalid")
	}
	var scheme string
	switch parsed.Scheme {
	case "https":
		scheme = "wss"
	case "http":
		hostname := parsed.Hostname()
		ip := net.ParseIP(hostname)
		if !strings.EqualFold(hostname, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return "", errors.New("envai local delegations require TLS except on loopback")
		}
		scheme = "ws"
	default:
		return "", errors.New("envai base URL must be an absolute HTTP(S) URL without path, credentials, query, or fragment")
	}
	return scheme + "://" + parsed.Host + "/api/v1/atp/v3/chats/" + chat + "/local-delegations", nil
}

type localDelegationSession struct {
	ctx         context.Context
	cancel      context.CancelFunc
	conn        *websocket.Conn
	handler     LocalDelegationAssignHandler
	finalResult func(context.Context, LocalDelegationAssign) (string, bool)
	writeMu     sync.Mutex
	mu          sync.Mutex
	cancels     map[string]context.CancelFunc
	seen        map[string]bool
	doneSent    map[string]bool
	frames      int
	done        chan struct{}
	closeOnce   sync.Once
	wg          sync.WaitGroup
	slots       chan struct{}
	onClose     func()
}

func newLocalDelegationSession(ctx context.Context, conn *websocket.Conn, handler LocalDelegationAssignHandler) *localDelegationSession {
	conn.SetReadLimit(localDelegationFrameLimit)
	sessionCtx, cancel := context.WithCancel(ctx)
	session := &localDelegationSession{
		ctx: sessionCtx, cancel: cancel, conn: conn, handler: handler,
		cancels: map[string]context.CancelFunc{}, seen: map[string]bool{}, doneSent: map[string]bool{},
		done: make(chan struct{}), slots: make(chan struct{}, maxLocalDelegationWorkers),
	}
	go func() {
		select {
		case <-sessionCtx.Done():
			session.close()
		case <-session.done:
		}
	}()
	return session
}

func (s *localDelegationSession) close() {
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

func (s *localDelegationSession) cancelAll() {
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

func (s *localDelegationSession) writeJSON(value any) error {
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

func (s *localDelegationSession) writeDone(id, status, result string) {
	s.mu.Lock()
	if s.doneSent[id] {
		s.mu.Unlock()
		return
	}
	s.doneSent[id] = true
	s.mu.Unlock()
	if err := s.writeJSON(localDelegationDoneFrame{Type: "done", ID: id, Status: status, Result: result}); err != nil {
		s.close()
	}
}

func (s *localDelegationSession) readFrame() (localDelegationServerFrame, error) {
	var frame localDelegationServerFrame
	messageType, raw, err := s.conn.ReadMessage()
	if err != nil {
		return frame, err
	}
	if messageType != websocket.TextMessage {
		return frame, errors.New("envai local delegation frame must be a text message")
	}
	if len(raw) > localDelegationFrameLimit {
		return frame, errors.New("envai local delegation frame exceeds supported size")
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&frame); err != nil {
		return frame, fmt.Errorf("invalid envai local delegation JSON: %w", err)
	}
	if frame.Type == "" {
		return frame, errors.New("envai local delegation frame has no type")
	}
	return frame, nil
}

func (s *localDelegationSession) serve() {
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
		case "assign":
			if !s.admit(frame) {
				return
			}
		case "error":
			s.cancelAll()
			return
		default:
			return
		}
	}
}

func (s *localDelegationSession) admit(frame localDelegationServerFrame) bool {
	s.mu.Lock()
	s.frames++
	if s.frames > maxLocalDelegationFrames {
		s.mu.Unlock()
		return false
	}
	if !validLocalDelegationID(frame.ID) {
		s.mu.Unlock()
		return false
	}
	if s.seen[frame.ID] {
		s.mu.Unlock()
		return false
	}
	s.seen[frame.ID] = true
	s.mu.Unlock()
	if !validDelegateAgentName(frame.Agent) || ValidateTurnModel(frame.Model) != nil || frame.Task == "" || len(frame.Task) > maxLocalDelegationTaskBytes {
		s.writeDone(frame.ID, "failed", "")
		return true
	}
	select {
	case s.slots <- struct{}{}:
	default:
		s.writeDone(frame.ID, "failed", "")
		return true
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { <-s.slots }()
		s.handleAssign(frame)
	}()
	return true
}

func (s *localDelegationSession) handleAssign(frame localDelegationServerFrame) {
	requestCtx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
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
	completed := false
	var result string
	func() {
		defer func() {
			if recover() != nil {
				completed = false
			}
		}()
		assign := LocalDelegationAssign{ID: frame.ID, Agent: frame.Agent, Model: frame.Model, Task: frame.Task}
		if s.finalResult != nil {
			result, completed = s.finalResult(requestCtx, assign)
		} else {
			completed = s.handler(requestCtx, assign)
		}
	}()
	status := "failed"
	if requestCtx.Err() != nil {
		return
	}
	if completed && (s.finalResult == nil || (strings.TrimSpace(result) != "" && len(result) <= maxLocalDelegationResultBytes && utf8.ValidString(result))) {
		status = "completed"
	} else {
		result = ""
	}
	s.writeDone(frame.ID, status, result)
}
