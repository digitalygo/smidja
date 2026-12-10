package localworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func swapWorkspaceRoot(t *testing.T, dir string, replacementBody string) string {
	t.Helper()
	parent := filepath.Dir(dir)
	moved := filepath.Join(parent, "moved-workspace-"+filepath.Base(dir))
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "note.txt"), replacementBody)
	return moved
}

func TestWorkspaceWriteAndEditFailClosedAfterRootReplacement(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "ws")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "note.txt"), "original body")
	workspace := openTestWorkspace(t, dir, false)
	moved := swapWorkspaceRoot(t, dir, "evil replacement body")
	defer os.RemoveAll(moved)

	if result := workspace.Read("note.txt"); !result.OK || !strings.Contains(resultJSON(t, result), "original body") || strings.Contains(resultJSON(t, result), "evil replacement body") {
		t.Fatalf("pinned read after replacement: %s", resultJSON(t, result))
	}
	hash := shaOf("original body")
	if result := workspace.Write(Arguments{Path: "note.txt", Content: "pwned", ExpectedSHA256: hash}); result.OK || result.Code != "path_changed" {
		t.Fatalf("write after root replacement must fail closed: %s", resultJSON(t, result))
	}
	if result := workspace.Write(Arguments{Path: "created.txt", Content: "pwned"}); result.OK || result.Code != "path_changed" {
		t.Fatalf("create after root replacement must fail closed: %s", resultJSON(t, result))
	}
	if result := workspace.Edit(Arguments{Path: "note.txt", OldText: "original", NewText: "pwned", ExpectedSHA256: hash}); result.OK || result.Code != "path_changed" {
		t.Fatalf("edit after root replacement must fail closed: %s", resultJSON(t, result))
	}
	for path, want := range map[string]string{
		filepath.Join(dir, "note.txt"):   "evil replacement body",
		filepath.Join(moved, "note.txt"): "original body",
	} {
		body, err := os.ReadFile(path)
		if err != nil || string(body) != want {
			t.Fatalf("%s = %q err=%v want %q", path, body, err, want)
		}
	}
	for _, path := range []string{filepath.Join(dir, "created.txt"), filepath.Join(moved, "created.txt")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("side effect escaped to %s err=%v", path, err)
		}
	}
}

func TestWorkspaceRootIdentityHelpers(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "ws")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "note.txt"), "body")
	first := openTestWorkspace(t, dir, false)
	second := openTestWorkspace(t, dir, true)
	if !first.SameRoot(second) || !second.SameRoot(first) {
		t.Fatal("two handles on one directory must share root identity")
	}
	if err := first.VerifyRootIdentity(); err != nil {
		t.Fatalf("verify before replacement: %v", err)
	}
	moved := swapWorkspaceRoot(t, dir, "replacement body")
	defer os.RemoveAll(moved)
	if err := first.VerifyRootIdentity(); err == nil {
		t.Fatal("verify after replacement must fail")
	}
	replacement := openTestWorkspace(t, dir, false)
	if first.SameRoot(replacement) {
		t.Fatal("replacement directory must not share root identity")
	}
	if err := replacement.VerifyRootIdentity(); err != nil {
		t.Fatalf("verify replacement handle: %v", err)
	}
}

func TestWorkspaceReopenRequiresTheApprovedRoot(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "workspace")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	approved := openTestWorkspace(t, dir, true)
	reopened, err := approved.Reopen(false)
	if err != nil || !approved.SameRoot(reopened) || reopened.ReadOnly() {
		t.Fatalf("unchanged root: handle=%v err=%v", reopened, err)
	}
	defer reopened.Close()
	moved := swapWorkspaceRoot(t, dir, "replacement")
	if _, err := approved.Reopen(false); !errors.Is(err, errPathChanged) {
		t.Fatalf("replacement directory: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := approved.Reopen(true); err == nil {
		t.Fatal("missing directory was reopened")
	}
	if err := os.Rename(moved, dir); err != nil {
		t.Fatal(err)
	}
	if err := approved.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := approved.Reopen(true); !errors.Is(err, errWorkspaceClosed) {
		t.Fatalf("closed handle: %v", err)
	}
}

func TestIgnoreMatchingBoundedDP(t *testing.T) {
	cases := []struct {
		pattern []string
		path    []string
		want    bool
	}{
		{[]string{"**"}, []string{"a", "b", "c"}, true},
		{[]string{"**", "b"}, []string{"b"}, true},
		{[]string{"a", "**", "b"}, []string{"a", "b"}, true},
		{[]string{"a", "**", "b"}, []string{"a", "x", "y", "b"}, true},
		{[]string{"a", "**", "b"}, []string{"a", "x", "y"}, false},
		{[]string{"a", "*", "c"}, []string{"a", "x", "c"}, true},
		{[]string{"a", "*", "c"}, []string{"a", "x", "y", "c"}, false},
		{[]string{"*.log"}, []string{"debug.log"}, true},
		{[]string{"**", "**", "a", "**"}, []string{"x", "a", "y"}, true},
		{[]string{"**", "**", "a", "**"}, []string{"x", "z", "y"}, false},
		{[]string{"a"}, []string{}, false},
		{[]string{}, []string{}, true},
		{[]string{}, []string{"a"}, false},
	}
	for _, tc := range cases {
		if got := matchIgnoreSegments(tc.pattern, tc.path); got != tc.want {
			t.Errorf("matchIgnoreSegments(%q, %q) = %v want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
	pathologicalPattern := append(strings.Split(strings.Repeat("**/", 40), "/")[:40], "zzz")
	deepPath := strings.Split(strings.Repeat("a/", 80), "/")[:80]
	started := time.Now()
	matched, err := matchIgnoreSegmentsBudgeted(pathologicalPattern, deepPath, &ignoreBudget{limit: maxIgnoreMatchSteps})
	if err != nil {
		t.Fatal(err)
	}
	if matched {
		t.Fatal("pathological pattern must not match unrelated deep path")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("bounded matching took %v", elapsed)
	}
	if _, err := matchIgnoreSegmentsBudgeted([]string{"a", "**", "b"}, []string{"a", "x", "b"}, &ignoreBudget{limit: 1}); err == nil {
		t.Fatal("exhausted ignore budget must fail")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := matchIgnoreSegmentsBudgeted([]string{"a", "**", "b"}, []string{"a", "b"}, &ignoreBudget{ctx: cancelled, limit: maxIgnoreMatchSteps}); err == nil {
		t.Fatal("cancelled ignore budget must fail")
	}
}

type cancelAfterIgnoreChecks struct {
	context.Context
	remaining int
}

func (ctx *cancelAfterIgnoreChecks) Err() error {
	ctx.remaining--
	if ctx.remaining < 0 {
		return context.Canceled
	}
	return nil
}

func TestIgnoreComponentWorkAndCancellationShareBudget(t *testing.T) {
	for _, pattern := range []ignorePattern{{Pattern: "*suffix"}, {Pattern: "**/*suffix", Anchored: true}} {
		if _, err := pattern.matchesBudgeted(strings.Repeat("a", 240)+"suffix", false, &ignoreBudget{limit: 400}); !errors.Is(err, errIgnoreBudgetExhausted) {
			t.Fatalf("wildcard component work not charged for %q: %v", pattern.Pattern, err)
		}
	}
	path := strings.Split(strings.Repeat("part/", 150)+"file", "/")
	pattern := strings.Split(strings.Repeat("**/", 60)+"file", "/")
	ctx := &cancelAfterIgnoreChecks{Context: context.Background(), remaining: 3}
	if _, err := matchIgnoreSegmentsBudgeted(pattern, path, &ignoreBudget{ctx: ctx, limit: maxIgnoreMatchSteps}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ongoing match did not check cancellation: %v", err)
	}
	if _, err := matchIgnoreSegmentsBudgeted(pattern, make([]string, maxIgnorePathSegments+1), &ignoreBudget{}); !errors.Is(err, errIgnoreBudgetExhausted) {
		t.Fatalf("overlong path entered the matcher: %v", err)
	}
}

func TestIgnoreSourcesAndSkippedPatternsShareBudget(t *testing.T) {
	dir := t.TempDir()
	workspace := openTestWorkspace(t, dir, true)
	repo := &repoContext{rootRel: ".", gitRel: "meta"}
	writeTestFile(t, filepath.Join(dir, "meta", "info", "exclude"), "*.tmp\n")
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "build/\n!important.tmp\n")
	writeTestFile(t, filepath.Join(dir, "sub", ".gitignore"), "*.log\n")
	rules := newIgnoreRules(workspace, repo, context.Background())
	for candidate, want := range map[string]bool{"a.tmp": true, "important.tmp": false, "sub/a.log": true, "build/note.txt": true, "root.log": false} {
		if got, err := rules.isIgnored(candidate, false); err != nil || got != want {
			t.Errorf("isIgnored(%q) = %v, %v; want %v", candidate, got, err, want)
		}
	}
	if _, err := rules.isIgnored(strings.Repeat("a/", maxIgnorePathSegments)+"file", false); !errors.Is(err, errIgnoreBudgetExhausted) {
		t.Fatalf("over-deep isIgnored: %v", err)
	}
	for _, source := range []string{"meta/info/exclude", ".gitignore", "sub/.gitignore"} {
		t.Run(source, func(t *testing.T) {
			path := filepath.Join(dir, source)
			previous, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			defer writeTestFile(t, path, string(previous))
			writeTestFile(t, path, strings.Repeat("\n", defaultMaxBytes+1))
			rules := newIgnoreRules(workspace, repo, context.Background())
			if _, err := rules.isIgnored("sub/visible.txt", false); !errors.Is(err, errIgnoreBudgetExhausted) {
				t.Fatalf("oversized %s was ignored rather than rejected: %v", source, err)
			}
		})
	}
	rules = newIgnoreRules(workspace, repo, context.Background())
	rules.cache["."] = []ignorePattern{{Pattern: "build", DirOnly: true}}
	rules.exclude = nil
	rules.budget.limit = rules.budget.steps + len("file.txt") + 1
	if _, err := rules.evaluate("file.txt", false); !errors.Is(err, errIgnoreBudgetExhausted) {
		t.Fatalf("skipped rule consumed no budget: %v", err)
	}
}

func TestIgnoreRuleBoundsOverflow(t *testing.T) {
	var many strings.Builder
	for index := 0; index < maxIgnorePatternsPerSource+10; index++ {
		fmt.Fprintf(&many, "f%d.log\n", index)
	}
	patterns, overflow := parseIgnoreDataBounded([]byte(many.String()), ".")
	if !overflow || len(patterns) != maxIgnorePatternsPerSource {
		t.Fatalf("pattern count overflow=%v patterns=%d", overflow, len(patterns))
	}
	if _, overflow := parseIgnoreDataBounded([]byte(strings.Repeat("a", maxIgnorePatternLength+1)+"\n"), "."); !overflow {
		t.Fatal("overlong pattern must overflow")
	}
	if _, overflow := parseIgnoreDataBounded([]byte(strings.Repeat("a/", maxIgnorePatternSegments+2)+"b\n"), "."); !overflow {
		t.Fatal("over-deep pattern must overflow")
	}
	if _, overflow := parseIgnoreDataBounded([]byte("*.log\n!important.log\n"), "."); overflow {
		t.Fatal("ordinary patterns must not overflow")
	}
}

func TestGitStatusFailsClosedOnIgnoreOverflow(t *testing.T) {
	var many strings.Builder
	for index := 0; index < maxIgnorePatternsPerSource+10; index++ {
		fmt.Fprintf(&many, "f%d.log\n", index)
	}
	cases := []struct {
		name      string
		gitignore string
	}{
		{name: "rule count", gitignore: many.String()},
		{name: "overlong rule", gitignore: strings.Repeat("a", maxIgnorePatternLength+1) + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
			writeTestFile(t, filepath.Join(dir, ".gitignore"), tc.gitignore)
			initTestRepo(t, dir)
			commitTestRepo(t, dir, "base")
			writeTestFile(t, filepath.Join(dir, "untracked.txt"), "untracked\n")
			workspace := openTestWorkspace(t, dir, false)
			if result := workspace.GitStatus(context.Background(), "."); result.OK {
				t.Fatalf("overflowed ignore rules must fail closed: %s", gitResultJSON(t, result))
			}
		})
	}
}

func TestWorkspaceIdentityEdgeCases(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "ws")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "note.txt"), "body")
	workspace := openTestWorkspace(t, dir, false)
	if workspace.SameRoot(nil) {
		t.Fatal("SameRoot(nil) must be false")
	}
	var nilWorkspace *Workspace
	if nilWorkspace.SameRoot(workspace) {
		t.Fatal("nil receiver SameRoot must be false")
	}
	moved := filepath.Join(parent, "gone")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(moved)
	if err := workspace.VerifyRootIdentity(); err == nil {
		t.Fatal("verify with root removed must fail")
	}
	closed, err := Open(moved, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closed.VerifyRootIdentity(); err == nil {
		t.Fatal("verify on closed workspace must fail")
	}
	if closed.SameRoot(workspace) || workspace.SameRoot(closed) {
		t.Fatal("closed workspace must not share root identity")
	}
}

func TestIgnorePatternBaseAndEvaluateGuards(t *testing.T) {
	patterns, _ := parseIgnoreDataBounded([]byte("*.log\nbuild/\n"), "sub")
	if len(patterns) != 2 {
		t.Fatalf("patterns = %+v", patterns)
	}
	if !patterns[0].matches("sub/a.log", false) {
		t.Fatal("base-relative pattern must match below its base")
	}
	if patterns[0].matches("other/a.log", false) {
		t.Fatal("base-relative pattern must not match outside its base")
	}
	if patterns[0].matches("sub", false) {
		t.Fatal("base-relative pattern must not match the base itself")
	}
	if patterns[1].matches("sub/build", false) {
		t.Fatal("dir-only pattern must not match files")
	}
	if !patterns[1].matches("sub/build", true) {
		t.Fatal("dir-only pattern must match directories")
	}

	workspace := openTestWorkspace(t, t.TempDir(), false)
	repo := &repoContext{rootRel: ".", gitRel: ".git"}
	rules := newIgnoreRules(workspace, repo, context.Background())
	deep := strings.Repeat("a/", maxIgnorePathSegments+1) + "leaf.txt"
	if _, err := rules.evaluate(deep, false); err == nil {
		t.Fatal("over-deep ignore path must fail the budget")
	}
	rules.overflow = true
	if _, err := rules.evaluate("main.go", false); err == nil {
		t.Fatal("overflowed ignore rules must fail evaluation")
	}
}

func TestIgnoreEvaluateFailsOnNestedOverflow(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "sub", ".gitignore"), strings.Repeat("a", maxIgnorePatternLength+1)+"\n")
	workspace := openTestWorkspace(t, dir, false)
	repo := &repoContext{rootRel: ".", gitRel: ".git"}
	rules := newIgnoreRules(workspace, repo, context.Background())
	if _, err := rules.evaluate("sub/untracked.txt", false); err == nil {
		t.Fatal("nested ignore overflow must fail evaluation")
	}
}

func TestIgnoreRulesRespectCancelledContext(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
	workspace := openTestWorkspace(t, dir, false)
	repo := &repoContext{rootRel: ".", gitRel: ".git"}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	rules := newIgnoreRules(workspace, repo, cancelled)
	if _, err := rules.isIgnored("debug.log", false); err == nil {
		t.Fatal("cancelled ignore evaluation must fail")
	}
}
