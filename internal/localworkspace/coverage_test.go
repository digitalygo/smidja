package localworkspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitIndexInfoCommand(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "update-index", "--index-info")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	return cmd
}

func execLookPathGit() (string, error) {
	return exec.LookPath("git")
}

type stubFileInfo struct{ sys any }

func (s stubFileInfo) Name() string       { return "stub" }
func (s stubFileInfo) Size() int64        { return 0 }
func (s stubFileInfo) Mode() os.FileMode  { return 0644 }
func (s stubFileInfo) ModTime() time.Time { return time.Time{} }
func (s stubFileInfo) IsDir() bool        { return false }
func (s stubFileInfo) Sys() any           { return s.sys }
func TestFailureMappingBranches(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "note.txt"), "body")
	writeTestFile(t, filepath.Join(dir, "binary.bin"), string([]byte{0, 1, 2}))
	writeTestFile(t, filepath.Join(dir, "big.txt"), strings.Repeat("a", defaultMaxBytes+1))
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, dir, false)
	if result := workspace.Read("missing.txt"); result.OK || result.Code != "not_found" {
		t.Fatalf("missing: %+v", result)
	}
	if result := workspace.List("note.txt"); result.OK || result.Code != "invalid_arguments" {
		t.Fatalf("list file: %+v", result)
	}
	if result := workspace.Read("subdir"); result.OK {
		t.Fatalf("read directory: %+v", result)
	}
	if result := workspace.Read("binary.bin"); result.OK || result.Code != "unsupported_file" {
		t.Fatalf("binary read: %+v", result)
	}
	if result := workspace.Read("big.txt"); result.OK || result.Code != "too_large" {
		t.Fatalf("big read: %+v", result)
	}
	if result := workspace.Read("bad\x00path"); result.OK || result.Code != "invalid_arguments" {
		t.Fatalf("invalid path: %+v", result)
	}
	if result := workspace.Grep(context.Background(), ".", "["); result.OK || result.Code != "invalid_arguments" {
		t.Fatalf("invalid regexp: %+v", result)
	}
	if result := workspace.Grep(context.Background(), "missing-dir", "x"); result.OK {
		t.Fatalf("missing grep: %+v", result)
	}
	if identityOf(nil) != "" {
		t.Fatal("nil file info must have no identity")
	}
	if _, known := linkCountOf(nil); known || !hasHardLink(nil) {
		t.Fatal("nil file info link count must be unknown and treated as a hard link")
	}
	if identityOf(stubFileInfo{sys: "not-stat"}) != "" {
		t.Fatal("non-stat file info must have no identity")
	}
	if _, known := linkCountOf(stubFileInfo{sys: "not-stat"}); known || !hasHardLink(stubFileInfo{sys: "not-stat"}) {
		t.Fatal("non-stat file info link count must be unknown and treated as a hard link")
	}
	if workspace.ReadOnly() {
		t.Fatal("writable workspace reported read-only")
	}
	rel, err := workspace.ResolveRel("note.txt")
	if err != nil || rel != "note.txt" {
		t.Fatalf("ResolveRel %q %v", rel, err)
	}
	if _, err := workspace.ResolveRel("../outside.txt"); err == nil {
		t.Fatal("ResolveRel outside must fail")
	}
}

func TestExecuteDispatchAndWriteErrorBranches(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "note.txt"), "alpha body")
	writeTestFile(t, filepath.Join(dir, "binary.bin"), string([]byte{0, 1}))
	workspace := openTestWorkspace(t, dir, false)
	ctx := context.Background()
	for name, args := range map[string]Arguments{
		"read":  {Path: "note.txt"},
		"list":  {Path: "."},
		"grep":  {Path: ".", Pattern: "alpha"},
		"write": {Path: "made.txt", Content: "made body", ExpectedSHA256: ""},
		"edit":  {Path: "note.txt", OldText: "alpha", NewText: "beta", ExpectedSHA256: shaOf("alpha body")},
	} {
		if result := workspace.Execute(ctx, name, args); !result.OK {
			t.Errorf("_execute %s: %s", name, resultJSON(t, result))
		}
	}
	if result := workspace.Write(Arguments{Path: "binary.bin", Content: "text", ExpectedSHA256: shaOf(string([]byte{0, 1}))}); result.OK {
		t.Fatal("write over binary must be denied")
	}
	if result := workspace.Edit(Arguments{Path: "binary.bin", OldText: "x", NewText: "y", ExpectedSHA256: shaOf(string([]byte{0, 1}))}); result.OK {
		t.Fatal("edit binary must be denied")
	}
	if result := workspace.Write(Arguments{Path: "no-such-dir/file.txt", Content: "x"}); result.OK {
		t.Fatal("write in missing directory must fail")
	}
	if result := workspace.Write(Arguments{Path: "nul.txt", Content: string([]byte{0, 1})}); result.OK {
		t.Fatal("binary write must fail")
	}
	if result := workspace.Write(Arguments{Path: "big.txt", Content: strings.Repeat("a", defaultMaxBytes+1)}); result.OK {
		t.Fatal("oversized write must fail")
	}
	if result := workspace.Edit(Arguments{Path: "note.txt", OldText: "", NewText: "x", ExpectedSHA256: shaOf("beta body")}); result.OK {
		t.Fatal("empty old_text edit must fail")
	}
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0755); err != nil {
		t.Fatal(err)
	}
	if result := workspace.Write(Arguments{Path: "adir", Content: "x"}); result.OK {
		t.Fatal("write over directory must fail")
	}
}

func TestListAndGrepTruncation(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		writeTestFile(t, filepath.Join(dir, name), "needle body\n")
	}
	workspace := openTestWorkspace(t, dir, false)
	workspace.maxEntries = 2
	listing := workspace.List(".")
	if !listing.OK || !listing.Truncated || len(decodeData[Listing](t, listing).Entries) != 2 {
		t.Fatalf("list truncation: %s", resultJSON(t, listing))
	}
	grepResult := workspace.Grep(context.Background(), ".", "needle")
	if !grepResult.OK || len(decodeData[[]Match](t, grepResult)) != 2 {
		t.Fatalf("grep truncation: %s", resultJSON(t, grepResult))
	}
	writeTestFile(t, filepath.Join(dir, "binary.bin"), string([]byte{0, 1}))
	binaryGrep := workspace.Grep(context.Background(), ".", "needle")
	if !binaryGrep.OK {
		t.Fatalf("grep with binary sibling: %s", resultJSON(t, binaryGrep))
	}
}

func TestPinnedPrimitivesNestedRenameRemoveAndErrors(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "sub", "a.txt"), "body")
	workspace := openTestWorkspace(t, dir, false)
	if err := workspace.pinned.renameSameDir("sub/a.txt", "sub/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := workspace.pinned.renameSameDir("sub/b.txt", "other/c.txt"); err == nil {
		t.Fatal("cross directory rename must fail")
	}
	if err := workspace.pinned.remove("sub/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("remove failed: %v", err)
	}
	if _, err := openPinnedFS(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("pinned open of missing directory must fail")
	}
	if err := workspace.Close(); err != nil {
		t.Fatal(err)
	}
	if err := workspace.Close(); err != nil {
		t.Fatalf("double close: %v", err)
	}
	workspace.pinned = nil
}

func TestAbsolutePathsThroughInputRootAlias(t *testing.T) {
	real := t.TempDir()
	writeTestFile(t, filepath.Join(real, "note.txt"), "alias body")
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "ws-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, link, false)
	result := workspace.Read(filepath.Join(link, "note.txt"))
	if !result.OK {
		t.Fatalf("read via input alias: %s", resultJSON(t, result))
	}
	result = workspace.Read(filepath.Join(workspace.RootPath(), "note.txt"))
	if !result.OK {
		t.Fatalf("read via canonical root: %s", resultJSON(t, result))
	}
}

func TestIgnorePatternMatching(t *testing.T) {
	patterns := parseIgnoreData([]byte("# comment\n*.log\n!important.log\nbuild/\n**/temp.txt\ndocs/**/draft.md\n/rooted.txt\n\\#hash.txt\nspace.txt \n"), ".")
	cases := []struct {
		path string
		dir  bool
		want bool
	}{
		{"a.log", false, true},
		{"important.log", false, false},
		{"build", true, true},
		{"build", false, false},
		{"x/temp.txt", false, true},
		{"temp.txt", false, true},
		{"docs/a/b/draft.md", false, true},
		{"docs/draft.md", false, true},
		{"rooted.txt", false, true},
		{"sub/rooted.txt", false, false},
		{"#hash.txt", false, true},
		{"space.txt", false, true},
	}
	for _, tc := range cases {
		ignored := false
		for _, pattern := range patterns {
			if pattern.matches(tc.path, tc.dir) {
				ignored = !pattern.Negate
			}
		}
		if ignored != tc.want {
			t.Errorf("path %s dir=%v ignored=%v want %v", tc.path, tc.dir, ignored, tc.want)
		}
	}
	if !matchIgnoreSegments([]string{"a", "**", "b"}, []string{"a", "x", "y", "b"}) {
		t.Fatal("** segment matching failed")
	}
	if matchIgnoreSegments([]string{"a", "b"}, []string{"a", "x", "b"}) {
		t.Fatal("segment matching must be exact")
	}
}

func TestDiffInternals(t *testing.T) {
	oldLines := make([]string, 2000)
	newLines := make([]string, 2000)
	for index := range oldLines {
		oldLines[index] = "old"
		newLines[index] = "new"
	}
	ops := diffOps(oldLines, newLines)
	if len(ops) != 4000 {
		t.Fatalf("fallback diff ops = %d", len(ops))
	}
	output := unifiedDiffSection([]byte("one\ntwo"), []byte("one\nchanged"), "a/file.txt", "b/file.txt")
	if !strings.Contains(output, "\\ No newline at end of file") {
		t.Fatalf("missing newline marker: %q", output)
	}
	if !matchIgnoreSegments([]string{"**"}, []string{"a", "b"}) {
		t.Fatal("bare ** must match all segments")
	}
}

func TestGitDirAndValidationHelpers(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	workspace := openTestWorkspace(t, dir, false)
	gitDir, err := workspace.GitDir(".")
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := Canonical(dir)
	if err != nil {
		t.Fatal(err)
	}
	if gitDir != filepath.Join(canonical, ".git") {
		t.Fatalf("git dir %q", gitDir)
	}
	if err := workspace.ValidateGitRepository("."); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.GitDir("main.go"); err == nil {
		t.Fatal("git dir for file path must fail")
	}
	if err := workspace.ValidateGitRepository("missing"); err == nil {
		t.Fatal("validation for missing path must fail")
	}
	noRepoDir := t.TempDir()
	noRepo := openTestWorkspace(t, noRepoDir, false)
	if _, err := noRepo.GitDir("."); err == nil {
		t.Fatal("git dir without repository must fail")
	}
	if err := noRepo.ValidateGitRepository("."); err == nil {
		t.Fatal("validation without repository must fail")
	}
}

func TestGitIgnoredDirectoryAndNegation(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "*.log\n!important.log\nignored_dir/\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	writeTestFile(t, filepath.Join(dir, "debug.log"), "debug\n")
	writeTestFile(t, filepath.Join(dir, "important.log"), "important\n")
	writeTestFile(t, filepath.Join(dir, "ignored_dir", "file.txt"), "ignored body\n")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("status: %s", gitResultJSON(t, statusResult))
	}
	status := decodeData[GitResult](t, statusResult)
	if _, ok := findGitFile(status.Files, "debug.log"); ok {
		t.Fatalf("ignored log listed: %+v", status.Files)
	}
	if _, ok := findGitFile(status.Files, "important.log"); !ok {
		t.Fatalf("negated log missing: %+v", status.Files)
	}
	if _, ok := findGitFile(status.Files, "ignored_dir/file.txt"); ok {
		t.Fatalf("ignored directory file listed: %+v", status.Files)
	}
}

func TestGitConflictIndexStatus(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "a.go"), "package a\n")
	initTestRepo(t, dir)
	commitTestRepo(t, dir, "base")
	sha := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD:a.go"))
	runTestGit(t, dir, "rm", "-q", "--cached", "a.go")
	indexInfo := "100644 " + sha + " 2\tconf.go\n100644 " + sha + " 3\tconf.go\n"
	cmd := gitIndexInfoCommand(t, dir)
	cmd.Stdin = strings.NewReader(indexInfo)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-index: %v %s", err, output)
	}
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("conflict status: %s", gitResultJSON(t, statusResult))
	}
	status := decodeData[GitResult](t, statusResult)
	conflictFile, ok := findGitFile(status.Files, "conf.go")
	if !ok || conflictFile.IndexStatus != "U" {
		t.Fatalf("conflict status %+v ok=%v all=%+v", conflictFile, ok, status.Files)
	}
}

func TestGitSHA256RepositoryAndLargeBlob(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// v1\n")
	if _, err := execLookPathGit(); err != nil {
		t.Skip("git unavailable")
	}
	runTestGit(t, dir, "init", "-q", "-b", "main", "--object-format=sha256")
	commitTestRepo(t, dir, "base")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// sha256 changed\n")
	workspace := openTestWorkspace(t, dir, false)
	statusResult := workspace.GitStatus(context.Background(), ".")
	if !statusResult.OK {
		t.Fatalf("sha256 status: %s", gitResultJSON(t, statusResult))
	}
	diffResult := workspace.GitDiff(context.Background(), ".", "main.go", false)
	if !diffResult.OK || !strings.Contains(gitResultJSON(t, diffResult), "sha256 changed") {
		t.Fatalf("sha256 diff: %s", gitResultJSON(t, diffResult))
	}
	largeDir := t.TempDir()
	writeTestFile(t, filepath.Join(largeDir, "big.txt"), strings.Repeat("a\n", 600000))
	initTestRepo(t, largeDir)
	commitTestRepo(t, largeDir, "base")
	writeTestFile(t, filepath.Join(largeDir, "big.txt"), strings.Repeat("b\n", 600000))
	largeWorkspace := openTestWorkspace(t, largeDir, false)
	largeDiff := largeWorkspace.GitDiff(context.Background(), ".", "big.txt", false)
	if !largeDiff.OK {
		t.Fatalf("large diff: %s", gitResultJSON(t, largeDiff))
	}
	output := decodeData[GitResult](t, largeDiff).Output
	if !strings.Contains(output, "Binary files a/big.txt and b/big.txt differ") {
		t.Fatalf("large blob must not inline content: %q", output[:min(len(output), 200)])
	}
}
