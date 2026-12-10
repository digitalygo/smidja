package localworkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func installPortableFallback(t *testing.T, withoutStat bool) {
	t.Helper()
	originalBackend := platformPinnedBackend
	originalIdentity := platformFileIdentity
	originalLinkCount := platformLinkCount
	t.Cleanup(func() {
		platformPinnedBackend = originalBackend
		platformFileIdentity = originalIdentity
		platformLinkCount = originalLinkCount
	})
	platformPinnedBackend = pinnedBackend{}
	if withoutStat {
		platformFileIdentity = nil
		platformLinkCount = nil
	}
}

func fallbackRepoWorkspace(t *testing.T) *Workspace {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// fallback marker v1\n")
	writeTestFile(t, filepath.Join(dir, "note.txt"), "fallback secret body\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// fallback marker v2\n")
	return openTestWorkspace(t, dir, false)
}

func TestPortableFallbackWithoutStatRefusesFileContent(t *testing.T) {
	installPortableFallback(t, true)
	workspace := fallbackRepoWorkspace(t)
	info, err := os.Lstat(filepath.Join(workspace.RootPath(), "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if identityOf(info) != "" {
		t.Fatal("unverifiable file identity must be empty")
	}
	if _, known := linkCountOf(info); known {
		t.Fatal("unverifiable link count must report unknown")
	}
	if !hasHardLink(info) {
		t.Fatal("unknown link count must be treated as a hard link")
	}
	read := workspace.Read("note.txt")
	if read.OK || read.Code != "unsupported_platform" {
		t.Fatalf("read without verifiable stat: %s", resultJSON(t, read))
	}
	if strings.Contains(resultJSON(t, read), "fallback secret body") {
		t.Fatal("read without verifiable stat leaked file content")
	}
	listing := workspace.List(".")
	if !listing.OK {
		t.Fatalf("list without verifiable stat: %s", resultJSON(t, listing))
	}
	listed := decodeData[Listing](t, listing)
	found := false
	for _, entry := range listed.Entries {
		if entry.Name == "note.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("listing missing note.txt: %+v", listed)
	}
	grep := workspace.Grep(context.Background(), ".", "fallback secret")
	if !grep.OK || len(decodeData[[]Match](t, grep)) != 0 {
		t.Fatalf("grep without verifiable stat must return no matches: %s", resultJSON(t, grep))
	}
	if strings.Contains(resultJSON(t, grep), "fallback secret body") {
		t.Fatal("grep without verifiable stat leaked file content")
	}
	if result := workspace.Write(Arguments{Path: "made.txt", Content: "made body"}); result.OK || result.Code != "unsupported_platform" {
		t.Fatalf("write without secure create: %s", resultJSON(t, result))
	}
	if result := workspace.Edit(Arguments{Path: "note.txt", OldText: "fallback", NewText: "changed", ExpectedSHA256: shaOf("fallback secret body\n")}); result.OK {
		t.Fatalf("edit without verifiable stat must fail: %s", resultJSON(t, result))
	}
	if result := workspace.GitStatus(context.Background(), "."); result.OK || result.Code != "unsupported_platform" {
		t.Fatalf("git status without pinned snapshot: %s", resultJSON(t, result))
	}
	if result := workspace.GitDiff(context.Background(), ".", "main.go", false); result.OK || result.Code != "unsupported_platform" {
		t.Fatalf("git diff without pinned snapshot: %s", resultJSON(t, result))
	}
	if err := workspace.pinned.renameSameDir("note.txt", "renamed.txt"); !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("rename without backend: %v", err)
	}
	if err := workspace.pinned.remove("note.txt"); !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("remove without backend: %v", err)
	}
	if _, _, err := workspace.pinned.openPinnedDirChain([]string{".git"}); !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("pinned chain without backend: %v", err)
	}
	if _, _, err := workspace.pinned.openPinnedChildDir(&pinnedDir{}, ".git"); !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("pinned child dir without backend: %v", err)
	}
	if _, _, err := workspace.pinned.openPinnedChildFile(&pinnedDir{}, "HEAD", os.O_RDONLY, 0); !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("pinned child file without backend: %v", err)
	}
	if _, err := workspace.pinned.readPinnedDir(&pinnedDir{}); !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("read pinned dir without backend: %v", err)
	}
	if _, err := workspace.Confine("note.txt"); err != nil {
		t.Fatalf("confine uses only portable metadata: %v", err)
	}
}

func TestPortableRootBackendReadsButRefusesWritesAndGit(t *testing.T) {
	installPortableFallback(t, false)
	workspace := fallbackRepoWorkspace(t)
	read := workspace.Read("note.txt")
	if !read.OK || !strings.Contains(resultJSON(t, read), "fallback secret body") {
		t.Fatalf("read through portable root backend: %s", resultJSON(t, read))
	}
	if result := workspace.List("."); !result.OK {
		t.Fatalf("list through portable root backend: %s", resultJSON(t, result))
	}
	grep := workspace.Grep(context.Background(), ".", "fallback secret")
	if !grep.OK || len(decodeData[[]Match](t, grep)) != 1 {
		t.Fatalf("grep through portable root backend: %s", resultJSON(t, grep))
	}
	file, err := workspace.pinned.openFile("note.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("read-only open through portable root backend: %v", err)
	}
	file.Close()
	if _, err := workspace.pinned.openFile("note.txt", os.O_WRONLY, 0); !errors.Is(err, errUnsupportedPlatform) {
		t.Fatalf("write open through portable root backend: %v", err)
	}
	if result := workspace.Write(Arguments{Path: "made.txt", Content: "made body"}); result.OK || result.Code != "unsupported_platform" {
		t.Fatalf("write without secure create backend: %s", resultJSON(t, result))
	}
	if result := workspace.Edit(Arguments{Path: "note.txt", OldText: "fallback", NewText: "changed", ExpectedSHA256: shaOf("fallback secret body\n")}); result.OK || result.Code != "unsupported_platform" {
		t.Fatalf("edit without secure create backend: %s", resultJSON(t, result))
	}
	if result := workspace.GitStatus(context.Background(), "."); result.OK || result.Code != "unsupported_platform" {
		t.Fatalf("git status without pinned snapshot backend: %s", resultJSON(t, result))
	}
	if result := workspace.GitDiff(context.Background(), ".", "main.go", false); result.OK || result.Code != "unsupported_platform" {
		t.Fatalf("git diff without pinned snapshot backend: %s", resultJSON(t, result))
	}
}
