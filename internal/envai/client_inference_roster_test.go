package envai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/planinference"
)

func TestParseDelegateRoster(t *testing.T) {
	system := "instructions\n\nSmidja Lid routing metadata: delegate_task resolves subagent_type by the exact agent_name, not the role label. Use this mapping for delegation: [{\"role\":\"coder\",\"agent_name\":\"smidja_ns_a1\"},{\"role\":\"reviewer\",\"agent_name\":\"smidja_ns_a2\"}]"
	roster := parseDelegateRoster(system)
	if roster["coder"] != "smidja_ns_a1" || roster["reviewer"] != "smidja_ns_a2" || len(roster) != 2 {
		t.Fatal(roster)
	}
	if parseDelegateRoster("no mapping here") != nil {
		t.Fatal("missing marker must be nil")
	}
	if parseDelegateRoster("Use this mapping for delegation: not-json") != nil {
		t.Fatal("malformed must be nil")
	}
	if parseDelegateRoster("Use this mapping for delegation: [{\"role\":\"coder\",\"agent_name\":\"bad name\"}]") != nil {
		t.Fatal("invalid agent name must be nil")
	}
	if parseDelegateRoster("Use this mapping for delegation: [{\"role\":\"coder\",\"agent_name\":\"smidja_ns_a1\"},{\"role\":\"coder\",\"agent_name\":\"smidja_ns_a9\"}]") != nil {
		t.Fatal("duplicate role must be nil")
	}
}

func TestRewriteDelegateToolCalls(t *testing.T) {
	roster := map[string]string{"coder": "smidja_ns_a1", "reviewer": "smidja_ns_a2"}
	calls := []planinference.ToolCall{
		{ID: "c1", CallID: "c1", Name: "delegate_task", Arguments: json.RawMessage(`{"subagent_type":"coder","description":"code","prompt":"do it"}`)},
		{ID: "c2", CallID: "c2", Name: planinference.SimulatorCalculatorTool, Arguments: json.RawMessage(`{"expression":"1+1"}`)},
		{ID: "c3", CallID: "c3", Name: "delegate_task", Arguments: json.RawMessage(`{"subagent_type":"unknown","description":"x","prompt":"y"}`)},
		{ID: "c4", CallID: "c4", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
	}
	out := rewriteDelegateToolCalls(calls, roster)
	var args map[string]any
	if err := json.Unmarshal(out[0].Arguments, &args); err != nil || args["subagent_type"] != "smidja_ns_a1" || args["description"] != "code" || args["prompt"] != "do it" {
		t.Fatal(string(out[0].Arguments))
	}
	if string(out[1].Arguments) != `{"expression":"1+1"}` {
		t.Fatal(string(out[1].Arguments))
	}
	if err := json.Unmarshal(out[2].Arguments, &args); err != nil || args["subagent_type"] != "unknown" {
		t.Fatal(string(out[2].Arguments))
	}
	if string(out[3].Arguments) != `{"path":"a.go"}` {
		t.Fatal(string(out[3].Arguments))
	}
	if !json.Valid(out[0].Arguments) || strings.Contains(string(out[0].Arguments), "coder\"") {
		t.Fatal(string(out[0].Arguments))
	}
	unchanged := rewriteDelegateToolCalls(calls, nil)
	if string(unchanged[0].Arguments) != string(calls[0].Arguments) {
		t.Fatal("nil roster must not rewrite")
	}
	bad := []planinference.ToolCall{{ID: "b", CallID: "b", Name: "delegate_task", Arguments: json.RawMessage(`not-json`)}}
	if string(rewriteDelegateToolCalls(bad, roster)[0].Arguments) != `not-json` {
		t.Fatal("malformed arguments must be preserved")
	}
	injected := []planinference.ToolCall{{ID: "i", CallID: "i", Name: "delegate_task", Arguments: json.RawMessage(`{"subagent_type":"coder","description":"x","prompt":"\"; rm -rf /; echo"}`)}}
	outInjected := rewriteDelegateToolCalls(injected, roster)
	if !json.Valid(outInjected[0].Arguments) {
		t.Fatal(string(outInjected[0].Arguments))
	}
	var injectedArgs map[string]any
	if err := json.Unmarshal(outInjected[0].Arguments, &injectedArgs); err != nil || injectedArgs["subagent_type"] != "smidja_ns_a1" || injectedArgs["prompt"] != `"; rm -rf /; echo` {
		t.Fatal(string(outInjected[0].Arguments))
	}
}
