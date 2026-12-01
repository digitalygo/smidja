package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
