package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/buildinfo"
	"github.com/digitalygo/smidja/internal/config"
	"github.com/digitalygo/smidja/internal/extensions"
	"github.com/digitalygo/smidja/internal/models"
	"github.com/digitalygo/smidja/internal/packages"
	"github.com/digitalygo/smidja/internal/providers/oauth"
	"github.com/digitalygo/smidja/internal/session"
	"github.com/digitalygo/smidja/internal/ui"
	"github.com/digitalygo/smidja/internal/update"
	"github.com/digitalygo/smidja/sdk"
)

var Version = "dev"

type Deps struct {
	Context context.Context

	Env    func(string) string
	Getwd  func() (string, error)
	Home   func() string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	FetchModels func(ctx context.Context) ([]models.ModelInfo, error)

	ModelsCatalog *models.CatalogSource

	NewUpdateClient func() *update.Client

	HTTPClient *http.Client

	AuthOptions func(provider string) oauth.Options

	NewPlanAccount func(dir string) (planAccount, error)

	NewPlanCatalog func(accessToken func(context.Context) (string, error)) (planCatalogClient, error)

	OpenBrowser func(string) error

	Bundle sdk.Bundle

	BuildInfo sdk.BuildInfo

	Config *config.Config

	Client agent.Client

	Tools []agent.Tool

	Store *session.Store

	ModelRegistry *models.Registry

	ExtensionRuntime *extensions.Runtime

	FetchArchive packages.FetchArchive

	FetchLatestVersion func(owner, repo string) (string, error)
}

func Run(args []string) error {
	return RunWithDeps(args, &Deps{
		FetchModels:   fetchOpenRouterModels,
		ModelsCatalog: &models.CatalogSource{},
	})
}

func fetchOpenRouterModels(ctx context.Context) ([]models.ModelInfo, error) {
	return models.FetchOpenRouterModels(ctx, nil)
}

func RunWithDeps(args []string, deps *Deps) error {
	d := &Deps{}
	if deps != nil {
		*d = *deps
	}
	if d.Context == nil {
		d.Context = context.Background()
	}
	if d.Env == nil {
		d.Env = os.Getenv
	}
	if d.Getwd == nil {
		d.Getwd = os.Getwd
	}
	if d.Home == nil {
		d.Home = func() string {
			h, err := os.UserHomeDir()
			if err != nil {
				return ""
			}
			return h
		}
	}
	if d.Stdin == nil {
		d.Stdin = os.Stdin
	}
	if d.Stdout == nil {
		d.Stdout = os.Stdout
	}
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	return run(args, d)
}

func run(args []string, d *Deps) error {
	if len(args) > 0 && isSubcommand(args[0]) {
		return runSubcommand(args[0], args[1:], d)
	}

	bootstrap, err := bootstrapExtensions(d)
	if err != nil {
		return fail(d, err)
	}
	defer bootstrap.close()

	var opts rootOptions
	fs := newRootFlagSet(&opts)
	bootstrap.flags.Apply(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(d.Stderr)
			return nil
		}
		fmt.Fprintf(d.Stderr, "smidja: %v\n", err)
		printUsage(d.Stderr)
		return err
	}
	bootstrap.flags.Capture(fs)
	if opts.version {
		fmt.Fprintf(d.Stdout, "smidja %s\n", versionFor(d))
		return nil
	}
	if err := validateTUIModeFlag(opts.tuiModeFlag, d); err != nil {
		return err
	}
	if err := validateThemeFlag(opts.useThemeFlag, d); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		err := fmt.Errorf("unexpected argument %q", fs.Arg(0))
		fmt.Fprintf(d.Stderr, "smidja: %v\n", err)
		printUsage(d.Stderr)
		return err
	}
	defaultProviderModel(&opts, d)
	return runChat(d, opts.prompt, opts.model, opts.system, opts.provider, opts.allowWorkspaceMCP, opts.continuePath, opts.tuiModeFlag, opts.useThemeFlag, bootstrap)
}

func validateTUIModeFlag(value string, d *Deps) error {
	if _, err := ui.ParseTUIMode(value); err != nil {
		fmt.Fprintf(d.Stderr, "smidja: %v\n", err)
		printUsage(d.Stderr)
		return err
	}
	return nil
}

func validateThemeFlag(value string, d *Deps) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	if _, err := config.ParseThemeSetting(value); err != nil {
		wrapped := fmt.Errorf("smidja: --use-theme: %w", err)
		fmt.Fprintf(d.Stderr, "%v\n", wrapped)
		printUsage(d.Stderr)
		return wrapped
	}
	return nil
}

func versionFor(d *Deps) string {
	if d != nil && d.BuildInfo.Version != "" {
		return d.BuildInfo.Version
	}
	if Version != "" {
		return Version
	}
	return buildinfo.Current().Version
}

func buildIdentity(d *Deps) buildinfo.Info {
	if d != nil && d.BuildInfo.Version != "" {
		return buildinfo.Info{
			Origin:  d.BuildInfo.Origin,
			Version: d.BuildInfo.Version,
			Commit:  d.BuildInfo.Commit,
		}
	}
	return buildinfo.Current()
}

var subcommands = map[string]bool{
	"plan-models":   true,
	"manager-setup": true,
	"manager":       true,
	"client":        true,
	"run":           true,
	"auth":          true,
	"import":        true,
	"update":        true,
	"version":       true,
	"pkg":           true,
	"gateway":       true,
}

func isSubcommand(name string) bool {
	return subcommands[name]
}

func runSubcommand(name string, args []string, d *Deps) error {
	switch name {
	case "manager-setup":
		return runManagerSetup(args, d)
	case "manager":
		return runManager(args, d)
	case "client":
		return runMachineClient(args, d)
	case "version":
		return runVersion(args, d)
	case "auth":
		return runAuth(args, d)
	case "plan-models":
		return runPlanModels(args, d)
	case "import":
		return runImport(args, d)
	case "update":
		return runUpdate(args, d)
	case "pkg":
		return runPkg(args, d)
	case "gateway":
		return runGateway(args, d)
	case "run":
		return runRun(args, d)
	default:
		return fail(d, fmt.Errorf("unknown subcommand %q", name))
	}
}

func fail(d *Deps, err error) error {
	fmt.Fprintf(d.Stderr, "smidja: %v\n", err)
	return err
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `usage: smidja [flags] [-p prompt] [subcommand]

Smidja is an agentic coding harness. With no arguments it starts an
interactive session that reads prompts from stdin and streams responses
to stdout. With -p it runs a single turn and exits.

flags:
  -p prompt       run one turn with the given prompt and exit
  -continue path  resume the session at the given path or id instead of
                  creating a new one (keeps the transcript and runtime
                  profile continuity of -p single turns)
  -model string   override the configured model (default: SMIDJA_MODEL)
  -provider id    select the provider driver (default: openrouter)
  -system string  override the default system prompt
  -tui-mode mode  select the interactive renderer (regular|fullscreen)
                  (default: regular or the configured tuiMode; used only
                  when stdin and stdout are terminals, otherwise the line
                  interface is used)
  -use-theme name[/name]
                  set the interactive theme for this run: a single theme
                  name, or lightTheme/darkTheme to follow the terminal
                  background (used only when stdin and stdout are
                  terminals)
  -version        print "smidja <version>" and exit
  -allow-workspace-mcp
                  spawn MCP servers defined in .smidja/mcp.json
                  (default: only ~/.smidja/mcp.json servers run)

subcommands:
  manager  run the Web UI manager using --config path.json
  manager-setup  explicitly register the remote Smidr and namespaced tools (add local_first_lid for local-first)
  client   expose local tools to a manager using --config path.json
  auth     manage provider credentials
  plan-models  list model slugs available to the signed-in ChatGPT plan
           account (alias for auth models chatgpt-plan)
  gateway  run the headless gateway (Telegram + local web server)
  import   import Pi sessions into the session store
  pkg      manage optional packages (install, list, inspect, activate,
           deactivate, update, verify, uninstall)
  run      run one turn with a prompt and exit; the prompt is either the
           positional argument or -p prompt
  update   update the harness binary from GitHub releases
  version  print the version; use --json for the full build identity
`)
}
