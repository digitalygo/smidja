package localtask

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

type fakeRunner struct {
	available bool
	result    RawResult
	err       error
	calls     []Invocation
	files     []string
	contents  map[string]string
}

func (f *fakeRunner) Available(context.Context) bool { return f.available }

func (f *fakeRunner) Label() string { return "fake-label" }

func (f *fakeRunner) Run(_ context.Context, invocation Invocation) (RawResult, error) {
	f.calls = append(f.calls, invocation)
	f.files = []string{}
	f.contents = map[string]string{}
	_ = filepath.WalkDir(invocation.SnapshotDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(invocation.SnapshotDir, path)
		if relErr != nil {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		f.files = append(f.files, rel)
		f.contents[rel] = string(data)
		return nil
	})
	sort.Strings(f.files)
	return f.result, f.err
}

type fakeApprover struct {
	decisions []bool
	err       error
	requests  []ApprovalRequest
	onApprove func(ctx context.Context) (bool, error)
}

func (f *fakeApprover) Approve(ctx context.Context, request ApprovalRequest) (bool, error) {
	f.requests = append(f.requests, request)
	if f.onApprove != nil {
		return f.onApprove(ctx)
	}
	if f.err != nil {
		return false, f.err
	}
	if len(f.decisions) == 0 {
		return true, nil
	}
	decision := f.decisions[0]
	f.decisions = f.decisions[1:]
	return decision, nil
}

func localTaskWorkspace(t *testing.T) string {
	t.Helper()
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		path := filepath.Join(workspace, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("note.txt", "workspace note")
	write("sub/inner.txt", "inner body")
	write(".env", "SECRET_DOTENV")
	write(".git/config", "SECRET_GITCONFIG")
	write("certs/key.pem", "SECRET_KEY")
	write("id_rsa", "SECRET_IDRSA")
	write("sub/secret.env", "SECRET_NESTED_ENV")
	if err := os.WriteFile(filepath.Join(workspace, "binary.bin"), []byte{'a', 0, 'b'}, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("OUTSIDE_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "link.txt")); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func newFakeService(t *testing.T, runner *fakeRunner, approver *fakeApprover, commands map[string]Command) *Service {
	t.Helper()
	if commands == nil {
		commands = map[string]Command{"hello": {Script: "printf hello"}}
	}
	service, err := New(Config{Commands: commands, Runner: runner, Approver: approver, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestServiceRunsApprovedCommandWithSnapshot(t *testing.T) {
	workspace := localTaskWorkspace(t)
	runner := &fakeRunner{available: true, result: RawResult{Output: []byte("hello from fake\n"), ExitCode: 0}}
	approver := &fakeApprover{}
	commands := map[string]Command{"hello": {Script: "printf hello", Paths: []string{"note.txt", "sub/inner.txt"}}}
	service := newFakeService(t, runner, approver, commands)
	result := service.Run(context.Background(), workspace, "hello")
	if !result.OK || result.Code != "" || result.Output != "hello from fake\n" || !result.Approved {
		t.Fatalf("result = %+v", result)
	}
	if len(runner.calls) != 1 || len(approver.requests) != 1 {
		t.Fatalf("calls runner=%d approver=%d", len(runner.calls), len(approver.requests))
	}
	request := approver.requests[0]
	if request.CommandName != "hello" || request.Display != "printf hello" || request.Directory != workspace || request.Sandbox != "fake-label" {
		t.Fatalf("approval request = %+v", request)
	}
	wantFiles := []string{"note.txt", "sub/inner.txt"}
	if strings.Join(runner.files, ",") != strings.Join(wantFiles, ",") {
		t.Fatalf("snapshot files = %v", runner.files)
	}
	if !reflect.DeepEqual(request.Paths, commands["hello"].Paths) || request.Timeout != defaultTimeout {
		t.Fatalf("approval does not describe the authorized inputs: %+v", request)
	}
	for rel, content := range runner.contents {
		if strings.Contains(content, "SECRET") || strings.Contains(content, "OUTSIDE") {
			t.Fatalf("snapshot leaked %s=%q", rel, content)
		}
	}
	if _, err := os.Stat(runner.calls[0].SnapshotDir); !os.IsNotExist(err) {
		t.Fatalf("snapshot not cleaned: %v", err)
	}
}

func TestServiceApprovalOutcomes(t *testing.T) {
	workspace := localTaskWorkspace(t)
	t.Run("denied", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service := newFakeService(t, runner, &fakeApprover{decisions: []bool{false}}, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "approval_denied" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
	t.Run("no terminal", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service := newFakeService(t, runner, &fakeApprover{err: ErrNoTerminal}, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "no_terminal" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
	t.Run("approval unavailable", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service := newFakeService(t, runner, &fakeApprover{err: errors.New("boom")}, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "approval_unavailable" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
	t.Run("cancelled while approving", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		approver := &fakeApprover{onApprove: func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}}
		service := newFakeService(t, runner, approver, nil)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		result := service.Run(ctx, workspace, "hello")
		if result.OK || result.Code != "cancelled" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
}

func TestServiceGates(t *testing.T) {
	workspace := localTaskWorkspace(t)
	t.Run("unknown command asks nobody", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		approver := &fakeApprover{}
		service := newFakeService(t, runner, approver, nil)
		result := service.Run(context.Background(), workspace, "nope")
		if result.OK || result.Code != "unknown_command" || len(runner.calls) != 0 || len(approver.requests) != 0 {
			t.Fatalf("result = %+v runner=%d approver=%d", result, len(runner.calls), len(approver.requests))
		}
	})
	t.Run("sandbox unavailable asks nobody", func(t *testing.T) {
		runner := &fakeRunner{available: false, result: RawResult{ExitCode: 0}}
		approver := &fakeApprover{}
		service := newFakeService(t, runner, approver, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "sandbox_unavailable" || len(runner.calls) != 0 || len(approver.requests) != 0 {
			t.Fatalf("result = %+v runner=%d approver=%d", result, len(runner.calls), len(approver.requests))
		}
	})
	t.Run("empty name", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		result := service.Run(context.Background(), workspace, " ")
		if result.OK || result.Code != "invalid_arguments" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result := service.Run(ctx, workspace, "hello")
		if result.OK || result.Code != "cancelled" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
}

func TestServiceRunnerOutcomes(t *testing.T) {
	workspace := localTaskWorkspace(t)
	t.Run("nonzero exit keeps output", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{Output: []byte("partial failure"), ExitCode: 7}}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "process_failed" || result.ExitCode != 7 || result.Output != "partial failure" {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{Output: []byte("slow"), ExitCode: -1, TimedOut: true}}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "timeout" || !result.TimedOut || result.Output != "slow" {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("runner unavailable midflight", func(t *testing.T) {
		runner := &fakeRunner{available: true, err: ErrSandboxUnavailable}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "sandbox_unavailable" {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("runner failure", func(t *testing.T) {
		runner := &fakeRunner{available: true, err: errors.New("boom")}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "runner_failed" {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("output sanitized and bounded", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{Output: append([]byte("\x1b[31m"), []byte(strings.Repeat("x", 5000))...), ExitCode: 0}}
		service, err := New(Config{Commands: map[string]Command{"hello": {Script: "true"}}, Runner: runner, Approver: &fakeApprover{}, MaxOutputBytes: 128, TempDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		result := service.Run(context.Background(), workspace, "hello")
		if !result.OK || len(result.Output) != 128 || !result.Truncated || strings.Contains(result.Output, "\x1b") {
			t.Fatalf("result ok=%v len=%d truncated=%v code=%s", result.OK, len(result.Output), result.Truncated, result.Code)
		}
	})
}

func TestServiceSnapshotFailures(t *testing.T) {
	workspace := localTaskWorkspace(t)
	t.Run("explicit subset only", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		commands := map[string]Command{"subset": {Argv: []string{"true"}, Paths: []string{"sub/inner.txt"}}}
		service := newFakeService(t, runner, &fakeApprover{}, commands)
		result := service.Run(context.Background(), workspace, "subset")
		if !result.OK || strings.Join(runner.files, ",") != "sub/inner.txt" {
			t.Fatalf("result = %+v files=%v", result, runner.files)
		}
	})
	t.Run("no paths sends no source", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		if result := service.Run(context.Background(), workspace, "hello"); !result.OK || len(runner.files) != 0 {
			t.Fatalf("result = %+v files=%v", result, runner.files)
		}
	})
	t.Run("directory, symlink, and hardlink fail closed", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("not approved"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, filepath.Join(workspace, "hardlink.txt")); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"sub", "link.txt", "hardlink.txt"} {
			runner := &fakeRunner{available: true}
			approver := &fakeApprover{}
			service := newFakeService(t, runner, approver, map[string]Command{"hello": {Script: "true", Paths: []string{path}}})
			result := service.Run(context.Background(), workspace, "hello")
			if result.OK || result.Code != "snapshot_failed" || len(runner.calls) != 0 || len(approver.requests) != 0 {
				t.Fatalf("%q was accepted: %+v", path, result)
			}
		}
	})
	t.Run("explicit binary fails closed", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		approver := &fakeApprover{}
		commands := map[string]Command{"bin": {Argv: []string{"true"}, Paths: []string{"binary.bin"}}}
		service := newFakeService(t, runner, approver, commands)
		result := service.Run(context.Background(), workspace, "bin")
		if result.OK || result.Code != "snapshot_failed" || len(runner.calls) != 0 || len(approver.requests) != 0 {
			t.Fatalf("result = %+v runner=%d approver=%d", result, len(runner.calls), len(approver.requests))
		}
	})
	t.Run("missing explicit path fails closed", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		commands := map[string]Command{"gone": {Argv: []string{"true"}, Paths: []string{"missing-dir"}}}
		service := newFakeService(t, runner, &fakeApprover{}, commands)
		result := service.Run(context.Background(), workspace, "gone")
		if result.OK || result.Code != "snapshot_failed" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
	t.Run("file limit fails closed", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service, err := New(Config{Commands: map[string]Command{"hello": {Script: "true", Paths: []string{"note.txt", "sub/inner.txt"}}}, Runner: runner, Approver: &fakeApprover{}, MaxFiles: 1, TempDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "snapshot_failed" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
	t.Run("byte limit fails closed", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service, err := New(Config{Commands: map[string]Command{"hello": {Script: "true", Paths: []string{"note.txt"}}}, Runner: runner, Approver: &fakeApprover{}, MaxTotalBytes: 4, TempDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		result := service.Run(context.Background(), workspace, "hello")
		if result.OK || result.Code != "snapshot_failed" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
	t.Run("missing workspace fails closed", func(t *testing.T) {
		runner := &fakeRunner{available: true, result: RawResult{ExitCode: 0}}
		service := newFakeService(t, runner, &fakeApprover{}, nil)
		result := service.Run(context.Background(), filepath.Join(t.TempDir(), "missing"), "hello")
		if result.OK || result.Code != "snapshot_failed" || len(runner.calls) != 0 {
			t.Fatalf("result = %+v calls=%d", result, len(runner.calls))
		}
	})
}

func TestServiceDoesNotRunConcurrentOrCancelledApprovals(t *testing.T) {
	workspace := localTaskWorkspace(t)
	runner := &fakeRunner{available: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	approver := &fakeApprover{onApprove: func(ctx context.Context) (bool, error) {
		close(entered)
		<-ctx.Done()
		return true, nil
	}}
	service := newFakeService(t, runner, approver, nil)
	first := make(chan Result, 1)
	go func() { first <- service.Run(ctx, workspace, "hello") }()
	<-entered
	if result := service.Run(context.Background(), workspace, "hello"); result.Code != "busy" {
		t.Fatalf("concurrent result = %+v", result)
	}
	cancel()
	if result := <-first; result.Code != "cancelled" || len(runner.calls) != 0 || len(approver.requests) != 1 {
		t.Fatalf("cancelled result = %+v, calls=%d approvals=%d", result, len(runner.calls), len(approver.requests))
	}
}

func TestServiceDeterministicReplay(t *testing.T) {
	workspace := localTaskWorkspace(t)
	run := func() ([]Result, []ApprovalRequest, []Invocation) {
		runner := &fakeRunner{available: true, result: RawResult{Output: []byte("replay-output"), ExitCode: 0}}
		approver := &fakeApprover{decisions: []bool{true, false}}
		service := newFakeService(t, runner, approver, nil)
		results := []Result{
			service.Run(context.Background(), workspace, "hello"),
			service.Run(context.Background(), workspace, "hello"),
			service.Run(context.Background(), workspace, "unknown"),
		}
		return results, approver.requests, runner.calls
	}
	firstResults, firstRequests, firstCalls := run()
	secondResults, secondRequests, secondCalls := run()
	if !reflect.DeepEqual(firstResults, secondResults) {
		t.Fatalf("replay results differ:\n%+v\n%+v", firstResults, secondResults)
	}
	if !reflect.DeepEqual(firstRequests, secondRequests) {
		t.Fatalf("replay approvals differ:\n%+v\n%+v", firstRequests, secondRequests)
	}
	if len(firstCalls) != 1 || len(secondCalls) != 1 || firstCalls[0].SnapshotDir == secondCalls[0].SnapshotDir {
		t.Fatalf("snapshot dirs must be fresh per run: %q %q", firstCalls[0].SnapshotDir, secondCalls[0].SnapshotDir)
	}
}

func TestServiceNamesSorted(t *testing.T) {
	service := newFakeService(t, &fakeRunner{available: true}, &fakeApprover{}, map[string]Command{
		"zeta":  {Script: "true"},
		"alpha": {Script: "true"},
	})
	if strings.Join(service.Names(), ",") != "alpha,zeta" {
		t.Fatalf("names = %v", service.Names())
	}
	if !service.HasCommands() {
		t.Fatal("expected commands")
	}
	var nilService *Service
	if nilService.HasCommands() || nilService.Names() != nil {
		t.Fatal("nil service must report no commands")
	}
}

func TestNewServiceValidation(t *testing.T) {
	runner := &fakeRunner{available: true}
	approver := &fakeApprover{}
	commands := map[string]Command{"hello": {Script: "true"}}
	if _, err := New(Config{Runner: runner, Approver: approver}); err == nil {
		t.Fatal("missing commands accepted")
	}
	if _, err := New(Config{Commands: commands, Approver: approver}); err == nil {
		t.Fatal("missing runner accepted")
	}
	if _, err := New(Config{Commands: commands, Runner: runner}); err == nil {
		t.Fatal("missing approver accepted")
	}
	if _, err := New(Config{Commands: map[string]Command{"Bad": {Script: "true"}}, Runner: runner, Approver: approver}); err == nil {
		t.Fatal("invalid command accepted")
	}
}

func TestEffectiveTimeoutClamps(t *testing.T) {
	service, err := New(Config{
		Commands:       map[string]Command{"hello": {Script: "true", TimeoutSeconds: 60}},
		Runner:         &fakeRunner{available: true},
		Approver:       &fakeApprover{},
		DefaultTimeout: time.Second,
		MaxTimeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := service.effectiveTimeout(service.cfg.Commands["hello"]); got != 5*time.Second {
		t.Fatalf("timeout = %v", got)
	}
	if got := service.effectiveTimeout(Command{}); got != time.Second {
		t.Fatalf("default timeout = %v", got)
	}
}
