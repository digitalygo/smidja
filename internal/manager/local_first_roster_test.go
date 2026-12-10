package manager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

const localFirstCoderWireName = "wrapped-coder"

const localFirstReviewerWireName = "wrapped-reviewer"

const localFirstRootWireName = "wrapped-root"

func localFirstTestManifest() privateconfig.Team {
	return privateconfig.Team{
		Name: "Local",
		Agents: []privateconfig.Agent{
			{Name: "smidr", Instructions: "Coordinate locally.", Model: "vendor/root-model", Tools: []string{"read", "git_status", "bash"}},
			{Name: "coder", Instructions: "Code carefully in the workspace.", Model: "local/coder-model", ModelSource: "chatgpt_plan", Tools: []string{"read", "list", "grep", "git_diff", "write", "edit", "bash", "unknown_tool"}},
			{Name: "reviewer", Instructions: "Review the workspace diff and report findings.", Model: "vendor/review-model", ModelSource: "project", Tools: []string{"read", "list", "grep", "git_diff", "git_status", "write", "bash"}},
			{Name: "ghost", Instructions: "Manifest only.", Model: "vendor/ghost-model", Tools: []string{"read"}},
		},
	}
}

func localFirstTestTeams() envai.TeamDetail {
	return envai.TeamDetail{
		ID:             "ceo-team",
		Name:           "Ceo",
		OrchestratorID: "agent-0",
		Members: []envai.TeamMemberDetail{
			{AgentDefinitionID: "agent-1", Name: "wrapped-coder", Role: "coder", Position: 1},
			{AgentDefinitionID: "agent-2", Name: "teams-only", Role: "teams-only", Position: 2},
			{AgentDefinitionID: "agent-3", Name: "wrapped-reviewer", Role: "reviewer", Position: 3},
		},
	}
}

func localFirstTestAgents() map[string]envai.AgentDefinition {
	return map[string]envai.AgentDefinition{
		"agent-0": {ID: "agent-0", AgentInput: envai.AgentInput{Name: "wrapped-root", Model: "vendor/teams-root", Mode: "primary"}},
		"agent-1": {ID: "agent-1", AgentInput: envai.AgentInput{Name: "wrapped-coder", Mode: "subagent", Config: map[string]any{envai.PlanModelConfigKey: "local/coder-model"}}},
		"agent-2": {ID: "agent-2", AgentInput: envai.AgentInput{Name: "teams-only", Model: "vendor/teams-only", Mode: "subagent"}},
		"agent-3": {ID: "agent-3", AgentInput: envai.AgentInput{Name: "wrapped-reviewer", Model: "vendor/review-model", Mode: "subagent"}},
	}
}

func localFirstRosterServer(t *testing.T, workspace string, configure func(*Config)) *Server {
	t.Helper()
	return testServer(t, func(c *Config) {
		c.LocalWorkspace = workspace
		c.LocalFirstTeam = "local-team"
		c.ManagedTeams = map[string]privateconfig.Team{"local-team": localFirstTestManifest()}
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
		if configure != nil {
			configure(c)
		}
	})
}

func TestLocalFirstWorkspaceResolution(t *testing.T) {
	dir := t.TempDir()
	resolved, err := resolveLocalFirstWorkspace(dir)
	if err != nil || resolved == "" {
		t.Fatalf("%q %v", resolved, err)
	}
	if _, err := filepath.EvalSymlinks(resolved); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", "relative/path", "/definitely/missing/smidja-ws", string(filepath.Separator), file, " /tmp "} {
		if _, err := resolveLocalFirstWorkspace(value); err == nil {
			t.Errorf("expected rejection of %q", value)
		}
	}
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "ws-link")
	if err := os.Symlink(dir, link); err == nil {
		got, err := resolveLocalFirstWorkspace(link)
		if err != nil || got != resolved {
			t.Fatalf("symlinked workspace %q %v want %q", got, err, resolved)
		}
	}
}

func TestLocalFirstRosterIntersectsTeamsAndManifest(t *testing.T) {
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	s := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.Remote = remote })
	roster, err := s.localFirstRoster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if roster.RootName != "smidr" || roster.RootWireName != localFirstRootWireName || len(roster.RootTools) != 2 || roster.RootTools[0] != "read" || roster.RootTools[1] != "git_status" {
		t.Fatalf("root %+v", roster)
	}
	if len(roster.Members) != 2 {
		t.Fatalf("members %+v", roster.Members)
	}
	coder := roster.Members[0]
	if coder.Name != "coder" || coder.WireName != localFirstCoderWireName || coder.AgentID != "agent-1" || coder.Model != "local/coder-model" || coder.Source != planSourceChatGPTPlan || coder.ManifestModel != "local/coder-model" || coder.ManifestSource != planSourceChatGPTPlan {
		t.Fatalf("coder %+v", coder)
	}
	reviewer, ok := roster.member("reviewer")
	if !ok || reviewer.WireName != localFirstReviewerWireName || reviewer.Model != "vendor/review-model" || reviewer.Source != planSourceProject {
		t.Fatalf("reviewer %+v %v", reviewer, ok)
	}
	if strings.Join(reviewer.Tools, ",") != "read,list,grep,git_diff,git_status" {
		t.Fatalf("reviewer tools %v", reviewer.Tools)
	}
	if coder.Instructions != "Code carefully in the workspace." {
		t.Fatalf("instructions %q", coder.Instructions)
	}
	wantTools := []string{"read", "list", "grep", "git_diff", "write", "edit"}
	if strings.Join(coder.Tools, ",") != strings.Join(wantTools, ",") {
		t.Fatalf("tools %v want %v", coder.Tools, wantTools)
	}
	if _, ok := roster.member("ghost"); ok {
		t.Fatal("manifest-only member must be excluded when Teams roster is available")
	}
	if _, ok := roster.member("teams-only"); ok {
		t.Fatal("Teams-only member must be excluded without a local manifest entry")
	}
	if remote.getTeamCalls != 1 || remote.getAgentCalls != 4 {
		t.Fatalf("metadata calls team=%d agent=%d", remote.getTeamCalls, remote.getAgentCalls)
	}
}

func TestLocalFirstRosterManifestOnlyWithoutCEOTeam(t *testing.T) {
	remote := &localFirstFakeRemote{}
	s := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.Remote = remote; c.CEOTeamID = "" })
	roster, err := s.localFirstRoster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(roster.Members) != 3 {
		t.Fatalf("members %+v", roster.Members)
	}
	coder, ok := roster.member("coder")
	if !ok || coder.Model != "local/coder-model" || coder.Source != planSourceChatGPTPlan || coder.AgentID != "" || coder.WireName != "" {
		t.Fatalf("coder %+v %v", coder, ok)
	}
	reviewer, ok := roster.member("reviewer")
	if !ok || reviewer.Model != "vendor/review-model" || reviewer.Source != planSourceProject || reviewer.WireName != "" {
		t.Fatalf("reviewer %+v %v", reviewer, ok)
	}
	if remote.getTeamCalls != 0 {
		t.Fatalf("unexpected Teams metadata calls: %d", remote.getTeamCalls)
	}
}

func TestLocalFirstRosterTeamsErrorsDoNotFallBack(t *testing.T) {
	sentinel := errors.New("teams offline sentinel")
	remote := &localFirstFakeRemote{teamErr: sentinel}
	s := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.Remote = remote })
	if _, err := s.localFirstRoster(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("expected teams error, got %v", err)
	}
	remote2 := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents(), agentErr: sentinel}
	s2 := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.Remote = remote2 })
	if _, err := s2.localFirstRoster(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("expected agent error, got %v", err)
	}
}

func TestLocalFirstRosterInvalidDeclaredLocalFailsClosed(t *testing.T) {
	agents := localFirstTestAgents()
	agents["agent-1"] = envai.AgentDefinition{ID: "agent-1", AgentInput: envai.AgentInput{Name: "wrapped-coder", Model: "vendor/teams-coder", Config: map[string]any{"source": 42}}}
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: agents}
	s := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.Remote = remote })
	roster, err := s.localFirstRoster(context.Background())
	if err == nil || roster != nil {
		t.Fatalf("invalid declared local member must fail closed: roster=%+v err=%v", roster, err)
	}
}

func TestLocalFirstRosterMatchesTeamsMemberByName(t *testing.T) {
	team := localFirstTestTeams()
	team.Members[0].Role = ""
	team.Members[0].Name = "coder"
	remote := &localFirstFakeRemote{team: team, agents: localFirstTestAgents()}
	s := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.Remote = remote })
	roster, err := s.localFirstRoster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	coder, ok := roster.member("coder")
	if !ok || coder.Model != "local/coder-model" {
		t.Fatalf("coder %+v %v", coder, ok)
	}
}

func TestLocalFirstRosterExplicitManifestMismatchExcludesMember(t *testing.T) {
	cases := []struct {
		name     string
		manifest func(*privateconfig.Team)
		agents   func(map[string]envai.AgentDefinition)
	}{
		{
			name: "project manifest persisted client",
			manifest: func(team *privateconfig.Team) {
				team.Agents[1].Model = "vendor/teams-coder"
				team.Agents[1].ModelSource = "project"
			},
		},
		{
			name: "explicit model mismatch against persisted project",
			manifest: func(team *privateconfig.Team) {
				team.Agents[1].Model = "vendor/other-model"
				team.Agents[1].ModelSource = "project"
			},
			agents: func(agents map[string]envai.AgentDefinition) {
				coder := agents["agent-1"]
				coder.Model = "vendor/teams-coder"
				coder.Config = map[string]any{"source": "project"}
				agents["agent-1"] = coder
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := localFirstTestManifest()
			if tc.manifest != nil {
				tc.manifest(&manifest)
			}
			agents := localFirstTestAgents()
			if tc.agents != nil {
				tc.agents(agents)
			}
			remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: agents}
			s := testServer(t, func(c *Config) {
				c.LocalWorkspace = t.TempDir()
				c.LocalFirstTeam = "local-team"
				c.ManagedTeams = map[string]privateconfig.Team{"local-team": manifest}
				c.WorkspaceID = "ws-1"
				c.CEOTeamID = "ceo-team"
				c.Remote = remote
			})
			roster, err := s.localFirstRoster(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := roster.member("coder"); ok {
				t.Fatalf("mismatched coder must be excluded: %+v", roster.Members)
			}
		})
	}
}

func TestLocalFirstManifestMatchesPersistedClientDirection(t *testing.T) {
	persistedProject := localFirstTeamsAgent{Source: planSourceProject, Model: "vendor/review-model", Valid: true}
	planAgent := privateconfig.Agent{Name: "coder", Model: "local/coder-model", ModelSource: planSourceChatGPTPlan}
	if localFirstManifestMatchesPersisted(planAgent, persistedProject) {
		t.Fatal("explicit chatgpt_plan manifest must not match a persisted project definition")
	}
	persistedPlan := localFirstTeamsAgent{Source: planSourceChatGPTPlan, Model: "local/coder-model", Valid: true}
	if !localFirstManifestMatchesPersisted(planAgent, persistedPlan) {
		t.Fatal("explicit chatgpt_plan manifest must match the same persisted plan definition")
	}
	wrongModel := planAgent
	wrongModel.Model = "local/other-model"
	if localFirstManifestMatchesPersisted(wrongModel, persistedPlan) {
		t.Fatal("explicit chatgpt_plan model must match the persisted plan model")
	}
	clientAgent := planAgent
	clientAgent.ModelSource = "client"
	if !localFirstManifestMatchesPersisted(clientAgent, persistedPlan) {
		t.Fatal("client alias manifest must match the equivalent persisted plan definition")
	}
	persistedClient := localFirstTeamsAgent{Source: "client", Model: "local/coder-model", Valid: true}
	if !localFirstManifestMatchesPersisted(planAgent, persistedClient) {
		t.Fatal("chatgpt_plan manifest must match the equivalent persisted client definition")
	}
	if localFirstManifestMatchesPersisted(clientAgent, persistedProject) {
		t.Fatal("client alias manifest must not match a persisted project definition")
	}
	implicitChanged := privateconfig.Agent{Name: "coder", Model: "vendor/other-model"}
	if localFirstManifestMatchesPersisted(implicitChanged, persistedPlan) {
		t.Fatal("implicit manifest must not adopt a server-changed plan model")
	}
	implicitExact := privateconfig.Agent{Name: "coder", Model: "local/coder-model"}
	if !localFirstManifestMatchesPersisted(implicitExact, persistedPlan) {
		t.Fatal("implicit manifest with the exact persisted plan model must match")
	}
	invalidRecord := persistedPlan
	invalidRecord.Valid = false
	if localFirstManifestMatchesPersisted(planAgent, invalidRecord) {
		t.Fatal("invalid persisted definition must not match")
	}
}

func TestLocalFirstRosterImplicitManifestAdoptsOnlyExactPlanModel(t *testing.T) {
	build := func(manifest privateconfig.Team) *Server {
		remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
		return testServer(t, func(c *Config) {
			c.LocalWorkspace = t.TempDir()
			c.LocalFirstTeam = "local-team"
			c.ManagedTeams = map[string]privateconfig.Team{"local-team": manifest}
			c.WorkspaceID = "ws-1"
			c.CEOTeamID = "ceo-team"
			c.Remote = remote
		})
	}
	changed := localFirstTestManifest()
	changed.Agents[1].Model = "vendor/manifest-coder"
	changed.Agents[1].ModelSource = ""
	roster, err := build(changed).localFirstRoster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := roster.member("coder"); ok {
		t.Fatalf("implicit manifest must not adopt the server plan model: %+v", roster.Members)
	}
	exact := localFirstTestManifest()
	exact.Agents[1].Model = "local/coder-model"
	exact.Agents[1].ModelSource = ""
	roster, err = build(exact).localFirstRoster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	coder, ok := roster.member("coder")
	if !ok || coder.Source != planSourceChatGPTPlan || coder.Model != "local/coder-model" || coder.WireName != localFirstCoderWireName || coder.ManifestModel != "local/coder-model" || coder.ManifestSource != planSourceProject {
		t.Fatalf("coder %+v %v", coder, ok)
	}
}

func TestLocalFirstRosterPrivateManifest(t *testing.T) {
	store, err := privateconfig.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	team := localFirstTestManifest()
	if _, err := store.ApplyOwner(privateconfig.Change{Action: "create", ID: "private:local", Kind: "team", Payload: mustJSON(t, team)}); err != nil {
		t.Fatal(err)
	}
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	s := testServer(t, func(c *Config) {
		c.Private = store
		c.LocalWorkspace = t.TempDir()
		c.LocalFirstTeam = "private:local"
		c.WorkspaceID = "ws-1"
		c.CEOTeamID = "ceo-team"
		c.Remote = remote
	})
	roster, err := s.localFirstRoster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := roster.member("coder"); !ok {
		t.Fatalf("members %+v", roster.Members)
	}
}

func TestLocalFirstManifestValidation(t *testing.T) {
	cases := []privateconfig.Team{
		{Agents: nil},
		{Name: "x", Agents: []privateconfig.Agent{{Name: "a", Instructions: "i", Model: "m/m"}, {Name: "a", Instructions: "i", Model: "m/m"}}},
		{Name: "x", Agents: []privateconfig.Agent{{Name: " padded", Instructions: "i", Model: "m/m"}}},
		{Name: "x", Agents: []privateconfig.Agent{{Name: "a", Instructions: "", Model: "m/m"}}},
		{Name: "x", Agents: []privateconfig.Agent{{Name: "a", Instructions: "i", Model: "m/m", ModelSource: "bogus"}}},
		{Name: "x", Agents: []privateconfig.Agent{{Name: "a", Instructions: "i", Model: "m/m", ModelSource: "client"}}},
	}
	for i, team := range cases {
		if _, err := validateLocalFirstManifest(team); err == nil {
			t.Errorf("case %d expected error", i)
		}
	}
	s := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.LocalFirstTeam = "raw-teams-id" })
	if _, err := s.localFirstRoster(context.Background()); err == nil {
		t.Fatal("raw Teams id must not be accepted as the local roster reference")
	}
	s2 := localFirstRosterServer(t, t.TempDir(), func(c *Config) { c.LocalFirstTeam = "private:missing" })
	if _, err := s2.localFirstRoster(context.Background()); err == nil {
		t.Fatal("missing private roster must error")
	}
}

func TestResolveLocalFirstTeamsAgent(t *testing.T) {
	cases := []struct {
		name   string
		config map[string]any
		model  string
		want   string
		source string
		valid  bool
	}{
		{"plain", nil, "vendor/model", "vendor/model", planSourceProject, true},
		{"plan key", map[string]any{envai.PlanModelConfigKey: "simulated-coder"}, "", "simulated-coder", planSourceChatGPTPlan, true},
		{"legacy client model", map[string]any{"client_model": "local/model"}, "vendor/model", "local/model", planSourceChatGPTPlan, true},
		{"legacy client source", map[string]any{"source": "client", "client_model": "local/model"}, "vendor/model", "local/model", planSourceChatGPTPlan, true},
		{"plan source matches plan key", map[string]any{"source": "chatgpt_plan", envai.PlanModelConfigKey: "local/model"}, "", "local/model", planSourceChatGPTPlan, true},
		{"project source conflicts with client model", map[string]any{"source": "project", "client_model": "local/model"}, "vendor/model", "", "", false},
		{"project source conflicts with plan key", map[string]any{"source": "project", envai.PlanModelConfigKey: "local/model"}, "", "", "", false},
		{"plan and client models differ", map[string]any{envai.PlanModelConfigKey: "local/model", "client_model": "local/other"}, "", "", "", false},
		{"bad source type", map[string]any{"source": 7}, "vendor/model", "", "", false},
		{"bad source value", map[string]any{"source": "nope"}, "vendor/model", "", "", false},
		{"bad client type", map[string]any{"client_model": 7}, "vendor/model", "", "", false},
		{"empty client", map[string]any{"client_model": ""}, "vendor/model", "", "", false},
		{"bad plan type", map[string]any{envai.PlanModelConfigKey: 7}, "", "", "", false},
		{"invalid model", nil, " bad model", "", "", false},
		{"empty model", nil, "", "", "", false},
	}
	for _, tc := range cases {
		got := resolveLocalFirstTeamsAgent(envai.AgentDefinition{ID: "a", AgentInput: envai.AgentInput{Model: tc.model, Config: tc.config}})
		if got.Valid != tc.valid || (tc.valid && (got.Model != tc.want || got.Source != tc.source)) {
			t.Errorf("%s: got %+v", tc.name, got)
		}
	}
}

func TestLocalFirstApprovedToolsIntersection(t *testing.T) {
	s := testServer(t, func(c *Config) {
		c.ToolBindings = map[string]ToolBinding{
			"myreader": {Name: "read"},
			"remoteed": {Name: "edit", ClientID: "laptop"},
			"shell":    {Name: "bash"},
		}
	})
	agent := privateconfig.Agent{Tools: []string{"myreader", "remoteed", "shell", "bash", "grep", "grep"}}
	got := s.localFirstApprovedTools(agent)
	if strings.Join(got, ",") != "read,grep" {
		t.Fatalf("approved %v", got)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
