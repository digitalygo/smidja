package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/planaccount"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

type fakePlanAccount struct {
	signedIn     bool
	loginErr     error
	logoutErr    error
	browserURLs  []string
	loginCalls   int
	confirmCalls int
	confirmInfo  planaccount.LoginConfirmation
}

func (f *fakePlanAccount) LoginWithConfirmation(ctx context.Context, openBrowser func(string) error, confirm planaccount.LoginConfirmer) error {
	f.loginCalls++
	if f.loginErr != nil {
		return f.loginErr
	}
	if err := openBrowser("https://auth.openai.com/api/accounts/authorize?client_id=test-client&state=state-secret-value&nonce=nonce-secret-value"); err != nil {
		return err
	}
	if confirm != nil {
		f.confirmCalls++
		f.confirmInfo = planaccount.LoginConfirmation{Subject: "user-1", Email: "user@example.com"}
		confirmed, err := confirm(ctx, f.confirmInfo)
		if err != nil {
			return err
		}
		if !confirmed {
			return planaccount.ErrConfirmationDeclined
		}
	}
	f.signedIn = true
	return nil
}

func (f *fakePlanAccount) Logout(context.Context) error {
	if f.logoutErr != nil {
		return f.logoutErr
	}
	f.signedIn = false
	return nil
}

func (f *fakePlanAccount) SignedIn() bool { return f.signedIn }

func (f *fakePlanAccount) AccessToken(context.Context) (string, error) {
	if !f.signedIn {
		return "", planaccount.ErrNotSignedIn
	}
	return "plan-access-token-for-test", nil
}

func mkdirPlanDir(t *testing.T, home string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".smidja", "plan-account"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func planDeps(home string, account planAccount, opened *[]string) (*Deps, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	deps := &Deps{
		Context: context.Background(),
		Env:     envFrom(map[string]string{"SMIDJA_PLAN_TOKEN": "env-token-must-be-ignored", "CHATGPT_PLAN_TOKEN": "env-token-must-be-ignored"}),
		Getwd:   func() (string, error) { return home, nil },
		Home:    func() string { return home },
		Stdin:   strings.NewReader("yes\n"),
		Stdout:  &stdout,
		Stderr:  &stderr,
		OpenBrowser: func(rawURL string) error {
			*opened = append(*opened, rawURL)
			return nil
		},
	}
	if account != nil {
		deps.NewPlanAccount = func(dir string) (planAccount, error) {
			return account, nil
		}
	}
	return deps, &stdout, &stderr
}

func TestAuthLoginChatGPTPlanWithFakeBrowser(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{}
	var opened []string
	deps, stdout, stderr := planDeps(home, account, &opened)
	if err := run([]string{"auth", "login", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("auth login chatgpt-plan: %v", err)
	}
	if !account.SignedIn() || account.loginCalls != 1 {
		t.Fatalf("account = %+v, want one login and signed in", account)
	}
	if account.confirmCalls != 1 || account.confirmInfo.Email != "user@example.com" || account.confirmInfo.Subject != "user-1" {
		t.Fatalf("confirmation calls=%d info=%+v", account.confirmCalls, account.confirmInfo)
	}
	if !strings.Contains(stdout.String(), "user@example.com") {
		t.Fatalf("stdout missing interactive confirmation identity: %q", stdout.String())
	}
	if len(opened) != 1 || !strings.HasPrefix(opened[0], "https://auth.openai.com/api/accounts/authorize?") {
		t.Fatalf("browser urls = %v", opened)
	}
	if !strings.Contains(stdout.String(), "signed in to chatgpt-plan") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	for _, leaked := range []string{"state-secret-value", "nonce-secret-value", "env-token-must-be-ignored", "plan-access-token-for-test", "test-client"} {
		if strings.Contains(stdout.String()+stderr.String(), leaked) {
			t.Fatalf("output leaked %q: stdout=%q stderr=%q", leaked, stdout.String(), stderr.String())
		}
	}
	if _, err := os.Lstat(filepath.Join(home, ".smidja", "auth.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plan login touched provider auth store: %v", err)
	}
}

func TestAuthLoginChatGPTPlanRejectsAPIKeyModeAndStaysSignedIn(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{signedIn: true}
	var opened []string
	deps, _, _ := planDeps(home, account, &opened)
	if err := run([]string{"auth", "login", "chatgpt-plan", "--api-key"}, deps); err == nil {
		t.Fatal("auth login chatgpt-plan --api-key accepted")
	}
	if account.loginCalls != 0 || len(opened) != 0 {
		t.Fatalf("api-key mode reached account/browser: calls=%d opened=%v", account.loginCalls, opened)
	}
	if err := run([]string{"auth", "login", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("auth login chatgpt-plan while signed in: %v", err)
	}
	if account.loginCalls != 0 || len(opened) != 0 {
		t.Fatalf("already-signed-in login reopened browser: calls=%d opened=%v", account.loginCalls, opened)
	}
}

func TestAuthLogoutChatGPTPlan(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{signedIn: true}
	var opened []string
	deps, stdout, _ := planDeps(home, account, &opened)
	if err := run([]string{"auth", "logout", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("auth logout chatgpt-plan: %v", err)
	}
	if account.SignedIn() {
		t.Fatal("account still signed in after logout")
	}
	if !strings.Contains(stdout.String(), "signed out of chatgpt-plan") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	stdout.Reset()
	if err := run([]string{"auth", "logout", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("second auth logout chatgpt-plan: %v", err)
	}
	if !strings.Contains(stdout.String(), "not signed in to chatgpt-plan") {
		t.Fatalf("stdout = %q, want idempotent not-signed-in line", stdout.String())
	}
}

func TestAuthLogoutChatGPTPlanRevocationUnconfirmed(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{signedIn: true, logoutErr: planaccount.ErrRevocationUnconfirmed}
	var opened []string
	deps, stdout, stderr := planDeps(home, account, &opened)
	if err := run([]string{"auth", "logout", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("revocation-unconfirmed logout reported success")
	}
	if !strings.Contains(stdout.String(), "revocation was not confirmed") {
		t.Fatalf("stdout = %q, want local sign-out warning", stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "plan-access-token") {
		t.Fatalf("logout output leaked token material: %q %q", stdout.String(), stderr.String())
	}
}

func TestAuthStatusChatGPTPlanSafeAndFocused(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	var opened []string
	deps, stdout, stderr := planDeps(home, account, &opened)
	if err := run([]string{"auth", "status", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("auth status chatgpt-plan: %v", err)
	}
	if !strings.Contains(stdout.String(), "chatgpt-plan: signed in") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "plan-access-token") {
		t.Fatal("status leaked access token")
	}
	account.signedIn = false
	stdout.Reset()
	if err := run([]string{"auth", "status", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("auth status chatgpt-plan signed out: %v", err)
	}
	if !strings.Contains(stdout.String(), "chatgpt-plan: not signed in") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestAuthStatusIncludesChatGPTPlanRow(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	var opened []string
	deps, stdout, _ := planDeps(home, account, &opened)
	if err := run([]string{"auth", "status"}, deps); err != nil {
		t.Fatalf("auth status: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "chatgpt-plan") || !strings.Contains(out, "signed in") {
		t.Fatalf("status table missing chatgpt-plan row:\n%s", out)
	}
	if !strings.Contains(out, "codex") {
		t.Fatalf("status table lost codex row:\n%s", out)
	}
	if strings.Contains(out, "plan-access-token") {
		t.Fatal("status table leaked access token")
	}
}

func TestAuthStatusChatGPTPlanWithoutAccountDirDoesNotCreateState(t *testing.T) {
	home := authHome(t)
	var opened []string
	deps, stdout, _ := planDeps(home, nil, &opened)
	if err := run([]string{"auth", "status", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("auth status chatgpt-plan without dir: %v", err)
	}
	if !strings.Contains(stdout.String(), "not signed in") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if _, err := os.Lstat(filepath.Join(home, ".smidja")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created plan account state: %v", err)
	}
}

func TestAuthChatGPTPlanHelpDiscoverability(t *testing.T) {
	home := authHome(t)
	var opened []string
	deps, stdout, _ := planDeps(home, &fakePlanAccount{}, &opened)
	if err := run([]string{"auth", "help"}, deps); err != nil {
		t.Fatalf("auth help: %v", err)
	}
	for _, want := range []string{"login chatgpt-plan", "logout chatgpt-plan", "status chatgpt-plan", "codex"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("auth help missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestValidatePlanAuthorizeURL(t *testing.T) {
	valid := "https://auth.openai.com/api/accounts/authorize?client_id=x&state=y"
	if err := validatePlanAuthorizeURL(valid); err != nil {
		t.Fatalf("valid authorize url rejected: %v", err)
	}
	for _, raw := range []string{
		"http://auth.openai.com/api/accounts/authorize?state=y",
		"https://evil.example/api/accounts/authorize?state=y",
		"https://auth.openai.com/api/accounts/token?state=y",
		"https://user@auth.openai.com/api/accounts/authorize?state=y",
		"https://auth.openai.com/api/accounts/authorize?state=y#fragment",
		"/api/accounts/authorize?state=y",
		"",
	} {
		if validatePlanAuthorizeURL(raw) == nil {
			t.Fatalf("unsafe authorize url %q accepted", raw)
		}
	}
}

func TestPlanBrowserOpenerRejectsBeforeLaunching(t *testing.T) {
	home := authHome(t)
	var opened []string
	deps, _, _ := planDeps(home, &fakePlanAccount{}, &opened)
	opener := planBrowserOpener(deps)
	if err := opener("http://auth.openai.com/api/accounts/authorize?state=y"); err == nil {
		t.Fatal("http authorize url accepted by browser opener")
	}
	if len(opened) != 0 {
		t.Fatalf("browser launched for invalid url: %v", opened)
	}
	if err := opener("https://auth.openai.com/api/accounts/authorize?state=y"); err != nil {
		t.Fatalf("valid authorize url rejected by opener: %v", err)
	}
	if len(opened) != 1 {
		t.Fatalf("browser opener calls = %d, want 1", len(opened))
	}
}

func TestPlanAccountDirRequiresHome(t *testing.T) {
	deps := &Deps{Home: func() string { return "" }}
	if _, err := planAccountDir(deps); err == nil {
		t.Fatal("empty home accepted for plan account dir")
	}
	deps.Home = func() string { return "relative-home" }
	if _, err := planAccountDir(deps); err == nil {
		t.Fatal("relative home accepted for plan account dir")
	}
	deps.Home = func() string { return authHome(t) }
	dir, err := planAccountDir(deps)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(dir) != "plan-account" || filepath.Dir(dir) == "." {
		t.Fatalf("plan account dir = %q", dir)
	}
}

func planManagerDeps(t *testing.T, signedIn bool) *Deps {
	t.Helper()
	d := serviceDeps()
	home := authHome(t)
	d.Home = func() string { return home }
	fake := &fakePlanAccount{signedIn: signedIn}
	d.NewPlanAccount = func(dir string) (planAccount, error) { return fake, nil }
	return d
}

func planWorkspaceDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func validPlanManagerConfig(t *testing.T) managerFileConfig {
	t.Helper()
	cfg := validManagerConfig(t)
	cfg.ChatGPTPlanEnabled = true
	cfg.LocalWorkspace = planWorkspaceDir(t)
	cfg.LocalFirstTeam = "plan-team"
	cfg.ManagedTeams = map[string]privateconfig.Team{
		"plan-team": {Name: "Plan", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Coordinate", Model: "gpt-5", ModelSource: "chatgpt_plan"}}},
	}
	return cfg
}

func TestManagerChatGPTPlanEnabledBuildsWithSignedInAccount(t *testing.T) {
	d := planManagerDeps(t, true)
	server, store, err := buildManager(validPlanManagerConfig(t), d)
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	store.Close()
}

func TestManagerChatGPTPlanEnabledRequiresSignedInAccount(t *testing.T) {
	d := planManagerDeps(t, false)
	base := d.Env
	d.Env = func(key string) string {
		if key == "SMIDJA_PLAN_TOKEN" {
			return "env-token-must-not-enable-live-plan"
		}
		return base(key)
	}
	server, store, err := buildManager(validPlanManagerConfig(t), d)
	if err == nil {
		server.Close()
		store.Close()
		t.Fatal("chatgpt_plan_enabled without signed-in plan account accepted (environment token must not substitute)")
	}
	if strings.Contains(err.Error(), "env-token-must-not-enable-live-plan") {
		t.Fatalf("error leaked env token: %v", err)
	}
}

func TestManagerChatGPTPlanConfigValidation(t *testing.T) {
	cases := map[string]func(t *testing.T, cfg *managerFileConfig){
		"enabled and simulation exclusive": func(_ *testing.T, cfg *managerFileConfig) { cfg.ChatGPTPlanSimulation = true },
		"enabled behind tls proxy":         func(_ *testing.T, cfg *managerFileConfig) { cfg.BehindTLSProxy = true },
		"enabled non-loopback":             func(_ *testing.T, cfg *managerFileConfig) { cfg.Listen = "0.0.0.0:8787" },
		"missing workspace":                func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalWorkspace = "" },
		"relative workspace":               func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalWorkspace = "workspace" },
		"root workspace":                   func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalWorkspace = string(filepath.Separator) },
		"missing workspace dir":            func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalWorkspace = filepath.Join(t.TempDir(), "absent") },
		"workspace is state dir":           func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalWorkspace = cfg.StateDir },
		"workspace inside state dir": func(_ *testing.T, cfg *managerFileConfig) {
			cfg.LocalWorkspace = filepath.Join(cfg.StateDir, "nested")
			if err := os.MkdirAll(cfg.LocalWorkspace, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"missing first team": func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalFirstTeam = "" },
		"unknown first team": func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalFirstTeam = "unknown-team" },
		"client first team":  func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalFirstTeam = "client:laptop" },
		"padded first team":  func(_ *testing.T, cfg *managerFileConfig) { cfg.LocalFirstTeam = " plan-team" },
		"missing private first team": func(_ *testing.T, cfg *managerFileConfig) {
			cfg.LocalFirstTeam = "private:absent-team"
		},
		"disabled with workspace": func(_ *testing.T, cfg *managerFileConfig) { cfg.ChatGPTPlanEnabled = false },
		"disabled with first team": func(_ *testing.T, cfg *managerFileConfig) {
			cfg.ChatGPTPlanEnabled = false
			cfg.LocalWorkspace = ""
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			d := planManagerDeps(t, true)
			cfg := validPlanManagerConfig(t)
			home := d.Home()
			switch name {
			case "workspace is home":
				cfg.LocalWorkspace = home
			default:
				mutate(t, &cfg)
			}
			server, store, err := buildManager(cfg, d)
			if err == nil {
				server.Close()
				store.Close()
				t.Fatalf("invalid live plan config %q accepted: %+v", name, cfg)
			}
		})
	}
	t.Run("workspace is home", func(t *testing.T) {
		d := planManagerDeps(t, true)
		cfg := validPlanManagerConfig(t)
		cfg.LocalWorkspace = d.Home()
		if server, store, err := buildManager(cfg, d); err == nil {
			server.Close()
			store.Close()
			t.Fatal("home directory as local_workspace accepted")
		}
	})
	t.Run("workspace inside smidja config dir", func(t *testing.T) {
		d := planManagerDeps(t, true)
		cfg := validPlanManagerConfig(t)
		cfg.LocalWorkspace = filepath.Join(d.Home(), ".smidja", "plan-account")
		if err := os.MkdirAll(cfg.LocalWorkspace, 0o700); err != nil {
			t.Fatal(err)
		}
		if server, store, err := buildManager(cfg, d); err == nil {
			server.Close()
			store.Close()
			t.Fatal("credential directory as local_workspace accepted")
		}
	})
	t.Run("symlinked workspace", func(t *testing.T) {
		d := planManagerDeps(t, true)
		cfg := validPlanManagerConfig(t)
		link := filepath.Join(t.TempDir(), "workspace-link")
		if err := os.Symlink(cfg.LocalWorkspace, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		cfg.LocalWorkspace = link
		if server, store, err := buildManager(cfg, d); err == nil {
			server.Close()
			store.Close()
			t.Fatal("symlinked local_workspace accepted")
		}
	})
}

func TestManagerChatGPTPlanPrivateFirstTeam(t *testing.T) {
	d := planManagerDeps(t, true)
	cfg := validPlanManagerConfig(t)
	cfg.LocalFirstTeam = "private:plan-team"
	cfg.ManagedTeams = nil
	privateStore, err := privateconfig.Open(filepath.Join(cfg.StateDir, "private"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(privateconfig.Team{Name: "Plan", Agents: []privateconfig.Agent{{Name: "manager", Instructions: "Coordinate", Model: "gpt-5", ModelSource: "chatgpt_plan"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := privateStore.ApplyOwner(privateconfig.Change{Action: "create", ID: "private:plan-team", Kind: "team", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := privateStore.Close(); err != nil {
		t.Fatal(err)
	}
	server, store, err := buildManager(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	store.Close()
}

func TestManagerChatGPTPlanFileConfigSurface(t *testing.T) {
	d := serviceDeps()
	cfg := validPlanManagerConfig(t)
	path := configPath(t, cfg)
	var loaded managerFileConfig
	if err := readServiceConfig([]string{"--config", path}, "manager", d, &loaded); err != nil {
		t.Fatal(err)
	}
	if !loaded.ChatGPTPlanEnabled || loaded.LocalWorkspace != cfg.LocalWorkspace || loaded.LocalFirstTeam != "plan-team" {
		t.Fatalf("loaded live plan config = %+v", loaded)
	}
	data, err := json.Marshal(managerFileConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["chatgpt_plan_enabled"] != false {
		t.Fatalf("chatgpt_plan_enabled default must marshal as false: %s", data)
	}
	if _, ok := raw["local_workspace"]; ok {
		t.Fatalf("empty local_workspace must be omitted: %s", data)
	}
	for _, legacy := range []string{
		`{"chatgpt_plan_enabled":true,"chatgpt_plan_token":"legacy-secret-value"}`,
		`{"chatgpt_plan_enabled":true,"plan_access_token_env":"TOKEN"}`,
		`{"chatgpt_plan_enabled":true,"live_plan_url":"https://example.invalid"}`,
	} {
		bad := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(bad, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}
		var rejected managerFileConfig
		err := readServiceConfig([]string{"--config", bad}, "manager", d, &rejected)
		if err == nil {
			t.Fatalf("legacy override config accepted: %s", legacy)
		}
		if strings.Contains(err.Error(), "legacy-secret-value") {
			t.Fatalf("config error leaked legacy secret value: %v", err)
		}
	}
}

func TestManagerOrdinaryConfigUnchangedWithoutLivePlan(t *testing.T) {
	d := serviceDeps()
	server, store, err := buildManager(validManagerConfig(t), d)
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	store.Close()
	cfg := validManagerConfig(t)
	cfg.ChatGPTPlanSimulation = true
	cfg.SimulatorDeviceTokenEnv = "SIMULATOR"
	server, store, err = buildManager(cfg, serviceDeps())
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	store.Close()
}

func TestPlanAccountDirNilHomeUsesUserHome(t *testing.T) {
	t.Setenv("HOME", authHome(t))
	dir, err := planAccountDir(&Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(dir) != "plan-account" {
		t.Fatalf("plan account dir = %q", dir)
	}
}

func TestWorkspaceOwnedByCurrentUserBranches(t *testing.T) {
	if workspaceOwnedByCurrentUser(nil) {
		t.Fatal("nil file info reported as owned")
	}
	info, err := os.Stat(planWorkspaceDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if !workspaceOwnedByCurrentUser(info) {
		t.Fatal("operator-owned temp workspace reported as unowned")
	}
}

func TestAuthStatusChatGPTPlanLoadErrorIsSafe(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	var opened []string
	deps, stdout, stderr := planDeps(home, nil, &opened)
	deps.NewPlanAccount = func(string) (planAccount, error) {
		return nil, errors.New("synthetic load failure")
	}
	if err := run([]string{"auth", "status"}, deps); err != nil {
		t.Fatalf("auth status with broken plan account: %v", err)
	}
	if !strings.Contains(stdout.String(), "chatgpt-plan") || !strings.Contains(stdout.String(), "unavailable") {
		t.Fatalf("status table = %q, want unavailable plan row", stdout.String())
	}
	if err := run([]string{"auth", "status", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("focused plan status accepted a broken plan account")
	}
	if strings.Contains(stdout.String()+stderr.String(), "synthetic load failure") && strings.Contains(stdout.String(), "synthetic") {
		t.Fatal("status table leaked load error detail")
	}
}

func TestAuthLoginChatGPTPlanFailureDoesNotLeak(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{loginErr: planaccount.ErrBrowserOpenFailed}
	var opened []string
	deps, stdout, stderr := planDeps(home, account, &opened)
	if err := run([]string{"auth", "login", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("failed plan login reported success")
	}
	if strings.Contains(stdout.String()+stderr.String(), "state-secret-value") {
		t.Fatal("failed plan login leaked authorization URL material")
	}
	if len(opened) != 0 {
		t.Fatalf("browser opened despite account failure before opener: %v", opened)
	}
}

func TestAuthLoginChatGPTPlanDeclinedConfirmationFails(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{}
	var opened []string
	deps, stdout, _ := planDeps(home, account, &opened)
	deps.Stdin = strings.NewReader("no\n")
	err := run([]string{"auth", "login", "chatgpt-plan"}, deps)
	if err == nil {
		t.Fatal("declined first sign-in confirmation reported success")
	}
	if account.SignedIn() {
		t.Fatal("declined confirmation still signed in")
	}
	if !strings.Contains(stdout.String(), "user@example.com") {
		t.Fatalf("stdout missing confirmation identity prompt: %q", stdout.String())
	}
	if strings.Contains(err.Error(), "state-secret-value") {
		t.Fatalf("error leaked authorization URL material: %v", err)
	}
}

type planFailingWriter struct{}

func (planFailingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestPlanLoginConfirmerBranches(t *testing.T) {
	confirmation := planaccount.LoginConfirmation{Subject: "user-1", Email: "user@example.com"}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	deps := &Deps{Stdin: strings.NewReader("yes\n"), Stdout: &bytes.Buffer{}}
	if ok, err := planLoginConfirmer(deps)(cancelled, confirmation); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled confirmer ok=%v err=%v", ok, err)
	}
	failing := &Deps{Stdin: strings.NewReader("yes\n"), Stdout: planFailingWriter{}}
	if ok, err := planLoginConfirmer(failing)(context.Background(), confirmation); ok || err == nil {
		t.Fatalf("failing stdout confirmer ok=%v err=%v", ok, err)
	}
	eofDeps := &Deps{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}}
	if ok, err := planLoginConfirmer(eofDeps)(context.Background(), confirmation); ok || err == nil {
		t.Fatalf("eof confirmer ok=%v err=%v", ok, err)
	}
	var stdout bytes.Buffer
	subjectDeps := &Deps{Stdin: strings.NewReader("YES\n"), Stdout: &stdout}
	if ok, err := planLoginConfirmer(subjectDeps)(context.Background(), planaccount.LoginConfirmation{Subject: "user-1"}); !ok || err != nil {
		t.Fatalf("subject confirmer ok=%v err=%v", ok, err)
	}
	if !strings.Contains(stdout.String(), "user-1") {
		t.Fatalf("subject confirmer stdout=%q", stdout.String())
	}
	if planStreamsInteractive(nil) || planStreamsInteractive(&Deps{}) {
		t.Fatal("nil streams reported interactive")
	}
}

func TestPlanLoginConfirmerSanitizesTerminalControls(t *testing.T) {
	cases := []struct {
		name         string
		confirmation planaccount.LoginConfirmation
		wantInOut    string
		notInOut     string
		wantErr      bool
	}{
		{name: "ansi email", confirmation: planaccount.LoginConfirmation{Subject: "user-1", Email: "\x1b[31muser@example.com\x1b[0m"}, wantInOut: "user@example.com"},
		{name: "newline injection email", confirmation: planaccount.LoginConfirmation{Subject: "user-1", Email: "user@example.com\nsmidja: signed in to evil\r\x1b[2J"}, wantInOut: "user-1", notInOut: "evil"},
		{name: "osc subject", confirmation: planaccount.LoginConfirmation{Subject: "\x1b]8;;https://evil.example\x07user-1\x1b]8;;\x07"}, wantInOut: "user-1"},
		{name: "escape sequence subject", confirmation: planaccount.LoginConfirmation{Subject: "\x1bcuser-1"}, wantInOut: "user-1"},
		{name: "osc st terminated subject", confirmation: planaccount.LoginConfirmation{Subject: "\x1b]8;;https://evil.example\x1b\\user-1"}, wantInOut: "user-1"},
		{name: "trailing escape subject", confirmation: planaccount.LoginConfirmation{Subject: "user-1\x1b"}, wantInOut: "user-1"},
		{name: "controls only email falls back to subject", confirmation: planaccount.LoginConfirmation{Subject: "user-1", Email: "\x1b[31m\x07"}, wantInOut: "user-1"},
		{name: "unterminated csi email", confirmation: planaccount.LoginConfirmation{Subject: "user-1", Email: "user@example.com\x1b[31"}, wantInOut: "user@example.com"},
		{name: "non email falls back to subject", confirmation: planaccount.LoginConfirmation{Subject: "user-1", Email: "not-an-email"}, wantInOut: "user-1"},
		{name: "unusable identity", confirmation: planaccount.LoginConfirmation{Subject: "\x1b\x07\n\r", Email: "\x07"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			deps := &Deps{Stdin: strings.NewReader("yes\n"), Stdout: &stdout}
			ok, err := planLoginConfirmer(deps)(context.Background(), tc.confirmation)
			out := stdout.String()
			if strings.ContainsAny(out, "\x1b\r\x07") {
				t.Fatalf("prompt leaked terminal controls: %q", out)
			}
			if tc.wantErr {
				if ok || err == nil {
					t.Fatalf("unusable identity ok=%v err=%v", ok, err)
				}
				if out != "" {
					t.Fatalf("unusable identity prompted %q", out)
				}
				return
			}
			if !ok || err != nil {
				t.Fatalf("confirmer ok=%v err=%v stdout=%q", ok, err, out)
			}
			if tc.notInOut != "" && strings.Contains(out, tc.notInOut) {
				t.Fatalf("prompt leaked %q: %q", tc.notInOut, out)
			}
			if !strings.Contains(out, tc.wantInOut) {
				t.Fatalf("prompt missing %q: %q", tc.wantInOut, out)
			}
			if strings.Count(out, "\n") != 1 {
				t.Fatalf("prompt newline count=%d stdout=%q", strings.Count(out, "\n"), out)
			}
		})
	}
}

func TestAuthLoginChatGPTPlanNoninteractiveStdinFailsClosed(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{}
	var opened []string
	deps, stdout, _ := planDeps(home, account, &opened)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := writer.WriteString("yes\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	deps.Stdin = reader
	err = run([]string{"auth", "login", "chatgpt-plan"}, deps)
	if err == nil {
		t.Fatal("piped confirmation input accepted for first sign-in")
	}
	if !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("error = %v, want interactive terminal refusal", err)
	}
	if account.SignedIn() {
		t.Fatal("noninteractive confirmation still signed in")
	}
	if strings.Contains(stdout.String(), "user@example.com") {
		t.Fatalf("identity displayed without interactive terminal: %q", stdout.String())
	}
}
