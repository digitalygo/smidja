package localworkspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func prepareSnapshotForTest(t *testing.T, workspace *Workspace) *repoContext {
	t.Helper()
	repo, err := workspace.prepareRepository(".")
	if err != nil {
		t.Fatalf("prepare snapshot: %v", err)
	}
	t.Cleanup(repo.cleanup)
	return repo
}

func TestPlatformSupportConstantsAndErrorMapping(t *testing.T) {
	if runtime.GOOS == "linux" {
		if !platformSupportsSecureCreate || !platformSupportsPinnedSnapshot {
			t.Fatal("linux must support secure create and pinned snapshots")
		}
	} else if platformSupportsSecureCreate || platformSupportsPinnedSnapshot {
		t.Fatal("non-linux platforms must not claim secure create or pinned snapshot support")
	}
	if result := failureForError(errUnsupportedPlatform, "fallback", "fallback"); result.Code != "unsupported_platform" {
		t.Fatalf("unsupported mapping: %+v", result)
	}
	if result := failureForError(errWorkspaceClosed, "fallback", "fallback"); result.Code != "workspace_closed" {
		t.Fatalf("closed mapping: %+v", result)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{".env", true},
		{"sub/credentials.json", true},
		{"a/b.go", false},
		{"refs/heads/main", false},
	} {
		if got := isProtectedRepoPath(tc.path); got != tc.want {
			t.Errorf("isProtectedRepoPath(%q) = %v want %v", tc.path, got, tc.want)
		}
	}
}

func TestSnapshotValidators(t *testing.T) {
	sha40 := strings.Repeat("a", 40)
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"main", true},
		{"v1.2.3", true},
		{"", false},
		{".", false},
		{"..", false},
		{".hidden", false},
		{"branch.lock", false},
		{"a..b", false},
		{"a b", false},
		{"a:b", false},
		{"a?b", false},
		{"a*b", false},
		{"a[b", false},
		{"a\\b", false},
		{"a~b", false},
		{"a^b", false},
	} {
		if got := validRefComponent(tc.value); got != tc.want {
			t.Errorf("validRefComponent(%q) = %v want %v", tc.value, got, tc.want)
		}
	}
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"refs/heads/main", true},
		{"refs/remotes/origin/main", true},
		{"heads/main", false},
		{"refs/heads/", false},
		{"refs/heads/main.", false},
		{"refs/heads/@{u}", false},
		{"refs//heads/main", false},
		{"refs/heads/bad..name", false},
	} {
		if got := validRefName(tc.value); got != tc.want {
			t.Errorf("validRefName(%q) = %v want %v", tc.value, got, tc.want)
		}
	}
	for _, tc := range []struct {
		line  string
		first bool
		want  bool
	}{
		{"# pack-refs with: peeled", true, true},
		{"# later comment", false, false},
		{"", true, false},
		{"^" + sha40, false, true},
		{"^zzzz", false, false},
		{sha40 + " refs/heads/main", false, true},
		{sha40 + " refs/pull/1/head", false, true},
		{sha40, false, false},
		{sha40 + " ", false, false},
		{"zzzz refs/heads/main", false, false},
		{sha40 + " heads/main", false, false},
	} {
		if got := validatePackedRefsLine(tc.line, tc.first, 40); got != tc.want {
			t.Errorf("validatePackedRefsLine(%q, %v) = %v want %v", tc.line, tc.first, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"pack-" + sha40 + ".pack", true},
		{"pack-" + sha40 + ".idx", true},
		{"pack-" + sha40 + ".rev", false},
		{"pack-xyz.pack", false},
		{"multi-pack-index", false},
		{"tmp_pack_123", false},
	} {
		if got := validPackFileName(tc.name, 40); got != tc.want {
			t.Errorf("validPackFileName(%q) = %v want %v", tc.name, got, tc.want)
		}
	}
	if !isLowerHexLength("ab12", 4) || isLowerHexLength("AB12", 4) || isLowerHexLength("ab1", 4) {
		t.Fatal("lower hex length checks failed")
	}
	budget := &snapshotBudget{total: maxGitSnapshotBytes}
	if budget.fits(1) || budget.add(1) == nil {
		t.Fatal("snapshot budget must reject overflow")
	}
	dir := t.TempDir()
	first := filepath.Join(dir, "a.txt")
	second := filepath.Join(dir, "b.txt")
	writeTestFile(t, first, "a")
	writeTestFile(t, second, "b")
	firstInfo, err := os.Lstat(first)
	if err != nil {
		t.Fatal(err)
	}
	secondInfo, err := os.Lstat(second)
	if err != nil {
		t.Fatal(err)
	}
	if identityMatches("", secondInfo) != true || identityMatches(identityOf(firstInfo), firstInfo) != true {
		t.Fatal("identity matches must accept empty expectation and equal identity")
	}
	if identityMatches(identityOf(firstInfo), secondInfo) != false {
		t.Fatal("identity matches must reject different inode")
	}
	if identityMatches(identityOf(firstInfo), nil) {
		t.Fatal("identity matches must reject nil info when an identity is expected")
	}
	if identityMatches("1:2", stubFileInfo{sys: "not-stat"}) {
		t.Fatal("identity matches must reject unverifiable info when an identity is expected")
	}
	snapshotFile := filepath.Join(dir, "written.txt")
	if err := writeSnapshotFile(snapshotFile, []byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := writeSnapshotFile(snapshotFile, []byte("data")); err == nil {
		t.Fatal("exclusive snapshot write must reject existing file")
	}
}

func TestGitSnapshotExcludesUntrustedMetadata(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	marker := filepath.Join(outside, "marker")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// v1\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	hookPath := filepath.Join(dir, ".git", "hooks", "post-index-change")
	writeTestFile(t, hookPath, "#!/bin/sh\ntouch "+marker+"\n")
	if err := os.Chmod(hookPath, 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, ".git", "info", "attributes"), "* filter=evil diff=evil merge=evil\n")
	writeTestFile(t, filepath.Join(dir, ".git", "info", "grafts"), "1111111111111111111111111111111111111111\n")
	writeTestFile(t, filepath.Join(dir, ".git", "FETCH_HEAD"), "2222222222222222222222222222222222222222\t\tbranch 'main' of example\n")
	writeTestFile(t, filepath.Join(dir, ".git", "objects", "info", "commit-graph"), "fake commit graph bytes")
	writeTestFile(t, filepath.Join(dir, ".git", "objects", "pack", "pack-3333333333333333333333333333333333333333.rev"), "fake rev")
	writeTestFile(t, filepath.Join(dir, ".git", "objects", "pack", "pack-3333333333333333333333333333333333333333.keep"), "")
	writeTestFile(t, filepath.Join(dir, ".git", "objects", "pack", "multi-pack-index"), "fake")
	writeTestFile(t, filepath.Join(dir, ".git", "objects", "pack", "pack-3333333333333333333333333333333333333333.pack.lock"), "")
	writeTestFile(t, filepath.Join(dir, ".git", "objects", "randomdir", "stray.txt"), "stray")
	writeTestFile(t, filepath.Join(dir, ".git", "refs", "stash"), strings.Repeat("c", 40)+"\n")
	writeTestFile(t, filepath.Join(dir, ".git", "refs", "notes", "note.txt"), "note")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// changed marker\n")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status with excluded metadata: %s", gitResultJSON(t, statusResult))
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "main.go", false)
	if !diffResult.OK || !strings.Contains(gitResultJSON(t, diffResult), "changed marker") {
		t.Fatalf("diff with excluded metadata: %s", gitResultJSON(t, diffResult))
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hook executed from excluded metadata: %v", err)
	}
	repo := prepareSnapshotForTest(t, workspace)
	allowedTop := map[string]bool{"HEAD": true, "config": true, "index": true, "packed-refs": true, "objects": true, "refs": true}
	topEntries, err := os.ReadDir(repo.gitDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range topEntries {
		if !allowedTop[entry.Name()] {
			t.Fatalf("unexpected snapshot top entry %q", entry.Name())
		}
	}
	for _, excluded := range []string{"description", "hooks", "info", "logs", "FETCH_HEAD", "commondir", "config.worktree"} {
		if _, err := os.Lstat(filepath.Join(repo.gitDir, excluded)); !os.IsNotExist(err) {
			t.Fatalf("excluded metadata %q present in snapshot", excluded)
		}
	}
	if _, err := os.Lstat(filepath.Join(repo.gitDir, "objects", "info")); !os.IsNotExist(err) {
		t.Fatal("objects/info present in snapshot")
	}
	packEntries, err := os.ReadDir(filepath.Join(repo.gitDir, "objects", "pack"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range packEntries {
		if strings.HasSuffix(entry.Name(), ".rev") || strings.HasSuffix(entry.Name(), ".keep") {
			t.Fatalf("unexpected pack sidecar %q in snapshot", entry.Name())
		}
	}
}

func TestValidateCompletedSnapshotRejectsTampering(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	workspace := openTestWorkspace(t, dir, false)
	cases := []struct {
		name   string
		tamper func(t *testing.T, repo *repoContext)
	}{
		{"commondir file", func(t *testing.T, repo *repoContext) {
			writeTestFile(t, filepath.Join(repo.gitDir, "commondir"), "/tmp/elsewhere\n")
		}},
		{"top symlink", func(t *testing.T, repo *repoContext) {
			if err := os.Symlink(dir, filepath.Join(repo.gitDir, "evil-link")); err != nil {
				t.Fatal(err)
			}
		}},
		{"invalid head", func(t *testing.T, repo *repoContext) {
			writeTestFile(t, filepath.Join(repo.gitDir, "HEAD"), "evil\n")
		}},
		{"altered config", func(t *testing.T, repo *repoContext) {
			writeTestFile(t, filepath.Join(repo.gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[diff \"evil\"]\n\tcommand = evil\n")
		}},
		{"objects info dir", func(t *testing.T, repo *repoContext) {
			writeTestFile(t, filepath.Join(repo.gitDir, "objects", "info", "alternates"), "/tmp/elsewhere\n")
		}},
		{"invalid loose ref", func(t *testing.T, repo *repoContext) {
			writeTestFile(t, filepath.Join(repo.gitDir, "refs", "heads", "evil-ref"), "not-a-sha\n")
		}},
		{"invalid packed refs", func(t *testing.T, repo *repoContext) {
			writeTestFile(t, filepath.Join(repo.gitDir, "packed-refs"), "zzzz refs/heads/main\n")
		}},
		{"missing head", func(t *testing.T, repo *repoContext) {
			if err := os.Remove(filepath.Join(repo.gitDir, "HEAD")); err != nil {
				t.Fatal(err)
			}
		}},
		{"index is directory", func(t *testing.T, repo *repoContext) {
			if err := os.Remove(filepath.Join(repo.gitDir, "index")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(repo.gitDir, "index"), 0755); err != nil {
				t.Fatal(err)
			}
		}},
		{"unknown refs namespace", func(t *testing.T, repo *repoContext) {
			writeTestFile(t, filepath.Join(repo.gitDir, "refs", "bogus", "thing"), strings.Repeat("d", 40)+"\n")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := prepareSnapshotForTest(t, workspace)
			tc.tamper(t, repo)
			if err := workspace.validateCompletedSnapshot(repo); err == nil {
				t.Fatalf("tampered snapshot %s must be rejected", tc.name)
			}
		})
	}
}

func TestGitSnapshotRejectsUnexpectedPinnedSources(t *testing.T) {
	cases := []struct {
		name   string
		modify func(t *testing.T, dir string, outside string)
	}{
		{"symlink in refs heads", func(t *testing.T, dir string, outside string) {
			target := filepath.Join(outside, "secret.txt")
			writeTestFile(t, target, "outside secret")
			if err := os.Symlink(target, filepath.Join(dir, ".git", "refs", "heads", "evil")); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink in pack dir", func(t *testing.T, dir string, outside string) {
			target := filepath.Join(outside, "fake.pack")
			writeTestFile(t, target, "fake pack")
			if err := os.Symlink(target, filepath.Join(dir, ".git", "objects", "pack", "pack-4444444444444444444444444444444444444444.pack")); err != nil {
				t.Fatal(err)
			}
		}},
		{"fifo in loose fanout", func(t *testing.T, dir string, outside string) {
			entries, err := os.ReadDir(filepath.Join(dir, ".git", "objects"))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.IsDir() && len(entry.Name()) == 2 {
					cmd := exec.Command("mkfifo", filepath.Join(dir, ".git", "objects", entry.Name(), "fifo-object"))
					if output, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("mkfifo: %v %s", err, output)
					}
					return
				}
			}
			t.Fatal("no loose fanout directory found")
		}},
		{"directory in loose fanout", func(t *testing.T, dir string, outside string) {
			entries, err := os.ReadDir(filepath.Join(dir, ".git", "objects"))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.IsDir() && len(entry.Name()) == 2 {
					if err := os.Mkdir(filepath.Join(dir, ".git", "objects", entry.Name(), "nested"), 0755); err != nil {
						t.Fatal(err)
					}
					return
				}
			}
			t.Fatal("no loose fanout directory found")
		}},
		{"loose ref invalid content", func(t *testing.T, dir string, outside string) {
			writeTestFile(t, filepath.Join(dir, ".git", "refs", "heads", "evil-ref"), "not-a-sha\n")
		}},
		{"packed refs invalid line", func(t *testing.T, dir string, outside string) {
			writeTestFile(t, filepath.Join(dir, ".git", "packed-refs"), "zzzz refs/heads/main\n")
		}},
		{"head invalid content", func(t *testing.T, dir string, outside string) {
			writeTestFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/bad..name\n")
		}},
		{"hardlinked pack file", func(t *testing.T, dir string, outside string) {
			target := filepath.Join(outside, "linked.pack")
			writeTestFile(t, target, "fake pack")
			if err := os.Link(target, filepath.Join(dir, ".git", "objects", "pack", "pack-5555555555555555555555555555555555555555.pack")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outside := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// v1\n")
			initTestRepo(t, dir)
			commitTestRepo(t, dir, "base")
			writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// changed marker\n")
			tc.modify(t, dir, outside)
			workspace := openTestWorkspace(t, dir, false)
			for _, result := range []Result{workspace.GitStatus(context.Background(), "."), workspace.GitDiff(context.Background(), ".", "main.go", false)} {
				if result.OK || !strings.Contains(gitResultJSON(t, result), "not approved") {
					t.Fatalf("unexpected pinned source %s must be refused: %s", tc.name, gitResultJSON(t, result))
				}
			}
		})
	}
}

func TestGitPackedRefsAndRemoteStyleRefs(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// v1\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	runTestGit(t, dir, "pack-refs", "--all")
	headSHA := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD"))
	writeTestFile(t, filepath.Join(dir, ".git", "refs", "remotes", "origin", "main"), headSHA+"\n")
	writeTestFile(t, filepath.Join(dir, ".git", "refs", "remotes", "origin", "HEAD"), "ref: refs/remotes/origin/main\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// packed changed\n")
	workspace := openTestWorkspace(t, dir, false)
	if result := workspace.GitStatus(context.Background(), "."); !result.OK {
		t.Fatalf("packed refs status: %s", gitResultJSON(t, result))
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "main.go", false)
	if !diffResult.OK || !strings.Contains(gitResultJSON(t, diffResult), "packed changed") {
		t.Fatalf("packed refs diff: %s", gitResultJSON(t, diffResult))
	}
}

func TestGitProtectedRenameDoesNotLeakNameOrContent(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".env"), "RENAME_SECRET_VALUE=TOPSECRET\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	runTestGit(t, dir, "mv", ".env", "public-renamed.txt")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("rename status: %s", gitResultJSON(t, statusResult))
	}
	statusJSON := gitResultJSON(t, statusResult)
	if strings.Contains(statusJSON, ".env") || strings.Contains(statusJSON, "RENAME_SECRET_VALUE") || strings.Contains(statusJSON, "TOPSECRET") {
		t.Fatalf("protected rename leaked in status: %s", statusJSON)
	}
	for _, file := range decodeData[GitResult](t, statusResult).Files {
		if strings.Contains(file.OriginalPath, ".env") || strings.Contains(file.Path, ".env") {
			t.Fatalf("protected original in rename record: %+v", file)
		}
	}
	stagedResult := workspace.GitDiff(context.Background(), ".", "", true)
	if !stagedResult.OK {
		t.Fatalf("staged diff after protected rename: %s", gitResultJSON(t, stagedResult))
	}
	stagedJSON := gitResultJSON(t, stagedResult)
	if strings.Contains(stagedJSON, ".env") || strings.Contains(stagedJSON, "TOPSECRET") {
		t.Fatalf("protected rename leaked in staged diff: %s", stagedJSON)
	}
	if result := workspace.GitDiff(context.Background(), ".", "public-renamed.txt", true); result.OK {
		t.Fatalf("explicit staged diff of renamed protected blob must be denied: %s", gitResultJSON(t, result))
	}
	if result := workspace.GitDiff(context.Background(), ".", "public-renamed.txt", false); result.OK {
		t.Fatalf("explicit unstaged diff of renamed protected blob must be denied: %s", gitResultJSON(t, result))
	}
}

func TestGitProtectedDestinationRenameDoesNotLeakName(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "old.go"), "package benign\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	runTestGit(t, dir, "mv", "old.go", ".env")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("destination rename status: %s", gitResultJSON(t, statusResult))
	}
	if strings.Contains(gitResultJSON(t, statusResult), ".env") {
		t.Fatalf("protected destination leaked in status: %s", gitResultJSON(t, statusResult))
	}
}

func TestWorkspaceHandleSurvivesLexicalPathReplacement(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "note.txt"), "original body\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// v1\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// lifespan changed\n")
	workspace, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if result := workspace.Read("note.txt"); !result.OK || !strings.Contains(gitResultJSON(t, result), "original body") {
			t.Fatalf("read attempt %d: %s", attempt, gitResultJSON(t, result))
		}
		if result := workspace.List("."); !result.OK {
			t.Fatalf("list attempt %d: %s", attempt, gitResultJSON(t, result))
		}
		if result := workspace.Grep(context.Background(), ".", "original body"); !result.OK {
			t.Fatalf("grep attempt %d: %s", attempt, gitResultJSON(t, result))
		}
		if result := workspace.GitStatus(context.Background(), "."); !result.OK {
			t.Fatalf("status attempt %d: %s", attempt, gitResultJSON(t, result))
		}
		if result := workspace.GitDiff(context.Background(), ".", "main.go", false); !result.OK || !strings.Contains(gitResultJSON(t, result), "lifespan changed") {
			t.Fatalf("diff attempt %d: %s", attempt, gitResultJSON(t, result))
		}
		if _, err := workspace.GitDir("."); err != nil {
			t.Fatalf("git dir attempt %d: %v", attempt, err)
		}
		if err := workspace.ValidateGitRepository("."); err != nil {
			t.Fatalf("validate attempt %d: %v", attempt, err)
		}
		if _, err := workspace.Confine("note.txt"); err != nil {
			t.Fatalf("confine attempt %d: %v", attempt, err)
		}
	}
	moved := filepath.Join(filepath.Dir(dir), "moved-workspace")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(moved)
	replacement := t.TempDir()
	writeTestFile(t, filepath.Join(replacement, "note.txt"), "replacement body\n")
	if err := os.Symlink(replacement, dir); err != nil {
		t.Fatal(err)
	}
	if result := workspace.Read("note.txt"); !result.OK || !strings.Contains(gitResultJSON(t, result), "original body") || strings.Contains(gitResultJSON(t, result), "replacement body") {
		t.Fatalf("read after lexical replacement must use pinned root: %s", gitResultJSON(t, result))
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "main.go", false)
	if !diffResult.OK || !strings.Contains(gitResultJSON(t, diffResult), "lifespan changed") {
		t.Fatalf("git diff after lexical replacement must use pinned root: %s", gitResultJSON(t, diffResult))
	}
	if err := workspace.Close(); err != nil {
		t.Fatal(err)
	}
	if err := workspace.Close(); err != nil {
		t.Fatalf("double close: %v", err)
	}
	if result := workspace.Read("note.txt"); result.OK || result.Code != "workspace_closed" {
		t.Fatalf("read after close: %+v", result)
	}
	if result := workspace.GitStatus(context.Background(), "."); result.OK || result.Code != "workspace_closed" {
		t.Fatalf("status after close: %+v", result)
	}
	if result := workspace.GitDiff(context.Background(), ".", "main.go", false); result.OK || result.Code != "workspace_closed" {
		t.Fatalf("diff after close: %+v", result)
	}
	if _, err := workspace.GitDir("."); err == nil {
		t.Fatal("git dir after close must fail")
	}
	if err := workspace.ValidateGitRepository("."); err == nil {
		t.Fatal("validate after close must fail")
	}
	if _, err := workspace.Confine("note.txt"); err == nil {
		t.Fatal("confine after close must fail")
	}
	if _, err := workspace.ResolveRel("note.txt"); err == nil {
		t.Fatal("resolve after close must fail")
	}
}
