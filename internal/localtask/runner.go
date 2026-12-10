package localtask

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Runner interface {
	Available(ctx context.Context) bool
	Label() string
	Run(ctx context.Context, invocation Invocation) (RawResult, error)
}

type Invocation struct {
	CommandName    string
	Command        Command
	SnapshotDir    string
	Timeout        time.Duration
	MaxOutputBytes int
}

type RawResult struct {
	Output    []byte
	ExitCode  int
	TimedOut  bool
	Truncated bool
}

type PodmanRunner struct {
	Binary string
	Image  string
}

var imageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var errContainerCleanup = errors.New("local task container cleanup failed")

func ValidImageID(image string) bool {
	return imageIDPattern.MatchString(image)
}

func (r *PodmanRunner) Label() string {
	if r == nil || !ValidImageID(r.Image) {
		return "podman:unset"
	}
	return "podman:" + r.Image
}

func (r *PodmanRunner) executable() (string, error) {
	if r == nil || !ValidImageID(r.Image) || runtime.GOOS != "linux" || os.Geteuid() <= 0 {
		return "", ErrSandboxUnavailable
	}
	binary := r.Binary
	if binary == "" {
		binary = "podman"
	}
	return exec.LookPath(binary)
}

func (r *PodmanRunner) Available(ctx context.Context) bool {
	binary, err := r.executable()
	return err == nil && r.available(ctx, binary)
}

func (r *PodmanRunner) available(ctx context.Context, binary string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	probe := podmanCommand(probeCtx, binary, "info", "--format", `{{.Host.Security.Rootless}} {{.Host.Security.SECCOMPEnabled}} {{.Host.CgroupsVersion}} {{range .Host.CgroupControllers}}{{.}} {{end}}`)
	output := &boundedWriter{limit: 512}
	probe.Stdout = output
	if probe.Run() != nil || !safePodmanHost(string(output.data)) || output.truncatedFlag {
		return false
	}
	return podmanCommand(probeCtx, binary, "image", "exists", r.Image).Run() == nil
}

func safePodmanHost(probe string) bool {
	fields := strings.Fields(probe)
	return len(fields) >= 6 && fields[0] == "true" && fields[1] == "true" && fields[2] == "v2" &&
		slices.Contains(fields[3:], "cpu") && slices.Contains(fields[3:], "memory") && slices.Contains(fields[3:], "pids")
}

func (r *PodmanRunner) Run(ctx context.Context, invocation Invocation) (RawResult, error) {
	failed := RawResult{ExitCode: -1}
	if !validSnapshotMount(invocation.SnapshotDir) || validateCommand(invocation.CommandName, invocation.Command) != nil {
		return failed, errors.New("invalid local task invocation")
	}
	binary, err := r.executable()
	if err != nil || !r.available(ctx, binary) {
		return failed, ErrSandboxUnavailable
	}
	metadata, err := os.MkdirTemp("", "smidja-podman-*")
	if err != nil {
		return failed, ErrSandboxUnavailable
	}
	defer os.RemoveAll(metadata)
	if !validSnapshotMount(metadata) {
		return failed, ErrSandboxUnavailable
	}
	resolver := filepath.Join(metadata, "resolv.conf")
	if err := os.WriteFile(resolver, nil, 0o644); err != nil {
		return failed, ErrSandboxUnavailable
	}
	name := "smidja-localtask-" + strings.ToLower(rand.Text())
	timeout := invocation.Timeout
	if timeout <= 0 || timeout > defaultMaxTimeout {
		timeout = defaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := podmanCommand(runCtx, binary, r.runArgs(name, resolver, timeout, invocation)...)
	limit := invocation.MaxOutputBytes
	if limit <= 0 || limit > DefaultMaxOutputBytes {
		limit = DefaultMaxOutputBytes
	}
	output := &boundedWriter{limit: limit}
	cmd.Stdout = output
	cmd.Stderr = output
	runErr := cmd.Run()
	if !removeContainer(binary, name) {
		return failed, errContainerCleanup
	}
	result := RawResult{Output: output.data, ExitCode: -1, TimedOut: errors.Is(runCtx.Err(), context.DeadlineExceeded), Truncated: output.truncatedFlag}
	if runCtx.Err() != nil {
		return result, nil
	}
	if runErr == nil {
		result.ExitCode = 0
		return result, nil
	}
	var exit *exec.ExitError
	if errors.As(runErr, &exit) && exit.ExitCode() != 125 {
		result.ExitCode = exit.ExitCode()
		return result, nil
	}
	return failed, ErrSandboxUnavailable
}

func validSnapshotMount(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, ":\n\r\x00")
}

func (r *PodmanRunner) runArgs(name, resolver string, timeout time.Duration, invocation Invocation) []string {
	seconds := strconv.FormatInt(int64((timeout+time.Second-1)/time.Second), 10)
	args := []string{
		"--hooks-dir=" + filepath.Dir(resolver), "run", "--rm", "--pull=never", "--network=none", "--no-hosts", "--no-hostname",
		"--read-only", "--read-only-tmpfs=false", "--cap-drop=ALL", "--security-opt=no-new-privileges:true",
		"--http-proxy=false", "--unsetenv-all", "--env-host=false", "--image-volume=ignore", "--no-healthcheck",
		"--log-driver=none", "--privileged=false", "--systemd=false", "--cgroups=enabled", "--cgroupns=private",
		"--ipc=private", "--pid=private", "--uts=private", "--userns=nomap", "--user=65534:65534", "--passwd=false",
		"--sdnotify=ignore", "--restart=no", "--entrypoint=", "--name=" + name, "--workdir=/work",
		"--memory=512m", "--memory-swap=512m", "--cpus=1", "--pids-limit=64", "--ulimit=core=0:0", "--ulimit=nofile=512:512",
		"--timeout=" + seconds, "--tmpfs=/scratch:rw,exec,nosuid,nodev,size=128m,mode=1777", "--tmpfs=/tmp:rw,exec,nosuid,nodev,size=64m,mode=1777",
		"--volume=" + invocation.SnapshotDir + ":/work:ro,nodev,nosuid,noexec,rprivate,Z",
		"--volume=" + resolver + ":/etc/resolv.conf:ro,nodev,nosuid,noexec,rprivate,Z",
	}
	for _, pair := range containerEnv() {
		args = append(args, "--env", pair)
	}
	args = append(args, "--", r.Image)
	if len(invocation.Command.Argv) > 0 {
		return append(args, invocation.Command.Argv...)
	}
	return append(args, "/bin/bash", "--noprofile", "--norc", "-c", invocation.Command.Script)
}

func containerEnv() []string {
	return []string{
		"PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/scratch", "TMPDIR=/tmp", "XDG_CACHE_HOME=/scratch/.cache", "GOCACHE=/scratch/.cache/go-build",
		"GOPATH=/scratch/go", "CARGO_HOME=/scratch/.cargo", "LANG=C.UTF-8", "TERM=dumb", "NO_COLOR=1",
		"GOTOOLCHAIN=local", "SMIDJA_LOCAL_TASK=1",
	}
}

func podmanCommand(ctx context.Context, binary string, arguments ...string) *exec.Cmd {
	args := []string{"--remote=false", "--default-mounts-file=/dev/null", "--events-backend=none"}
	cmd := exec.CommandContext(ctx, binary, append(args, arguments...)...)
	cmd.Env = []string{"CONTAINERS_CONF=/dev/null"}
	for _, key := range []string{"PATH", "HOME", "XDG_RUNTIME_DIR", "TMPDIR"} {
		if value := os.Getenv(key); value != "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.Dir = "/"
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	return cmd
}

func removeContainer(binary, name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return podmanCommand(ctx, binary, "rm", "--force", "--ignore", name).Run() == nil
}

type boundedWriter struct {
	mu            sync.Mutex
	limit         int
	data          []byte
	truncatedFlag bool
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	remaining := w.limit - len(w.data)
	if len(p) > remaining {
		p = p[:remaining]
		w.truncatedFlag = true
	}
	w.data = append(w.data, p...)
	return n, nil
}
