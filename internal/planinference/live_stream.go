package planinference

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/digitalygo/smidja/internal/agent"
)

type liveSlot struct {
	kind      string
	pos       int
	partial   *strings.Builder
	callID    string
	itemID    string
	name      string
	namespace string
}

type liveStreamState struct {
	model          string
	advertised     map[string]struct{}
	onText         func(string)
	onThinking     func(string)
	blocks         []agent.ContentBlock
	builders       []*strings.Builder
	slots          map[int]*liveSlot
	toolNamespaces map[int]string
	responseID     string
	usage          agent.Usage
	sawCompleted   bool
}

func readLiveStream(ctx context.Context, body io.ReadCloser, model string, advertised map[string]struct{}, onText func(string), onThinking func(string)) (*agent.AssistantMessage, error) {
	state := &liveStreamState{
		model:          model,
		advertised:     advertised,
		onText:         onText,
		onThinking:     onThinking,
		slots:          make(map[int]*liveSlot),
		toolNamespaces: make(map[int]string),
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			body.Close()
		case <-done:
		}
	}()
	defer close(done)

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), liveMaxSSELineBytes)

	var dataLines []string
	flush := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		data := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		return state.apply(data)
	}

	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return nil, err
			}
			if state.sawCompleted {
				return state.result()
			}
		case strings.HasPrefix(line, ":"):
			continue
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			dataLines = append(dataLines, value)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, &Error{kind: KindCancelled}
	}
	if err := scanner.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &Error{kind: KindCancelled}
		}
		return nil, &Error{kind: KindMalformedResponse}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, &Error{kind: KindCancelled}
	}
	if !state.sawCompleted {
		return nil, &Error{kind: KindMalformedResponse}
	}
	return state.result()
}

func (s *liveStreamState) apply(data string) error {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(data), &head); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	switch head.Type {
	case "response.created", "response.in_progress", "response.queued":
		var event struct {
			Response struct {
				ID    string `json:"id"`
				Model string `json:"model"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return &Error{kind: KindMalformedResponse}
		}
		if event.Response.Model != "" && event.Response.Model != s.model {
			return &Error{kind: KindMalformedResponse}
		}
		if event.Response.ID != "" && s.responseID == "" {
			s.responseID = event.Response.ID
		}
		return nil
	case "response.output_item.added":
		return s.outputItemAdded(data)
	case "response.output_item.done":
		return s.outputItemDone(data)
	case "response.output_text.delta", "response.refusal.delta":
		var event liveDeltaEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return &Error{kind: KindMalformedResponse}
		}
		s.addTextDelta(event.OutputIndex, event.Delta)
		return nil
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		var event liveDeltaEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return &Error{kind: KindMalformedResponse}
		}
		s.addThinkingDelta(event.OutputIndex, event.Delta)
		return nil
	case "response.function_call_arguments.delta":
		var event liveDeltaEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return &Error{kind: KindMalformedResponse}
		}
		s.addArgumentsDelta(event.OutputIndex, event.Delta)
		return nil
	case "response.function_call_arguments.done":
		var event liveArgumentsEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return &Error{kind: KindMalformedResponse}
		}
		s.finalizeArguments(event.OutputIndex, event.Arguments)
		return nil
	case "response.completed":
		return s.completed(data)
	case "response.incomplete":
		return &Error{kind: KindIncompleteResponse}
	case "response.failed":
		return s.failed(data)
	case "error", "response.error":
		return s.streamError(data)
	default:
		return nil
	}
}

type liveOutputItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

func (s *liveStreamState) outputItemAdded(data string) error {
	var event liveOutputItemEvent
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	var item liveOutputItem
	if err := json.Unmarshal(event.Item, &item); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	switch item.Type {
	case "reasoning":
		builder := &strings.Builder{}
		s.blocks = append(s.blocks, agent.ContentBlock{Type: agent.BlockTypeThinking})
		s.builders = append(s.builders, builder)
		s.slots[event.OutputIndex] = &liveSlot{kind: agent.BlockTypeThinking, pos: len(s.blocks) - 1}
	case "message":
		builder := &strings.Builder{}
		s.blocks = append(s.blocks, agent.ContentBlock{Type: agent.BlockTypeText})
		s.builders = append(s.builders, builder)
		s.slots[event.OutputIndex] = &liveSlot{kind: agent.BlockTypeText, pos: len(s.blocks) - 1}
	case liveFunctionCallItemType:
		partial := &strings.Builder{}
		partial.WriteString(item.Arguments)
		pos := len(s.blocks)
		s.blocks = append(s.blocks, agent.ContentBlock{
			Type: agent.BlockTypeToolCall,
			ID:   liveToolBlockID(item.CallID, item.ID),
			Name: item.Name,
		})
		s.builders = append(s.builders, nil)
		s.slots[event.OutputIndex] = &liveSlot{
			kind:      agent.BlockTypeToolCall,
			pos:       pos,
			partial:   partial,
			callID:    item.CallID,
			itemID:    item.ID,
			name:      item.Name,
			namespace: item.Namespace,
		}
		if item.Namespace != "" {
			s.toolNamespaces[pos] = item.Namespace
		}
	default:
		delete(s.slots, event.OutputIndex)
	}
	return nil
}

func (s *liveStreamState) outputItemDone(data string) error {
	var event liveOutputItemEvent
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	var item liveOutputItem
	if err := json.Unmarshal(event.Item, &item); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	slot, ok := s.slots[event.OutputIndex]
	if !ok {
		if err := s.outputItemAdded(data); err != nil {
			return err
		}
		slot, ok = s.slots[event.OutputIndex]
		if !ok {
			return nil
		}
	}
	slotKind := slot.kind
	if slotKind == agent.BlockTypeThinking && item.Type != "reasoning" {
		return &Error{kind: KindMalformedResponse}
	}
	if slotKind == agent.BlockTypeText && item.Type != "message" {
		return &Error{kind: KindMalformedResponse}
	}
	if slotKind == agent.BlockTypeToolCall && item.Type != liveFunctionCallItemType {
		return &Error{kind: KindMalformedResponse}
	}
	switch slot.kind {
	case agent.BlockTypeThinking:
		text := liveJoinedItemTexts(item)
		if text != "" {
			s.blocks[slot.pos].Thinking = text
		} else if builder := s.builders[slot.pos]; builder != nil {
			s.blocks[slot.pos].Thinking = builder.String()
		}
		delete(s.slots, event.OutputIndex)
	case agent.BlockTypeText:
		var text strings.Builder
		for _, part := range item.Content {
			if part.Type == "refusal" {
				text.WriteString(part.Refusal)
			} else {
				text.WriteString(part.Text)
			}
		}
		if text.Len() > 0 {
			s.blocks[slot.pos].Text = text.String()
		} else if builder := s.builders[slot.pos]; builder != nil {
			s.blocks[slot.pos].Text = builder.String()
		}
		delete(s.slots, event.OutputIndex)
	case agent.BlockTypeToolCall:
		callID := item.CallID
		if callID == "" {
			callID = slot.callID
		}
		itemID := item.ID
		if itemID == "" {
			itemID = slot.itemID
		}
		name := item.Name
		if name == "" {
			name = slot.name
		}
		namespace := item.Namespace
		if namespace == "" {
			namespace = slot.namespace
		}
		arguments := item.Arguments
		if arguments == "" && slot.partial != nil {
			arguments = slot.partial.String()
		}
		if namespace != "" {
			s.toolNamespaces[slot.pos] = namespace
		}
		if arguments == "" {
			arguments = "{}"
		}
		if !isJSONObject(json.RawMessage(arguments)) {
			return &Error{kind: KindMalformedResponse}
		}
		s.blocks[slot.pos].ID = liveToolBlockID(callID, itemID)
		s.blocks[slot.pos].Name = name
		s.blocks[slot.pos].Arguments = json.RawMessage(arguments)
		delete(s.slots, event.OutputIndex)
	}
	return nil
}

func liveJoinedItemTexts(item liveOutputItem) string {
	summary := make([]string, 0, len(item.Summary))
	for _, part := range item.Summary {
		summary = append(summary, part.Text)
	}
	if joined := strings.Join(summary, "\n\n"); strings.TrimSpace(joined) != "" {
		return strings.TrimSuffix(joined, "\n\n")
	}
	content := make([]string, 0, len(item.Content))
	for _, part := range item.Content {
		content = append(content, part.Text)
	}
	joined := strings.Join(content, "\n\n")
	return strings.TrimSuffix(joined, "\n\n")
}

func (s *liveStreamState) addTextDelta(index int, delta string) {
	slot, ok := s.slots[index]
	if !ok || slot.kind != agent.BlockTypeText {
		return
	}
	if builder := s.builders[slot.pos]; builder != nil {
		builder.WriteString(delta)
	}
	if delta != "" && s.onText != nil {
		s.onText(delta)
	}
}

func (s *liveStreamState) addThinkingDelta(index int, delta string) {
	slot, ok := s.slots[index]
	if !ok || slot.kind != agent.BlockTypeThinking {
		return
	}
	if builder := s.builders[slot.pos]; builder != nil {
		builder.WriteString(delta)
	}
	if delta != "" && s.onThinking != nil {
		s.onThinking(delta)
	}
}

func (s *liveStreamState) addArgumentsDelta(index int, delta string) {
	slot, ok := s.slots[index]
	if !ok || slot.kind != agent.BlockTypeToolCall || slot.partial == nil {
		return
	}
	slot.partial.WriteString(delta)
}

func (s *liveStreamState) finalizeArguments(index int, arguments string) {
	slot, ok := s.slots[index]
	if !ok || slot.kind != agent.BlockTypeToolCall || slot.partial == nil {
		return
	}
	slot.partial.Reset()
	slot.partial.WriteString(arguments)
}

type liveDeltaEvent struct {
	OutputIndex int    `json:"output_index"`
	Delta       string `json:"delta"`
}

type liveArgumentsEvent struct {
	OutputIndex int    `json:"output_index"`
	Arguments   string `json:"arguments"`
}

type liveOutputItemEvent struct {
	OutputIndex int             `json:"output_index"`
	Item        json.RawMessage `json:"item"`
}

type liveUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	TotalTokens        int64 `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u *liveUsage) toUsage() agent.Usage {
	var cached int64
	var cacheWrite int64
	if u.InputTokensDetails != nil {
		cached = u.InputTokensDetails.CachedTokens
		cacheWrite = u.InputTokensDetails.CacheWriteTokens
	}
	var reasoning int64
	if u.OutputTokensDetails != nil {
		reasoning = u.OutputTokensDetails.ReasoningTokens
	}
	input := u.InputTokens - cached - cacheWrite
	if input < 0 {
		input = 0
	}
	return agent.Usage{
		Input:       input,
		Output:      u.OutputTokens,
		CacheRead:   cached,
		CacheWrite:  cacheWrite,
		Reasoning:   reasoning,
		TotalTokens: u.TotalTokens,
	}
}

type liveResponseObject struct {
	ID     string     `json:"id"`
	Status string     `json:"status"`
	Model  string     `json:"model"`
	Usage  *liveUsage `json:"usage"`
	Error  *struct {
		Code string `json:"code"`
	} `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

func (s *liveStreamState) completed(data string) error {
	var event struct {
		Response liveResponseObject `json:"response"`
	}
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	resp := event.Response
	if resp.Model != "" && resp.Model != s.model {
		return &Error{kind: KindMalformedResponse}
	}
	switch resp.Status {
	case "", "completed":
	case "incomplete":
		return &Error{kind: KindIncompleteResponse}
	case "failed", "cancelled":
		code := ""
		if resp.Error != nil {
			code = resp.Error.Code
		}
		return &Error{kind: liveStreamErrorKind(code)}
	default:
		return &Error{kind: KindMalformedResponse}
	}
	if resp.Error != nil {
		return &Error{kind: liveStreamErrorKind(resp.Error.Code)}
	}
	s.sawCompleted = true
	if resp.ID != "" {
		s.responseID = resp.ID
	}
	if resp.Usage != nil {
		s.usage = resp.Usage.toUsage()
	}
	return nil
}

func (s *liveStreamState) failed(data string) error {
	var event struct {
		Response struct {
			Error *struct {
				Code string `json:"code"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	code := ""
	if event.Response.Error != nil {
		code = event.Response.Error.Code
	}
	return &Error{kind: liveStreamErrorKind(code)}
}

func (s *liveStreamState) streamError(data string) error {
	var event struct {
		Code  string `json:"code"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return &Error{kind: KindMalformedResponse}
	}
	code := event.Code
	if event.Error != nil && event.Error.Code != "" {
		code = event.Error.Code
	}
	return &Error{kind: liveStreamErrorKind(code)}
}

func (s *liveStreamState) result() (*agent.AssistantMessage, error) {
	for i := range s.blocks {
		switch s.blocks[i].Type {
		case agent.BlockTypeText:
			if s.blocks[i].Text == "" {
				if builder := s.builders[i]; builder != nil {
					s.blocks[i].Text = builder.String()
				}
			}
		case agent.BlockTypeThinking:
			if s.blocks[i].Thinking == "" {
				if builder := s.builders[i]; builder != nil {
					s.blocks[i].Thinking = builder.String()
				}
			}
		case agent.BlockTypeToolCall:
			if len(s.blocks[i].Arguments) == 0 {
				if slot := s.slotForPos(i); slot != nil && slot.partial != nil && slot.partial.Len() > 0 {
					s.blocks[i].Arguments = json.RawMessage(slot.partial.String())
				} else {
					s.blocks[i].Arguments = json.RawMessage("{}")
				}
			}
			if s.blocks[i].Name == "" {
				if slot := s.slotForPos(i); slot != nil {
					s.blocks[i].Name = slot.name
					if s.blocks[i].ID == "|" || s.blocks[i].ID == "" {
						s.blocks[i].ID = liveToolBlockID(slot.callID, slot.itemID)
					}
				}
			}
		}
	}

	content := []agent.ContentBlock{}
	seenCalls := make(map[string]struct{})
	hasText := false
	hasToolCall := false
	for i, block := range s.blocks {
		switch block.Type {
		case agent.BlockTypeText:
			if block.Text == "" {
				continue
			}
			hasText = true
			content = append(content, block)
		case agent.BlockTypeThinking:
			if block.Thinking == "" && block.ThinkingSignature == "" {
				continue
			}
			block.ThinkingSignature = ""
			content = append(content, block)
		case agent.BlockTypeToolCall:
			if namespace := s.toolNamespaces[i]; namespace != "" {
				return nil, &Error{kind: KindMalformedResponse}
			}
			if slot := s.slotForPos(i); slot != nil && slot.namespace != "" {
				return nil, &Error{kind: KindMalformedResponse}
			}
			if block.Name == "" {
				return nil, &Error{kind: KindMalformedResponse}
			}
			if _, ok := s.advertised[block.Name]; !ok {
				return nil, &Error{kind: KindMalformedResponse}
			}
			callID, _ := splitLiveToolCallID(block.ID)
			if callID == "" {
				return nil, &Error{kind: KindMalformedResponse}
			}
			if _, exists := seenCalls[callID]; exists {
				return nil, &Error{kind: KindMalformedResponse}
			}
			seenCalls[callID] = struct{}{}
			if len(block.Arguments) == 0 {
				block.Arguments = json.RawMessage("{}")
			}
			if !isJSONObject(block.Arguments) {
				return nil, &Error{kind: KindMalformedResponse}
			}
			hasToolCall = true
			content = append(content, block)
		default:
			return nil, &Error{kind: KindMalformedResponse}
		}
	}
	if !hasText && !hasToolCall {
		return nil, &Error{kind: KindMalformedResponse}
	}
	stopReason := "stop"
	if hasToolCall {
		stopReason = "toolUse"
	}
	return &agent.AssistantMessage{
		Role:       string(agent.RoleAssistant),
		Content:    content,
		API:        liveStreamAPI,
		Provider:   liveStreamProvider,
		Model:      s.model,
		ResponseID: s.responseID,
		Usage:      s.usage,
		StopReason: stopReason,
		Timestamp:  agent.NowMillis(),
	}, nil
}

func (s *liveStreamState) slotForPos(pos int) *liveSlot {
	for _, slot := range s.slots {
		if slot.pos == pos {
			return slot
		}
	}
	return nil
}

func liveToolBlockID(callID string, itemID string) string {
	if itemID == "" {
		return callID
	}
	if callID == "" {
		return "|" + itemID
	}
	return callID + "|" + itemID
}
