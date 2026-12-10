package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/digitalygo/smidja/internal/planinference"
)

type planCatalogClient interface {
	Catalog(ctx context.Context) ([]planinference.CatalogEntry, error)
}

func newPlanCatalogClient(d *Deps, account planAccount) (planCatalogClient, error) {
	var tokenFunc func(context.Context) (string, error)
	if account != nil {
		tokenFunc = account.AccessToken
	}
	if d != nil && d.NewPlanCatalog != nil {
		client, err := d.NewPlanCatalog(tokenFunc)
		if err != nil {
			return nil, err
		}
		if client == nil {
			return nil, errors.New("plan catalog: catalog client is unavailable")
		}
		return client, nil
	}
	if tokenFunc == nil {
		return nil, errors.New("plan catalog: signed-in plan account is required")
	}
	return planinference.NewLiveClient(tokenFunc), nil
}

func runAuthModels(args []string, d *Deps) error {
	fs := flag.NewFlagSet("auth models", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	flags, positionals, err := splitSubcommandArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printAuthUsage(d.Stderr)
			return nil
		}
		return fail(d, err)
	}
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printAuthUsage(d.Stderr)
			return nil
		}
		return fail(d, err)
	}
	if len(positionals) != 1 {
		return fail(d, errors.New("auth models: exactly one provider argument is required"))
	}
	if !isPlanProvider(positionals[0]) {
		return fail(d, fmt.Errorf("auth models: unsupported provider %q", positionals[0]))
	}
	return runAuthModelsChatGPTPlan(d)
}

func runPlanModels(args []string, d *Deps) error {
	fs := flag.NewFlagSet("plan-models", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	flags, positionals, err := splitSubcommandArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printPlanModelsUsage(d.Stderr)
			return nil
		}
		return fail(d, err)
	}
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printPlanModelsUsage(d.Stderr)
			return nil
		}
		return fail(d, err)
	}
	if len(positionals) > 1 {
		return fail(d, errors.New("plan-models: unexpected arguments"))
	}
	if len(positionals) == 1 && !isPlanProvider(positionals[0]) {
		return fail(d, fmt.Errorf("plan-models: unsupported provider %q", positionals[0]))
	}
	return runAuthModelsChatGPTPlan(d)
}

func runAuthModelsChatGPTPlan(d *Deps) error {
	dir, err := planAccountDir(d)
	if err != nil {
		return fail(d, fmt.Errorf("auth models %s: %w", planProviderName, err))
	}
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fail(d, fmt.Errorf("auth models %s: not signed in; run smidja auth login %s", planProviderName, planProviderName))
		}
		return fail(d, fmt.Errorf("auth models %s: %w", planProviderName, err))
	}
	account, err := newPlanAccountAt(d, dir)
	if err != nil {
		return fail(d, fmt.Errorf("auth models %s: %w", planProviderName, err))
	}
	if account == nil || !account.SignedIn() {
		return fail(d, fmt.Errorf("auth models %s: not signed in; run smidja auth login %s", planProviderName, planProviderName))
	}
	client, err := newPlanCatalogClient(d, account)
	if err != nil {
		return fail(d, errors.New("auth models "+planProviderName+": model catalog unavailable"))
	}
	ctx := d.Context
	if ctx == nil {
		ctx = context.Background()
	}
	entries, err := client.Catalog(ctx)
	if err != nil {
		return fail(d, fmt.Errorf("auth models %s: %s", planProviderName, planCatalogErrorMessage(err)))
	}
	cleaned := cleanPlanModelEntries(entries)
	if len(cleaned) == 0 {
		return fail(d, fmt.Errorf("auth models %s: no models available for this account", planProviderName))
	}
	for _, entry := range cleaned {
		if entry.DisplayName != "" {
			fmt.Fprintf(d.Stdout, "%s\t%s\n", entry.Model, entry.DisplayName)
		} else {
			fmt.Fprintf(d.Stdout, "%s\n", entry.Model)
		}
	}
	return nil
}

func planCatalogErrorMessage(err error) string {
	if err == nil {
		return "failed to list models"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "cancelled"
	}
	var planErr *planinference.Error
	if errors.As(err, &planErr) {
		switch planErr.Kind() {
		case planinference.KindSessionUnavailable:
			return "session unavailable; run smidja auth login " + planProviderName
		case planinference.KindModelUnavailable:
			return "no models available for this account"
		case planinference.KindPlanExhausted:
			return "ChatGPT plan usage limit reached"
		case planinference.KindCancelled:
			return "cancelled"
		case planinference.KindMalformedResponse:
			return "model catalog response was malformed"
		case planinference.KindInvalidRequest:
			return "model catalog request was invalid"
		case planinference.KindIncompleteResponse:
			return "model catalog request was incomplete"
		case planinference.KindClientUnavailable:
			return "model catalog request failed"
		}
	}
	return "failed to list models"
}

func cleanPlanModelEntries(entries []planinference.CatalogEntry) []planinference.CatalogEntry {
	cleaned := []planinference.CatalogEntry{}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !validPlanModelSlug(entry.Model) {
			continue
		}
		if _, exists := seen[entry.Model]; exists {
			continue
		}
		seen[entry.Model] = struct{}{}
		display := sanitizePlanTerminalText(entry.DisplayName)
		if display == entry.Model {
			display = ""
		}
		cleaned = append(cleaned, planinference.CatalogEntry{Model: entry.Model, DisplayName: display})
	}
	return cleaned
}

func validPlanModelSlug(model string) bool {
	if model == "" || len(model) > 512 || model != strings.TrimSpace(model) {
		return false
	}
	for _, r := range model {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func printPlanModelsUsage(w io.Writer) {
	fmt.Fprintf(w, `usage: smidja plan-models [chatgpt-plan]

List the model slugs available to the signed-in ChatGPT plan account,
one per line, with the display name when the catalog provides one.
Copy the slug into the model field of a manager or manager-setup
configuration. This command is read-only: it signs nothing in or out
and runs no inference. Run smidja auth login chatgpt-plan first if
you are not signed in. Alias: smidja auth models chatgpt-plan.
`)
}
