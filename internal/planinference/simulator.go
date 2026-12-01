package planinference

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/digitalygo/smidja/internal/agent"
)

const (
	SimulatorSmidrModel     = "simulated-smidr"
	SimulatorCoderModel     = "simulated-coder"
	SimulatorDelegateTool   = "delegate_task"
	SimulatorCalculatorTool = "calculator"
)

type SimulatorDriver struct {
	defaultModel string
}

func NewSimulatorDriver(defaultModel string) *SimulatorDriver {
	return &SimulatorDriver{defaultModel: strings.TrimSpace(defaultModel)}
}

func (d *SimulatorDriver) Catalog() []CatalogEntry {
	seen := map[string]bool{}
	var entries []CatalogEntry
	for _, model := range []string{SimulatorSmidrModel, SimulatorCoderModel, d.defaultModel} {
		if model == "" || seen[model] {
			continue
		}
		seen[model] = true
		entries = append(entries, CatalogEntry{Model: model})
	}
	return entries
}

func (d *SimulatorDriver) StreamTurn(ctx context.Context, req *agent.TurnRequest, onText func(string), _ func(string)) (*agent.AssistantMessage, error) {
	if ctx == nil || req == nil {
		return nil, &Error{kind: KindInvalidRequest}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !d.allows(req.Model) {
		return nil, &Error{kind: KindModelUnavailable}
	}
	advertised := make(map[string]bool, len(req.Tools))
	for _, tool := range req.Tools {
		if tool != nil {
			advertised[tool.Name()] = true
		}
	}
	hasPriorTool := false
	start := 0
	for index, message := range req.Messages {
		if message != nil && message.User != nil {
			start = index + 1
		}
	}
	for _, message := range req.Messages[start:] {
		if message == nil {
			continue
		}
		if message.ToolResult != nil {
			hasPriorTool = true
		}
		if message.Assistant != nil {
			for _, block := range message.Assistant.Content {
				if block.Type == agent.BlockTypeToolCall {
					hasPriorTool = true
				}
			}
		}
	}
	if req.Model == SimulatorCoderModel {
		return simulatorCoderTurn(req, advertised, hasPriorTool, onText), nil
	}
	return simulatorSmidrTurn(req, advertised, hasPriorTool, onText), nil
}

func (d *SimulatorDriver) allows(model string) bool {
	if model == SimulatorSmidrModel || model == SimulatorCoderModel {
		return true
	}
	return d != nil && d.defaultModel != "" && model == d.defaultModel
}

func simulatorSmidrTurn(req *agent.TurnRequest, advertised map[string]bool, hasPriorTool bool, onText func(string)) *agent.AssistantMessage {
	if advertised[SimulatorDelegateTool] && !hasPriorTool {
		text := "Delegating to coder and reviewer."
		emitText(onText, text)
		return &agent.AssistantMessage{
			Role:       string(agent.RoleAssistant),
			StopReason: "toolUse",
			ResponseID: "sim-smidr-delegate",
			Usage:      agent.Usage{Input: 1, Output: 1, TotalTokens: 2},
			Content: []agent.ContentBlock{
				{Type: agent.BlockTypeText, Text: text},
				{Type: agent.BlockTypeToolCall, ID: "sim-delegate-coder", Name: SimulatorDelegateTool, Arguments: json.RawMessage(`{"subagent_type":"coder","description":"Simulated coding","prompt":"Write the benign simulated example."}`)},
				{Type: agent.BlockTypeToolCall, ID: "sim-delegate-reviewer", Name: SimulatorDelegateTool, Arguments: json.RawMessage(`{"subagent_type":"reviewer","description":"Simulated review","prompt":"Review the benign simulated example."}`)},
			},
		}
	}
	text := "Simulated Smidr response."
	if hasPriorTool {
		text = "Simulated Smidr final response."
	}
	emitText(onText, text)
	return &agent.AssistantMessage{
		Role:       string(agent.RoleAssistant),
		StopReason: "stop",
		ResponseID: "sim-smidr-1",
		Usage:      agent.Usage{Input: 1, Output: 1, TotalTokens: 2},
		Content:    []agent.ContentBlock{{Type: agent.BlockTypeText, Text: text}},
	}
}

func simulatorCoderTurn(req *agent.TurnRequest, advertised map[string]bool, hasPriorTool bool, onText func(string)) *agent.AssistantMessage {
	if advertised[SimulatorCalculatorTool] && !hasPriorTool {
		text := "Simulated coder calculating."
		emitText(onText, text)
		return &agent.AssistantMessage{
			Role:       string(agent.RoleAssistant),
			StopReason: "toolUse",
			ResponseID: "sim-coder-calc",
			Usage:      agent.Usage{Input: 1, Output: 1, TotalTokens: 2},
			Content: []agent.ContentBlock{
				{Type: agent.BlockTypeText, Text: text},
				{Type: agent.BlockTypeToolCall, ID: "sim-calculator-1", Name: SimulatorCalculatorTool, Arguments: json.RawMessage(`{"expression":"1+1"}`)},
			},
		}
	}
	text := "Simulated coder response."
	if hasPriorTool {
		text = "Simulated coder final response."
	}
	emitText(onText, text)
	return &agent.AssistantMessage{
		Role:       string(agent.RoleAssistant),
		StopReason: "stop",
		ResponseID: "sim-coder-1",
		Usage:      agent.Usage{Input: 1, Output: 1, TotalTokens: 2},
		Content:    []agent.ContentBlock{{Type: agent.BlockTypeText, Text: text}},
	}
}

func emitText(onText func(string), text string) {
	if onText != nil {
		onText(text)
	}
}
