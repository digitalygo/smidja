package localtask

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/digitalygo/smidja/internal/localworkspace"
)

const defaultMaxFiles = 64

const defaultMaxTotalBytes = 16 << 20

const defaultTimeout = 2 * time.Minute

const defaultMaxTimeout = 10 * time.Minute

const approvalAndSnapshotTimeout = 2 * time.Minute

type Config struct {
	Commands       map[string]Command
	Runner         Runner
	Approver       Approver
	MaxFiles       int
	MaxTotalBytes  int64
	MaxOutputBytes int
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	TempDir        string
}

type Service struct {
	cfg   Config
	names []string
	busy  atomic.Bool
}

func New(cfg Config) (*Service, error) {
	if err := ValidateCommands(cfg.Commands); err != nil {
		return nil, err
	}
	if cfg.Runner == nil {
		return nil, errors.New("local task runner is required")
	}
	if cfg.Approver == nil {
		return nil, errors.New("local task approver is required")
	}
	if cfg.MaxFiles <= 0 || cfg.MaxFiles > defaultMaxFiles {
		cfg.MaxFiles = defaultMaxFiles
	}
	if cfg.MaxTotalBytes <= 0 || cfg.MaxTotalBytes > defaultMaxTotalBytes {
		cfg.MaxTotalBytes = defaultMaxTotalBytes
	}
	if cfg.MaxOutputBytes <= 0 || cfg.MaxOutputBytes > DefaultMaxOutputBytes {
		cfg.MaxOutputBytes = DefaultMaxOutputBytes
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = defaultTimeout
	}
	if cfg.MaxTimeout <= 0 || cfg.MaxTimeout > defaultMaxTimeout {
		cfg.MaxTimeout = defaultMaxTimeout
	}
	if cfg.DefaultTimeout > cfg.MaxTimeout {
		cfg.DefaultTimeout = cfg.MaxTimeout
	}
	cfg.Commands = cloneCommands(cfg.Commands)
	names := make([]string, 0, len(cfg.Commands))
	for name := range cfg.Commands {
		names = append(names, name)
	}
	sort.Strings(names)
	return &Service{cfg: cfg, names: names}, nil
}

func (s *Service) Names() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.names...)
}

func (s *Service) HasCommands() bool {
	return s != nil && len(s.names) > 0
}

type Result struct {
	OK        bool   `json:"ok"`
	Command   string `json:"command,omitempty"`
	Output    string `json:"output,omitempty"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Approved  bool   `json:"approved,omitempty"`
	Error     string `json:"error,omitempty"`
	Code      string `json:"code,omitempty"`
}

func (s *Service) Run(ctx context.Context, workspace, name string) Result {
	return s.run(ctx, name, func() (*localworkspace.Workspace, func(), error) {
		opened, err := localworkspace.Open(workspace, true)
		if err != nil {
			return nil, func() {}, errSnapshot
		}
		if opened.RootPath() != workspace {
			opened.Close()
			return nil, func() {}, errSnapshot
		}
		return opened, func() { opened.Close() }, nil
	})
}

func (s *Service) RunWorkspace(ctx context.Context, workspace *localworkspace.Workspace, name string) Result {
	return s.run(ctx, name, func() (*localworkspace.Workspace, func(), error) {
		if workspace == nil {
			return nil, func() {}, errSnapshot
		}
		return workspace, func() {}, nil
	})
}

func (s *Service) run(ctx context.Context, name string, acquire func() (*localworkspace.Workspace, func(), error)) Result {
	fail := func(code, message string) Result {
		return Result{OK: false, Command: name, ExitCode: -1, Error: message, Code: code}
	}
	if s == nil || s.cfg.Runner == nil || s.cfg.Approver == nil {
		return fail("sandbox_unavailable", "local tasks are not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if name == "" || name != strings.TrimSpace(name) {
		return fail("invalid_arguments", "command name is required")
	}
	command, ok := s.cfg.Commands[name]
	if !ok {
		return fail("unknown_command", "unknown local task command")
	}
	if err := ctx.Err(); err != nil {
		return fail("cancelled", "local task was cancelled")
	}
	if !s.busy.CompareAndSwap(false, true) {
		return fail("busy", "another local task is in progress")
	}
	defer s.busy.Store(false)
	approvalCtx, cancel := context.WithTimeout(ctx, approvalAndSnapshotTimeout)
	defer cancel()
	if !s.cfg.Runner.Available(approvalCtx) {
		if approvalCtx.Err() != nil {
			return fail("cancelled", "local task was cancelled")
		}
		return fail("sandbox_unavailable", "rootless sandbox is unavailable")
	}
	workspace, releaseWorkspace, err := acquire()
	if err != nil {
		if approvalCtx.Err() != nil {
			return fail("cancelled", "local task was cancelled")
		}
		return fail("snapshot_failed", "local task snapshot could not be built")
	}
	defer releaseWorkspace()
	snapshot, err := s.buildSnapshot(approvalCtx, workspace, command)
	if err != nil {
		if approvalCtx.Err() != nil {
			return fail("cancelled", "local task was cancelled")
		}
		return fail("snapshot_failed", "local task snapshot could not be built")
	}
	defer os.RemoveAll(snapshot.root)
	approved, err := s.cfg.Approver.Approve(approvalCtx, ApprovalRequest{
		CommandName: name,
		Display:     command.Display(),
		Directory:   workspace.RootPath(),
		Sandbox:     s.cfg.Runner.Label(),
		Paths:       append([]string(nil), command.Paths...),
		Timeout:     s.effectiveTimeout(command),
	})
	if approvalCtx.Err() != nil {
		return fail("cancelled", "local task approval expired or was cancelled")
	}
	cancel()
	if err != nil {
		if errors.Is(err, ErrNoTerminal) {
			return fail("no_terminal", "no controlling terminal for local task approval")
		}
		return fail("approval_unavailable", "local task approval is unavailable")
	}
	if !approved {
		return fail("approval_denied", "local task was denied at the terminal")
	}
	if err := workspace.VerifyRootIdentity(); err != nil {
		result := fail("workspace_changed", "local workspace changed during approval")
		result.Approved = true
		return result
	}
	raw, err := s.cfg.Runner.Run(ctx, Invocation{
		CommandName:    name,
		Command:        command,
		SnapshotDir:    snapshot.workDir,
		Timeout:        s.effectiveTimeout(command),
		MaxOutputBytes: s.cfg.MaxOutputBytes,
	})
	if err != nil {
		result := fail("runner_failed", "local task runner failed")
		if ctx.Err() != nil {
			result = fail("cancelled", "local task was cancelled")
		} else if errors.Is(err, ErrSandboxUnavailable) {
			result = fail("sandbox_unavailable", "rootless sandbox is unavailable")
		} else if errors.Is(err, errContainerCleanup) {
			result = fail("cleanup_failed", "local task cleanup failed; inspect local Podman containers")
		}
		result.Approved = true
		return result
	}
	result := Result{
		Command:   name,
		ExitCode:  raw.ExitCode,
		TimedOut:  raw.TimedOut,
		Truncated: raw.Truncated || len(raw.Output) > s.cfg.MaxOutputBytes,
		Approved:  true,
		Output:    sanitizeOutput(raw.Output, s.cfg.MaxOutputBytes),
	}
	if raw.TimedOut {
		result.Code = "timeout"
		result.Error = "local task timed out"
		return result
	}
	if ctx.Err() != nil {
		result.Code = "cancelled"
		result.Error = "local task was cancelled"
		return result
	}
	if raw.ExitCode != 0 {
		result.Code = "process_failed"
		result.Error = "local task exited with a nonzero code"
		return result
	}
	result.OK = true
	return result
}

func (s *Service) effectiveTimeout(command Command) time.Duration {
	timeout := s.cfg.DefaultTimeout
	if command.TimeoutSeconds > 0 {
		timeout = time.Duration(command.TimeoutSeconds) * time.Second
	}
	if timeout > s.cfg.MaxTimeout {
		timeout = s.cfg.MaxTimeout
	}
	return timeout
}

func sanitizeOutput(data []byte, limit int) string {
	if limit <= 0 {
		limit = DefaultMaxOutputBytes
	}
	text := strings.ToValidUTF8(string(data), "\uFFFD")
	var out strings.Builder
	out.Grow(len(text))
	runes := []rune(text)
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == '\x1b' {
			i = skipEscape(runes, i)
			continue
		}
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Cf, r) {
			i++
			continue
		}
		out.WriteRune(r)
		i++
	}
	result := out.String()
	if len(result) > limit {
		result = string([]byte(result)[:limit])
		for len(result) > 0 && !utf8.ValidString(result) {
			result = result[:len(result)-1]
		}
	}
	return result
}

func skipEscape(runes []rune, start int) int {
	i := start + 1
	if i >= len(runes) {
		return i
	}
	switch runes[i] {
	case '[':
		i++
		for i < len(runes) {
			r := runes[i]
			i++
			if r >= 0x40 && r <= 0x7e {
				break
			}
		}
		return i
	case ']':
		i++
		for i < len(runes) {
			if runes[i] == '\a' {
				return i + 1
			}
			if runes[i] == '\x1b' && i+1 < len(runes) && runes[i+1] == '\\' {
				return i + 2
			}
			i++
		}
		return i
	case '(', ')', '*', '+':
		return i + 2
	default:
		return i + 1
	}
}
