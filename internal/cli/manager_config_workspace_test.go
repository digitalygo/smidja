package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/localworkspace"
)

func managerConfigWorkspaceFixture(t *testing.T) string {
	t.Helper()
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func writeManagerConfigAt(t *testing.T, path string, cfg managerFileConfig) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestValidateManagerConfigOutsideWorkspace(t *testing.T) {
	workspace := managerConfigWorkspaceFixture(t)
	outside := t.TempDir()
	validate := func(path, workspace string) error {
		file, _ := os.Open(path)
		if file != nil {
			defer file.Close()
		}
		if workspace == "" {
			return validateManagerConfigOutsideWorkspace(file, nil)
		}
		approved, err := localworkspace.Open(workspace, true)
		if err != nil {
			t.Fatal(err)
		}
		defer approved.Close()
		return validateManagerConfigOutsideWorkspace(file, approved)
	}
	writeConfig := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	inside := writeConfig(filepath.Join(workspace, "manager.json"))
	nested := writeConfig(filepath.Join(workspace, "sub", "manager.json"))
	outsideConfig := writeConfig(filepath.Join(outside, "manager.json"))
	sibling := writeConfig(filepath.Join(parentOf(workspace), filepath.Base(workspace)+"-sibling", "manager.json"))

	linkToInside := filepath.Join(outside, "link-inside.json")
	if err := os.Symlink(inside, linkToInside); err != nil {
		t.Fatal(err)
	}
	linkToOutside := filepath.Join(outside, "link-outside.json")
	if err := os.Symlink(outsideConfig, linkToOutside); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(outside, "linkdir")
	if err := os.Symlink(workspace, linkDir); err != nil {
		t.Fatal(err)
	}
	throughLinkDir := filepath.Join(linkDir, "manager.json")

	linkParent := filepath.Join(outside, "parent-link")
	if err := os.Symlink(filepath.Dir(outside), linkParent); err != nil {
		t.Fatal(err)
	}
	throughOutsideParentLink := filepath.Join(linkParent, filepath.Base(outside), "manager.json")

	workspaceLinkParent := filepath.Join(outside, "ws-parent-link")
	if err := os.Symlink(filepath.Dir(workspace), workspaceLinkParent); err != nil {
		t.Fatal(err)
	}
	workspaceViaLink := filepath.Join(workspaceLinkParent, filepath.Base(workspace))
	insideLink := filepath.Join(workspace, "outside-dir")
	if err := os.Symlink(outside, insideLink); err != nil {
		t.Fatal(err)
	}

	rejected := map[string]string{
		"direct inside":         inside,
		"nested inside":         nested,
		"symlink to inside":     linkToInside,
		"symlink to outside":    linkToOutside,
		"through symlinked dir": throughLinkDir,
		"through alias inside":  filepath.Join(insideLink, "manager.json"),
		"workspace directory":   workspace,
		"missing config":        filepath.Join(outside, "missing.json"),
		"empty path":            "",
	}
	for name, configPath := range rejected {
		if err := validate(configPath, workspace); err == nil {
			t.Errorf("%s: config %q inside workspace %q accepted", name, configPath, workspace)
		}
	}
	if err := validate(inside, workspaceViaLink); err == nil {
		t.Error("workspace reached through symlinked parent accepted config inside real workspace")
	}
	allowed := map[string]string{
		"outside":                     outsideConfig,
		"sibling prefix":              sibling,
		"through outside parent link": throughOutsideParentLink,
	}
	for name, configPath := range allowed {
		if err := validate(configPath, workspace); err != nil {
			t.Errorf("%s: config %q rejected: %v", name, configPath, err)
		}
	}
	if err := validate(inside, ""); err != nil {
		t.Errorf("no local workspace configured must skip the gate: %v", err)
	}
}

func TestValidateManagerConfigRejectsPathReplacementAfterRead(t *testing.T) {
	workspace := managerConfigWorkspaceFixture(t)
	approved, err := localworkspace.Open(workspace, true)
	if err != nil {
		t.Fatal(err)
	}
	defer approved.Close()
	path := filepath.Join(t.TempDir(), "manager.json")
	writeManagerConfigAt(t, path, managerFileConfig{})
	var cfg managerFileConfig
	file, err := openServiceConfig([]string{"--config", path}, "manager", planManagerDeps(t, false), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := os.Rename(path, filepath.Join(workspace, "moved.json")); err != nil {
		t.Fatal(err)
	}
	if err := validateManagerConfigOutsideWorkspace(file, approved); err == nil {
		t.Fatal("missing active configuration path was accepted")
	}
	writeManagerConfigAt(t, path, cfg)
	if err := validateManagerConfigOutsideWorkspace(file, approved); err == nil {
		t.Fatal("replacement configuration was accepted as the file read")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := validateManagerConfigOutsideWorkspace(file, approved); err == nil {
		t.Fatal("closed configuration file was accepted")
	}
}

func parentOf(path string) string {
	return filepath.Dir(path)
}

func TestRunManagerAcceptsConfigOutsideLocalWorkspace(t *testing.T) {
	cfg := validPlanManagerConfig(t)
	path := filepath.Join(t.TempDir(), "manager.json")
	writeManagerConfigAt(t, path, cfg)
	d := planManagerDeps(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.Context = ctx
	if err := runManager([]string{"--config", path}, d); err != nil {
		t.Fatal(err)
	}
}

func TestRunManagerRejectsConfigInsideLocalWorkspace(t *testing.T) {
	workspace := managerConfigWorkspaceFixture(t)
	cfg := validPlanManagerConfig(t)
	cfg.LocalWorkspace = workspace
	insidePath := filepath.Join(workspace, "manager.json")
	writeManagerConfigAt(t, insidePath, cfg)
	d := planManagerDeps(t, true)
	err := runManager([]string{"--config", insidePath}, d)
	if err == nil {
		t.Fatal("manager accepted config inside local_workspace")
	}
	if !strings.Contains(err.Error(), "outside local_workspace") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunManagerRejectsSymlinkedConfigIntoLocalWorkspace(t *testing.T) {
	workspace := managerConfigWorkspaceFixture(t)
	cfg := validPlanManagerConfig(t)
	cfg.LocalWorkspace = workspace
	realPath := filepath.Join(workspace, "manager.json")
	writeManagerConfigAt(t, realPath, cfg)
	linkPath := filepath.Join(t.TempDir(), "manager-link.json")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}
	d := planManagerDeps(t, true)
	err := runManager([]string{"--config", linkPath}, d)
	if err == nil {
		t.Fatal("manager accepted symlinked config into local_workspace")
	}
	if !strings.Contains(err.Error(), "outside local_workspace") {
		t.Fatalf("unexpected error: %v", err)
	}
}
