package localtask

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/digitalygo/smidja/internal/localworkspace"
)

func TestRunWorkspaceFailsClosedWhenRootSwappedDuringApproval(t *testing.T) {
	workspacePath := localTaskWorkspace(t)
	handle, err := localworkspace.Open(workspacePath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	parent := filepath.Dir(workspacePath)
	moved := filepath.Join(parent, "moved-during-approval")
	runner := &fakeRunner{available: true, result: RawResult{Output: []byte("ran\n"), ExitCode: 0}}
	approver := &fakeApprover{onApprove: func(context.Context) (bool, error) {
		if err := os.Rename(workspacePath, moved); err != nil {
			return false, err
		}
		if err := os.Mkdir(workspacePath, 0o755); err != nil {
			return false, err
		}
		if err := os.WriteFile(filepath.Join(workspacePath, "note.txt"), []byte("evil replacement"), 0o644); err != nil {
			return false, err
		}
		return true, nil
	}}
	commands := map[string]Command{"hello": {Script: "printf hello", Paths: []string{"note.txt"}}}
	service := newFakeService(t, runner, approver, commands)
	result := service.RunWorkspace(context.Background(), handle, "hello")
	if result.OK || result.Code != "workspace_changed" {
		t.Fatalf("expected workspace_changed, got %+v", result)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("runner must not run after root swap: %+v", runner.calls)
	}
	if len(approver.requests) != 1 || approver.requests[0].Directory != handle.RootPath() {
		t.Fatalf("approval directory = %+v want %q", approver.requests, handle.RootPath())
	}
	body, err := os.ReadFile(filepath.Join(workspacePath, "note.txt"))
	if err != nil || string(body) != "evil replacement" {
		t.Fatalf("replacement changed: %q %v", body, err)
	}
	body, err = os.ReadFile(filepath.Join(moved, "note.txt"))
	if err != nil || string(body) != "workspace note" {
		t.Fatalf("original changed: %q %v", body, err)
	}
}

func TestRunWorkspaceNilAndClosedHandlesFailClosed(t *testing.T) {
	workspacePath := localTaskWorkspace(t)
	runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
	service := newFakeService(t, runner, &fakeApprover{}, nil)
	if result := service.RunWorkspace(context.Background(), nil, "hello"); result.OK || result.Code != "snapshot_failed" {
		t.Fatalf("nil workspace result = %+v", result)
	}
	closed, err := localworkspace.Open(workspacePath, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if result := service.RunWorkspace(context.Background(), closed, "hello"); result.OK || result.Code != "snapshot_failed" {
		t.Fatalf("closed workspace result = %+v", result)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("runner calls = %d", len(runner.calls))
	}
}

func TestRunWorkspaceRetainedHandleRunsApprovedSnapshot(t *testing.T) {
	workspacePath := localTaskWorkspace(t)
	handle, err := localworkspace.Open(workspacePath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	runner := &fakeRunner{available: true, result: RawResult{Output: []byte("hello from fake\n"), ExitCode: 0}}
	approver := &fakeApprover{}
	commands := map[string]Command{"hello": {Script: "printf hello", Paths: []string{"note.txt", "sub/inner.txt"}}}
	service := newFakeService(t, runner, approver, commands)
	result := service.RunWorkspace(context.Background(), handle, "hello")
	if !result.OK || len(runner.calls) != 1 {
		t.Fatalf("result=%+v calls=%d", result, len(runner.calls))
	}
	if runner.contents["note.txt"] != "workspace note" || runner.contents["sub/inner.txt"] != "inner body" {
		t.Fatalf("snapshot contents = %+v", runner.contents)
	}
}
