package planinference

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
)

func simulatorAdapter(t *testing.T, defaultModel string) *Adapter {
	t.Helper()
	driver := NewSimulatorDriver(defaultModel)
	adapter, err := New(driver, driver.Catalog(), WithNow(func() time.Time { return fixedNow }), WithSessionProvider(validSessionProvider()))
	if err != nil {
		t.Fatalf("New simulator adapter: %v", err)
	}
	return adapter
}

func TestSimulatorCatalogDeterministic(t *testing.T) {
	driver := NewSimulatorDriver("")
	catalog := driver.Catalog()
	if len(catalog) != 2 || catalog[0].Model != SimulatorSmidrModel || catalog[1].Model != SimulatorCoderModel {
		t.Fatalf("catalog = %+v", catalog)
	}
	driver = NewSimulatorDriver(SimulatorCoderModel)
	if got := len(driver.Catalog()); got != 2 {
		t.Fatalf("duplicate default catalog len = %d", got)
	}
	driver = NewSimulatorDriver("my-plan-model")
	catalog = driver.Catalog()
	if len(catalog) != 3 || catalog[2].Model != "my-plan-model" {
		t.Fatalf("custom catalog = %+v", catalog)
	}
}

func TestSimulatorRootDelegatesOnlyWhenAdvertised(t *testing.T) {
	adapter := simulatorAdapter(t, "")
	var deltas []string
	req := Request{Model: SimulatorSmidrModel, Messages: []*agent.Message{userMessage("build it")}, Tools: []ToolDescriptor{{Type: "function", Name: SimulatorDelegateTool, Parameters: json.RawMessage(`{"type":"object"}`)}}, OnText: func(d string) { deltas = append(deltas, d) }}
	result, err := adapter.Turn(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "Delegating to coder and reviewer." || len(result.ToolCalls) != 2 {
		t.Fatalf("result = %+v", result)
	}
	if result.ToolCalls[0].Name != SimulatorDelegateTool || result.ToolCalls[1].Name != SimulatorDelegateTool {
		t.Fatalf("calls = %+v", result.ToolCalls)
	}
	var coderArgs map[string]string
	if err := json.Unmarshal(result.ToolCalls[0].Arguments, &coderArgs); err != nil || coderArgs["subagent_type"] != "coder" {
		t.Fatalf("coder args = %s %v", result.ToolCalls[0].Arguments, err)
	}
	var reviewerArgs map[string]string
	if err := json.Unmarshal(result.ToolCalls[1].Arguments, &reviewerArgs); err != nil || reviewerArgs["subagent_type"] != "reviewer" {
		t.Fatalf("reviewer args = %s %v", result.ToolCalls[1].Arguments, err)
	}
	if len(deltas) != 1 || deltas[0] != result.Text {
		t.Fatalf("deltas = %v", deltas)
	}
	plain := Request{Model: SimulatorSmidrModel, Messages: []*agent.Message{userMessage("build it")}}
	result, err = adapter.Turn(context.Background(), plain)
	if err != nil || result.Text != "Simulated Smidr response." || len(result.ToolCalls) != 0 {
		t.Fatalf("plain result = %+v %v", result, err)
	}
}

func TestSimulatorCoderCalculatorOnlyWhenAdvertised(t *testing.T) {
	adapter := simulatorAdapter(t, "")
	req := Request{Model: SimulatorCoderModel, Messages: []*agent.Message{userMessage("calculate")}, Tools: []ToolDescriptor{{Type: "function", Name: SimulatorCalculatorTool, Parameters: json.RawMessage(`{"type":"object"}`)}}}
	result, err := adapter.Turn(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ToolCalls) != 1 || result.ToolCalls[0].Name != SimulatorCalculatorTool {
		t.Fatalf("result = %+v", result)
	}
	if string(result.ToolCalls[0].Arguments) != `{"expression":"1+1"}` {
		t.Fatalf("args = %s", result.ToolCalls[0].Arguments)
	}
	plain := Request{Model: SimulatorCoderModel, Messages: []*agent.Message{userMessage("calculate")}}
	result, err = adapter.Turn(context.Background(), plain)
	if err != nil || result.Text != "Simulated coder response." || len(result.ToolCalls) != 0 {
		t.Fatalf("plain result = %+v %v", result, err)
	}
}

func TestSimulatorFinalAfterToolResult(t *testing.T) {
	adapter := simulatorAdapter(t, "")
	req := Request{
		Model: SimulatorCoderModel,
		Tools: []ToolDescriptor{{Type: "function", Name: SimulatorCalculatorTool}},
		Messages: []*agent.Message{
			userMessage("calculate"),
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "sim-calculator-1", Name: SimulatorCalculatorTool, Arguments: json.RawMessage(`{"expression":"1+1"}`)}}}},
			{ToolResult: &agent.ToolResultMessage{ToolCallID: "sim-calculator-1", ToolName: SimulatorCalculatorTool, Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "2"}}}},
		},
	}
	result, err := adapter.Turn(context.Background(), req)
	if err != nil || result.Text != "Simulated coder final response." || len(result.ToolCalls) != 0 {
		t.Fatalf("result = %+v %v", result, err)
	}
}

func TestSimulatorRootFinalAfterDelegateResult(t *testing.T) {
	adapter := simulatorAdapter(t, "")
	req := Request{
		Model: SimulatorSmidrModel,
		Tools: []ToolDescriptor{{Type: "function", Name: SimulatorDelegateTool}},
		Messages: []*agent.Message{
			userMessage("build it"),
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "sim-delegate-coder", Name: SimulatorDelegateTool, Arguments: json.RawMessage(`{"subagent_type":"coder"}`)}}}},
			{ToolResult: &agent.ToolResultMessage{ToolCallID: "sim-delegate-coder", ToolName: SimulatorDelegateTool, Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "done"}}}},
		},
	}
	result, err := adapter.Turn(context.Background(), req)
	if err != nil || result.Text != "Simulated Smidr final response." || len(result.ToolCalls) != 0 {
		t.Fatalf("result = %+v %v", result, err)
	}
}

func TestSimulatorSecondUserTurnDelegatesAgain(t *testing.T) {
	adapter := simulatorAdapter(t, "")
	req := Request{
		Model: SimulatorSmidrModel,
		Tools: []ToolDescriptor{{Type: "function", Name: SimulatorDelegateTool}},
		Messages: []*agent.Message{
			userMessage("build it"),
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "sim-delegate-coder", Name: SimulatorDelegateTool, Arguments: json.RawMessage(`{"subagent_type":"coder"}`)}}}},
			{ToolResult: &agent.ToolResultMessage{ToolCallID: "sim-delegate-coder", ToolName: SimulatorDelegateTool, Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "done"}}}},
			userMessage("build something else"),
		},
	}
	result, err := adapter.Turn(context.Background(), req)
	if err != nil || len(result.ToolCalls) != 2 || result.Text != "Delegating to coder and reviewer." {
		t.Fatalf("second user turn result = %+v %v", result, err)
	}
}

func TestSimulatorCoderSecondUserTurnCalculatesAgain(t *testing.T) {
	adapter := simulatorAdapter(t, "")
	req := Request{
		Model: SimulatorCoderModel,
		Tools: []ToolDescriptor{{Type: "function", Name: SimulatorCalculatorTool}},
		Messages: []*agent.Message{
			userMessage("calculate"),
			{Assistant: &agent.AssistantMessage{Content: []agent.ContentBlock{{Type: agent.BlockTypeToolCall, ID: "sim-calculator-1", Name: SimulatorCalculatorTool, Arguments: json.RawMessage(`{"expression":"1+1"}`)}}}},
			{ToolResult: &agent.ToolResultMessage{ToolCallID: "sim-calculator-1", ToolName: SimulatorCalculatorTool, Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: "2"}}}},
			userMessage("calculate again"),
		},
	}
	result, err := adapter.Turn(context.Background(), req)
	if err != nil || len(result.ToolCalls) != 1 || result.ToolCalls[0].Name != SimulatorCalculatorTool {
		t.Fatalf("second user turn result = %+v %v", result, err)
	}
}

func TestSimulatorUnknownModelAndCustomDefault(t *testing.T) {
	adapter := simulatorAdapter(t, "my-plan-model")
	req := Request{Model: "unknown-model", Messages: []*agent.Message{userMessage("hi")}}
	if _, err := adapter.Turn(context.Background(), req); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("err = %v", err)
	}
	req.Model = "my-plan-model"
	result, err := adapter.Turn(context.Background(), req)
	if err != nil || result.Text != "Simulated Smidr response." {
		t.Fatalf("custom default result = %+v %v", result, err)
	}
	driver := NewSimulatorDriver("")
	if _, err := driver.StreamTurn(context.Background(), &agent.TurnRequest{Model: "unknown"}, nil, nil); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("driver err = %v", err)
	}
	if _, err := driver.StreamTurn(nil, &agent.TurnRequest{Model: SimulatorSmidrModel}, nil, nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil ctx err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := driver.StreamTurn(ctx, &agent.TurnRequest{Model: SimulatorSmidrModel}, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled err = %v", err)
	}
}
