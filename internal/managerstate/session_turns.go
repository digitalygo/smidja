package managerstate

import (
	"strings"

	"github.com/digitalygo/smidja/internal/envai"
)

func (s *Store) changeSession(e event) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.commit(e); err != nil {
		return Session{}, err
	}
	return clone(s.sessions[e.SessionID]), nil
}

func (s *Store) StartSessionTurn(id, requestID, text string) (Session, error) {
	return s.StartSessionTurnWithModel(id, requestID, text, "")
}
func (s *Store) StartSessionTurnWithModel(id, requestID, text, model string) (Session, error) {
	return s.StartSessionTurnWithModelAndSource(id, requestID, text, model, "")
}
func (s *Store) StartSessionTurnWithModelAndSource(id, requestID, text, model, source string) (Session, error) {
	return s.StartSessionTurnWithModelSourceAndRelay(id, requestID, text, model, source, false)
}
func (s *Store) StartSessionTurnWithModelSourceAndRelay(id, requestID, text, model, source string, relay bool) (Session, error) {
	return s.StartSessionTurnWithModelSourceRelayAndPlanMode(id, requestID, text, model, source, relay, "")
}
func (s *Store) StartSessionTurnWithModelSourceRelayAndPlanMode(id, requestID, text, model, source string, relay bool, planMode string) (Session, error) {
	return s.changeSession(event{Type: "session.turn_started", SessionID: id, RequestID: requestID, Text: text, Model: model, Source: source, PlanMode: planMode, Relay: relay})
}
func (s *Store) CompleteLocalSessionTurn(id, requestID, output string) (Session, error) {
	return s.changeSession(event{Type: "session.local_turn_completed", SessionID: id, RequestID: requestID, Text: output})
}

const MaxLocalChildResultBytes = 1 << 20

const MaxLocalChildResults = 128

func (s *Store) RecordLocalChildResult(sessionID, requestID, member, agent, model, text string) (Session, error) {
	return s.changeSession(event{Type: "session.local_child_result", SessionID: sessionID, RequestID: requestID, Member: member, Agent: agent, Model: model, Text: text})
}

func reduceLocalChildResult(session *Session, e event) error {
	if strings.TrimSpace(e.Member) == "" || e.Member != strings.TrimSpace(e.Member) || len(e.Member) > 255 {
		return ErrConflict
	}
	if e.Agent != "" && (e.Agent != strings.TrimSpace(e.Agent) || len(e.Agent) > 255) {
		return ErrConflict
	}
	if e.Model == "" || envai.ValidateTurnModel(e.Model) != nil {
		return ErrConflict
	}
	if strings.TrimSpace(e.Text) == "" || len(e.Text) > MaxLocalChildResultBytes {
		return ErrConflict
	}
	if session.Turn != nil && e.RequestID != "" && e.RequestID != session.Turn.RequestID {
		return ErrConflict
	}
	session.LocalChildResults = append(session.LocalChildResults, LocalChildResult{RequestID: e.RequestID, Member: e.Member, Agent: e.Agent, Model: e.Model, Text: e.Text, At: e.At})
	if len(session.LocalChildResults) > MaxLocalChildResults {
		session.LocalChildResults = append([]LocalChildResult(nil), session.LocalChildResults[len(session.LocalChildResults)-MaxLocalChildResults:]...)
	}
	return nil
}
func (s *Store) AttachSessionTurn(id, requestID, chatID, turnID string) (Session, error) {
	return s.changeSession(event{Type: "session.turn_attached", SessionID: id, RequestID: requestID, ChatID: chatID, TurnID: turnID})
}
func (s *Store) RecordSessionOutput(id, requestID, output string) (Session, error) {
	return s.changeSession(event{Type: "session.turn_output", SessionID: id, RequestID: requestID, Text: output})
}
func (s *Store) CompleteSessionTurn(id, requestID, output string) (Session, error) {
	return s.changeSession(event{Type: "session.turn_completed", SessionID: id, RequestID: requestID, Text: output})
}
func (s *Store) PauseSessionTurn(id, requestID, reason string) (Session, error) {
	return s.changeSession(event{Type: "session.turn_paused", SessionID: id, RequestID: requestID, Text: reason})
}
func (s *Store) ResumeSessionFollow(id, requestID string) (Session, error) {
	return s.changeSession(event{Type: "session.turn_followed", SessionID: id, RequestID: requestID})
}
func (s *Store) RecordSessionSequence(id, requestID string, sequence uint64) (Session, error) {
	return s.changeSession(event{Type: "session.turn_sequence", SessionID: id, RequestID: requestID, RemoteSequence: sequence})
}
func (s *Store) CancelSessionTurn(id, requestID string) (Session, error) {
	return s.changeSession(event{Type: "session.turn_cancelled", SessionID: id, RequestID: requestID})
}

func reduceSessionTurn(session *Session, e event) error {
	if strings.TrimSpace(e.RequestID) == "" {
		return ErrConflict
	}
	turn := session.Turn
	if e.Type == "session.turn_started" {
		if turn != nil && turn.Status != Completed && turn.Status != Cancelled {
			return ErrConflict
		}
		if strings.TrimSpace(e.Text) == "" {
			return ErrConflict
		}
		for _, message := range session.Messages {
			if message.ID == e.RequestID+"-user" {
				return ErrConflict
			}
		}
		if e.Source != "" && e.Source != "project" && e.Source != "chatgpt_plan" {
			return ErrConflict
		}
		if e.Source == "chatgpt_plan" && e.Model == "" {
			return ErrConflict
		}
		if e.Relay && e.Source != "project" {
			return ErrConflict
		}
		switch e.PlanMode {
		case "":
		case PlanModeLive, PlanModeSimulation, PlanModeRelay, PlanModeRelayWrite:
			if e.Source != "chatgpt_plan" || e.Model == "" || e.Relay {
				return ErrConflict
			}
		default:
			return ErrConflict
		}
		if e.Model != "" && envai.ValidateTurnModel(e.Model) != nil {
			return ErrConflict
		}
		session.Turn = &SessionTurn{RequestID: e.RequestID, Status: "submitting", Model: e.Model, Source: e.Source, PlanMode: e.PlanMode, Relay: e.Relay}
		session.Messages = append(session.Messages, Message{ID: e.RequestID + "-user", Role: "user", Content: e.Text, ChatID: session.ChatID, LocalInitiated: true, At: e.At})
		return nil
	}
	if turn == nil || turn.RequestID != e.RequestID || turn.Status == Completed || turn.Status == Cancelled {
		return ErrConflict
	}
	if turn.IsLivePlan() && e.Type != "session.local_turn_completed" && e.Type != "session.turn_paused" && e.Type != "session.turn_cancelled" {
		return ErrConflict
	}
	switch e.Type {
	case "session.local_turn_completed":
		if turn.PlanMode != PlanModeLive || turn.Source != "chatgpt_plan" || turn.Status != "submitting" || strings.TrimSpace(e.Text) == "" {
			return ErrConflict
		}
		if turn.OutputRecorded && turn.Output != e.Text {
			return ErrConflict
		}
		session.Messages = append(session.Messages, Message{ID: e.RequestID + "-assistant", Role: "assistant", Content: e.Text, ChatID: session.ChatID, LocalInitiated: true, At: e.At})
		turn.Output = e.Text
		turn.OutputRecorded = true
		turn.Status = Completed
		turn.Reason = ""
	case "session.turn_attached":
		if turn.Status != "submitting" || e.ChatID == "" || e.TurnID == "" || (session.ChatID != "" && session.ChatID != e.ChatID) {
			return ErrConflict
		}
		session.ChatID = e.ChatID
		turn.TurnID = e.TurnID
		turn.Status = Running
	case "session.turn_output":
		if turn.Status != Running || turn.TurnID == "" || (turn.OutputRecorded && turn.Output != e.Text) {
			return ErrConflict
		}
		turn.Output = e.Text
		turn.OutputRecorded = true
	case "session.turn_completed":
		if turn.Status != Running || turn.TurnID == "" || (turn.OutputRecorded && turn.Output != e.Text) {
			return ErrConflict
		}
		session.Messages = append(session.Messages, Message{ID: e.RequestID + "-assistant", Role: "assistant", Content: e.Text, ChatID: session.ChatID, TurnID: turn.TurnID, LocalInitiated: true, At: e.At})
		turn.Output = e.Text
		turn.OutputRecorded = true
		turn.Status = Completed
		turn.Reason = ""
	case "session.turn_paused":
		if (turn.Status != Running && turn.Status != "submitting") || strings.TrimSpace(e.Text) == "" {
			return ErrConflict
		}
		turn.Status = Paused
		turn.Reason = e.Text
	case "session.turn_followed":
		if (turn.Status != Paused && turn.Status != Running) || turn.TurnID == "" {
			return ErrConflict
		}
		turn.Status = Running
		turn.Reason = ""
	case "session.turn_sequence":
		if turn.Status != Running || e.RemoteSequence <= turn.LastSequence {
			return ErrConflict
		}
		turn.LastSequence = e.RemoteSequence
	case "session.turn_cancelled":
		turn.Status = Cancelled
	}
	return nil
}
