package planinference

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/digitalygo/smidja/internal/agent"
)

type livePayload struct {
	Model        string            `json:"model"`
	Instructions string            `json:"instructions,omitempty"`
	Input        []json.RawMessage `json:"input"`
	Stream       bool              `json:"stream"`
	Store        bool              `json:"store"`
}

type liveFunctionTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type liveAdditionalToolsItem struct {
	Type  string             `json:"type"`
	Role  string             `json:"role"`
	Tools []liveFunctionTool `json:"tools"`
}

type liveInputItem struct {
	Type      string `json:"type"`
	Role      string `json:"role,omitempty"`
	Status    string `json:"status,omitempty"`
	ID        string `json:"id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
	Content   any    `json:"content,omitempty"`
}

type liveInputTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type liveOutputTextContent struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
}

func buildLivePayload(req *agent.TurnRequest, descriptors []ToolDescriptor) ([]byte, error) {
	input, err := buildLiveInput(req, descriptors)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(livePayload{
		Model:        req.Model,
		Instructions: req.System,
		Input:        input,
		Stream:       true,
		Store:        false,
	})
	if err != nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	return payload, nil
}

func buildLiveInput(req *agent.TurnRequest, descriptors []ToolDescriptor) ([]json.RawMessage, error) {
	items := []json.RawMessage{}
	if len(descriptors) > 0 {
		item, err := marshalLiveItem(liveAdditionalToolsItem{
			Type:  "additional_tools",
			Role:  liveAdditionalToolsRole,
			Tools: liveFunctionTools(descriptors),
		})
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	messageItems := 0
	for _, message := range req.Messages {
		converted, err := liveMessageItems(message)
		if err != nil {
			return nil, err
		}
		items = append(items, converted...)
		messageItems += len(converted)
	}
	if messageItems == 0 {
		return nil, &Error{kind: KindInvalidRequest}
	}
	return items, nil
}

func liveFunctionTools(descriptors []ToolDescriptor) []liveFunctionTool {
	tools := make([]liveFunctionTool, 0, len(descriptors))
	for _, descriptor := range descriptors {
		parameters := descriptor.Parameters
		if len(parameters) == 0 {
			parameters = json.RawMessage(liveDefaultToolSchema)
		}
		tools = append(tools, liveFunctionTool{
			Type:        "function",
			Name:        descriptor.Name,
			Description: descriptor.Description,
			Parameters:  parameters,
		})
	}
	return tools
}

func liveToolDescriptors(tools []agent.Tool) ([]ToolDescriptor, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	descriptors := make([]ToolDescriptor, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			return nil, &Error{kind: KindInvalidRequest}
		}
		name := tool.Name()
		if !validLiveToolName(name) {
			return nil, &Error{kind: KindInvalidRequest}
		}
		schema := tool.Schema()
		if len(bytes.TrimSpace(schema)) == 0 {
			schema = json.RawMessage(liveDefaultToolSchema)
		} else if !isJSONObject(schema) {
			return nil, &Error{kind: KindInvalidRequest}
		}
		descriptors = append(descriptors, ToolDescriptor{
			Type:        "function",
			Name:        name,
			Description: tool.Description(),
			Parameters:  schema,
		})
	}
	return descriptors, nil
}

func validLiveToolName(name string) bool {
	if name == "" || len(name) > liveMaxToolNameBytes {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func liveMessageItems(message *agent.Message) ([]json.RawMessage, error) {
	if message == nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	variants := 0
	if message.User != nil {
		variants++
	}
	if message.Assistant != nil {
		variants++
	}
	if message.ToolResult != nil {
		variants++
	}
	if variants != 1 {
		return nil, &Error{kind: KindInvalidRequest}
	}
	switch {
	case message.User != nil:
		return liveUserItems(message.User)
	case message.Assistant != nil:
		return liveAssistantItems(message.Assistant)
	default:
		item, err := liveToolResultItem(message.ToolResult)
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{item}, nil
	}
}

func liveUserItems(user *agent.UserMessage) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(user.Content)
	if len(trimmed) == 0 {
		return nil, &Error{kind: KindInvalidRequest}
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, &Error{kind: KindInvalidRequest}
		}
		item, err := marshalLiveItem(liveInputItem{
			Type:    "message",
			Role:    string(agent.RoleUser),
			Content: []liveInputTextContent{{Type: "input_text", Text: text}},
		})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{item}, nil
	case '[':
		var blocks []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err != nil || len(blocks) == 0 {
			return nil, &Error{kind: KindInvalidRequest}
		}
		content := make([]liveInputTextContent, 0, len(blocks))
		for _, block := range blocks {
			if block.Type != agent.BlockTypeText || block.Text == nil {
				return nil, &Error{kind: KindInvalidRequest}
			}
			content = append(content, liveInputTextContent{Type: "input_text", Text: *block.Text})
		}
		item, err := marshalLiveItem(liveInputItem{
			Type:    "message",
			Role:    string(agent.RoleUser),
			Content: content,
		})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{item}, nil
	default:
		return nil, &Error{kind: KindInvalidRequest}
	}
}

func liveAssistantItems(assistant *agent.AssistantMessage) ([]json.RawMessage, error) {
	items := []json.RawMessage{}
	for _, block := range assistant.Content {
		switch block.Type {
		case agent.BlockTypeText:
			item, err := marshalLiveItem(liveInputItem{
				Type:   "message",
				Role:   string(agent.RoleAssistant),
				Status: "completed",
				Content: []liveOutputTextContent{{
					Type:        "output_text",
					Text:        block.Text,
					Annotations: []any{},
				}},
			})
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		case agent.BlockTypeThinking:
			continue
		case agent.BlockTypeToolCall:
			callID, itemID := splitLiveToolCallID(block.ID)
			if callID == "" {
				return nil, &Error{kind: KindInvalidRequest}
			}
			if itemID != "" && !strings.HasPrefix(itemID, "fc_") {
				itemID = ""
			}
			arguments := strings.TrimSpace(string(block.Arguments))
			if arguments == "" {
				arguments = "{}"
			}
			if !isJSONObject(json.RawMessage(arguments)) {
				return nil, &Error{kind: KindInvalidRequest}
			}
			item, err := marshalLiveItem(liveInputItem{
				Type:      liveFunctionCallItemType,
				ID:        itemID,
				CallID:    callID,
				Name:      block.Name,
				Arguments: arguments,
			})
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		default:
			return nil, &Error{kind: KindInvalidRequest}
		}
	}
	return items, nil
}

func liveToolResultItem(result *agent.ToolResultMessage) (json.RawMessage, error) {
	callID, _ := splitLiveToolCallID(result.ToolCallID)
	if callID == "" {
		return nil, &Error{kind: KindInvalidRequest}
	}
	var output strings.Builder
	first := true
	for _, block := range result.Content {
		if block.Type != agent.BlockTypeText {
			return nil, &Error{kind: KindInvalidRequest}
		}
		if !first {
			output.WriteString("\n")
		}
		first = false
		output.WriteString(block.Text)
	}
	text := output.String()
	if text == "" {
		text = liveEmptyToolOutput
	}
	return marshalLiveItem(liveInputItem{
		Type:   "function_call_output",
		CallID: callID,
		Output: text,
	})
}

func splitLiveToolCallID(id string) (string, string) {
	callID, itemID, found := strings.Cut(id, "|")
	if !found {
		return id, ""
	}
	return callID, itemID
}

func marshalLiveItem(item any) (json.RawMessage, error) {
	raw, err := json.Marshal(item)
	if err != nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	return raw, nil
}
