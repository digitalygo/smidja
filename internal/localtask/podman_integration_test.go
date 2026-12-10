package localtask

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPodmanRunnerRealImage(t *testing.T) {
	image := os.Getenv("SMIDJA_LOCALTASK_TEST_IMAGE")
	if image == "" {
		t.Skip("set SMIDJA_LOCALTASK_TEST_IMAGE to a locally present image to run the real Podman sandbox check")
	}
	runner := &PodmanRunner{Image: image}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if !runner.Available(ctx) {
		t.Fatal("requested rootless Podman sandbox or pinned image is unavailable")
	}
	t.Setenv("SMIDJA_HOST_SECRET_SENTINEL", "not-for-the-container")
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("sandbox-note-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".env"), []byte("sandbox-secret-sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}
	service, err := New(Config{
		Commands: map[string]Command{
			"check": {Paths: []string{"note.txt"}, Script: `set -eu
printf 'note='; cat note.txt
[[ ! -e .env && -z ${SMIDJA_HOST_SECRET_SENTINEL:-} && ! -s /etc/resolv.conf ]]
[[ "$(echo /sys/class/net/*)" == /sys/class/net/lo ]]
[[ "$(id -u)" == 65534 && "$(cat /sys/fs/cgroup/memory.max)" == 536870912 && "$(cat /sys/fs/cgroup/pids.max)" == 64 ]]
grep -Eq '^CapEff:[[:space:]]+0+$' /proc/self/status
grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status
grep -Eq '^Seccomp:[[:space:]]+2$' /proc/self/status
if (printf changed > note.txt) 2>/dev/null; then exit 1; fi
printf artifact > "$HOME/artifact.txt"
printf isolated`},
		},
		Runner:   runner,
		Approver: &fakeApprover{},
		TempDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	result := service.Run(ctx, workspace, "check")
	if !result.OK {
		t.Fatalf("result = %+v", result)
	}
	if result.Output != "note=sandbox-note-bodyisolated" {
		t.Fatalf("output = %q", result.Output)
	}
	if strings.Contains(result.Output, "sandbox-secret-sentinel") {
		t.Fatalf("secret leaked in output = %q", result.Output)
	}
}
