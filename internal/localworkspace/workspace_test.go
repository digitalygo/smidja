package localworkspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTestWorkspace(t *testing.T, dir string, readOnly bool) *Workspace {
	t.Helper()
	workspace, err := Open(dir, readOnly)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workspace.Close() })
	return workspace
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func resultJSON(t *testing.T, result Result) string {
	t.Helper()
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func shaOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func decodeData[T any](t *testing.T, result Result) T {
	t.Helper()
	encoded, err := json.Marshal(result.Data)
	if err != nil {
		t.Fatal(err)
	}
	var value T
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestOpenRejectsUnsafeRoots(t *testing.T) {
	for _, value := range []string{"", "relative/path", string(filepath.Separator), "/definitely/missing/smidja-ws"} {
		if _, err := Open(value, false); err == nil {
			t.Errorf("expected rejection of %q", value)
		}
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	writeTestFile(t, file, "x")
	if _, err := Open(file, false); err == nil {
		t.Error("file root must be rejected")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	if _, err := Open(home, false); err == nil {
		t.Error("home root must be rejected")
	}
	configWorkspace := filepath.Join(home, ".config", "project")
	if err := os.MkdirAll(configWorkspace, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(configWorkspace, false); err == nil {
		t.Error("workspace under user config must be rejected")
	}
	stateWorkspace := filepath.Join(home, ".local", "state", "project")
	if err := os.MkdirAll(stateWorkspace, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(stateWorkspace, false); err == nil {
		t.Error("workspace under user state must be rejected")
	}
	sshWorkspace := filepath.Join(home, ".ssh", "project")
	if err := os.MkdirAll(sshWorkspace, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(sshWorkspace, false); err == nil {
		t.Error("workspace under user ssh directory must be rejected")
	}
	customState := filepath.Join(t.TempDir(), "state")
	customWorkspace := filepath.Join(customState, "project")
	if err := os.MkdirAll(customWorkspace, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", customState)
	if _, err := Open(customWorkspace, false); err == nil {
		t.Error("workspace under XDG state must be rejected")
	}
}

func TestOpenCanonicalizesSymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "ws-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, link, false)
	writeTestFile(t, filepath.Join(real, "note.txt"), "note body")
	result := workspace.Read("note.txt")
	if !result.OK || !strings.Contains(resultJSON(t, result), "note body") {
		t.Fatalf("read through canonical root: %s", resultJSON(t, result))
	}
	canonical, err := Canonical(real)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.RootPath() != canonical {
		t.Fatalf("root %q want %q", workspace.RootPath(), canonical)
	}
}

func TestReadListGrepEnforceProtectedAndSymlinkPaths(t *testing.T) {
	workspaceDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(workspaceDir, "note.txt"), "workspace note body")
	writeTestFile(t, filepath.Join(workspaceDir, ".env"), "SECRET_ENV_BODY")
	writeTestFile(t, filepath.Join(workspaceDir, ".ssh", "id_rsa"), "SECRET_KEY_BODY")
	writeTestFile(t, filepath.Join(workspaceDir, "credentials.json"), "SECRET_CREDENTIAL_BODY")
	writeTestFile(t, filepath.Join(workspaceDir, "private.key"), "SECRET_PRIVATE_KEY_BODY")
	writeTestFile(t, filepath.Join(workspaceDir, "sub", ".env"), "SECRET_SUB_ENV_BODY")
	writeTestFile(t, filepath.Join(workspaceDir, "sub", "good.txt"), "sub good body")
	writeTestFile(t, filepath.Join(workspaceDir, ".git", "config"), "SECRET_GIT_CONFIG_BODY")
	writeTestFile(t, filepath.Join(outsideDir, "secret.txt"), "OUTSIDE_SECRET_BODY")
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(workspaceDir, "escape-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("note.txt", filepath.Join(workspaceDir, "alias-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(workspaceDir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, workspaceDir, false)
	result := workspace.Read("note.txt")
	if !result.OK || decodeData[File](t, result).Content != "workspace note body" {
		t.Fatalf("confined read: %s", resultJSON(t, result))
	}
	for _, protectedPath := range []string{".env", ".ssh/id_rsa", "credentials.json", "private.key", "sub/.env", ".git/config", ".ssh", "id_rsa", "keys/private.pem"} {
		denied := workspace.Read(protectedPath)
		if denied.OK {
			t.Errorf("protected read %s unexpectedly succeeded: %s", protectedPath, resultJSON(t, denied))
		}
	}
	for _, secret := range []string{"SECRET_ENV_BODY", "SECRET_KEY_BODY", "SECRET_CREDENTIAL_BODY", "SECRET_PRIVATE_KEY_BODY", "SECRET_SUB_ENV_BODY", "SECRET_GIT_CONFIG_BODY"} {
		if strings.Contains(resultJSON(t, workspace.Read(".env")), secret) {
			t.Fatalf("protected secret leaked: %s", secret)
		}
	}
	for _, escapePath := range []string{"escape-link", "alias-link", "linkdir/secret.txt", "../outside/secret.txt", filepath.Join(outsideDir, "secret.txt")} {
		denied := workspace.Read(escapePath)
		if denied.OK || strings.Contains(resultJSON(t, denied), "OUTSIDE_SECRET_BODY") {
			t.Errorf("escape read %s: %s", escapePath, resultJSON(t, denied))
		}
	}
	listingResult := workspace.List(".")
	if !listingResult.OK {
		t.Fatalf("list: %s", resultJSON(t, listingResult))
	}
	listing := decodeData[Listing](t, listingResult)
	names := map[string]Entry{}
	for _, entry := range listing.Entries {
		names[entry.Name] = entry
	}
	if _, ok := names["note.txt"]; !ok {
		t.Fatalf("list missing note.txt: %+v", listing)
	}
	for _, hidden := range []string{".env", ".ssh", ".git", "credentials.json", "private.key"} {
		if _, ok := names[hidden]; ok {
			t.Errorf("list exposed protected entry %s", hidden)
		}
	}
	if entry, ok := names["alias-link"]; !ok || !entry.Symlink || entry.Directory {
		t.Fatalf("symlink entry metadata: %+v", names)
	}
	for _, badList := range []string{".ssh", "linkdir", "escape-link", filepath.Join(outsideDir, "secret.txt")} {
		if denied := workspace.List(badList); denied.OK {
			t.Errorf("list %s unexpectedly succeeded", badList)
		}
	}
	grepResult := workspace.Grep(context.Background(), ".", "workspace note")
	if !grepResult.OK || !strings.Contains(resultJSON(t, grepResult), "note.txt") {
		t.Fatalf("grep: %s", resultJSON(t, grepResult))
	}
	for _, pattern := range []string{"SECRET", "OUTSIDE_SECRET_BODY"} {
		found := workspace.Grep(context.Background(), ".", pattern)
		if !found.OK || strings.Contains(resultJSON(t, found), "SECRET") {
			t.Errorf("grep leaked for %s: %s", pattern, resultJSON(t, found))
		}
	}
	if denied := workspace.Grep(context.Background(), ".env", "SECRET"); denied.OK {
		t.Error("grep of protected file must be denied")
	}
	if denied := workspace.Grep(context.Background(), "linkdir", "OUTSIDE"); denied.OK {
		t.Error("grep through symlink directory must be denied")
	}
	single := workspace.Grep(context.Background(), "note.txt", "note body")
	if !single.OK || !strings.Contains(resultJSON(t, single), "note.txt") {
		t.Fatalf("single file grep: %s", resultJSON(t, single))
	}
}

func TestHardlinkPathsAreDenied(t *testing.T) {
	workspaceDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(outsideDir, "original.txt"), "hardlinked body")
	if err := os.Link(filepath.Join(outsideDir, "original.txt"), filepath.Join(workspaceDir, "hard.txt")); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, workspaceDir, false)
	if result := workspace.Read("hard.txt"); result.OK || strings.Contains(resultJSON(t, result), "hardlinked body") {
		t.Fatalf("hardlink read: %s", resultJSON(t, result))
	}
	hash := shaOf("hardlinked body")
	if result := workspace.Write(Arguments{Path: "hard.txt", Content: "replaced", ExpectedSHA256: hash}); result.OK {
		t.Fatal("hardlink write must be denied")
	}
	if result := workspace.Edit(Arguments{Path: "hard.txt", OldText: "hardlinked", NewText: "changed", ExpectedSHA256: hash}); result.OK {
		t.Fatal("hardlink edit must be denied")
	}
	body, err := os.ReadFile(filepath.Join(outsideDir, "original.txt"))
	if err != nil || string(body) != "hardlinked body" {
		t.Fatalf("hardlink target changed: %q %v", body, err)
	}
}

func TestWriteAndEditHashProtection(t *testing.T) {
	workspaceDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(workspaceDir, "note.txt"), "alpha beta")
	writeTestFile(t, filepath.Join(workspaceDir, ".env"), "ORIGINAL_ENV")
	writeTestFile(t, filepath.Join(workspaceDir, ".ssh", "id_rsa"), "ORIGINAL_KEY")
	writeTestFile(t, filepath.Join(workspaceDir, "repeated.txt"), "repeat repeat")
	if err := os.Symlink(outsideDir, filepath.Join(workspaceDir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("note.txt", filepath.Join(workspaceDir, "alias-link")); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, workspaceDir, false)
	created := workspace.Write(Arguments{Path: "created.txt", Content: "made inside", ExpectedSHA256: ""})
	if !created.OK {
		t.Fatalf("create: %s", resultJSON(t, created))
	}
	if body, err := os.ReadFile(filepath.Join(workspaceDir, "created.txt")); err != nil || string(body) != "made inside" {
		t.Fatalf("created body %q %v", body, err)
	}
	if result := workspace.Write(Arguments{Path: "created.txt", Content: "overwrite", ExpectedSHA256: ""}); result.OK {
		t.Fatal("existing write with empty hash must conflict")
	}
	if result := workspace.Write(Arguments{Path: "missing.txt", Content: "nope", ExpectedSHA256: shaOf("missing")}); result.OK {
		t.Fatal("create with hash must conflict")
	}
	if result := workspace.Write(Arguments{Path: "created.txt", Content: "overwrite", ExpectedSHA256: shaOf("wrong")}); result.OK {
		t.Fatal("write with wrong hash must conflict")
	}
	if body, _ := os.ReadFile(filepath.Join(workspaceDir, "created.txt")); string(body) != "made inside" {
		t.Fatalf("failed write changed file: %q", body)
	}
	replaced := workspace.Write(Arguments{Path: "created.txt", Content: "replaced body", ExpectedSHA256: shaOf("made inside")})
	if !replaced.OK {
		t.Fatalf("hash checked write: %s", resultJSON(t, replaced))
	}
	edited := workspace.Edit(Arguments{Path: "note.txt", OldText: "beta", NewText: "gamma", ExpectedSHA256: shaOf("alpha beta")})
	if !edited.OK {
		t.Fatalf("hash checked edit: %s", resultJSON(t, edited))
	}
	if result := workspace.Edit(Arguments{Path: "repeated.txt", OldText: "repeat", NewText: "once", ExpectedSHA256: shaOf("repeat repeat")}); result.OK {
		t.Fatal("ambiguous edit must be denied")
	}
	if result := workspace.Edit(Arguments{Path: "note.txt", OldText: "alpha", NewText: "changed", ExpectedSHA256: shaOf("wrong")}); result.OK {
		t.Fatal("edit with wrong hash must be denied")
	}
	for _, path := range []string{".env", ".ssh/id_rsa", "new.key", "credentials.json", ".github/workflows/test.yml"} {
		if result := workspace.Write(Arguments{Path: path, Content: "pwned", ExpectedSHA256: ""}); result.OK {
			t.Errorf("protected write %s must be denied", path)
		}
	}
	if body, _ := os.ReadFile(filepath.Join(workspaceDir, ".env")); string(body) != "ORIGINAL_ENV" {
		t.Fatalf(".env changed: %q", body)
	}
	if body, _ := os.ReadFile(filepath.Join(workspaceDir, ".ssh", "id_rsa")); string(body) != "ORIGINAL_KEY" {
		t.Fatalf("key changed: %q", body)
	}
	for _, args := range []Arguments{
		{Path: "linkdir/pwned.txt", Content: "pwned"},
		{Path: "../outside.txt", Content: "pwned"},
		{Path: "alias-link", Content: "pwned", ExpectedSHA256: shaOf("alpha gamma")},
	} {
		if result := workspace.Write(args); result.OK {
			t.Errorf("escaping write %+v must be denied", args)
		}
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink write escaped: %v", err)
	}
	if body, _ := os.ReadFile(filepath.Join(workspaceDir, "note.txt")); string(body) != "alpha gamma" {
		t.Fatalf("note changed through symlink: %q", body)
	}
	if result := workspace.Edit(Arguments{Path: ".env", OldText: "ORIGINAL", NewText: "changed", ExpectedSHA256: shaOf("ORIGINAL_ENV")}); result.OK {
		t.Fatal("protected edit must be denied")
	}
	if result := workspace.Edit(Arguments{Path: "missing.txt", OldText: "a", NewText: "b", ExpectedSHA256: shaOf("a")}); result.OK {
		t.Fatal("missing edit must be denied")
	}
}

func TestReadOnlyAndExecutePolicies(t *testing.T) {
	workspaceDir := t.TempDir()
	writeTestFile(t, filepath.Join(workspaceDir, "note.txt"), "read only body")
	workspace := openTestWorkspace(t, workspaceDir, true)
	if result := workspace.Read("note.txt"); !result.OK {
		t.Fatalf("read only workspace read: %s", resultJSON(t, result))
	}
	if result := workspace.Write(Arguments{Path: "new.txt", Content: "nope"}); result.OK {
		t.Fatal("read only write must be denied")
	}
	if result := workspace.Edit(Arguments{Path: "note.txt", OldText: "read", NewText: "changed", ExpectedSHA256: shaOf("read only body")}); result.OK {
		t.Fatal("read only edit must be denied")
	}
	if result := workspace.Execute(context.Background(), "bash", Arguments{Path: "note.txt"}); result.OK {
		t.Fatal("bash must never execute")
	}
	if result := workspace.Execute(context.Background(), "unknown", Arguments{Path: "note.txt"}); result.OK {
		t.Fatal("unknown tool must be denied")
	}
}

func TestConfineAndRepoFileValidation(t *testing.T) {
	workspaceDir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(workspaceDir, "note.txt"), "body")
	if err := os.Symlink(outsideDir, filepath.Join(workspaceDir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, workspaceDir, false)
	confined, err := workspace.Confine("note.txt")
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := Canonical(workspaceDir)
	if err != nil {
		t.Fatal(err)
	}
	if confined != filepath.Join(canonical, "note.txt") {
		t.Fatalf("confined %q", confined)
	}
	if _, err := workspace.Confine("linkdir/secret.txt"); err == nil {
		t.Fatal("symlink confinement must fail")
	}
	if _, err := workspace.Confine(".env"); err == nil {
		t.Fatal("protected confinement must fail")
	}
	if _, err := workspace.Confine("../outside.txt"); err == nil {
		t.Fatal("outside confinement must fail")
	}
	for _, valid := range []string{"main.go", "a/b.go", ""} {
		if err := ValidateRepoFile(valid); err != nil {
			t.Errorf("valid repo file %q: %v", valid, err)
		}
	}
	for _, invalid := range []string{"../secret", "/abs/path", ".", "..", "a/../../secret"} {
		if err := ValidateRepoFile(invalid); err == nil {
			t.Errorf("invalid repo file %q must fail", invalid)
		}
	}
}

func TestScanGitConfigLocalRules(t *testing.T) {
	cases := []struct {
		name string
		data string
		bad  bool
	}{
		{"clean", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n", false},
		{"sha256 extension", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tobjectformat = sha256\n", false},
		{"credential helper section", "[credential]\n\thelper = evil\n", true},
		{"merge driver", "[merge \"evil\"]\n\tdriver = evil\n", true},
		{"gpg program", "[gpg]\n\tprogram = evil\n", true},
		{"core ssh command", "[core]\n\tsshCommand = evil\n", true},
		{"other extension", "[extensions]\n\trefstorage = reftable\n", true},
		{"include if", "[includeIf \"gitdir:x\"]\n\tpath = ../evil\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ScanGitConfig([]byte(tc.data))
			if tc.bad && err == nil {
				t.Fatal("expected rejection")
			}
			if !tc.bad && err != nil {
				t.Fatalf("expected acceptance: %v", err)
			}
		})
	}
}
