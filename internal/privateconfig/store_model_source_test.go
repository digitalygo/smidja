package privateconfig

import (
	"encoding/json"
	"testing"
)

func TestAgentModelSourceValidation(t *testing.T) {
	for _, payload := range []string{
		`{"name":"Team","agents":[{"name":"Lead","instructions":"Work","model":"simulated-smidr","model_source":"chatgpt_plan"}]}`,
		`{"name":"Team","agents":[{"name":"Lead","instructions":"Work","model":"vendor/model","model_source":"project"}]}`,
		`{"name":"Team","agents":[{"name":"Lead","instructions":"Work","model":"vendor/model"}]}`,
	} {
		s := openTest(t)
		change := Change{Action: "create", ID: "private:team", Kind: "team", Payload: json.RawMessage(payload)}
		entity, err := s.ApplyOwner(change)
		if err != nil {
			t.Fatal(payload, err)
		}
		if entity.Revision != 1 {
			t.Fatal(entity)
		}
	}
	for _, source := range []string{"unknown", "ChatGPT_Plan", " chatgpt_plan", "chatgpt_plan "} {
		fresh := openTest(t)
		payload, _ := json.Marshal(Team{Name: "Team", Agents: []Agent{{Name: "Lead", Instructions: "Work", Model: "simulated-smidr", ModelSource: source}}})
		change := Change{Action: "create", ID: "private:team", Kind: "team", Payload: payload}
		if _, err := fresh.ApplyOwner(change); err == nil {
			t.Fatalf("source %q accepted", source)
		}
		if len(fresh.List("team", true)) != 0 {
			t.Fatal("invalid source persisted")
		}
	}
	if (Agent{}).EffectiveModelSource() != "project" || (Agent{ModelSource: "chatgpt_plan"}).EffectiveModelSource() != "chatgpt_plan" {
		t.Fatal("effective source")
	}
}
