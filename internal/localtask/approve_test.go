package localtask

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

type fakeTerminal struct {
	input     string
	reply     func(string) string
	out       bytes.Buffer
	reader    *strings.Reader
	writeErr  error
	noTimeout bool
}

func (f *fakeTerminal) Read(p []byte) (int, error) {
	if f.reader == nil {
		if f.reply != nil {
			f.input = f.reply(promptCode(f.out.String()))
		}
		f.reader = strings.NewReader(f.input)
	}
	return f.reader.Read(p)
}

func (f *fakeTerminal) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return f.out.Write(p)
}

func (f *fakeTerminal) Close() error { return nil }

func (f *fakeTerminal) SetDeadline(time.Time) error {
	if f.noTimeout {
		return os.ErrNoDeadline
	}
	return nil
}

func promptCode(prompt string) string {
	_, tail, _ := strings.Cut(prompt, "Type ")
	code, _, _ := strings.Cut(tail, " and press Enter")
	return code
}

func TestTerminalApproverDecisions(t *testing.T) {
	request := ApprovalRequest{CommandName: "go-test", Display: "go test ./...", Directory: "/work/example", Sandbox: "podman:" + fakeImage, Paths: []string{"pkg/file.go"}, Timeout: time.Minute}
	cases := []struct {
		reply func(string) string
		want  bool
	}{
		{func(code string) string { return code + "\n" }, true},
		{func(code string) string { return " " + code + " \n" }, false},
		{func(code string) string { return code }, false},
		{func(code string) string { return code + " extra\n" }, false},
		{func(string) string { return "y\n" }, false},
		{func(string) string { return "n\n" }, false},
		{func(string) string { return "\n" }, false},
		{func(string) string { return "" }, false},
		{func(code string) string { return strings.Repeat("a", 128) + code + "\n" }, false},
	}
	for index, tc := range cases {
		terminal := &fakeTerminal{reply: tc.reply}
		approver := &TerminalApprover{open: func() (approvalTerminal, error) { return terminal, nil }}
		got, err := approver.Approve(context.Background(), request)
		if err != nil || got != tc.want {
			t.Fatalf("case %d got=%v err=%v want=%v", index, got, err, tc.want)
		}
		prompt := terminal.out.String()
		for _, want := range []string{"approve local task", "command name: go-test", "run: go test ./...", "directory: /work/example", "sandbox: podman:" + fakeImage, `source files: ["pkg/file.go"]`, "time limit: 1m0s", "output may be sent to the model"} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("prompt missing %q", want)
			}
		}
	}
}

func TestTerminalApprovalPromptShowsFullCommandWithoutControls(t *testing.T) {
	script := strings.Repeat("a", 2000) + "\n\x1b[2J\u202e marker"
	prompt := approvalPrompt(ApprovalRequest{Display: script, Directory: "workspace\a"}, "SAMPLE")
	if !strings.Contains(prompt, strings.Repeat("a", 2000)+`\n\x1b[2J\u202e marker`) || !strings.Contains(prompt, `workspace\a`) || !strings.Contains(prompt, "none (empty snapshot)") {
		t.Fatalf("prompt did not describe the exact command and path: %q", prompt)
	}
}

func TestTerminalApproverOpenFailure(t *testing.T) {
	for _, approver := range []*TerminalApprover{
		nil, {},
		{open: func() (approvalTerminal, error) { return nil, errors.New("no tty") }},
		{open: func() (approvalTerminal, error) { return nil, nil }},
		{open: func() (approvalTerminal, error) { return &fakeTerminal{noTimeout: true}, nil }},
	} {
		approved, err := approver.Approve(context.Background(), ApprovalRequest{})
		if approved || !errors.Is(err, ErrNoTerminal) {
			t.Fatalf("approved=%v err=%v", approved, err)
		}
	}
}

func TestTerminalApproverRejectsNonTerminalFile(t *testing.T) {
	if NewTerminalApprover().open == nil {
		t.Fatal("constructor has no controlling terminal opener")
	}
	file, err := os.CreateTemp(t.TempDir(), "not-a-terminal-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	approver := &TerminalApprover{open: func() (approvalTerminal, error) { return file, nil }}
	approved, err := approver.Approve(context.Background(), ApprovalRequest{})
	if approved || !errors.Is(err, ErrNoTerminal) {
		t.Fatalf("approved=%v err=%v", approved, err)
	}
}

func TestTerminalApproverContextCancel(t *testing.T) {
	t.Run("before prompt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		approver := &TerminalApprover{open: func() (approvalTerminal, error) {
			t.Fatal("cancelled call attempted to open the terminal")
			return nil, nil
		}}
		approved, err := approver.Approve(ctx, ApprovalRequest{})
		if approved || !errors.Is(err, context.Canceled) {
			t.Fatalf("approved=%v err=%v", approved, err)
		}
	})
	t.Run("while reading", func(t *testing.T) {
		left, right := net.Pipe()
		defer right.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		approver := &TerminalApprover{open: func() (approvalTerminal, error) { return left, nil }}
		done := make(chan error, 1)
		go func() {
			approved, err := approver.Approve(ctx, ApprovalRequest{CommandName: "hello"})
			if approved {
				err = errors.New("cancelled call was approved")
			}
			done <- err
		}()
		_ = right.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := bufio.NewReader(right).ReadString('>'); err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestTerminalApproverControllingTTY(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux util-linux script")
	}
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("util-linux script is unavailable")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, script, "-qec", shellQuote(binary)+" -test.run=^TestTerminalApprovalChild$", "/dev/null")
	cmd.Env = append(os.Environ(), "SMIDJA_LOCALTASK_TTY_CHILD=1")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = &bytes.Buffer{}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var transcript strings.Builder
	scanner := bufio.NewScanner(output)
	for scanner.Scan() {
		line := scanner.Text()
		transcript.WriteString(line + "\n")
		if code := promptCode(line); code != "" {
			if _, err := input.Write([]byte(code + "\n")); err != nil {
				cancel()
				_ = cmd.Wait()
				t.Fatal(err)
			}
		}
	}
	if err := cmd.Wait(); err != nil || scanner.Err() != nil || !strings.Contains(transcript.String(), "PASS") {
		t.Fatalf("controlling terminal did not approve: %v, %v; output=%q; stderr=%s", err, scanner.Err(), transcript.String(), cmd.Stderr)
	}
}

func TestTerminalApprovalChild(t *testing.T) {
	if os.Getenv("SMIDJA_LOCALTASK_TTY_CHILD") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	approved, err := NewTerminalApprover().Approve(ctx, ApprovalRequest{CommandName: "hello", Display: "printf hello"})
	if !approved || err != nil {
		t.Fatalf("approved=%v err=%v", approved, err)
	}
}

func TestTerminalApproverRejectsWriteFailure(t *testing.T) {
	approver := &TerminalApprover{open: func() (approvalTerminal, error) { return &fakeTerminal{writeErr: errors.New("no write")}, nil }}
	approved, err := approver.Approve(context.Background(), ApprovalRequest{})
	if approved || err == nil {
		t.Fatalf("approved=%v err=%v", approved, err)
	}
}
