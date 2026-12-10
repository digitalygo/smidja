package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/planinference"
)

type fakePlanCatalog struct {
	entries []planinference.CatalogEntry
	err     error
	calls   int
}

func (f *fakePlanCatalog) Catalog(context.Context) ([]planinference.CatalogEntry, error) {
	f.calls++
	return f.entries, f.err
}

func planModelsDeps(t *testing.T, home string, account *fakePlanAccount, catalog *fakePlanCatalog, capturedDir *string) (*Deps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var opened []string
	deps, stdout, stderr := planDeps(home, account, &opened)
	deps.NewPlanAccount = func(dir string) (planAccount, error) {
		*capturedDir = dir
		return account, nil
	}
	deps.NewPlanCatalog = func(accessToken func(context.Context) (string, error)) (planCatalogClient, error) {
		if accessToken == nil {
			t.Error("catalog seam received a nil access token func")
		} else if token, err := accessToken(context.Background()); err != nil || token != "plan-access-token-for-test" {
			t.Errorf("catalog seam token = %q err = %v, want the plan account token func", token, err)
		}
		return catalog, nil
	}
	return deps, stdout, stderr
}

func TestAuthModelsChatGPTPlanPrintsAvailableSlugsOnly(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	catalog := &fakePlanCatalog{entries: []planinference.CatalogEntry{
		{Model: "gpt-6.1-sol", DisplayName: "GPT 6.1 Sol"},
		{Model: "gpt-5"},
		{Model: "gpt-5", DisplayName: "Duplicate Five"},
		{Model: "bad slug", DisplayName: "Bad"},
		{Model: "", DisplayName: "Empty"},
		{Model: "gpt-tab\tname"},
		{Model: "gpt-evil", DisplayName: "\x1b[31mEvil\x1b[0m Name\ninjected"},
		{Model: "gpt-same", DisplayName: "gpt-same"},
	}}
	var dir string
	deps, stdout, stderr := planModelsDeps(t, home, account, catalog, &dir)
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("auth models chatgpt-plan: %v", err)
	}
	want := "gpt-6.1-sol\tGPT 6.1 Sol\ngpt-5\ngpt-evil\tEvil Nameinjected\ngpt-same\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
	if dir != filepath.Join(home, ".smidja", "plan-account") {
		t.Fatalf("plan account dir = %q", dir)
	}
	if catalog.calls != 1 {
		t.Fatalf("catalog calls = %d, want 1", catalog.calls)
	}
	if account.loginCalls != 0 || !account.SignedIn() {
		t.Fatalf("models run changed sign-in state: loginCalls=%d signedIn=%v", account.loginCalls, account.SignedIn())
	}
	for _, leaked := range []string{"plan-access-token-for-test", "env-token-must-be-ignored", "Duplicate Five", "Bad"} {
		if strings.Contains(stdout.String()+stderr.String(), leaked) {
			t.Fatalf("output leaked %q: stdout=%q stderr=%q", leaked, stdout.String(), stderr.String())
		}
	}
	if strings.ContainsAny(stdout.String(), "\x1b\r") {
		t.Fatalf("stdout leaked terminal controls: %q", stdout.String())
	}
	if _, err := os.Lstat(filepath.Join(home, ".smidja", "auth.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("models run touched provider auth store: %v", err)
	}
}

func TestPlanModelsAliasPrintsAvailableSlugs(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	catalog := &fakePlanCatalog{entries: []planinference.CatalogEntry{{Model: "gpt-alias", DisplayName: "GPT Alias"}}}
	var dir string
	deps, stdout, _ := planModelsDeps(t, home, account, catalog, &dir)
	if err := run([]string{"plan-models"}, deps); err != nil {
		t.Fatalf("plan-models: %v", err)
	}
	if stdout.String() != "gpt-alias\tGPT Alias\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	stdout.Reset()
	if err := run([]string{"plan-models", "chatgpt-plan"}, deps); err != nil {
		t.Fatalf("plan-models chatgpt-plan: %v", err)
	}
	if stdout.String() != "gpt-alias\tGPT Alias\n" || catalog.calls != 2 {
		t.Fatalf("stdout = %q catalog calls = %d", stdout.String(), catalog.calls)
	}
}

func TestAuthModelsChatGPTPlanRequiresSignedIn(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: false}
	catalog := &fakePlanCatalog{entries: []planinference.CatalogEntry{{Model: "gpt-5"}}}
	var dir string
	deps, stdout, stderr := planModelsDeps(t, home, account, catalog, &dir)
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("auth models accepted a signed-out plan account")
	}
	if catalog.calls != 0 {
		t.Fatalf("catalog called while signed out: %d", catalog.calls)
	}
	if stdout.String() != "" {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	if !strings.Contains(stderr.String(), "not signed in") || !strings.Contains(stderr.String(), "auth login chatgpt-plan") {
		t.Fatalf("stderr = %q, want signed-in guidance", stderr.String())
	}
}

func TestAuthModelsChatGPTPlanWithoutAccountDirDoesNotCreateState(t *testing.T) {
	home := authHome(t)
	account := &fakePlanAccount{signedIn: true}
	catalog := &fakePlanCatalog{entries: []planinference.CatalogEntry{{Model: "gpt-5"}}}
	var dir string
	deps, _, _ := planModelsDeps(t, home, account, catalog, &dir)
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("auth models accepted a missing plan account")
	}
	if dir != "" || catalog.calls != 0 {
		t.Fatalf("missing account dir reached account/catalog: dir=%q calls=%d", dir, catalog.calls)
	}
	if _, err := os.Lstat(filepath.Join(home, ".smidja")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("models run created plan account state: %v", err)
	}
}

func TestAuthModelsArgumentErrorsDoNotFetch(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	catalog := &fakePlanCatalog{entries: []planinference.CatalogEntry{{Model: "gpt-5"}}}
	var dir string
	deps, stdout, _ := planModelsDeps(t, home, account, catalog, &dir)
	for _, args := range [][]string{
		{"auth", "models"},
		{"auth", "models", "bogus"},
		{"auth", "models", "chatgpt-plan", "extra"},
		{"auth", "models", "codex"},
		{"plan-models", "bogus"},
		{"plan-models", "chatgpt-plan", "extra"},
		{"auth", "models", "--bogus", "chatgpt-plan"},
		{"plan-models", "--bogus"},
	} {
		stdout.Reset()
		if err := run(args, deps); err == nil {
			t.Fatalf("%v accepted", args)
		}
		if stdout.String() != "" {
			t.Fatalf("%v wrote stdout %q", args, stdout.String())
		}
	}
	if catalog.calls != 0 {
		t.Fatalf("catalog called for invalid arguments: %d", catalog.calls)
	}
}

func TestAuthModelsCatalogErrorsAreSafe(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		want    string
		notWant string
	}{
		{name: "generic secret error", err: errors.New("boom plan-access-token-for-test acct-secret-1"), want: "failed to list models", notWant: "acct-secret-1"},
		{name: "session unavailable", err: planinference.ErrSessionUnavailable, want: "session unavailable", notWant: ""},
		{name: "plan exhausted", err: planinference.ErrPlanExhausted, want: "usage limit", notWant: ""},
		{name: "malformed", err: planinference.ErrMalformedResponse, want: "malformed", notWant: ""},
		{name: "cancelled", err: context.Canceled, want: "cancelled", notWant: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := authHome(t)
			mkdirPlanDir(t, home)
			account := &fakePlanAccount{signedIn: true}
			catalog := &fakePlanCatalog{err: tc.err}
			var dir string
			deps, stdout, stderr := planModelsDeps(t, home, account, catalog, &dir)
			if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
				t.Fatal("catalog error reported success")
			}
			out := stdout.String() + stderr.String()
			if stdout.String() != "" {
				t.Fatalf("stdout = %q, want empty on catalog error", stdout.String())
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("output = %q, want %q", out, tc.want)
			}
			for _, leaked := range []string{"plan-access-token-for-test", "boom"} {
				if strings.Contains(out, leaked) {
					t.Fatalf("output leaked %q: %q", leaked, out)
				}
			}
			if tc.notWant != "" && strings.Contains(out, tc.notWant) {
				t.Fatalf("output leaked %q: %q", tc.notWant, out)
			}
		})
	}
}

func TestAuthModelsEmptyCatalogFails(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	catalog := &fakePlanCatalog{entries: []planinference.CatalogEntry{{Model: " bad"}, {Model: ""}}}
	var dir string
	deps, stdout, _ := planModelsDeps(t, home, account, catalog, &dir)
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("empty catalog reported success")
	}
	if stdout.String() != "" {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
}

func TestAuthModelsSeamFailuresAreSafe(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	var opened []string
	deps, stdout, stderr := planDeps(home, account, &opened)
	deps.NewPlanCatalog = func(func(context.Context) (string, error)) (planCatalogClient, error) {
		return nil, errors.New("seam plan-access-token-for-test failure")
	}
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("seam failure reported success")
	}
	if strings.Contains(stdout.String()+stderr.String(), "plan-access-token-for-test") || strings.Contains(stdout.String()+stderr.String(), "seam") {
		t.Fatalf("seam error leaked into output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	deps.NewPlanCatalog = func(func(context.Context) (string, error)) (planCatalogClient, error) {
		return nil, nil
	}
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("nil catalog client reported success")
	}
}

func TestNewPlanCatalogClientDefaultsWithoutNetwork(t *testing.T) {
	account := &fakePlanAccount{signedIn: true}
	client, err := newPlanCatalogClient(&Deps{}, account)
	if err != nil || client == nil {
		t.Fatalf("default catalog client = %v err = %v", client, err)
	}
	if _, ok := client.(*planinference.LiveClient); !ok {
		t.Fatalf("default catalog client type = %T, want *planinference.LiveClient", client)
	}
	if _, err := newPlanCatalogClient(&Deps{}, nil); err == nil {
		t.Fatal("default catalog client accepted a nil account")
	}
	if _, err := newPlanCatalogClient(nil, nil); err == nil {
		t.Fatal("catalog client accepted nil deps and account")
	}
	mock := &fakePlanCatalog{}
	seamed := &Deps{NewPlanCatalog: func(func(context.Context) (string, error)) (planCatalogClient, error) { return mock, nil }}
	client, err = newPlanCatalogClient(seamed, nil)
	if err != nil || client != planCatalogClient(mock) {
		t.Fatalf("seamed catalog client = %v err = %v", client, err)
	}
	failing := &Deps{NewPlanCatalog: func(func(context.Context) (string, error)) (planCatalogClient, error) {
		return nil, errors.New("seam unavailable")
	}}
	if _, err := newPlanCatalogClient(failing, account); err == nil {
		t.Fatal("seam error swallowed")
	}
}

func TestPlanCatalogErrorMessageKinds(t *testing.T) {
	cases := map[error]string{
		nil:                                 "failed to list models",
		planinference.ErrModelUnavailable:   "no models available",
		planinference.ErrClientUnavailable:  "model catalog request failed",
		planinference.ErrInvalidRequest:     "invalid",
		planinference.ErrIncompleteResponse: "incomplete",
		planinference.ErrCancelled:          "cancelled",
		context.DeadlineExceeded:            "cancelled",
		errors.New("other acct-secret-2"):   "failed to list models",
	}
	for err, want := range cases {
		if got := planCatalogErrorMessage(err); !strings.Contains(got, want) || strings.Contains(got, "acct-secret-2") {
			t.Errorf("planCatalogErrorMessage(%v) = %q, want containing %q without secrets", err, got, want)
		}
	}
}

func TestAuthModelsChatGPTPlanSetupFailures(t *testing.T) {
	home := authHome(t)
	mkdirPlanDir(t, home)
	account := &fakePlanAccount{signedIn: true}
	catalog := &fakePlanCatalog{entries: []planinference.CatalogEntry{{Model: "gpt-5"}}}
	var dir string
	deps, stdout, _ := planModelsDeps(t, home, account, catalog, &dir)
	deps.Home = func() string { return "" }
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("auth models accepted an empty home directory")
	}
	deps.Home = func() string { return home }
	deps.NewPlanAccount = func(string) (planAccount, error) { return nil, errors.New("synthetic account load failure") }
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps); err == nil {
		t.Fatal("auth models accepted an account load failure")
	}
	if catalog.calls != 0 {
		t.Fatalf("catalog called after setup failures: %d", catalog.calls)
	}
	deps2, stdout2, _ := planModelsDeps(t, home, account, catalog, &dir)
	deps2.Context = nil
	if err := run([]string{"auth", "models", "chatgpt-plan"}, deps2); err != nil {
		t.Fatalf("auth models with nil context: %v", err)
	}
	if stdout2.String() != "gpt-5\n" {
		t.Fatalf("stdout = %q", stdout2.String())
	}
	_ = stdout
}

func TestCleanPlanModelEntries(t *testing.T) {
	got := cleanPlanModelEntries([]planinference.CatalogEntry{
		{Model: "gpt-a", DisplayName: "  GPT A  "},
		{Model: "gpt-a"},
		{Model: "gpt b"},
		{Model: strings.Repeat("x", 513)},
		{Model: "gpt-b", DisplayName: "gpt-b"},
	})
	if len(got) != 2 || got[0].Model != "gpt-a" || got[0].DisplayName != "GPT A" || got[1].Model != "gpt-b" || got[1].DisplayName != "" {
		t.Fatalf("cleaned = %+v", got)
	}
}

func TestAuthModelsHelpDiscoverability(t *testing.T) {
	home := authHome(t)
	var opened []string
	deps, stdout, _ := planDeps(home, &fakePlanAccount{}, &opened)
	if err := run([]string{"auth", "help"}, deps); err != nil {
		t.Fatalf("auth help: %v", err)
	}
	for _, want := range []string{"models chatgpt-plan", "plan-models", "manager-setup"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("auth help missing %q:\n%s", want, stdout.String())
		}
	}
	var helpStdout, helpStderr bytes.Buffer
	helpDeps := &Deps{Env: envFrom(nil), Getwd: func() (string, error) { return home, nil }, Home: func() string { return home }, Stdin: strings.NewReader(""), Stdout: &helpStdout, Stderr: &helpStderr}
	if err := run([]string{"plan-models", "-h"}, helpDeps); err != nil {
		t.Fatalf("plan-models -h: %v", err)
	}
	if !strings.Contains(helpStderr.String(), "usage: smidja plan-models") {
		t.Fatalf("plan-models help = %q", helpStderr.String())
	}
	if err := run([]string{"auth", "models", "-h"}, helpDeps); err != nil {
		t.Fatalf("auth models -h: %v", err)
	}
	if !strings.Contains(helpStderr.String(), "models chatgpt-plan") {
		t.Fatalf("auth models help = %q", helpStderr.String())
	}
}
