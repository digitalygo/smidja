package localtask

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

type ApprovalRequest struct {
	CommandName string
	Display     string
	Directory   string
	Sandbox     string
	Paths       []string
	Timeout     time.Duration
}

type Approver interface {
	Approve(ctx context.Context, request ApprovalRequest) (bool, error)
}

type approvalTerminal interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

type TerminalApprover struct {
	open func() (approvalTerminal, error)
}

func NewTerminalApprover() *TerminalApprover {
	return &TerminalApprover{open: openControllingTerminal}
}

func openControllingTerminal() (approvalTerminal, error) {
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	return terminal, nil
}

func (a *TerminalApprover) Approve(ctx context.Context, request ApprovalRequest) (bool, error) {
	if a == nil || a.open == nil {
		return false, ErrNoTerminal
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	terminal, err := a.open()
	if err != nil || terminal == nil {
		return false, ErrNoTerminal
	}
	defer terminal.Close()
	if file, ok := terminal.(*os.File); ok {
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return false, ErrNoTerminal
		}
	}
	deadline := time.Now().Add(approvalAndSnapshotTimeout)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	if err := terminal.SetDeadline(deadline); err != nil {
		return false, ErrNoTerminal
	}
	stop := context.AfterFunc(ctx, func() { _ = terminal.SetDeadline(time.Now()) })
	defer stop()
	code := rand.Text()[:8]
	if _, err := io.WriteString(terminal, approvalPrompt(request, code)); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errors.New("approval prompt could not be written")
	}
	line, err := bufio.NewReader(io.LimitReader(terminal, 128)).ReadString('\n')
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return err == nil && strings.TrimSuffix(line, "\n") == code, nil
}

func approvalPrompt(request ApprovalRequest, code string) string {
	paths := "none (empty snapshot)"
	if len(request.Paths) > 0 {
		paths = fmt.Sprintf("%+q", request.Paths)
	}
	return fmt.Sprintf("smidja: approve local task?\ncommand name: %s\nrun: %s\ndirectory: %s\nsandbox: %s\nsource files: %s\ntime limit: %s\nTask output may be sent to the model. Type %s and press Enter to approve this invocation. Any other input denies it.\n> ",
		terminalDisplay(request.CommandName), terminalDisplay(request.Display), terminalDisplay(request.Directory), terminalDisplay(request.Sandbox), paths, request.Timeout, code)
}

func terminalDisplay(value string) string {
	quoted := strconv.QuoteToASCII(value)
	return quoted[1 : len(quoted)-1]
}
