package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/digitalygo/smidja/internal/planaccount"
	"github.com/digitalygo/smidja/internal/privateconfig"
	"github.com/digitalygo/smidja/internal/ui"
)

const planProviderName = "chatgpt-plan"

const planAuthorizeHost = "auth.openai.com"
const planAuthorizePath = "/api/accounts/authorize"

type planAccount interface {
	LoginWithConfirmation(ctx context.Context, openBrowser func(string) error, confirm planaccount.LoginConfirmer) error
	Logout(ctx context.Context) error
	SignedIn() bool
	AccessToken(ctx context.Context) (string, error)
}

func isPlanProvider(name string) bool {
	return name == planProviderName || name == "chatgpt_plan"
}

func planAccountDir(d *Deps) (string, error) {
	if d == nil {
		return "", errors.New("plan account: missing dependencies")
	}
	home := d.Home
	if home == nil {
		home = func() string {
			value, err := os.UserHomeDir()
			if err != nil {
				return ""
			}
			return value
		}
	}
	return planAccountDirForHome(home())
}

func planAccountDirForHome(home string) (string, error) {
	home = strings.TrimSpace(home)
	if home == "" || !filepath.IsAbs(home) {
		return "", errors.New("plan account: user home directory is required")
	}
	return filepath.Join(filepath.Clean(home), ".smidja", "plan-account"), nil
}

func newPlanAccount(d *Deps) (planAccount, error) {
	dir, err := planAccountDir(d)
	if err != nil {
		return nil, err
	}
	return newPlanAccountAt(d, dir)
}

func newPlanAccountAt(d *Deps, dir string) (planAccount, error) {
	if d != nil && d.NewPlanAccount != nil {
		return d.NewPlanAccount(dir)
	}
	return planaccount.New(dir)
}

func planBrowserOpener(d *Deps) func(string) error {
	return func(rawURL string) error {
		if err := validatePlanAuthorizeURL(rawURL); err != nil {
			return err
		}
		if d != nil && d.OpenBrowser != nil {
			return d.OpenBrowser(rawURL)
		}
		return openBrowserURL(rawURL)
	}
}

func validatePlanAuthorizeURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed == nil {
		return errors.New("plan account: invalid authorization URL")
	}
	if parsed.Scheme != "https" || parsed.Host != planAuthorizeHost || parsed.Path != planAuthorizePath || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("plan account: invalid authorization URL")
	}
	return nil
}

func runAuthLoginChatGPTPlan(d *Deps) error {
	account, err := newPlanAccount(d)
	if err != nil {
		return fail(d, fmt.Errorf("auth login %s: %w", planProviderName, err))
	}
	if account.SignedIn() {
		fmt.Fprintf(d.Stdout, "smidja: already signed in to %s\n", planProviderName)
		return nil
	}
	if err := account.LoginWithConfirmation(d.Context, planBrowserOpener(d), planLoginConfirmer(d)); err != nil {
		return fail(d, fmt.Errorf("auth login %s: %w", planProviderName, err))
	}
	fmt.Fprintf(d.Stdout, "smidja: signed in to %s\n", planProviderName)
	return nil
}

func planLoginConfirmer(d *Deps) planaccount.LoginConfirmer {
	return func(ctx context.Context, confirmation planaccount.LoginConfirmation) (bool, error) {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		if !planStreamsInteractive(d) {
			return false, errors.New("plan account: first sign-in requires an interactive terminal")
		}
		identity := planLoginDisplayIdentity(confirmation)
		if identity == "" {
			return false, errors.New("plan account: first sign-in identity is unavailable")
		}
		if _, err := fmt.Fprintf(d.Stdout, "smidja: first sign-in for %s requires confirmation\ntype yes and press enter to confirm this account: ", identity); err != nil {
			return false, err
		}
		line, err := bufio.NewReader(d.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return false, err
		}
		return strings.EqualFold(strings.TrimSpace(line), "yes"), nil
	}
}

func planLoginDisplayIdentity(confirmation planaccount.LoginConfirmation) string {
	if email := sanitizePlanTerminalText(confirmation.Email); validPlanDisplayEmail(email) {
		return email
	}
	return sanitizePlanTerminalText(confirmation.Subject)
}

func validPlanDisplayEmail(email string) bool {
	return email != "" && len(email) <= 254 && strings.Contains(email, "@") && !strings.ContainsAny(email, " <>")
}

func sanitizePlanTerminalText(value string) string {
	var out strings.Builder
	out.Grow(len(value))
	runes := []rune(value)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b {
			if i+1 >= len(runes) {
				break
			}
			switch runes[i+1] {
			case '[':
				i += 2
				for i < len(runes) && !(runes[i] >= 0x40 && runes[i] <= 0x7e) {
					i++
				}
			case ']':
				i += 2
				for i < len(runes) && runes[i] != 0x07 && runes[i] != 0x1b {
					i++
				}
				if i < len(runes) && runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
					i++
				}
			default:
				i++
			}
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		out.WriteRune(r)
	}
	return strings.TrimSpace(out.String())
}

func planStreamsInteractive(d *Deps) bool {
	if d == nil || d.Stdin == nil || d.Stdout == nil {
		return false
	}
	_, stdinIsFile := d.Stdin.(*os.File)
	_, stdoutIsFile := d.Stdout.(*os.File)
	if !stdinIsFile && !stdoutIsFile {
		return true
	}
	return stdinIsFile && stdoutIsFile && ui.ShouldUseTUI(d.Stdin, d.Stdout, "")
}

func runAuthLogoutChatGPTPlan(d *Deps) error {
	account, err := newPlanAccount(d)
	if err != nil {
		return fail(d, fmt.Errorf("auth logout %s: %w", planProviderName, err))
	}
	if !account.SignedIn() {
		fmt.Fprintf(d.Stdout, "smidja: not signed in to %s\n", planProviderName)
		return nil
	}
	if err := account.Logout(d.Context); err != nil {
		if errors.Is(err, planaccount.ErrRevocationUnconfirmed) {
			fmt.Fprintf(d.Stdout, "smidja: signed out of %s locally; token revocation was not confirmed\n", planProviderName)
		}
		return fail(d, fmt.Errorf("auth logout %s: %w", planProviderName, err))
	}
	fmt.Fprintf(d.Stdout, "smidja: signed out of %s\n", planProviderName)
	return nil
}

func planAccountStatus(d *Deps) (string, error) {
	dir, err := planAccountDir(d)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "not signed in", nil
		}
		return "", err
	}
	account, err := newPlanAccountAt(d, dir)
	if err != nil {
		return "", err
	}
	if account.SignedIn() {
		return "signed in", nil
	}
	return "not signed in", nil
}

func runAuthStatusChatGPTPlan(d *Deps) error {
	status, err := planAccountStatus(d)
	if err != nil {
		return fail(d, fmt.Errorf("auth status %s: %w", planProviderName, err))
	}
	fmt.Fprintf(d.Stdout, "smidja: %s: %s\n", planProviderName, status)
	return nil
}

func planStatusRow(d *Deps) statusRow {
	status, err := planAccountStatus(d)
	if err != nil {
		status = "unavailable"
	}
	return statusRow{provider: planProviderName, kind: "plan", status: status}
}

var privateTeamRefPattern = regexp.MustCompile(`^private:[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func validateLocalFirstTeam(value string, managed map[string]privateconfig.Team) error {
	if value == "" || value != strings.TrimSpace(value) {
		return errors.New("local_first_team must be an exact managed team id or private roster reference")
	}
	if _, ok := managed[value]; ok {
		return nil
	}
	if privateTeamRefPattern.MatchString(value) {
		return nil
	}
	return errors.New("local_first_team must be an exact managed team id or private roster reference")
}

func validateLocalWorkspace(value string, protectedDirs []string, home string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) || !filepath.IsAbs(value) {
		return "", errors.New("local_workspace must be an absolute path")
	}
	cleaned := filepath.Clean(value)
	if cleaned == string(filepath.Separator) || cleaned == "." {
		return "", errors.New("local_workspace must not be a root or credential path")
	}
	lexicalInfo, err := os.Lstat(cleaned)
	if err != nil || lexicalInfo.Mode()&os.ModeSymlink != 0 || !lexicalInfo.IsDir() {
		return "", errors.New("local_workspace must be an existing directory and not a symlink")
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		cleaned = resolved
	}
	if home != "" {
		cleanedHome := filepath.Clean(home)
		if resolved, err := filepath.EvalSymlinks(cleanedHome); err == nil {
			cleanedHome = resolved
		}
		if cleaned == cleanedHome {
			return "", errors.New("local_workspace must not be the user home directory")
		}
	}
	for _, protected := range protectedDirs {
		if protected == "" {
			continue
		}
		candidate := filepath.Clean(protected)
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			candidate = resolved
		}
		if pathWithin(cleaned, candidate) || pathWithin(candidate, cleaned) {
			return "", errors.New("local_workspace must not overlap credential or state paths")
		}
	}
	info, err := os.Stat(cleaned)
	if err != nil || !info.IsDir() {
		return "", errors.New("local_workspace must be an existing directory")
	}
	if !workspaceOwnedByCurrentUser(info) {
		return "", errors.New("local_workspace must be owned by the current operator")
	}
	return cleaned, nil
}

func pathWithin(path, dir string) bool {
	if path == dir {
		return true
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
