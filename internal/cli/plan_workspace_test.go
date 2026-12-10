package cli

import (
	"os"
	"testing"
)

func TestWorkspaceOwnerFallbackRefusesAttestation(t *testing.T) {
	dir := planWorkspaceDir(t)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	original := platformWorkspaceOwnerUID
	defer func() { platformWorkspaceOwnerUID = original }()
	platformWorkspaceOwnerUID = nil
	if workspaceOwnedByCurrentUser(info) {
		t.Fatal("missing owner extractor reported workspace as owned")
	}
	if _, err := validateLocalWorkspace(dir, nil, ""); err == nil {
		t.Fatal("workspace validation accepted workspace without verifiable owner")
	}
	platformWorkspaceOwnerUID = func(os.FileInfo) (int, bool) { return os.Getuid() + 1, true }
	if workspaceOwnedByCurrentUser(info) {
		t.Fatal("workspace owned by another user reported as owned")
	}
	platformWorkspaceOwnerUID = func(os.FileInfo) (int, bool) { return os.Getuid(), false }
	if workspaceOwnedByCurrentUser(info) {
		t.Fatal("unverifiable owner reported as owned")
	}
	platformWorkspaceOwnerUID = original
	if !workspaceOwnedByCurrentUser(info) {
		t.Fatal("operator-owned workspace reported as unowned with platform extractor restored")
	}
}
