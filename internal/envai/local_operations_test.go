package envai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func localOperationsFixture(t *testing.T, features string, handler http.HandlerFunc) *Client {
	t.Helper()
	return fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			fmt.Fprintf(w, `{"protocol_version":3,"contract_version":3,"features":[%s]}`, features)
			return
		}
		handler(w, r)
	})
}

func TestGetTeamAndAgentMetadata(t *testing.T) {
	var seen []string
	c := localOperationsFixture(t, `"local_first_operations"`, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/teams/team-1":
			if r.Body != nil {
				var probe struct{}
				_ = json.NewDecoder(r.Body).Decode(&probe)
			}
			fmt.Fprint(w, `{"data":{"id":"team-1","name":"smidja_0123456789abcdef_team","description":"","orchestrator_id":"agent-0","members":[{"agent_definition_id":"agent-1","name":"smidja_0123456789abcdef_a1","position":1,"role":"coder"}],"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}}`)
		case "/api/v1/agents/agent-1":
			fmt.Fprint(w, `{"data":{"id":"agent-1","project_id":"project-1","created_by_user_id":"user-1","name":"smidja_0123456789abcdef_a1","description":"","system_prompt":"work","model":"","mode":"subagent","tools_enabled":[{"name":"calculator"}],"external_tools_enabled":[{"name":"read"}],"permissions":[],"can_write_knowledge":false,"can_write_skills":false,"config":{"source":"client","client_model":"local/model"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}}`)
		default:
			t.Error(r.URL)
			w.WriteHeader(404)
		}
	})
	ctx := context.Background()
	team, err := c.GetTeam(ctx, "team-1")
	if err != nil {
		t.Fatal(err)
	}
	if team.ID != "team-1" || team.OrchestratorID != "agent-0" || len(team.Members) != 1 || team.Members[0].Role != "coder" {
		t.Fatalf("%+v", team)
	}
	agent, err := c.GetAgent(ctx, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if agent.ID != "agent-1" || agent.Name != "smidja_0123456789abcdef_a1" || agent.Model != "" || len(agent.ToolsEnabled) != 1 || agent.ToolsEnabled[0].Name != "calculator" || len(agent.ExternalToolsEnabled) != 1 || agent.ExternalToolsEnabled[0].Name != "read" {
		t.Fatalf("%+v", agent)
	}
	if team.Members[0].Name != "smidja_0123456789abcdef_a1" || team.Members[0].Role != "coder" {
		t.Fatalf("member wire identity %+v", team.Members[0])
	}
	if agent.Config["source"] != "client" || agent.Config["client_model"] != "local/model" {
		t.Fatalf("config %+v", agent.Config)
	}
	joined := strings.Join(seen, ",")
	if !strings.Contains(joined, "GET /api/v1/teams/team-1") || !strings.Contains(joined, "GET /api/v1/agents/agent-1") {
		t.Fatalf("requests %v", seen)
	}
}

func TestGetTeamIdentityMismatchFailsClosed(t *testing.T) {
	c := localOperationsFixture(t, `"local_first_operations"`, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"other-team"}}`)
	})
	if _, err := c.GetTeam(context.Background(), "team-1"); err == nil {
		t.Fatal("expected identity mismatch error")
	}
	c2 := localOperationsFixture(t, `"local_first_operations"`, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"other-agent"}}`)
	})
	if _, err := c2.GetAgent(context.Background(), "agent-1"); err == nil {
		t.Fatal("expected agent identity mismatch error")
	}
}

func TestLocalOperationAssignmentAndTurn(t *testing.T) {
	var bodies []LocalOperationInput
	var rawBodies []map[string]json.RawMessage
	c := localOperationsFixture(t, `"local_first_operations"`, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/atp/v3/chats/chat/local-operations" || r.Method != http.MethodPost {
			t.Error(r.Method, r.URL)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatal(err)
		}
		rawBodies = append(rawBodies, raw)
		var input LocalOperationInput
		if err := json.NewDecoder(bytes.NewReader(data)).Decode(&input); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, input)
		if input.Tool == "delegate_task" {
			fmt.Fprint(w, `{"status":"client_assignment","agent":"smidja_0123456789abcdef_a1","model":"local/model","source":"client"}`)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"status":"accepted","turn_id":"turn-1"}`)
	})
	ctx := context.Background()
	result, status, err := c.LocalOperation(ctx, "chat", LocalOperationInput{Tool: "delegate_task", Arguments: json.RawMessage(`{"description":"Fix bug","prompt":"Fix it","subagent_type":"smidja_0123456789abcdef_a1"}`), ExpectedSource: "client", ExpectedModel: "local/model"})
	if err != nil || status != 200 || result.Status != "client_assignment" || result.Agent != "smidja_0123456789abcdef_a1" || result.Model != "local/model" || result.Source != "client" {
		t.Fatalf("%+v %d %v", result, status, err)
	}
	result, status, err = c.LocalOperation(ctx, "chat", LocalOperationInput{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"}`)})
	if err != nil || status != 202 || result.TurnID != "turn-1" || result.Status != "accepted" {
		t.Fatalf("%+v %d %v", result, status, err)
	}
	result, status, err = c.LocalOperation(ctx, "chat", LocalOperationInput{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"}`), Member: "smidja_0123456789abcdef_a1"})
	if err != nil || status != 202 || result.TurnID != "turn-1" {
		t.Fatalf("child op %+v %d %v", result, status, err)
	}
	if len(bodies) != 3 || bodies[0].Tool != "delegate_task" || bodies[1].Tool != "wiki_read" || bodies[2].Tool != "wiki_read" {
		t.Fatalf("%+v", bodies)
	}
	if len(rawBodies[0]) != 4 {
		t.Fatalf("delegate body keys %v", rawBodies[0])
	}
	var delegatePins struct {
		ExpectedSource string `json:"expected_source"`
		ExpectedModel  string `json:"expected_model"`
	}
	if err := json.Unmarshal(mustRawJSON(t, rawBodies[0]), &delegatePins); err != nil {
		t.Fatal(err)
	}
	if delegatePins.ExpectedSource != "client" || delegatePins.ExpectedModel != "local/model" {
		t.Fatalf("pins %+v", delegatePins)
	}
	if _, present := rawBodies[0]["member"]; present {
		t.Fatal("delegate body must not carry member")
	}
	if len(rawBodies[1]) != 2 {
		t.Fatalf("root body keys %v", rawBodies[1])
	}
	var childBody struct {
		Member string `json:"member"`
	}
	if err := json.Unmarshal(mustRawJSON(t, rawBodies[2]), &childBody); err != nil {
		t.Fatal(err)
	}
	if childBody.Member != "smidja_0123456789abcdef_a1" || len(rawBodies[2]) != 3 {
		t.Fatalf("child body %+v keys=%v", childBody, rawBodies[2])
	}
}

func mustRawJSON(t *testing.T, raw map[string]json.RawMessage) []byte {
	t.Helper()
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLocalOperationFailClosed(t *testing.T) {
	ctx := context.Background()
	posts := 0
	c := localOperationsFixture(t, `"strict_model"`, func(w http.ResponseWriter, r *http.Request) {
		posts++
		fmt.Fprint(w, `{}`)
	})
	_, _, err := c.LocalOperation(ctx, "chat", LocalOperationInput{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"}`)})
	if err == nil || !errors.Is(err, ErrUnsupportedFeature) {
		t.Fatalf("missing feature: %v", err)
	}
	if posts != 0 {
		t.Fatalf("request sent without advertised feature: %d", posts)
	}
	for _, input := range []LocalOperationInput{
		{Tool: "", Arguments: json.RawMessage(`{}`)},
		{Tool: "Bad Tool", Arguments: json.RawMessage(`{}`)},
		{Tool: "wiki_read", Arguments: nil},
		{Tool: "wiki_read", Arguments: json.RawMessage(`null`)},
		{Tool: "wiki_read", Arguments: json.RawMessage(`["page"]`)},
		{Tool: "wiki_read", Arguments: json.RawMessage(`{`)},
		{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"a","page":"b"}`)},
		{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"} {}`)},
		{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"} garbage`)},
		{Tool: "delegate_task", Arguments: json.RawMessage(`{"description":"x","prompt":"y","subagent_type":"z"}`)},
		{Tool: "delegate_task", Arguments: json.RawMessage(`{"description":"x","prompt":"y","subagent_type":"z"}`), ExpectedSource: "client"},
		{Tool: "delegate_task", Arguments: json.RawMessage(`{"description":"x","prompt":"y","subagent_type":"z"}`), ExpectedSource: "bogus", ExpectedModel: "local/model"},
		{Tool: "delegate_task", Arguments: json.RawMessage(`{"description":"x","prompt":"y","subagent_type":"z"}`), ExpectedSource: "client", ExpectedModel: "local/model", Member: "smidja_a1"},
		{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"}`), ExpectedSource: "project", ExpectedModel: "vendor/model"},
		{Tool: "read", Arguments: json.RawMessage(`{"path":"note.txt"}`), Member: "smidja_a1"},
		{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"}`), Member: "bad member"},
	} {
		if _, _, err := c.LocalOperation(ctx, "chat", input); err == nil {
			t.Fatalf("expected rejection of %+v", input)
		}
	}
	if posts != 0 {
		t.Fatalf("invalid input reached network: %d", posts)
	}
}

func TestLocalOperationAPIErrorStatus(t *testing.T) {
	c := localOperationsFixture(t, `"local_first_operations"`, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"code":"forbidden","message":"nope"}`)
	})
	_, status, err := c.LocalOperation(context.Background(), "chat", LocalOperationInput{Tool: "wiki_read", Arguments: json.RawMessage(`{"page":"home"}`)})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || status != http.StatusForbidden || apiErr.Status != http.StatusForbidden {
		t.Fatalf("status %d err %v", status, err)
	}
}
