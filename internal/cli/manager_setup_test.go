package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/manager"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

func setupFixture(t *testing.T, failPath string, features []string) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	tools := 0
	agents := 0
	teams := 0
	posts := 0
	if features == nil {
		features = []string{"smidja_client_inference_simulation"}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer private-api-key" {
			t.Error("invalid setup auth")
			http.Error(w, "bad request", 400)
			return
		}
		if len(r.Header.Values("X-Envai-Simulator-Device")) != 0 {
			t.Error("simulator device header sent by manager-setup")
			http.Error(w, "bad request", 400)
			return
		}
		if r.Header.Get("Cookie") != "" {
			t.Error("cookie sent by manager-setup")
			http.Error(w, "bad request", 400)
			return
		}
		if r.Method != "POST" && r.Method != "GET" {
			t.Error("invalid setup method")
			http.Error(w, "bad request", 400)
			return
		}
		if r.URL.Path == failPath && (failPath != "/api/v1/tools" || tools == 1) {
			http.Error(w, "fixture failure", 502)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/atp/") {
			w.Header().Set("X-Envai-Contract-Version", "3")
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/atp/v3/capabilities":
			json.NewEncoder(w).Encode(envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: features})
		case r.Method == "GET" && r.URL.Path == "/api/v1/models":
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "fixture-model", "display_name": "Fixture", "type": "llm", "selectable": true}}})
		case r.Method == "POST" && r.URL.Path == "/api/v1/tools":
			posts++
			var input envai.ToolDefinition
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad JSON", 400)
				return
			}
			tools++
			input.ID = "tool-" + input.Name
			json.NewEncoder(w).Encode(map[string]any{"data": input})
		case r.Method == "POST" && r.URL.Path == "/api/v1/agents":
			posts++
			var input envai.AgentInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad JSON", 400)
				return
			}
			agents++
			if input.Model != "fixture-model" && input.Model != "" {
				t.Error("unexpected agent model", input.Model)
			}
			if agents == 1 && len(input.Permissions) != 0 {
				t.Error("bootstrap CEO must not grant permissions", input.Permissions)
			}
			if agents == 2 && (len(input.Permissions) != 1 || !input.Permissions["calculator"] || len(input.ToolsEnabled) != 0) {
				t.Error("simulation root grant", input.Permissions, input.ToolsEnabled)
			}
			if agents == 3 && (len(input.Permissions) != 1 || !input.Permissions["calculator"] || len(input.ToolsEnabled) != 1 || input.ToolsEnabled[0].Name != "calculator") {
				t.Error("simulation coder grant", input.Permissions, input.ToolsEnabled)
			}
			if agents == 4 && (len(input.Permissions) != 0 || len(input.ToolsEnabled) != 0) {
				t.Error("simulation reviewer must not grant calculator", input.Permissions, input.ToolsEnabled)
			}
			id := "fixture-ceo"
			if agents > 1 {
				id = "sim-agent-" + input.Name
			}
			json.NewEncoder(w).Encode(map[string]any{"data": envai.AgentDefinition{ID: id, AgentInput: input}})
		case r.Method == "POST" && r.URL.Path == "/api/v1/teams":
			posts++
			var input envai.TeamInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad JSON", 400)
				return
			}
			teams++
			if teams == 1 && input.OrchestratorID != "fixture-ceo" {
				t.Error("team does not bind CEO")
			}
			id := "fixture-team"
			if teams > 1 {
				id = "simulation-team"
			}
			json.NewEncoder(w).Encode(map[string]any{"data": envai.Team{ID: id}})
		default:
			t.Error("unexpected fixture path", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, &posts
}
func setupConfig(t *testing.T, url string) string {
	return configPath(t, managerSetupConfig{EnvaiURL: url, EnvaiKeyEnv: "KEY", Namespace: "local", Model: "fixture-model"})
}

func simulationSetupConfig(t *testing.T, url string) string {
	t.Helper()
	return configPath(t, managerSetupConfig{EnvaiURL: url, EnvaiKeyEnv: "KEY", Namespace: "local", Model: "fixture-model", SimulationTeam: &privateconfig.Team{Name: "Simulation", Description: "Simulated CEO", Agents: []privateconfig.Agent{
		{Name: "smidr", Instructions: "Coordinate simulated work.", Model: "simulated-smidr", ModelSource: "chatgpt_plan"},
		{Name: "coder", Instructions: "Write the benign simulated example.", Model: "simulated-coder", ModelSource: "chatgpt_plan", NativeTools: []string{"calculator"}},
		{Name: "reviewer", Instructions: "Review the benign simulated example.", Model: "fixture-model", ModelSource: "project"},
	}}})
}

func TestManagerSetupValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		config *managerSetupConfig
	}{
		{name: "missing arguments"},
		{name: "unknown flag", args: []string{"--unknown"}},
		{name: "missing key reference", config: &managerSetupConfig{EnvaiURL: "http://127.0.0.1", Namespace: "local", Model: "model"}},
		{name: "missing key value", config: &managerSetupConfig{EnvaiURL: "http://127.0.0.1", EnvaiKeyEnv: "UNSET", Namespace: "local", Model: "model"}},
		{name: "invalid URL", config: &managerSetupConfig{EnvaiURL: ":bad", EnvaiKeyEnv: "KEY", Namespace: "local", Model: "model"}},
		{name: "invalid namespace", config: &managerSetupConfig{EnvaiURL: "http://127.0.0.1", EnvaiKeyEnv: "KEY", Namespace: "Invalid!", Model: "model"}},
		{name: "missing model", config: &managerSetupConfig{EnvaiURL: "http://127.0.0.1", EnvaiKeyEnv: "KEY", Namespace: "local"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := serviceDeps()
			args := tc.args
			if tc.config != nil {
				args = []string{"--config", configPath(t, *tc.config)}
			}
			if err := runManagerSetup(args, d); err == nil {
				t.Fatal("invalid setup accepted")
			}
			if strings.Contains(d.Stderr.(*bytes.Buffer).String(), "private-api-key") {
				t.Fatal("credential leaked")
			}
		})
	}
}

func TestManagerSetupRouteBootstrapSuccess(t *testing.T) {
	server, _ := setupFixture(t, "", nil)
	d := serviceDeps()
	d.Context = nil
	path := setupConfig(t, server.URL)
	if err := RunWithDeps([]string{"manager-setup", "--config", path}, d); err != nil {
		t.Fatal(err, d.Stderr)
	}
	var result manager.BootstrapResult
	if err := json.Unmarshal(d.Stdout.(*bytes.Buffer).Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Namespace != "local" || result.AgentID != "fixture-ceo" || result.TeamID != "fixture-team" || len(result.ToolIDs) == 0 || len(result.ToolBindings) != len(result.ToolIDs) {
		t.Fatal(result)
	}
	if strings.Contains(d.Stdout.(*bytes.Buffer).String(), "private-api-key") {
		t.Fatal("credential printed")
	}
}

func TestManagerSetupPreservesPartialResources(t *testing.T) {
	for _, failure := range []string{"/api/v1/tools", "/api/v1/agents", "/api/v1/teams"} {
		t.Run(failure, func(t *testing.T) {
			server, _ := setupFixture(t, failure, nil)
			d := serviceDeps()
			if err := runManagerSetup([]string{"--config", setupConfig(t, server.URL)}, d); err == nil {
				t.Fatal("setup failure hidden")
			}
			var result manager.BootstrapResult
			if err := json.Unmarshal(d.Stdout.(*bytes.Buffer).Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if len(result.ToolIDs) == 0 || result.TeamID != "" {
				t.Fatal("partial resource report missing", result)
			}
			if failure == "/api/v1/teams" && result.AgentID != "fixture-ceo" {
				t.Fatal("created agent omitted")
			}
			if !strings.Contains(d.Stderr.(*bytes.Buffer).String(), "retained") {
				t.Fatal(d.Stderr)
			}
		})
	}
}

func TestManagerSetupOutputFailure(t *testing.T) {
	server, _ := setupFixture(t, "", nil)
	d := serviceDeps()
	d.Stdout = failingWriter{}
	err := runManagerSetup([]string{"--config", setupConfig(t, server.URL)}, d)
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatal(err)
	}
}

func TestManagerSetupSimulationSuccess(t *testing.T) {
	server, _ := setupFixture(t, "", nil)
	d := serviceDeps()
	path := simulationSetupConfig(t, server.URL)
	if err := RunWithDeps([]string{"manager-setup", "--config", path}, d); err != nil {
		t.Fatal(err, d.Stderr)
	}
	var result manager.BootstrapSimulationResult
	if err := json.Unmarshal(d.Stdout.(*bytes.Buffer).Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.TeamID != "fixture-team" || result.SimulationTeamID != "simulation-team" || len(result.SimulationAgentIDs) != 3 || result.SimulationDigest == "" {
		t.Fatal(result)
	}
	if strings.Contains(d.Stdout.(*bytes.Buffer).String(), "private-api-key") {
		t.Fatal("credential printed")
	}
}

func TestManagerSetupSimulationRequiresCapabilityBeforeMutation(t *testing.T) {
	server, posts := setupFixture(t, "", []string{})
	d := serviceDeps()
	path := simulationSetupConfig(t, server.URL)
	if err := runManagerSetup([]string{"--config", path}, d); err == nil {
		t.Fatal("missing simulator capability accepted")
	}
	if *posts != 0 {
		t.Fatalf("remote mutated without simulator capability: %d posts", *posts)
	}
	output := d.Stdout.(*bytes.Buffer).String() + d.Stderr.(*bytes.Buffer).String()
	if strings.Contains(output, "private-api-key") {
		t.Fatal("credential leaked")
	}
}

func TestManagerSetupSimulationRejectsNonCatalogReviewer(t *testing.T) {
	server, posts := setupFixture(t, "", nil)
	d := serviceDeps()
	path := configPath(t, managerSetupConfig{EnvaiURL: server.URL, EnvaiKeyEnv: "KEY", Namespace: "local", Model: "fixture-model", SimulationTeam: &privateconfig.Team{Name: "Simulation", Agents: []privateconfig.Agent{
		{Name: "smidr", Instructions: "Coordinate.", Model: "simulated-smidr", ModelSource: "chatgpt_plan"},
		{Name: "coder", Instructions: "Code.", Model: "simulated-coder", ModelSource: "chatgpt_plan", NativeTools: []string{"calculator"}},
		{Name: "reviewer", Instructions: "Review.", Model: "missing-model", ModelSource: "project"},
	}}})
	if err := runManagerSetup([]string{"--config", path}, d); err == nil {
		t.Fatal("non-catalog reviewer accepted")
	}
	if *posts != 0 {
		t.Fatalf("remote mutated before catalog check: %d posts", *posts)
	}
}

func TestManagerSetupMalformedConfiguration(t *testing.T) {
	d := serviceDeps()
	path := configPath(t, map[string]string{"unexpected": "field"})
	if err := runManagerSetup([]string{"--config", path}, d); err == nil {
		t.Fatal("unknown config accepted")
	}
}

func TestManagerSetupSimulationIgnoresDeviceTokenAndCookie(t *testing.T) {
	server, _ := setupFixture(t, "", nil)
	d := serviceDeps()
	base := d.Env
	d.Env = func(key string) string {
		if key == "SIMULATOR" {
			return "not-a-device-token"
		}
		return base(key)
	}
	path := simulationSetupConfig(t, server.URL)
	if err := RunWithDeps([]string{"manager-setup", "--config", path}, d); err != nil {
		t.Fatal(err, d.Stderr)
	}
	var result manager.BootstrapSimulationResult
	if err := json.Unmarshal(d.Stdout.(*bytes.Buffer).Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.TeamID != "fixture-team" || result.SimulationTeamID != "simulation-team" || len(result.SimulationAgentIDs) != 3 {
		t.Fatalf("disposable simulation result = %+v", result)
	}
	output := d.Stdout.(*bytes.Buffer).String() + d.Stderr.(*bytes.Buffer).String()
	for _, leaked := range []string{"private-api-key", "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8", "not-a-device-token"} {
		if strings.Contains(output, leaked) {
			t.Fatalf("manager-setup leaked %q", leaked)
		}
	}
}

func TestManagerSetupRejectsSimulatorDeviceTokenField(t *testing.T) {
	d := serviceDeps()
	path := configPath(t, map[string]any{"envai_url": "http://127.0.0.1", "envai_key_env": "KEY", "namespace": "local", "model": "fixture-model", "simulator_device_token_env": "SIMULATOR"})
	if err := runManagerSetup([]string{"--config", path}, d); err == nil {
		t.Fatal("manager-setup accepted simulator device token field")
	}
	output := d.Stdout.(*bytes.Buffer).String() + d.Stderr.(*bytes.Buffer).String()
	if strings.Contains(output, "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8") {
		t.Fatal("manager-setup leaked simulator token")
	}
}

type localFirstSetupFixture struct {
	mu     sync.Mutex
	posts  int
	tools  []envai.ToolDefinition
	agents []envai.AgentInput
	teams  []envai.TeamInput
}

func (f *localFirstSetupFixture) snapshot() (int, []envai.ToolDefinition, []envai.AgentInput, []envai.TeamInput) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts, append([]envai.ToolDefinition{}, f.tools...), append([]envai.AgentInput{}, f.agents...), append([]envai.TeamInput{}, f.teams...)
}

func localFirstRefs(refs []envai.ToolReference) any {
	out := []map[string]string{}
	for _, ref := range refs {
		out = append(out, map[string]string{"name": ref.Name})
	}
	return out
}

func localFirstSetupServer(t *testing.T, features []string, models []string) (*httptest.Server, *localFirstSetupFixture) {
	t.Helper()
	if features == nil {
		features = []string{envai.LocalFirstOperationsFeature, envai.LocalFirstDelegationsFeature}
	}
	if models == nil {
		models = []string{"fixture/paid-model"}
	}
	fixture := &localFirstSetupFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer private-api-key" {
			t.Error("invalid local-first setup auth")
			http.Error(w, "bad request", 400)
			return
		}
		if len(r.Header.Values("X-Envai-Simulator-Device")) != 0 {
			t.Error("simulator device header sent by local-first setup")
			http.Error(w, "bad request", 400)
			return
		}
		if r.Header.Get("Cookie") != "" {
			t.Error("cookie sent by local-first setup")
			http.Error(w, "bad request", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/atp/") {
			w.Header().Set("X-Envai-Contract-Version", "3")
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/atp/v3/capabilities":
			json.NewEncoder(w).Encode(envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: features})
		case r.Method == "GET" && r.URL.Path == "/api/v1/models":
			entries := []map[string]any{}
			for _, model := range models {
				entries = append(entries, map[string]any{"id": model, "display_name": model, "type": "llm", "selectable": true})
			}
			json.NewEncoder(w).Encode(map[string]any{"data": entries})
		case r.Method == "POST" && r.URL.Path == "/api/v1/tools":
			fixture.posts++
			var input envai.ToolDefinition
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad JSON", 400)
				return
			}
			fixture.tools = append(fixture.tools, input)
			input.ID = "tool-" + input.Name
			json.NewEncoder(w).Encode(map[string]any{"data": input})
		case r.Method == "POST" && r.URL.Path == "/api/v1/agents":
			fixture.posts++
			var input envai.AgentInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad JSON", 400)
				return
			}
			fixture.agents = append(fixture.agents, input)
			seq := len(fixture.agents)
			var permissions any = []any{}
			if len(input.Permissions) > 0 {
				permissions = input.Permissions
			}
			var config any = []any{}
			if len(input.Config) > 0 {
				config = input.Config
			}
			var model any
			if input.Model != "" {
				model = input.Model
			}
			payload := map[string]any{
				"id": fmt.Sprintf("lf-agent-%d", seq), "name": input.Name, "description": input.Description,
				"system_prompt": input.SystemPrompt, "mode": input.Mode, "model": model,
				"tools_enabled": localFirstRefs(input.ToolsEnabled), "external_tools_enabled": localFirstRefs(input.ExternalToolsEnabled),
				"permissions": permissions, "config": config,
			}
			json.NewEncoder(w).Encode(map[string]any{"data": payload})
		case r.Method == "POST" && r.URL.Path == "/api/v1/teams":
			fixture.posts++
			var input envai.TeamInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad JSON", 400)
				return
			}
			fixture.teams = append(fixture.teams, input)
			members := []map[string]string{}
			for _, member := range input.Members {
				members = append(members, map[string]string{"agent_definition_id": member.AgentDefinitionID, "role": member.Role})
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "lf-team", "name": input.Name, "orchestrator_id": input.OrchestratorID, "members": members}})
		default:
			t.Error("unexpected local-first fixture path", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, fixture
}

func localFirstSetupManifest() privateconfig.Team {
	return privateconfig.Team{Name: "Local-first CEO", Description: "Local-first Lid", Agents: []privateconfig.Agent{
		{Name: "smidr", Instructions: "Coordinate local-first work.", Model: "gpt-5.5", ModelSource: "chatgpt_plan", NativeTools: []string{"wiki_read", "wiki_ls", "exa_search", "calculator"}, Tools: []string{"read", "git_status", "write", "edit"}},
		{Name: "coder", Instructions: "Inspect the workspace.", Model: "gpt-5.5", ModelSource: "chatgpt_plan", NativeTools: []string{"calculator"}, Tools: []string{"read", "list", "grep", "git_status", "git_diff", "write", "edit"}},
		{Name: "reviewer", Instructions: "Review the change.", Model: "fixture/paid-model", ModelSource: "project", NativeTools: []string{"wiki_read", "calculator"}, Tools: []string{"read", "git_diff"}},
	}}
}

func localFirstSetupConfig(t *testing.T, url string, lid privateconfig.Team) string {
	t.Helper()
	return configPath(t, managerSetupConfig{EnvaiURL: url, EnvaiKeyEnv: "KEY", Namespace: "local", LocalFirstTeam: &lid})
}

func TestManagerSetupLocalFirstSuccessAgainstLaravelEmptyArrays(t *testing.T) {
	server, fixture := localFirstSetupServer(t, nil, nil)
	d := serviceDeps()
	path := localFirstSetupConfig(t, server.URL, localFirstSetupManifest())
	if err := RunWithDeps([]string{"manager-setup", "--config", path}, d); err != nil {
		t.Fatal(err, d.Stderr)
	}
	var result manager.LocalFirstBootstrapResult
	if err := json.Unmarshal(d.Stdout.(*bytes.Buffer).Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.TeamID != "lf-team" || result.LocalFirstTeamID != "lf-team" || len(result.AgentIDs) != 3 || len(result.Roster) != 3 || result.Digest == "" {
		t.Fatalf("result = %+v", result)
	}
	for index, entry := range result.Roster {
		wantRole := []string{"smidr", "coder", "reviewer"}[index]
		if entry.Role != wantRole || entry.AgentName == wantRole || !strings.HasSuffix(entry.AgentName, fmt.Sprintf("_a%d", index)) {
			t.Fatalf("roster entry = %+v", entry)
		}
	}
	if result.ManagerInstructions == nil || result.ManagerInstructions.CEOTeamID != "lf-team" || !result.ManagerInstructions.ChatGPTPlanEnabled || result.ManagerInstructions.CEOPlanModel != "gpt-5.5" || result.ManagerInstructions.ManagedTeamKey != "local_local_first" || result.ManagerInstructions.PrivateTeamRef != "private:local_local_first" {
		t.Fatalf("instructions = %+v", result.ManagerInstructions)
	}
	if len(result.ManagerInstructions.ManagedTeams["local_local_first"].Agents) != 3 || len(result.ManagerInstructions.ToolBindings) != 5 {
		t.Fatalf("instructions content = %+v", result.ManagerInstructions)
	}
	output := d.Stdout.(*bytes.Buffer).String() + d.Stderr.(*bytes.Buffer).String()
	if strings.Contains(output, "private-api-key") {
		t.Fatal("credential printed")
	}
	posts, tools, agents, teams := fixture.snapshot()
	if posts != 9 || len(tools) != 5 || len(agents) != 3 || len(teams) != 1 {
		t.Fatalf("posts = %d tools = %v agents = %d teams = %d", posts, tools, len(agents), len(teams))
	}
	for _, tool := range tools {
		if !strings.HasPrefix(tool.Name, "local_") || strings.Contains(tool.Name, "bash") || strings.Contains(tool.Name, "write") || strings.Contains(tool.Name, "tasks_") {
			t.Fatalf("tool = %+v", tool)
		}
	}
	reviewer := agents[2]
	if reviewer.Model != "fixture/paid-model" || len(reviewer.ExternalToolsEnabled) != 2 || reviewer.ExternalToolsEnabled[0].Name != "local_read" || reviewer.ExternalToolsEnabled[1].Name != "local_git_diff" {
		t.Fatalf("reviewer = %+v", reviewer)
	}
	if len(reviewer.Permissions) != 2 || !reviewer.Permissions["read"] || !reviewer.Permissions["calculator"] {
		t.Fatalf("reviewer permissions = %v", reviewer.Permissions)
	}
	root := agents[0]
	if len(root.Permissions) != 4 || !root.Permissions["read"] || !root.Permissions["list"] || !root.Permissions["websearch"] || !root.Permissions["calculator"] {
		t.Fatalf("root permissions = %v", root.Permissions)
	}
	for index, agent := range agents {
		if len(agent.ToolsEnabled) != 0 {
			t.Fatalf("agent %d tools_enabled = %v, want empty so only derived permissions grant server tools", index, agent.ToolsEnabled)
		}
		for _, ref := range agent.ExternalToolsEnabled {
			if strings.Contains(ref.Name, "write") || strings.Contains(ref.Name, "edit") || strings.Contains(ref.Name, "bash") {
				t.Fatalf("agent %d external tools = %v, local-only tools must not register on Teams", index, agent.ExternalToolsEnabled)
			}
		}
	}
	if teams[0].OrchestratorID != "lf-agent-1" {
		t.Fatalf("team = %+v", teams[0])
	}
	if len(teams[0].Members) != 2 || teams[0].Members[0].Role != "coder" || teams[0].Members[1].Role != "reviewer" {
		t.Fatalf("members = %+v", teams[0].Members)
	}
}

func TestManagerSetupLocalFirstLaravelEmptyPermissions(t *testing.T) {
	server, fixture := localFirstSetupServer(t, nil, nil)
	lid := localFirstSetupManifest()
	lid.Agents[2].NativeTools = nil
	d := serviceDeps()
	path := localFirstSetupConfig(t, server.URL, lid)
	if err := RunWithDeps([]string{"manager-setup", "--config", path}, d); err != nil {
		t.Fatal(err, d.Stderr)
	}
	_, _, agents, _ := fixture.snapshot()
	if len(agents) != 3 || len(agents[2].Permissions) != 0 || len(agents[2].ToolsEnabled) != 0 {
		t.Fatalf("reviewer = %+v", agents)
	}
}

func TestManagerSetupLocalFirstPreflightBeforeMutation(t *testing.T) {
	t.Run("missing capability empty array", func(t *testing.T) {
		server, fixture := localFirstSetupServer(t, []string{}, nil)
		d := serviceDeps()
		path := localFirstSetupConfig(t, server.URL, localFirstSetupManifest())
		if err := runManagerSetup([]string{"--config", path}, d); err == nil {
			t.Fatal("missing local-first capability accepted")
		}
		if posts, _, _, _ := fixture.snapshot(); posts != 0 {
			t.Fatalf("remote mutated without capability: %d posts", posts)
		}
		output := d.Stdout.(*bytes.Buffer).String() + d.Stderr.(*bytes.Buffer).String()
		if !strings.Contains(output, envai.LocalFirstOperationsFeature) || strings.Contains(output, "private-api-key") {
			t.Fatalf("output = %q", output)
		}
	})
	t.Run("mixed sources missing delegations capability", func(t *testing.T) {
		server, fixture := localFirstSetupServer(t, []string{envai.LocalFirstOperationsFeature}, nil)
		d := serviceDeps()
		path := localFirstSetupConfig(t, server.URL, localFirstSetupManifest())
		if err := runManagerSetup([]string{"--config", path}, d); err == nil {
			t.Fatal("mixed sources without delegations capability accepted")
		}
		if posts, _, _, _ := fixture.snapshot(); posts != 0 {
			t.Fatalf("remote mutated without delegations capability: %d posts", posts)
		}
		if !strings.Contains(d.Stderr.(*bytes.Buffer).String(), envai.LocalFirstDelegationsFeature) {
			t.Fatalf("stderr = %q", d.Stderr)
		}
	})
	t.Run("reviewer missing from empty catalog", func(t *testing.T) {
		server, fixture := localFirstSetupServer(t, nil, []string{})
		d := serviceDeps()
		path := localFirstSetupConfig(t, server.URL, localFirstSetupManifest())
		if err := runManagerSetup([]string{"--config", path}, d); err == nil {
			t.Fatal("non-catalog reviewer accepted")
		}
		if posts, _, _, _ := fixture.snapshot(); posts != 0 {
			t.Fatalf("remote mutated before catalog check: %d posts", posts)
		}
	})
	t.Run("arbitrary grants rejected", func(t *testing.T) {
		for _, mutate := range []func(*privateconfig.Team){
			func(v *privateconfig.Team) { v.Agents[2].Tools = []string{"read", "bash"} },
			func(v *privateconfig.Team) { v.Agents[2].Tools = []string{"read", "write"} },
			func(v *privateconfig.Team) { v.Agents[0].NativeTools = []string{"cron"} },
			func(v *privateconfig.Team) { v.Agents[2].Model = "missing/model" },
		} {
			server, fixture := localFirstSetupServer(t, nil, nil)
			lid := localFirstSetupManifest()
			mutate(&lid)
			d := serviceDeps()
			path := localFirstSetupConfig(t, server.URL, lid)
			if err := runManagerSetup([]string{"--config", path}, d); err == nil {
				t.Fatalf("invalid manifest accepted: %+v", lid)
			}
			if posts, _, _, _ := fixture.snapshot(); posts != 0 {
				t.Fatalf("remote mutated for invalid manifest: %d posts", posts)
			}
		}
	})
}

func TestManagerSetupLocalFirstAndSimulationMutuallyExclusive(t *testing.T) {
	server, fixture := localFirstSetupServer(t, nil, nil)
	lid := localFirstSetupManifest()
	simulation := privateconfig.Team{Name: "Simulation", Agents: []privateconfig.Agent{{Name: "smidr", Instructions: "Coordinate.", Model: "simulated-smidr", ModelSource: "chatgpt_plan"}}}
	d := serviceDeps()
	path := configPath(t, managerSetupConfig{EnvaiURL: server.URL, EnvaiKeyEnv: "KEY", Namespace: "local", Model: "fixture-model", SimulationTeam: &simulation, LocalFirstTeam: &lid})
	if err := runManagerSetup([]string{"--config", path}, d); err == nil {
		t.Fatal("simulation and local-first accepted together")
	}
	if posts, _, _, _ := fixture.snapshot(); posts != 0 {
		t.Fatalf("remote mutated: %d posts", posts)
	}
	if !strings.Contains(d.Stderr.(*bytes.Buffer).String(), "mutually exclusive") {
		t.Fatalf("stderr = %q", d.Stderr)
	}
}

func TestManagerSetupLocalFirstExamplesLoad(t *testing.T) {
	d := serviceDeps()
	setupPath := filepath.Join("..", "..", "docs", "revamp", "setup-local-first.example.json")
	var setup managerSetupConfig
	if err := readServiceConfig([]string{"--config", setupPath}, "manager-setup", d, &setup); err != nil {
		t.Fatal(err)
	}
	if setup.LocalFirstTeam == nil || setup.SimulationTeam != nil || setup.Namespace != "my_manager" || len(setup.LocalFirstTeam.Agents) != 3 {
		t.Fatalf("setup example = %+v", setup)
	}
	managerPath := filepath.Join("..", "..", "docs", "revamp", "manager-local-first.example.json")
	var managerCfg managerFileConfig
	if err := readServiceConfig([]string{"--config", managerPath}, "manager", d, &managerCfg); err != nil {
		t.Fatal(err)
	}
	if !managerCfg.ChatGPTPlanEnabled || managerCfg.LocalFirstTeam != "my_manager_local_first" || managerCfg.CEOPlanModel != setup.LocalFirstTeam.Agents[0].Model {
		t.Fatalf("manager example = %+v", managerCfg)
	}
	managed, ok := managerCfg.ManagedTeams[managerCfg.LocalFirstTeam]
	if !ok {
		t.Fatal("manager example local_first_team is not a managed team")
	}
	setupJSON, _ := json.Marshal(setup.LocalFirstTeam)
	managedJSON, _ := json.Marshal(managed)
	if string(setupJSON) != string(managedJSON) {
		t.Fatalf("examples diverge:\n%s\n%s", setupJSON, managedJSON)
	}
	for _, binding := range []string{"my_manager_read", "my_manager_git_diff"} {
		if _, ok := managerCfg.ToolBindings[binding]; !ok {
			t.Fatalf("manager example missing binding %s", binding)
		}
	}
}

func TestManagerSetupHelpMentionsLocalFirst(t *testing.T) {
	var output bytes.Buffer
	printUsage(&output)
	if !strings.Contains(output.String(), "manager-setup") || !strings.Contains(output.String(), "local_first_lid") {
		t.Fatalf("usage = %s", output.String())
	}
}
