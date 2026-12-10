package localworkspace

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, output)
	}
	return string(output)
}

func initTestRepo(t *testing.T, dir string) {
	t.Helper()
	runTestGit(t, dir, "init", "-q", "-b", "main")
}

func commitTestRepo(t *testing.T, dir string, message string) {
	t.Helper()
	runTestGit(t, dir, "add", "-A")
	runTestGit(t, dir, "-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-qm", message)
}

func gitResultJSON(t *testing.T, result Result) string {
	t.Helper()
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func findGitFile(files []GitFile, path string) (GitFile, bool) {
	for _, file := range files {
		if file.Path == path {
			return file, true
		}
	}
	return GitFile{}, false
}

func TestGitStatusAndDiffBenignGoRepo(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/repo\n\ngo 1.26\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() {}\n")
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() { println(\"changed marker\") }\n")
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "untracked note\n")
	writeTestFile(t, filepath.Join(dir, "debug.log"), "ignored log body\n")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status: %s", gitResultJSON(t, statusResult))
	}
	status := decodeData[GitResult](t, statusResult)
	if status.Branch != "main" {
		t.Fatalf("branch %q files %+v", status.Branch, status.Files)
	}
	mainFile, ok := findGitFile(status.Files, "main.go")
	if !ok || mainFile.IndexStatus != " " || mainFile.WorktreeStatus != "M" {
		t.Fatalf("main status %+v ok=%v all=%+v", mainFile, ok, status.Files)
	}
	if _, ok := findGitFile(status.Files, "notes.txt"); !ok {
		t.Fatalf("untracked note missing: %+v", status.Files)
	}
	if _, ok := findGitFile(status.Files, "debug.log"); ok {
		t.Fatalf("ignored file listed: %+v", status.Files)
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "main.go", false)
	if !diffResult.OK {
		t.Fatalf("diff: %s", gitResultJSON(t, diffResult))
	}
	diff := decodeData[GitResult](t, diffResult)
	if !strings.Contains(diff.Output, "diff --git a/main.go b/main.go") || !strings.Contains(diff.Output, "changed marker") || !strings.Contains(diff.Output, "--- a/main.go") {
		t.Fatalf("diff output %q", diff.Output)
	}
	runTestGit(t, dir, "add", "main.go")
	stagedStatusResult := workspace.GitStatus(context.Background(), ".")
	if !stagedStatusResult.OK {
		t.Fatalf("staged status: %s", gitResultJSON(t, stagedStatusResult))
	}
	stagedStatus := decodeData[GitResult](t, stagedStatusResult)
	stagedFile, ok := findGitFile(stagedStatus.Files, "main.go")
	if !ok || stagedFile.IndexStatus != "M" || stagedFile.WorktreeStatus != " " {
		t.Fatalf("staged main status %+v ok=%v", stagedFile, ok)
	}
	stagedDiffResult := workspace.GitDiff(context.Background(), ".", "", true)
	if !stagedDiffResult.OK {
		t.Fatalf("staged diff: %s", gitResultJSON(t, stagedDiffResult))
	}
	if stagedDiff := decodeData[GitResult](t, stagedDiffResult); !strings.Contains(stagedDiff.Output, "changed marker") {
		t.Fatalf("staged diff output %q", stagedDiff.Output)
	}
	emptyDiff := workspace.GitDiff(context.Background(), ".", "main.go", false)
	if !emptyDiff.OK {
		t.Fatalf("unstaged after stage: %s", gitResultJSON(t, emptyDiff))
	}
	if output := decodeData[GitResult](t, emptyDiff).Output; output != "" {
		t.Fatalf("unstaged diff after stage = %q", output)
	}
}

func TestGitDiffDeniesProtectedFilesAndScopesResults(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// v1\n")
	writeTestFile(t, filepath.Join(dir, ".env"), "SECRET_ENV_V1\n")
	writeTestFile(t, filepath.Join(dir, "credentials.json"), "{\"v\":1}\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// changed marker\n")
	writeTestFile(t, filepath.Join(dir, ".env"), "SECRET_ENV_V2\n")
	writeTestFile(t, filepath.Join(dir, "credentials.json"), "{\"v\":2}\n")
	workspace := openTestWorkspace(t, dir, false)
	for _, file := range []string{".env", "credentials.json"} {
		result := workspace.GitDiff(context.Background(), ".", file, false)
		if result.OK || strings.Contains(gitResultJSON(t, result), "SECRET_ENV_V2") {
			t.Fatalf("protected diff %s: %s", file, gitResultJSON(t, result))
		}
	}
	unfiltered := workspace.GitDiff(context.Background(), ".", "", false)
	if !unfiltered.OK {
		t.Fatalf("unfiltered diff: %s", gitResultJSON(t, unfiltered))
	}
	output := decodeData[GitResult](t, unfiltered).Output
	if !strings.Contains(output, "changed marker") || strings.Contains(output, "SECRET_ENV") || strings.Contains(output, ".env") || strings.Contains(output, "credentials.json") {
		t.Fatalf("scoped diff %q", output)
	}
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status: %s", gitResultJSON(t, statusResult))
	}
	statusJSON := gitResultJSON(t, statusResult)
	if strings.Contains(statusJSON, "SECRET_ENV") || strings.Contains(statusJSON, ".env") || strings.Contains(statusJSON, "credentials.json") {
		t.Fatalf("status leaked protected paths: %s", statusJSON)
	}
	if invalid := workspace.GitDiff(context.Background(), ".", "../secret.txt", false); invalid.OK {
		t.Fatal("invalid repo file must be denied")
	}
}

func TestGitNestedRepositoryLayout(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// root v1\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "root base")
	nested := filepath.Join(dir, "nested")
	writeTestFile(t, filepath.Join(nested, "inner.go"), "package nested\n// inner v1\n")
	writeTestFile(t, filepath.Join(nested, "pkg", "util.go"), "package pkg\n// util v1\n")
	initTestRepo(t, nested)
	commitTestRepo(t, nested, "nested base")
	writeTestFile(t, filepath.Join(nested, "inner.go"), "package nested\n// inner changed\n")
	writeTestFile(t, filepath.Join(nested, "pkg", "util.go"), "package pkg\n// util changed\n")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("root status: %s", gitResultJSON(t, statusResult))
	}
	rootStatus := decodeData[GitResult](t, statusResult)
	if _, ok := findGitFile(rootStatus.Files, "nested/"); !ok {
		t.Fatalf("nested repo entry missing: %+v", rootStatus.Files)
	}
	if _, ok := findGitFile(rootStatus.Files, "nested/inner.go"); ok {
		t.Fatalf("nested interior leaked into root status: %+v", rootStatus.Files)
	}
	nestedDiff := workspace.GitDiff(context.Background(), "nested", "inner.go", false)
	if !nestedDiff.OK || !strings.Contains(gitResultJSON(t, nestedDiff), "inner changed") {
		t.Fatalf("nested diff: %s", gitResultJSON(t, nestedDiff))
	}
	deepDiff := workspace.GitDiff(context.Background(), "nested/pkg", "pkg/util.go", false)
	if !deepDiff.OK || !strings.Contains(gitResultJSON(t, deepDiff), "util changed") {
		t.Fatalf("deep nested diff: %s", gitResultJSON(t, deepDiff))
	}
	nestedStatus := workspace.GitStatus(context.Background(), "nested/pkg")
	if !nestedStatus.OK {
		t.Fatalf("nested subdir status: %s", gitResultJSON(t, nestedStatus))
	}
}

func TestGitWorkspaceBelowExternalRepositoryIsDenied(t *testing.T) {
	parent := t.TempDir()
	writeTestFile(t, filepath.Join(parent, "main.go"), "package main\n")
	initTestRepo(t, parent)
	commitTestRepo(t, parent, "base")
	workspaceDir := filepath.Join(parent, "subworkspace")
	writeTestFile(t, filepath.Join(workspaceDir, "note.txt"), "local note\n")
	workspace := openTestWorkspace(t, workspaceDir, false)
	if result := workspace.GitStatus(context.Background(), "."); result.OK {
		t.Fatalf("external repository must not be trusted: %s", gitResultJSON(t, result))
	}
	if result := workspace.GitDiff(context.Background(), ".", "", false); result.OK {
		t.Fatal("external repository diff must be denied")
	}
}

func TestGitSymlinkChangesDoNotLeakOutsideContent(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	writeTestFile(t, outsideFile, "OUTSIDE_SECRET_BODY")
	writeTestFile(t, filepath.Join(dir, "real.txt"), "real v1\n")
	initTestRepo(t, dir)
	if err := os.Symlink("real.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	commitTestRepo(t, dir, "base")
	if err := os.Remove(filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "untracked-link")); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status: %s", gitResultJSON(t, statusResult))
	}
	status := decodeData[GitResult](t, statusResult)
	linkFile, ok := findGitFile(status.Files, "link.txt")
	if !ok || linkFile.WorktreeStatus != "M" {
		t.Fatalf("symlink status %+v ok=%v all=%+v", linkFile, ok, status.Files)
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "link.txt", false)
	if !diffResult.OK {
		t.Fatalf("symlink diff: %s", gitResultJSON(t, diffResult))
	}
	output := decodeData[GitResult](t, diffResult).Output
	if strings.Contains(output, "OUTSIDE_SECRET_BODY") || strings.Contains(output, outsideFile) {
		t.Fatalf("symlink diff leaked outside source: %q", output)
	}
	if result := workspace.GitDiff(context.Background(), ".", "untracked-link", false); result.OK {
		t.Fatalf("untracked symlink diff must be denied: %s", gitResultJSON(t, result))
	}
	if err := os.Remove(filepath.Join(dir, "real.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "real.txt")); err != nil {
		t.Fatal(err)
	}
	typeStatusResult := workspace.GitStatus(context.Background(), ".")
	if !typeStatusResult.OK {
		t.Fatalf("typechange status: %s", gitResultJSON(t, typeStatusResult))
	}
	typeStatus := decodeData[GitResult](t, typeStatusResult)
	realFile, ok := findGitFile(typeStatus.Files, "real.txt")
	if !ok || realFile.WorktreeStatus != "T" {
		t.Fatalf("regular to symlink status %+v ok=%v all=%+v", realFile, ok, typeStatus.Files)
	}
	typeDiffResult := workspace.GitDiff(context.Background(), ".", "real.txt", false)
	if !typeDiffResult.OK {
		t.Fatalf("typechange diff: %s", gitResultJSON(t, typeDiffResult))
	}
	typeOutput := decodeData[GitResult](t, typeDiffResult).Output
	if strings.Contains(typeOutput, "OUTSIDE_SECRET_BODY") || strings.Contains(typeOutput, outsideFile) || !strings.Contains(typeOutput, "real v1") {
		t.Fatalf("typechange diff leaked or lost old content: %q", typeOutput)
	}
}

func TestGitMaliciousAndUnsupportedLayoutsAreRefused(t *testing.T) {
	cases := []struct {
		name   string
		modify func(t *testing.T, dir string, outside string)
	}{
		{"diff driver", func(t *testing.T, dir string, outside string) {
			configPath := filepath.Join(dir, ".git", "config")
			data, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, []byte("[diff \"evil\"]\n\tcommand = touch "+filepath.Join(outside, "marker")+"\n")...)
			if err := os.WriteFile(configPath, data, 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"filter", func(t *testing.T, dir string, outside string) {
			configPath := filepath.Join(dir, ".git", "config")
			data, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, []byte("[filter \"evil\"]\n\tclean = touch "+filepath.Join(outside, "marker")+"\n")...)
			if err := os.WriteFile(configPath, data, 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"include", func(t *testing.T, dir string, outside string) {
			configPath := filepath.Join(dir, ".git", "config")
			data, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, []byte("[include]\n\tpath = "+filepath.Join(outside, "config")+"\n")...)
			if err := os.WriteFile(configPath, data, 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"commondir", func(t *testing.T, dir string, outside string) {
			writeTestFile(t, filepath.Join(dir, ".git", "commondir"), outside+"\n")
		}},
		{"alternates", func(t *testing.T, dir string, outside string) {
			writeTestFile(t, filepath.Join(dir, ".git", "objects", "info", "alternates"), outside+"\n")
		}},
		{"worktree gitdir file", func(t *testing.T, dir string, outside string) {
			if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, "real-git-dir")); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(dir, ".git"), "gitdir: "+outside+"\n")
		}},
		{"symlink inside git dir", func(t *testing.T, dir string, outside string) {
			if err := os.Symlink(outside, filepath.Join(dir, ".git", "evil-link")); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlinked git dir", func(t *testing.T, dir string, outside string) {
			if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, "real-git-dir")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(dir, "real-git-dir"), filepath.Join(dir, ".git")); err != nil {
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
					t.Fatalf("unsafe repository must be refused: %s", gitResultJSON(t, result))
				}
			}
			if _, err := os.Stat(filepath.Join(outside, "marker")); !os.IsNotExist(err) {
				t.Fatalf("workspace defined command executed: %v", err)
			}
		})
	}
}

func TestGitDeletedRenamedUntrackedUnbornAndDetached(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "deleted.go"), "package deleted\n// remove me\n")
	writeTestFile(t, filepath.Join(dir, "old.go"), "package renamed\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	if err := os.Remove(filepath.Join(dir, "deleted.go")); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "mv", "old.go", "new.go")
	writeTestFile(t, filepath.Join(dir, "fresh.txt"), "fresh untracked body\n")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status: %s", gitResultJSON(t, statusResult))
	}
	status := decodeData[GitResult](t, statusResult)
	deletedFile, ok := findGitFile(status.Files, "deleted.go")
	if !ok || deletedFile.WorktreeStatus != "D" {
		t.Fatalf("deleted status %+v ok=%v all=%+v", deletedFile, ok, status.Files)
	}
	renamedFile, ok := findGitFile(status.Files, "new.go")
	if !ok || renamedFile.OriginalPath != "old.go" || renamedFile.IndexStatus != "R" {
		t.Fatalf("renamed status %+v ok=%v all=%+v", renamedFile, ok, status.Files)
	}
	deletedDiff := workspace.GitDiff(context.Background(), ".", "deleted.go", false)
	if !deletedDiff.OK || !strings.Contains(gitResultJSON(t, deletedDiff), "remove me") {
		t.Fatalf("deleted diff: %s", gitResultJSON(t, deletedDiff))
	}
	freshDiff := workspace.GitDiff(context.Background(), ".", "fresh.txt", false)
	if !freshDiff.OK {
		t.Fatalf("untracked diff: %s", gitResultJSON(t, freshDiff))
	}
	freshOutput := decodeData[GitResult](t, freshDiff).Output
	if !strings.Contains(freshOutput, "fresh untracked body") || !strings.Contains(freshOutput, "--- /dev/null") {
		t.Fatalf("fresh diff %q", freshOutput)
	}
	unbornDir := t.TempDir()
	writeTestFile(t, filepath.Join(unbornDir, "added.go"), "package added\n// staged body\n")
	initTestRepo(t, unbornDir)
	runTestGit(t, unbornDir, "add", "added.go")
	unbornWorkspace := openTestWorkspace(t, unbornDir, false)
	unbornStatusResult := unbornWorkspace.GitStatus(context.Background(), ".")
	if !unbornStatusResult.OK {
		t.Fatalf("unborn status: %s", gitResultJSON(t, unbornStatusResult))
	}
	unbornStatus := decodeData[GitResult](t, unbornStatusResult)
	addedFile, ok := findGitFile(unbornStatus.Files, "added.go")
	if !ok || addedFile.IndexStatus != "A" {
		t.Fatalf("unborn added %+v ok=%v", addedFile, ok)
	}
	unbornDiff := unbornWorkspace.GitDiff(context.Background(), ".", "added.go", true)
	if !unbornDiff.OK || !strings.Contains(gitResultJSON(t, unbornDiff), "staged body") {
		t.Fatalf("unborn staged diff: %s", gitResultJSON(t, unbornDiff))
	}
	headSHA := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD"))
	runTestGit(t, dir, "checkout", "-q", headSHA)
	detachedResult := workspace.GitStatus(context.Background(), ".")
	if !detachedResult.OK {
		t.Fatalf("detached status: %s", gitResultJSON(t, detachedResult))
	}
	if detached := decodeData[GitResult](t, detachedResult); !detached.Detached {
		t.Fatalf("expected detached HEAD: %+v", detached)
	}
}

func TestGitBinaryAndExecBitChanges(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "data.bin"), string([]byte{0, 1, 2, 3}))
	writeTestFile(t, filepath.Join(dir, "script.sh"), "#!/bin/sh\necho hi\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	writeTestFile(t, filepath.Join(dir, "data.bin"), string([]byte{0, 9, 9, 9}))
	if err := os.Chmod(filepath.Join(dir, "script.sh"), 0755); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, dir, false)
	diffResult := workspace.GitDiff(context.Background(), ".", "data.bin", false)
	if !diffResult.OK {
		t.Fatalf("binary diff: %s", gitResultJSON(t, diffResult))
	}
	output := decodeData[GitResult](t, diffResult).Output
	if !strings.Contains(output, "Binary files a/data.bin and b/data.bin differ") {
		t.Fatalf("binary diff output %q", output)
	}
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status: %s", gitResultJSON(t, statusResult))
	}
	status := decodeData[GitResult](t, statusResult)
	scriptFile, ok := findGitFile(status.Files, "script.sh")
	if !ok || scriptFile.WorktreeStatus != "M" {
		t.Fatalf("exec bit status %+v ok=%v", scriptFile, ok)
	}
	scriptDiff := workspace.GitDiff(context.Background(), ".", "script.sh", false)
	if !scriptDiff.OK || !strings.Contains(gitResultJSON(t, scriptDiff), "old mode 100644") {
		t.Fatalf("exec bit diff: %s", gitResultJSON(t, scriptDiff))
	}
}

func TestGitlinkEntryIsScopedWithoutContent(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	headSHA := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD"))
	runTestGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+headSHA+",submod")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status: %s", gitResultJSON(t, statusResult))
	}
	status := decodeData[GitResult](t, statusResult)
	submodFile, ok := findGitFile(status.Files, "submod")
	if !ok || submodFile.IndexStatus != "A" {
		t.Fatalf("gitlink status %+v ok=%v all=%+v", submodFile, ok, status.Files)
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "submod", true)
	if !diffResult.OK || !strings.Contains(gitResultJSON(t, diffResult), "diff --git a/submod b/submod") {
		t.Fatalf("gitlink diff: %s", gitResultJSON(t, diffResult))
	}
}

func TestGitNoRepositoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "note.txt"), "no repo\n")
	workspace := openTestWorkspace(t, dir, false)
	if result := workspace.GitStatus(context.Background(), "."); result.OK {
		t.Fatal("status without repository must fail")
	}
	if result := workspace.GitDiff(context.Background(), ".", "", false); result.OK {
		t.Fatal("diff without repository must fail")
	}
}

func TestGitStatusDoesNotRefreshRealIndex(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// v1\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	indexPath := filepath.Join(dir, ".git", "index")
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(indexPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "main.go"), time.Now().Add(time.Hour), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, dir, false)
	if result := workspace.GitStatus(context.Background(), "."); !result.OK {
		t.Fatalf("status: %s", gitResultJSON(t, result))
	}
	if result := workspace.GitDiff(context.Background(), ".", "", false); !result.OK {
		t.Fatalf("diff: %s", gitResultJSON(t, result))
	}
	indexAfter, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	infoAfter, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(indexAfter) != string(indexBefore) || !infoAfter.ModTime().Equal(oldTime) {
		t.Fatalf("git operation refreshed the real index")
	}
}

func TestGitHooksAndAttributesAreNotExecuted(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	marker := filepath.Join(outside, "marker")
	writeTestFile(t, filepath.Join(dir, ".gitattributes"), "*.txt filter=evil diff=evil\n")
	writeTestFile(t, filepath.Join(dir, "note.txt"), "attribute v1\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	hookPath := filepath.Join(dir, ".git", "hooks", "post-index-change")
	writeTestFile(t, hookPath, "#!/bin/sh\ntouch "+marker+"\n")
	if err := os.Chmod(hookPath, 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "note.txt"), "attribute v2 changed\n")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status with hooks and attributes: %s", gitResultJSON(t, statusResult))
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "note.txt", false)
	if !diffResult.OK || !strings.Contains(gitResultJSON(t, diffResult), "attribute v2 changed") {
		t.Fatalf("attribute diff: %s", gitResultJSON(t, diffResult))
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hook or filter executed: %v", err)
	}
}
