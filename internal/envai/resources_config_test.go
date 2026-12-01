package envai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAgentInputConfigOmitempty(t *testing.T) {
	ordinary := AgentInput{Name: "smidja_ns_a0", SystemPrompt: "work", Model: "vendor/root", Mode: "primary"}
	raw, err := json.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "\"config\"") || strings.Contains(string(raw), "\"permissions\"") {
		t.Fatal(string(raw))
	}
	granted := AgentInput{Name: "smidja_ns_a0", SystemPrompt: "work", Mode: "primary", Permissions: map[string]bool{"calculator": true}}
	raw, err = json.Marshal(granted)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\"permissions\":{\"calculator\":true}") {
		t.Fatal(string(raw))
	}
	plan := AgentInput{Name: "smidja_ns_a1", SystemPrompt: "work", Mode: "subagent", Config: map[string]any{PlanModelConfigKey: "simulated-coder"}}
	raw, err = json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\"config\":{\"smidja_plan_model\":\"simulated-coder\"}") {
		t.Fatal(string(raw))
	}
	if strings.Contains(string(raw), "\"model\"") {
		t.Fatal(string(raw))
	}
}

func TestAgentDefinitionConfigEcho(t *testing.T) {
	var def AgentDefinition
	if err := json.Unmarshal([]byte(`{"id":"agent-1","name":"smidja_ns_a1","system_prompt":"work","mode":"subagent","config":{"smidja_plan_model":"simulated-coder"},"permissions":{"calculator":true}}`), &def); err != nil {
		t.Fatal(err)
	}
	if def.ID != "agent-1" {
		t.Fatal(def)
	}
	if def.Config["smidja_plan_model"] != "simulated-coder" {
		t.Fatal(def)
	}
	if len(def.Permissions) != 1 || !def.Permissions["calculator"] {
		t.Fatal(def)
	}
	var ordinary AgentDefinition
	if err := json.Unmarshal([]byte(`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","model":"vendor/root"}`), &ordinary); err != nil {
		t.Fatal(err)
	}
	if ordinary.Config != nil || ordinary.Permissions != nil || ordinary.Model != "vendor/root" {
		t.Fatal(ordinary)
	}
	if PlanModelConfigKey != "smidja_plan_model" {
		t.Fatal(PlanModelConfigKey)
	}
}

func TestAgentDefinitionEmptyArrayMaps(t *testing.T) {
	for _, tt := range []struct {
		name           string
		payload        string
		permissionsNil bool
		configNil      bool
		permissions    map[string]bool
		config         map[string]any
	}{
		{name: "empty arrays", payload: `{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","model":"vendor/root","permissions":[],"config":[]}`, permissionsNil: true, configNil: true},
		{name: "empty objects", payload: `{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","permissions":{},"config":{}}`, permissions: map[string]bool{}, config: map[string]any{}},
		{name: "null", payload: `{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","permissions":null,"config":null}`, permissionsNil: true, configNil: true},
		{name: "missing", payload: `{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary"}`, permissionsNil: true, configNil: true},
		{name: "empty permissions with plan config", payload: `{"id":"agent-1","name":"smidja_ns_a1","system_prompt":"work","mode":"subagent","model":null,"permissions":[],"config":{"smidja_plan_model":"simulated-coder"}}`, permissionsNil: true, config: map[string]any{"smidja_plan_model": "simulated-coder"}},
		{name: "empty config with permissions", payload: `{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","permissions":{"calculator":true},"config":[]}`, permissions: map[string]bool{"calculator": true}, configNil: true},
		{name: "typed maps", payload: `{"id":"agent-1","name":"smidja_ns_a1","system_prompt":"work","mode":"subagent","permissions":{"calculator":true},"config":{"smidja_plan_model":"simulated-coder"}}`, permissions: map[string]bool{"calculator": true}, config: map[string]any{"smidja_plan_model": "simulated-coder"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var def AgentDefinition
			if err := json.Unmarshal([]byte(tt.payload), &def); err != nil {
				t.Fatal(err)
			}
			if def.ID == "" || def.Name == "" || def.SystemPrompt != "work" || def.Mode == "" {
				t.Fatal(def)
			}
			if tt.permissionsNil && def.Permissions != nil {
				t.Fatal(def)
			}
			if tt.configNil && def.Config != nil {
				t.Fatal(def)
			}
			if tt.permissions != nil && (len(def.Permissions) != len(tt.permissions) || def.Permissions["calculator"] != tt.permissions["calculator"]) {
				t.Fatal(def)
			}
			if tt.permissions != nil && def.Permissions == nil {
				t.Fatal(def)
			}
			if tt.config != nil && (len(def.Config) != len(tt.config) || def.Config["smidja_plan_model"] != tt.config["smidja_plan_model"]) {
				t.Fatal(def)
			}
			if tt.config != nil && def.Config == nil {
				t.Fatal(def)
			}
		})
	}
	for _, payload := range []string{
		`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","permissions":[true]}`,
		`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","config":["x"]}`,
		`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","permissions":"x"}`,
		`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","config":"x"}`,
		`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","permissions":{"calculator":"yes"}}`,
		`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","permissions":1}`,
		`{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","config":1}`,
	} {
		var def AgentDefinition
		if err := json.Unmarshal([]byte(payload), &def); err == nil {
			t.Fatal(payload)
		}
	}
	null := AgentDefinition{ID: "agent-0"}
	if err := json.Unmarshal([]byte(`null`), &null); err != nil || null.ID != "agent-0" {
		t.Fatal(null, err)
	}
}

func TestCreateAgentLaravelEmptyMaps(t *testing.T) {
	for _, tt := range []struct {
		name    string
		payload string
		input   AgentInput
		model   string
		config  string
	}{
		{name: "ordinary", payload: `{"data":{"id":"agent-0","name":"smidja_ns_a0","system_prompt":"work","mode":"primary","model":"vendor/root","permissions":[],"config":[]}}`, input: AgentInput{Name: "smidja_ns_a0", SystemPrompt: "work", Model: "vendor/root", Mode: "primary"}, model: "vendor/root"},
		{name: "plan", payload: `{"data":{"id":"agent-1","name":"smidja_ns_a1","system_prompt":"work","mode":"subagent","model":null,"permissions":[],"config":{"smidja_plan_model":"simulated-coder"}}}`, input: AgentInput{Name: "smidja_ns_a1", SystemPrompt: "work", Mode: "subagent", Config: map[string]any{PlanModelConfigKey: "simulated-coder"}}, model: "", config: "simulated-coder"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/agents" {
					t.Error(r.URL.Path)
				}
				fmt.Fprint(w, tt.payload)
			})
			agent, err := c.CreateAgent(context.Background(), tt.input)
			if err != nil {
				t.Fatal(err)
			}
			if agent.Model != tt.model || agent.Permissions != nil {
				t.Fatal(agent)
			}
			if tt.config == "" && agent.Config != nil {
				t.Fatal(agent)
			}
			if tt.config != "" && agent.Config[PlanModelConfigKey] != tt.config {
				t.Fatal(agent)
			}
		})
	}
}
