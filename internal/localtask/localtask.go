package localtask

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
)

const ToolName = "bash"

const DefaultMaxOutputBytes = 256 << 10

var ErrSandboxUnavailable = errors.New("rootless sandbox unavailable")

var ErrNoTerminal = errors.New("no controlling terminal")

var commandNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

type Command struct {
	Argv           []string `json:"argv,omitempty"`
	Script         string   `json:"script,omitempty"`
	Paths          []string `json:"paths,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
	Description    string   `json:"description,omitempty"`
}

func ValidCommandName(name string) bool {
	return commandNamePattern.MatchString(name)
}

func ValidateCommands(commands map[string]Command) error {
	if len(commands) == 0 || len(commands) > 64 {
		return errors.New("configure between 1 and 64 local task commands")
	}
	for name, command := range commands {
		if err := validateCommand(name, command); err != nil {
			return err
		}
	}
	return nil
}

func validateCommand(name string, command Command) error {
	if !ValidCommandName(name) {
		return errors.New("local task command names must be 1-64 characters of lowercase letters, digits, underscores, or hyphens and start with a letter")
	}
	hasArgv := len(command.Argv) > 0
	hasScript := strings.TrimSpace(command.Script) != ""
	if hasArgv == hasScript {
		return errors.New("local task command " + name + " must set exactly one of argv or script")
	}
	if hasArgv {
		if len(command.Argv) > 32 {
			return errors.New("local task command " + name + " argv has too many arguments")
		}
		total := 0
		for index, arg := range command.Argv {
			if strings.ContainsRune(arg, '\x00') {
				return errors.New("local task command " + name + " argv contains an invalid character")
			}
			if index == 0 && (arg == "" || len(arg) > 256 || strings.ContainsAny(arg, " \t\r\n")) {
				return errors.New("local task command " + name + " argv executable is invalid")
			}
			total += len(arg)
		}
		if total > 8192 {
			return errors.New("local task command " + name + " argv is too large")
		}
	}
	if hasScript && (len(command.Script) > 16384 || strings.ContainsRune(command.Script, '\x00')) {
		return errors.New("local task command " + name + " script is invalid")
	}
	if command.TimeoutSeconds < 0 || command.TimeoutSeconds > int(defaultMaxTimeout.Seconds()) {
		return errors.New("local task command " + name + " timeout_seconds is out of range")
	}
	if len(command.Description) > 256 || strings.ContainsRune(command.Description, '\x00') {
		return errors.New("local task command " + name + " description is invalid")
	}
	if len(command.Paths) > 64 {
		return errors.New("local task command " + name + " paths has too many entries")
	}
	seen := map[string]bool{}
	for _, path := range command.Paths {
		if err := validateSnapshotPath(path); err != nil {
			return errors.New("local task command " + name + " has an invalid source path")
		}
		if seen[path] {
			return errors.New("local task command " + name + " source paths must not contain duplicates")
		}
		seen[path] = true
	}
	return nil
}

func validateSnapshotPath(path string) error {
	if len(path) > 1024 || strings.Count(path, string(filepath.Separator)) >= 32 || !filepath.IsLocal(path) || path == "." || path != strings.TrimSpace(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\\") {
		return errors.New("invalid source path")
	}
	for _, component := range strings.Split(path, string(filepath.Separator)) {
		if isProtectedComponent(component) {
			return errors.New("invalid source path")
		}
	}
	return nil
}

func isProtectedComponent(component string) bool {
	if strings.HasPrefix(component, ".") {
		return true
	}
	lower := strings.ToLower(component)
	switch lower {
	case "credentials", "secrets", "keys", "keystore", "passwd", "shadow":
		return true
	}
	if strings.Contains(lower, "credential") || strings.Contains(lower, "secret") {
		return true
	}
	if strings.Contains(lower, "service-account") || strings.Contains(lower, "service_account") {
		return true
	}
	for _, prefix := range []string{"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, suffix := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".env"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func (c Command) Display() string {
	if len(c.Argv) > 0 {
		parts := make([]string, 0, len(c.Argv))
		for _, arg := range c.Argv {
			parts = append(parts, quoteDisplayArg(arg))
		}
		return strings.Join(parts, " ")
	}
	return c.Script
}

func quoteDisplayArg(arg string) string {
	if arg != "" {
		safe := true
		for _, r := range arg {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			case strings.ContainsRune("_@%+=:,./-", r):
			default:
				safe = false
			}
		}
		if safe {
			return arg
		}
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}

func cloneCommands(commands map[string]Command) map[string]Command {
	cloned := make(map[string]Command, len(commands))
	for name, command := range commands {
		command.Argv = append([]string(nil), command.Argv...)
		command.Paths = append([]string(nil), command.Paths...)
		cloned[name] = command
	}
	return cloned
}
