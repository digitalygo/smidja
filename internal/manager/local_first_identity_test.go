package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/localworkspace"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
)

func TestLocalFirstTurnToolsRetainApprovedRoot(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "ws")
	if err := os.Mkdir(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	original := "workspace note body"
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	tools, err := s.localFirstTools(context.Background(), localFirstSession(), "coder")
	if err != nil {
		t.Fatal(err)
	}
	defer closeLocalFirstTools(tools)

	moved := replaceLocalFirstWorkspace(t, workspace)

	result := findTool(t, tools, "read").Exec(context.Background(), json.RawMessage(`{"path":"note.txt"}`))
	if result.IsError || !strings.Contains(resultText(result), original) || strings.Contains(resultText(result), "evil replacement body") {
		t.Fatalf("turn read must stay on approved root: %q", resultText(result))
	}
	sum := sha256.Sum256([]byte(original))
	writeArgs, _ := json.Marshal(map[string]string{"path": "note.txt", "content": "pwned", "expected_sha256": hex.EncodeToString(sum[:])})
	result = findTool(t, tools, "write").Exec(context.Background(), writeArgs)
	if !result.IsError {
		t.Fatalf("write after root replacement must fail closed: %q", resultText(result))
	}
	for path, want := range map[string]string{
		filepath.Join(workspace, "note.txt"): "evil replacement body",
		filepath.Join(moved, "note.txt"):     original,
	} {
		body, err := os.ReadFile(path)
		if err != nil || string(body) != want {
			t.Fatalf("%s = %q err=%v want %q", path, body, err, want)
		}
	}
}

func replaceLocalFirstWorkspace(t *testing.T, workspace string) string {
	t.Helper()
	moved := workspace + "-moved"
	t.Cleanup(func() { _ = os.RemoveAll(moved) })
	if err := os.Rename(workspace, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("evil replacement body"), 0o600); err != nil {
		t.Fatal(err)
	}
	return moved
}

func TestLivePlanPinsRootBeforeCatalogAuthorization(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "unchanged"
		if replace {
			name = "replaced"
		}
		t.Run(name, func(t *testing.T) {
			workspace, _ := localFirstWorkspaceFixture(t)
			remote := newFakeLocalDelegationRemote()
			live := newFakeLivePlan("live-model")
			live.catalogHook = func(int) ([]planinference.CatalogEntry, error) {
				if replace {
					replaceLocalFirstWorkspace(t, workspace)
				}
				return live.catalog, nil
			}
			s := localDelegationTestServer(t, remote, live)
			s.cfg.LocalWorkspace = workspace
			session := newChatSession(t, s)
			if _, err := s.cfg.Store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, "request", "task", "live-model", planSourceChatGPTPlan, false, planModeLive); err != nil {
				t.Fatal(err)
			}
			s.runLivePlanTurn(session.ID, "request")
			wantStatus, wantCalls := managerstate.Completed, 1
			if replace {
				wantStatus, wantCalls = managerstate.Paused, 0
			}
			updated := getChat(t, s, session.ID)
			if updated.Turn.Status != wantStatus || streamCalls(live) != wantCalls {
				t.Fatalf("turn status = %s, stream calls = %d", updated.Turn.Status, streamCalls(live))
			}
		})
	}
}

func TestLocalFirstCommandsRejectAReplacementBeforeStartingOperation(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	s := localFirstToolServer(t, workspace, remote, &localFirstFakeLivePlan{})
	ctx := context.Background()
	tools, err := s.localFirstTools(ctx, localFirstSession(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeLocalFirstTools(tools)
	replaceLocalFirstWorkspace(t, workspace)
	for name, arguments := range map[string]string{
		"calculator":    `{"expression":"1+1"}`,
		"delegate_task": `{"description":"Check local notes","prompt":"Read the note","subagent_type":"coder"}`,
	} {
		result := findTool(t, tools, name).Exec(ctx, json.RawMessage(arguments))
		if !result.IsError || !strings.Contains(resultText(result), "workspace is unavailable") {
			t.Fatalf("%s result: %s", name, resultText(result))
		}
	}
	if len(remote.ops) != 0 || len(remote.chatTeams) != 0 {
		t.Fatal("an operation started without the approved workspace")
	}
}

func TestLocalDelegationRetainsApprovedRootBetweenResolutionAndStart(t *testing.T) {
	ctx := context.Background()
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := newFakeLocalDelegationRemote()
	live := newFakeLivePlan("local/coder-model")
	s := localDelegationTestServer(t, remote, live)
	s.cfg.LocalWorkspace = workspace
	session := newChatSession(t, s)
	session, err := s.cfg.Store.AttachSessionIdentity(session.ID, "chat", "ceo", "ceo-team")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, eligible, err := s.resolveLocalDelegationSnapshot(ctx)
	if err != nil || !eligible {
		t.Fatalf("resolve: eligible=%v err=%v", eligible, err)
	}
	replaceLocalFirstWorkspace(t, workspace)
	turn, err := s.startLocalDelegationTurn(session, "req", "task", snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer s.cancelPlanTurn(session.ID, "req")
	grant := s.resolveLiveBoundAuthority(session.ChatID, turn.TurnID)
	result := grant.execute(ctx, envai.ToolRequest{ToolName: "read", Args: json.RawMessage(`{"path":"note.txt"}`)})
	encoded, _ := json.Marshal(result)
	if !result.OK || !strings.Contains(string(encoded), "workspace note body") {
		t.Fatalf("paid root lost approved descriptor: %s", encoded)
	}
	if s.handleLocalDelegationAssign(ctx, session, snapshot, envai.LocalDelegationAssign{Agent: "wrapped-coder", Model: "local/coder-model", Task: "Read the note"}) || streamCalls(live) != 0 {
		t.Fatal("local child accepted a replacement workspace")
	}
}

func TestPinnedChildToolsRejectMismatchedBoundWorkspace(t *testing.T) {
	workspace, _ := localFirstWorkspaceFixture(t)
	remote := &localFirstFakeRemote{team: localFirstTestTeams(), agents: localFirstTestAgents()}
	plan := &localFirstFakeLivePlan{catalog: []planinference.CatalogEntry{{Model: "local/coder-model"}}}
	s := localFirstToolServer(t, workspace, remote, plan)
	bound, err := localworkspace.Open(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer bound.Close()
	member := localDelegationMemberSnapshot{logicalName: "coder", wireName: "wrapped-coder", source: planSourceChatGPTPlan, model: "local/coder-model", tools: []string{"read"}}
	tools, err := s.pinnedLocalFirstTools(context.Background(), localFirstSession(), member, bound)
	if err == nil {
		closeLocalFirstTools(tools)
		t.Fatal("child tools bound to a different root must fail closed")
	}
}
