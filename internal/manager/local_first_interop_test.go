package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

const (
	interopManagerToken      = "interop-manager-token-0123456789abcdef"
	interopPlanToken         = "interop-plan-token-0123456789abcdef"
	interopParentSentinel    = "PARENT-HISTORY-SENTINEL-9f27"
	interopOutsideSentinel   = "OUTSIDE-WORKSPACE-SENTINEL-41cd"
	interopCoderSentinel     = "CODER-OUTPUT-SENTINEL-77aa"
	interopReverseSentinel   = "REVERSE-CODER-OUTPUT-SENTINEL-53de"
	interopNoteSentinel      = "WORKSPACE-NOTE-SENTINEL-2b81"
	interopDiffSentinel      = "DIFF-ADDED-SENTINEL-6e03"
	interopCoderInstructions = "Code carefully in the workspace."
)

type interopRoleFixture struct {
	LogicalName  string `json:"logical_name"`
	WireName     string `json:"wire_name"`
	AgentID      string `json:"agent_id"`
	Source       string `json:"source"`
	PlanModel    string `json:"plan_model"`
	ProjectModel string `json:"project_model"`
}

type interopFixtureFile struct {
	TeamID           string             `json:"team_id"`
	ProjectID        string             `json:"project_id"`
	WorkspaceID      string             `json:"workspace_id"`
	Root             interopRoleFixture `json:"root"`
	Coder            interopRoleFixture `json:"coder"`
	Reviewer         interopRoleFixture `json:"reviewer"`
	ProjectRootModel string             `json:"project_root_model"`
	NoncatalogModel  string             `json:"noncatalog_model"`
	ReadTool         string             `json:"read_tool"`
	DiffTool         string             `json:"diff_tool"`
	LaravelTeam      json.RawMessage    `json:"laravel_team"`
	LaravelAgents    []json.RawMessage  `json:"laravel_agents"`
	LaravelModels    json.RawMessage    `json:"laravel_models"`
}

func loadInteropFixtureFile(t *testing.T) interopFixtureFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "local_first_interop_fixture.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture interopFixtureFile
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func interopManifest(fixture interopFixtureFile) privateconfig.Team {
	return privateconfig.Team{
		Name: "Local",
		Agents: []privateconfig.Agent{
			{Name: fixture.Root.LogicalName, Instructions: "Coordinate locally.", Model: fixture.Root.PlanModel, ModelSource: fixture.Root.Source, Tools: []string{"read", "git_status"}},
			{Name: fixture.Coder.LogicalName, Instructions: interopCoderInstructions, Model: fixture.Coder.PlanModel, ModelSource: fixture.Coder.Source, Tools: []string{"read", "list", "grep", "git_diff", "write", "edit"}},
			{Name: fixture.Reviewer.LogicalName, Instructions: "Review the workspace diff and report findings.", Model: fixture.Reviewer.ProjectModel, ModelSource: fixture.Reviewer.Source, Tools: []string{"read", "git_diff"}},
		},
	}
}

func interopToolBindings(fixture interopFixtureFile) map[string]ToolBinding {
	return map[string]ToolBinding{
		fixture.ReadTool: {Name: "read"},
		fixture.DiffTool: {Name: "git_diff"},
	}
}

func TestLocalFirstInteropFixtureRosterDecoders(t *testing.T) {
	fixture := loadInteropFixtureFile(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/teams/"):
			fmt.Fprintf(w, `{"data":%s}`, fixture.LaravelTeam)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/agents/"):
			agentID := strings.TrimPrefix(r.URL.Path, "/api/v1/agents/")
			for _, raw := range fixture.LaravelAgents {
				var probe struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(raw, &probe)
				if probe.ID == agentID {
					fmt.Fprintf(w, `{"data":%s}`, raw)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"type":"not_found","message":"agent not found"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models":
			_, _ = w.Write(fixture.LaravelModels)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := envai.New(envai.Config{BaseURL: server.URL, APIKey: "interop-fixture-key"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	team, err := client.GetTeam(ctx, fixture.TeamID)
	if err != nil {
		t.Fatal(err)
	}
	if team.ID != fixture.TeamID || team.OrchestratorID != fixture.Root.AgentID || len(team.Members) != 2 ||
		team.Members[0].AgentDefinitionID != fixture.Coder.AgentID || team.Members[0].Name != fixture.Coder.WireName || team.Members[0].Role != fixture.Coder.LogicalName ||
		team.Members[1].AgentDefinitionID != fixture.Reviewer.AgentID || team.Members[1].Name != fixture.Reviewer.WireName || team.Members[1].Role != fixture.Reviewer.LogicalName {
		t.Fatalf("team = %+v", team)
	}
	if _, err := client.GetTeam(ctx, "team_wrong"); err == nil {
		t.Fatal("identity mismatch must fail closed")
	}
	root, err := client.GetAgent(ctx, fixture.Root.AgentID)
	if err != nil || root.Name != fixture.Root.WireName || root.Model != "" || root.Config[envai.PlanModelConfigKey] != fixture.Root.PlanModel {
		t.Fatalf("root agent = %+v err=%v", root, err)
	}
	coder, err := client.GetAgent(ctx, fixture.Coder.AgentID)
	if err != nil || coder.Name != fixture.Coder.WireName || coder.Model != "" || coder.Config[envai.PlanModelConfigKey] != fixture.Coder.PlanModel {
		t.Fatalf("coder agent = %+v err=%v", coder, err)
	}
	reviewer, err := client.GetAgent(ctx, fixture.Reviewer.AgentID)
	if err != nil || reviewer.Name != fixture.Reviewer.WireName || reviewer.Model != fixture.Reviewer.ProjectModel || reviewer.Config[envai.PlanModelConfigKey] != nil || len(reviewer.ExternalToolsEnabled) != 2 || reviewer.ExternalToolsEnabled[0].Name != fixture.ReadTool || reviewer.ExternalToolsEnabled[1].Name != fixture.DiffTool {
		t.Fatalf("reviewer agent = %+v err=%v", reviewer, err)
	}
	models, err := client.ListModels(ctx)
	if err != nil || len(models) != 2 || models[0].ID != fixture.Reviewer.ProjectModel || models[1].ID != fixture.ProjectRootModel {
		t.Fatalf("models = %+v err=%v, want only the project catalog entries", models, err)
	}
	for _, model := range models {
		if model.ID == fixture.NoncatalogModel || model.ID == fixture.Coder.PlanModel || model.ID == fixture.Root.PlanModel {
			t.Fatalf("non-project model %q in server catalog", model.ID)
		}
	}
	workspace := t.TempDir()
	s := testServer(t, func(c *Config) {
		c.Remote = client
		c.WorkspaceID = fixture.WorkspaceID
		c.CEOTeamID = fixture.TeamID
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = "interop-team"
		c.ManagedTeams = map[string]privateconfig.Team{"interop-team": interopManifest(fixture)}
		c.ToolBindings = interopToolBindings(fixture)
	})
	roster, err := s.localFirstRoster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if roster.RootName != fixture.Root.LogicalName || roster.RootWireName != fixture.Root.WireName || len(roster.Members) != 2 {
		t.Fatalf("roster root = %q %q members=%+v", roster.RootName, roster.RootWireName, roster.Members)
	}
	resolvedCoder, ok := roster.member(fixture.Coder.LogicalName)
	if !ok || resolvedCoder.WireName != fixture.Coder.WireName || resolvedCoder.AgentID != fixture.Coder.AgentID || resolvedCoder.Model != fixture.Coder.PlanModel || resolvedCoder.Source != planSourceChatGPTPlan {
		t.Fatalf("coder roster = %+v ok=%v", resolvedCoder, ok)
	}
	resolvedReviewer, ok := roster.member(fixture.Reviewer.LogicalName)
	if !ok || resolvedReviewer.WireName != fixture.Reviewer.WireName || resolvedReviewer.AgentID != fixture.Reviewer.AgentID || resolvedReviewer.Model != fixture.Reviewer.ProjectModel || resolvedReviewer.Source != planSourceProject || strings.Join(resolvedReviewer.Tools, ",") != "read,git_diff" {
		t.Fatalf("reviewer roster = %+v ok=%v", resolvedReviewer, ok)
	}
	if name, ok := s.localFirstSandboxToolName(fixture.ReadTool); !ok || name != "read" {
		t.Fatalf("read binding = %q %v", name, ok)
	}
	if name, ok := s.localFirstSandboxToolName(fixture.DiffTool); !ok || name != "git_diff" {
		t.Fatalf("diff binding = %q %v", name, ok)
	}
}

type interopRewriteTransport struct {
	base string
	next http.RoundTripper
}

func (t *interopRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.openai.com" {
		return t.next.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	base, err := url.Parse(t.base)
	if err != nil {
		return nil, err
	}
	clone.URL.Scheme = base.Scheme
	clone.URL.Host = base.Host
	return t.next.RoundTrip(clone)
}

type interopCountingTransport struct {
	mu       sync.Mutex
	next     http.RoundTripper
	requests []interopRecordedHTTP
}

type interopRecordedHTTP struct {
	Method string
	Path   string
	Body   string
}

func (t *interopCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
		req.Body = io.NopCloser(strings.NewReader(string(body)))
	}
	t.mu.Lock()
	t.requests = append(t.requests, interopRecordedHTTP{Method: req.Method, Path: req.URL.Path, Body: string(body)})
	t.mu.Unlock()
	return t.next.RoundTrip(req)
}

func (t *interopCountingTransport) snapshot() []interopRecordedHTTP {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]interopRecordedHTTP(nil), t.requests...)
}

type interopLLMCall struct {
	Model        string
	Instructions string
	Body         string
	AuthOK       bool
}

type interopLLMServer struct {
	mu      sync.Mutex
	calls   []interopLLMCall
	badAuth bool
}

func interopQuote(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func interopSSEText(model, text, responseID string) string {
	events := []string{
		fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"model":%q}}`, responseID, model),
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"","annotations":[]}]}}`,
		fmt.Sprintf(`{"type":"response.output_text.delta","output_index":0,"delta":%s}`, interopQuote(text)),
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":%s,"annotations":[]}]}}`, interopQuote(text)),
		fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","model":%q,"usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25},"output":[]}}`, responseID, model),
	}
	var builder strings.Builder
	for _, event := range events {
		builder.WriteString("data: " + event + "\n\n")
	}
	return builder.String()
}

func interopSSETool(model, name, callID, itemID, arguments, responseID string) string {
	events := []string{
		fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"model":%q}}`, responseID, model),
		fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":%s,"call_id":%s,"name":%s,"arguments":""}}`, interopQuote(itemID), interopQuote(callID), interopQuote(name)),
		fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":0,"delta":%s}`, interopQuote(arguments)),
		fmt.Sprintf(`{"type":"response.function_call_arguments.done","output_index":0,"arguments":%s}`, interopQuote(arguments)),
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":%s,"call_id":%s,"name":%s,"arguments":%s}}`, interopQuote(itemID), interopQuote(callID), interopQuote(name), interopQuote(arguments)),
		fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","model":%q,"usage":{"input_tokens":11,"output_tokens":4,"total_tokens":15},"output":[]}}`, responseID, model),
	}
	var builder strings.Builder
	for _, event := range events {
		builder.WriteString("data: " + event + "\n\n")
	}
	return builder.String()
}

func (s *interopLLMServer) handler(fixture interopFixtureFile) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"models":[{"slug":%q,"id":%q,"display_name":%q,"visibility":"list"},{"slug":%q,"id":%q,"display_name":%q,"visibility":"list"}]}`, fixture.Root.PlanModel, fixture.Root.PlanModel, fixture.Root.PlanModel, fixture.Coder.PlanModel, fixture.Coder.PlanModel, fixture.Coder.PlanModel)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"route_not_found","message":"unexpected"}}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Model        string `json:"model"`
			Instructions string `json:"instructions"`
		}
		_ = json.Unmarshal(body, &request)
		authOK := r.Header.Get("Authorization") == "Bearer "+interopPlanToken
		s.mu.Lock()
		s.calls = append(s.calls, interopLLMCall{Model: request.Model, Instructions: request.Instructions, Body: string(body), AuthOK: authOK})
		callIndex := len(s.calls)
		if !authOK {
			s.badAuth = true
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		raw := string(body)
		responseID := fmt.Sprintf("resp_interop_%d", callIndex)
		switch {
		case request.Instructions == interopCoderInstructions && strings.Contains(raw, "keep the result on the device"):
			fmt.Fprint(w, interopSSEText(request.Model, "reverse coder finished "+interopReverseSentinel, responseID))
		case request.Instructions == interopCoderInstructions && strings.Contains(raw, "function_call_output"):
			fmt.Fprint(w, interopSSEText(request.Model, "coder finished locally "+interopCoderSentinel, responseID))
		case request.Instructions == interopCoderInstructions:
			fmt.Fprint(w, interopSSETool(request.Model, "read", "call_coder_read", "fc_coder_read", `{"path":"note.txt"}`, responseID))
		case strings.Contains(raw, "reviewer approved the local change"):
			fmt.Fprint(w, interopSSEText(request.Model, "root final coded and reviewed", responseID))
		case strings.Contains(raw, interopCoderSentinel):
			fmt.Fprint(w, interopSSETool(request.Model, "delegate_task", "call_root_review", "fc_root_review", `{"description":"Review change","prompt":"Review the local change in note.txt using read and git_diff","subagent_type":"reviewer"}`, responseID))
		case strings.Contains(raw, "LOCALONLY"):
			fmt.Fprint(w, interopSSEText(request.Model, "local only reply", responseID))
		default:
			fmt.Fprint(w, interopSSETool(request.Model, "delegate_task", "call_root_code", "fc_root_code", `{"description":"Read note","prompt":"Read note.txt in the workspace and summarize it privately","subagent_type":"coder"}`, responseID))
		}
	})
}

func (s *interopLLMServer) snapshot() ([]interopLLMCall, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]interopLLMCall(nil), s.calls...), s.badAuth
}

func interopGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.email=interop@test", "-c", "user.name=Interop"}, args...)
	cmd := exec.Command("git", full...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func interopTempDir(t *testing.T) string {
	t.Helper()
	parent := os.Getenv("SMIDJA_INTEROP_WORKSPACE_PARENT")
	if parent == "" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp(parent, "fixture-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func interopWorkspace(t *testing.T) string {
	t.Helper()
	workspace := interopTempDir(t)
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("note line one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	interopGit(t, workspace, "init", "-q")
	interopGit(t, workspace, "add", "note.txt")
	interopGit(t, workspace, "commit", "-qm", "initial note")
	updated := "note line one\n" + interopNoteSentinel + "\n" + interopDiffSentinel + "\n"
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := interopTempDir(t)
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte(interopOutsideSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func interopPollSession(t *testing.T, s *Server, sessionID string) managerstate.Session {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		session, err := s.cfg.Store.GetSession(sessionID)
		if err == nil && session.Turn != nil && (session.Turn.Status == managerstate.Completed || session.Turn.Status == managerstate.Paused) {
			return session
		}
		time.Sleep(50 * time.Millisecond)
	}
	session, _ := s.cfg.Store.GetSession(sessionID)
	t.Fatalf("session %s did not complete: %+v", sessionID, session.Turn)
	return session
}

func TestLocalFirstInteropHarness(t *testing.T) {
	dir := os.Getenv("SMIDJA_INTEROP_DIR")
	if dir == "" {
		t.Skip("set SMIDJA_INTEROP_DIR to run the hermetic two-repository harness")
	}
	readyData, err := os.ReadFile(filepath.Join(dir, "ready.json"))
	if err != nil {
		t.Skipf("interop ready file unavailable: %v", err)
	}
	var ready struct {
		URL    string `json:"url"`
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(readyData, &ready); err != nil || ready.URL == "" || ready.APIKey == "" {
		t.Fatalf("invalid interop ready file: %v", err)
	}
	fixture := loadInteropFixtureFile(t)
	completed := false
	defer func() {
		done := map[string]any{
			"ok": completed,
			"private_sentinels": []string{
				interopParentSentinel, interopOutsideSentinel, interopCoderSentinel, interopReverseSentinel, interopManagerToken, interopPlanToken,
			},
			"approved_sentinels": []string{interopNoteSentinel, interopDiffSentinel},
		}
		data, err := json.Marshal(done)
		if err != nil {
			return
		}
		_ = os.WriteFile(filepath.Join(dir, "smidja-done.json"), data, 0o600)
	}()

	workspace := interopWorkspace(t)
	llm := &interopLLMServer{}
	llmServer := httptest.NewServer(llm.handler(fixture))
	defer llmServer.Close()

	originalTransport := http.DefaultTransport
	http.DefaultTransport = &interopRewriteTransport{base: llmServer.URL, next: &http.Transport{Proxy: nil}}
	defer func() { http.DefaultTransport = originalTransport }()
	liveClient := planinference.NewLiveClient(func(context.Context) (string, error) { return interopPlanToken, nil })

	sanityEntries, err := liveClient.Catalog(context.Background())
	if err != nil {
		t.Fatalf("loopback provider catalog: %v", err)
	}
	sanityModels := map[string]bool{}
	for _, entry := range sanityEntries {
		sanityModels[entry.Model] = true
	}
	if !sanityModels[fixture.Root.PlanModel] || !sanityModels[fixture.Coder.PlanModel] {
		t.Fatalf("loopback provider catalog = %+v, want root and coder plan models", sanityEntries)
	}
	sanityContent, _ := json.Marshal("LOCALONLY direct sanity")
	sanityMessage, err := liveClient.StreamTurn(context.Background(), &agent.TurnRequest{
		Model:    fixture.Root.PlanModel,
		Messages: []*agent.Message{{User: &agent.UserMessage{Role: string(agent.RoleUser), Content: sanityContent}}},
	}, nil, nil)
	if err != nil || sanityMessage == nil || len(sanityMessage.Content) != 1 || sanityMessage.Content[0].Text != "local only reply" {
		t.Fatalf("loopback provider stream: message=%+v err=%v", sanityMessage, err)
	}

	counting := &interopCountingTransport{next: originalTransport}
	teamsClient, err := envai.New(envai.Config{BaseURL: ready.URL, APIKey: ready.APIKey, HTTPClient: &http.Client{Transport: counting}})
	if err != nil {
		t.Fatal(err)
	}

	server := testServer(t, func(c *Config) {
		c.Token = interopManagerToken
		c.Remote = teamsClient
		c.WorkspaceID = fixture.WorkspaceID
		c.CEOTeamID = fixture.TeamID
		c.CEOPlanModel = fixture.Root.PlanModel
		c.LivePlan = liveClient
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = "interop-team"
		c.ManagedTeams = map[string]privateconfig.Team{"interop-team": interopManifest(fixture)}
		c.ToolBindings = interopToolBindings(fixture)
	})
	probeTools, err := server.localFirstTools(context.Background(), managerstate.Session{ID: "debug"}, "")
	if err != nil {
		t.Fatalf("local-first root tools: %v", err)
	}
	probeContent, _ := json.Marshal("LOCALONLY with tools")
	probeMessage, err := liveClient.StreamTurn(context.Background(), &agent.TurnRequest{
		Model:    fixture.Root.PlanModel,
		Messages: []*agent.Message{{User: &agent.UserMessage{Role: string(agent.RoleUser), Content: probeContent}}},
		Tools:    probeTools,
	}, nil, nil)
	if err != nil || probeMessage == nil || len(probeMessage.Content) != 1 || probeMessage.Content[0].Type != agent.BlockTypeText {
		t.Fatalf("loopback provider stream with tools: message=%+v err=%v tools=%v", probeMessage, err, toolNames(probeTools))
	}

	managerHTTP := httptest.NewServer(server)
	defer managerHTTP.Close()
	httpClient := &http.Client{Timeout: time.Minute, Transport: &http.Transport{Proxy: nil}}
	doManager := func(method, path, body string) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, managerHTTP.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+interopManagerToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}
	createSession := func(title string) string {
		t.Helper()
		status, data := doManager(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"title":%q}`, title))
		if status != http.StatusCreated && status != http.StatusOK {
			t.Fatalf("create session = %d %s", status, data)
		}
		var session struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(data, &session); err != nil || session.ID == "" {
			t.Fatalf("create session decode %s: %v", data, err)
		}
		return session.ID
	}
	postMessage := func(sessionID, body string) int {
		t.Helper()
		status, data := doManager(http.MethodPost, "/api/sessions/"+sessionID+"/messages", body)
		if status != http.StatusAccepted {
			t.Fatalf("post message = %d %s", status, data)
		}
		return status
	}
	assertNoSentinel := func(label, body string, sentinels ...string) {
		t.Helper()
		for _, sentinel := range sentinels {
			if strings.Contains(body, sentinel) {
				t.Fatalf("sentinel leaked into %s", label)
			}
		}
	}

	ctx := context.Background()
	probeChat, err := teamsClient.CreateChat(ctx, fixture.WorkspaceID, fixture.TeamID)
	if err != nil {
		t.Fatal(err)
	}
	_, statusCode, err := teamsClient.LocalOperation(envai.WithTurnProof(ctx, strings.Repeat("p", 40)), probeChat.ID, envai.LocalOperationInput{
		Tool:           "delegate_task",
		Arguments:      json.RawMessage(fmt.Sprintf(`{"description":"Code locally","prompt":"Read note.txt locally","subagent_type":%q}`, fixture.Coder.WireName)),
		ExpectedSource: "client",
		ExpectedModel:  fixture.NoncatalogModel,
	})
	var apiErr *envai.APIError
	if err == nil || statusCode != http.StatusConflict {
		t.Fatalf("noncatalog pin = status %d err %v, want 409", statusCode, err)
	}
	if ok := errors.As(err, &apiErr); !ok || apiErr.Code != "local_operation_conflict" {
		t.Fatalf("noncatalog pin error = %v, want local_operation_conflict", err)
	}

	countPosts := func(requests []interopRecordedHTTP) int {
		posts := 0
		for _, req := range requests {
			if req.Method == http.MethodPost {
				posts++
			}
		}
		return posts
	}
	beforeLocalOnly := countPosts(counting.snapshot())
	session := createSession("interop local only")
	postMessage(session, fmt.Sprintf(`{"message":"LOCALONLY reply directly %s","source":"chatgpt_plan","model":%q}`, interopParentSentinel, fixture.Root.PlanModel))
	finished := interopPollSession(t, server, session)
	if finished.Turn.Status != managerstate.Completed || finished.Turn.Output != "local only reply" {
		calls, _ := llm.snapshot()
		t.Fatalf("local-only turn = %+v llmCalls=%d last=%+v", finished.Turn, len(calls), calls[len(calls)-1])
	}
	if got := countPosts(counting.snapshot()); got != beforeLocalOnly {
		t.Fatalf("local-only turn posted to Teams: posts %d -> %d", beforeLocalOnly, got)
	}

	noncatalogSession := createSession("interop noncatalog")
	status, data := doManager(http.MethodPost, "/api/sessions/"+noncatalogSession+"/messages", fmt.Sprintf(`{"message":"hello","source":"chatgpt_plan","model":%q}`, fixture.NoncatalogModel))
	if status != http.StatusBadRequest {
		t.Fatalf("noncatalog plan model = %d %s, want 400", status, data)
	}

	forward := createSession("interop forward")
	postMessage(forward, fmt.Sprintf(`{"message":"Code the note and get it reviewed %s","source":"chatgpt_plan","model":%q}`, interopParentSentinel, fixture.Root.PlanModel))
	finished = interopPollSession(t, server, forward)
	if finished.Turn.Status != managerstate.Completed || finished.Turn.Output != "root final coded and reviewed" {
		t.Fatalf("forward turn = %+v reason=%q", finished.Turn, finished.Turn.Reason)
	}

	reverse := createSession("interop reverse")
	postMessage(reverse, fmt.Sprintf(`{"message":"Ask the local coder to apply the fix","source":"project","model":%q}`, fixture.ProjectRootModel))
	finished = interopPollSession(t, server, reverse)
	if finished.Turn.Status != managerstate.Completed || finished.Turn.Output != "project root final" {
		t.Fatalf("reverse turn = %+v reason=%q", finished.Turn, finished.Turn.Reason)
	}

	llmCalls, badAuth := llm.snapshot()
	if badAuth || len(llmCalls) == 0 {
		t.Fatalf("loopback provider auth failures=%v calls=%d", badAuth, len(llmCalls))
	}
	coderCalls := 0
	parentInRoot := false
	for _, call := range llmCalls {
		assertNoSentinel("provider request", call.Body, interopManagerToken, ready.APIKey, interopOutsideSentinel)
		if call.Instructions == interopCoderInstructions {
			coderCalls++
			assertNoSentinel("coder request", call.Body, interopParentSentinel)
		}
		if call.Instructions == localSmidrSystemPrompt && strings.Contains(call.Body, interopParentSentinel) {
			parentInRoot = true
		}
	}
	if coderCalls < 2 {
		t.Fatalf("coder provider calls = %d, want forward read turn plus reverse turn", coderCalls)
	}
	if !parentInRoot {
		t.Fatal("parent sentinel never reached the local root provider (script sanity)")
	}
	for _, req := range counting.snapshot() {
		assertNoSentinel("Teams request "+req.Method+" "+req.Path, req.Body, interopParentSentinel, interopOutsideSentinel, interopCoderSentinel, interopReverseSentinel, interopManagerToken, interopPlanToken)
	}
	teamRequests := counting.snapshot()
	toolOutputs, localOps := 0, 0
	for _, req := range teamRequests {
		if strings.HasSuffix(req.Path, "/tool-output") {
			toolOutputs++
		}
		if strings.HasSuffix(req.Path, "/local-operations") {
			localOps++
		}
	}
	if toolOutputs != 2 {
		t.Fatalf("tool-output posts from manager side = %d, want 2", toolOutputs)
	}
	if localOps < 3 {
		t.Fatalf("local-operations posts from manager side = %d, want coder, reviewer and the noncatalog probe", localOps)
	}
	completed = true
}
