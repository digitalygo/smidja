package localtask

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const fakeImage = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", "'\\''") + "'"
}

type podmanFixture struct {
	output   string
	backend  string
	exitCode int
	noImage  bool
	slow     bool
	noRemove bool
}

func writeFakePodman(t *testing.T, fixture podmanFixture) (string, string, string) {
	t.Helper()
	if runtime.GOOS != "linux" || os.Geteuid() <= 0 {
		t.Skip("the local Podman runner requires a non-root Linux user")
	}
	dir := t.TempDir()
	record := filepath.Join(dir, "args.txt")
	envRecord := filepath.Join(dir, "env.txt")
	backend := fixture.backend
	if backend == "" {
		backend = "true true v2 cpu memory pids"
	}
	status := map[bool]string{true: "1", false: "0"}
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" >> " + shellQuote(record) + "\n" +
		"env | sort >> " + shellQuote(envRecord) + "\n" +
		"while case \"$1\" in --*) true;; *) false;; esac; do shift; done\n" +
		"if [ \"$1\" = info ]; then printf '%s' " + shellQuote(backend) + "; exit 0; fi\n" +
		"if [ \"$1\" = image ]; then exit " + status[fixture.noImage] + "; fi\n" +
		"if [ \"$1\" = rm ]; then exit " + status[fixture.noRemove] + "; fi\n"
	if fixture.slow {
		script += "exec sleep 30\n"
	}
	script += "printf '%s' " + shellQuote(fixture.output) + "\nexit " + strconv.Itoa(fixture.exitCode) + "\n"
	binary := filepath.Join(dir, "podman")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, record, envRecord
}

func readRecorded(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPodmanRunnerRunsArgvWithScrubbedSandbox(t *testing.T) {
	t.Setenv("SMIDJA_HOST_SECRET_SENTINEL", "host-secret-sentinel-value")
	t.Setenv("CONTAINER_HOST", "ssh://not-a-local-podman")
	t.Setenv("CONTAINERS_CONF_OVERRIDE", "config-with-extra-mounts")
	binary, record, envRecord := writeFakePodman(t, podmanFixture{output: "argv-output"})
	runner := &PodmanRunner{Binary: binary, Image: fakeImage}
	if !runner.Available(context.Background()) {
		t.Fatal("fake Podman image exists probe failed")
	}
	snapshotDir := t.TempDir()
	result, err := runner.Run(context.Background(), Invocation{
		CommandName:    "go-test",
		Command:        Command{Argv: []string{"go", "test", "./..."}},
		SnapshotDir:    snapshotDir,
		Timeout:        10 * time.Second,
		MaxOutputBytes: 4096,
	})
	if err != nil || result.ExitCode != 0 || string(result.Output) != "argv-output" {
		t.Fatalf("result = %+v output=%q err=%v", result, result.Output, err)
	}
	args := strings.Fields(readRecorded(t, record))
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--remote=false", "--default-mounts-file=/dev/null", "--hooks-dir=", "--events-backend=none",
		"--pull=never", "--network=none", "--read-only", "--read-only-tmpfs=false", "--cap-drop=ALL",
		"--security-opt=no-new-privileges:true", "--http-proxy=false", "--unsetenv-all", "--env-host=false",
		"--volume=" + snapshotDir + ":/work:ro,nodev,nosuid,noexec,rprivate,Z", ":/etc/resolv.conf:ro,", "--workdir=/work",
		"--tmpfs=/scratch:rw,exec,nosuid,nodev,size=128m,mode=1777", "--timeout=10", "--memory=512m", "--cpus=1",
		"--pids-limit=64", "--log-driver=none", "--userns=nomap", "--no-healthcheck", "--image-volume=ignore",
		"--env HOME=/scratch", "--env GOTOOLCHAIN=local", "-- " + fakeImage + " go test ./...", "rm --force --ignore smidja-localtask-",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("podman args missing %q in %q", want, joined)
		}
	}
	clientEnv := readRecorded(t, envRecord)
	for _, forbidden := range []string{"SMIDJA_HOST_SECRET_SENTINEL", "host-secret-sentinel-value", "CONTAINER_HOST", "CONTAINERS_CONF_OVERRIDE"} {
		if strings.Contains(joined, forbidden) || strings.Contains(clientEnv, forbidden) {
			t.Fatalf("host setting %s leaked into Podman argv or environment", forbidden)
		}
	}
	if !strings.Contains(clientEnv, "CONTAINERS_CONF=/dev/null") || strings.Count(joined, "--volume=") != 2 {
		t.Fatalf("unexpected effective config or extra mounts: %q", joined)
	}
}

func TestPodmanRunnerRunsScriptViaBashAndPropagatesExitCode(t *testing.T) {
	binary, record, _ := writeFakePodman(t, podmanFixture{exitCode: 7, output: "script-output"})
	runner := &PodmanRunner{Binary: binary, Image: fakeImage}
	result, err := runner.Run(context.Background(), testInvocation(t))
	if err != nil || result.ExitCode != 7 || string(result.Output) != "script-output" {
		t.Fatalf("result = %+v output=%q err=%v", result, result.Output, err)
	}
	joined := strings.Join(strings.Fields(readRecorded(t, record)), " ")
	if !strings.Contains(joined, fakeImage+" /bin/bash --noprofile --norc -c printf hi") {
		t.Fatalf("script args = %q", joined)
	}
}

func testInvocation(t *testing.T) Invocation {
	t.Helper()
	return Invocation{CommandName: "hello", Command: Command{Script: "printf hi"}, SnapshotDir: t.TempDir(), Timeout: 10 * time.Second, MaxOutputBytes: 128}
}

func TestPodmanRunnerBoundsOutput(t *testing.T) {
	binary, _, _ := writeFakePodman(t, podmanFixture{output: strings.Repeat("x", 5000)})
	runner := &PodmanRunner{Binary: binary, Image: fakeImage}
	result, err := runner.Run(context.Background(), testInvocation(t))
	if err != nil || len(result.Output) != 128 || !result.Truncated {
		t.Fatalf("output len=%d truncated=%v err=%v", len(result.Output), result.Truncated, err)
	}
}

func TestPodmanRunnerTimeout(t *testing.T) {
	binary, record, _ := writeFakePodman(t, podmanFixture{slow: true})
	runner := &PodmanRunner{Binary: binary, Image: fakeImage}
	started := time.Now()
	invocation := testInvocation(t)
	invocation.Timeout = 200 * time.Millisecond
	result, err := runner.Run(context.Background(), invocation)
	if err != nil || !result.TimedOut || time.Since(started) > 10*time.Second {
		t.Fatalf("result = %+v err=%v, took %v", result, err, time.Since(started))
	}
	if args := readRecorded(t, record); !strings.Contains(args, "--timeout=1\n") || !strings.Contains(args, "rm\n--force\n--ignore\n") {
		t.Fatalf("timeout missed sandbox watchdog or cleanup: %q", args)
	}
}

func TestPodmanRunnerUnavailable(t *testing.T) {
	ctx := context.Background()
	missing := &PodmanRunner{Binary: filepath.Join(t.TempDir(), "no-podman"), Image: fakeImage}
	if missing.Available(ctx) {
		t.Fatal("missing binary reported available")
	}
	if _, err := missing.Run(ctx, testInvocation(t)); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("run err = %v", err)
	}
	for _, image := range []string{"", "-v", "bad image", "bad;rm", "image:latest", "image@" + fakeImage, strings.ToUpper(fakeImage), fakeImage[:len(fakeImage)-1]} {
		runner := &PodmanRunner{Image: image}
		if ValidImageID(image) || runner.Available(ctx) || runner.Label() != "podman:unset" {
			t.Fatalf("mutable or invalid image %q accepted", image)
		}
	}
	if got := (&PodmanRunner{Image: fakeImage}).Label(); got != "podman:"+fakeImage {
		t.Fatalf("label = %q", got)
	}
	for _, fixture := range []podmanFixture{{noImage: true}, {backend: "false true v2 cpu memory pids"}, {backend: "true false v2 cpu memory pids"}, {backend: "true true v1 cpu memory pids"}, {backend: "true true v2 io memory pids"}, {backend: "true true v2 cpu io pids"}, {backend: "true true v2 cpu memory io"}} {
		binary, record, _ := writeFakePodman(t, fixture)
		runner := &PodmanRunner{Binary: binary, Image: fakeImage}
		if runner.Available(ctx) {
			t.Fatalf("unsafe or unavailable host accepted: %+v", fixture)
		}
		if _, err := runner.Run(ctx, testInvocation(t)); !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("unsafe host returned %v", err)
		}
		if strings.Contains(readRecorded(t, record), "\nrun\n") {
			t.Fatal("unavailable host attempted container execution")
		}
	}
}

func TestPodmanRunnerRejectsInvalidInvocation(t *testing.T) {
	runner := &PodmanRunner{Image: fakeImage}
	for _, command := range []Command{{}, {Argv: []string{"true"}, Script: "true"}, {Argv: []string{"\x00"}}} {
		invocation := testInvocation(t)
		invocation.Command = command
		if _, err := runner.Run(context.Background(), invocation); err == nil || errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("invalid command accepted or probed: %+v err=%v", command, err)
		}
	}
	for _, path := range []string{"", "relative", "/tmp/work:/etc", "/tmp/../other", "/tmp/line\nbreak"} {
		invocation := testInvocation(t)
		invocation.SnapshotDir = path
		if _, err := runner.Run(context.Background(), invocation); err == nil || errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("invalid mount %q accepted or probed: %v", path, err)
		}
	}
}

func TestPodmanRunnerFailsClosedOnEngineOrCleanupError(t *testing.T) {
	for _, tc := range []struct {
		fixture podmanFixture
		want    error
	}{
		{podmanFixture{exitCode: 125, output: "do not return host diagnostics"}, ErrSandboxUnavailable},
		{podmanFixture{noRemove: true}, errContainerCleanup},
	} {
		binary, _, _ := writeFakePodman(t, tc.fixture)
		runner := &PodmanRunner{Binary: binary, Image: fakeImage}
		result, err := runner.Run(context.Background(), testInvocation(t))
		if !errors.Is(err, tc.want) || len(result.Output) != 0 || result.ExitCode != -1 {
			t.Fatalf("result = %+v err=%v, want %v", result, err, tc.want)
		}
	}
}
