# Smidja

Agentic coding harness written in Go, distributed as a single static binary with zero runtime dependencies. MIT licensed.

Smidja (Icelandic spelling: Smiðja) means "forge" in Old Norse. It is the forge for code and AI agents: one binary that carries your entire agentic workflow inside it.

## Why

Existing harnesses proved that a minimal core where everything is an extension works well. But they ship as TypeScript on Node.js: heavy runtime, fragile dependency trees, installs that require an ecosystem. Smidja keeps the minimal-core idea and compiles it down.

Two distribution shapes exist, and they are not interchangeable. A compiled bundle is a full build of the binary with skills, agents, prompts, and Go extensions baked in: installing someone's bundle means running their binary with their workflow already inside, and updating means updating the binary, never syncing scattered files. You create one from the public [smidja-bundle-template](https://github.com/digitalygo/smidja-bundle-template) and distribute it as release binaries. A content-only package is a versioned public GitHub repository of markdown content and config defaults with no code at all: `smidja pkg` installs it into an existing harness and it extends the workflow without touching the binary.

## Principles

- Single static binary, zero dependencies, install and done.
- Everything is an extension, compiled into the build.
- Binary-first distribution: a bundle carries its skills, agents, prompts, and extensions inside the binary, and optional packages extend the harness after install.
- Smart context management built in: tool pruning below thresholds, verbatim message selection instead of lossy summaries.
- Deterministic updates: every build knows its origin, rollback is reinstalling the previous version.
- Respect existing standards: reads `AGENTS.md`, keeps its own state in `~/.smidja/`.

Content precedence, highest first: bundle > trusted workspace > user content in `~/.smidja` > active packages > core defaults.

## Status

Fasi 0-4 are complete, and the Fase 5 technical creator tooling is now available: the creator guides for compiled bundles and content packages plus the public [smidja-bundle-template](https://github.com/digitalygo/smidja-bundle-template) are published, the public [smidja-packages](https://github.com/digitalygo/smidja-packages) package catalog is available for discovery, and real external clean-room creator validation is still pending.

The interactive TUI is a separate workstream on the `feat/tui` branch. Phases P0 to P7 and the runtime completion slices R1 to R5 are implemented there. P7 adds the extension-facing UI surface: custom components, message, entry, and Markdown renderers, a custom editor, autocomplete providers, terminal input hooks, footer and header hooks, editor text accessors, theme enumeration, and tools-expanded state. The runtime completion adds one-shot `smidja run` and prompt templates, the composed extension host contexts and delivery mailbox, the model, thinking, provider, flag, and event controls, isolated agent execution through `/agent` and the model-callable `subagent` tool, and the R5 agent availability label refresh. The local test binary is installed with this runtime and passed independent acceptance against local fixtures, with no live provider credentials and no reuse of Pi credentials. Final identity and readback live in the pull request, the operation record, and the living plans. The work is not merged into `alpha`: [pull request #1](https://github.com/digitalygo/smidja/pull/1) is open. `smidja update` replaces this local prerelease with the public release, so wait until user testing concludes before updating. Print mode and non-TTY sessions keep the legacy line interface. See the [SDK parity matrix](docs/sdk-parity-matrix.md) for what is runtime-backed and what stays deferred, and the [SDK runtime](docs/sdk-runtime.md) page for the composed host rules.

- Fase 0 (spike): a working Go harness on OpenRouter with streaming, tools, and Pi-aligned JSONL sessions, benchmarked against Pi (see `docs/benchmarks/phase-0.md`).
- Fase 1 (internal MVP): smart context management, extension hooks, `smidja import` for Pi sessions, and deterministic self-update.
- Fase 2 (distribution): extended providers through the API-key manifest and OAuth flows, the GitHub release pipeline, the brew formula, and `smidja pkg` installs from public repositories.
- Fase 3 (optional packages): skills, agents, prompts, and config defaults ship in opt-in packages activated with `smidja pkg`, keeping the base binary lean.
- Fase 4 (remote gateway): `smidja gateway` runs a Telegram bot and a local web server over the same session primitives as the CLI.

Final gate details and the phase-by-phase execution ledger live in the plan under [substrate/traces/plans](substrate/traces/plans/2026-08-24-smidja-harness-plan.md).

## Docs

- [Auth](docs/auth.md): how provider credentials work, `smidja auth` commands, where tokens live
- [Settings](docs/settings.md): the settings files, supported fields, and configuration precedence
- [Prompts](docs/prompts.md): prompt templates, invocation, argument expansion, and the expansion budget
- [Agents](docs/agents.md): agent definition files, the `/agent` command, the model-callable subagent tool, child session isolation, and bounded results
- [TUI](docs/tui.md): TTY selection, renderer modes, flags, sessions, search, images, trust, and sign-in
- [Extension UI SDK](docs/sdk-ui.md): the optional `ExtendedUI` and `UIRegistrationAPI` surfaces, component lifecycle, renderers, editor and terminal hooks
- [SDK runtime](docs/sdk-runtime.md): the composed extension host contexts, backed session, tool, model, thinking, provider, flag, and event actions, direct exec bounds, and lifecycle rules
- [Themes](docs/themes.md): theme files, required tokens, selection, and hot reload
- [Keybindings](docs/keybindings.md): action IDs, defaults, and user overrides
- [Transcript search](docs/transcript-search.md): search budgets and the wrap-boundary limitation
- [Brew tap](docs/brew.md): installing and upgrading through the public [digitalygo/homebrew-smidja](https://github.com/digitalygo/homebrew-smidja) tap
- [Providers manifest](docs/providers-manifest.md): the frozen API-key provider catalogue
- [Creating compiled bundles](docs/creating-bundles.md): the bundle template, the `sdk.Bundle` contract, build identity, and release assets
- [Creating content packages](docs/creating-content-packages.md): the package manifest, validation rules, and the `smidja pkg` lifecycle
- [Local-first ChatGPT plan guide](docs/revamp/local-first.md): production local-first setup with ChatGPT plan sign-in, manager configuration, and per-agent model routing
- [Public package catalog](https://github.com/digitalygo/smidja-packages): the publisher-maintained discovery index for content packages; listing is not endorsement and installation never depends on it

### Inferenza client con orchestrazione Envai Teams

Con `chatgpt_plan_enabled` attivo e l’account già collegato, imposta
`chatgpt_plan_relay: true` nella configurazione del manager e associa
`local_workspace` e `local_first_team` alla workspace e al roster approvati.
Serve un server Envai Teams che annunci la capability ATP v3
`client_inference_relay`. Nella chat Smidr scegli il modello del Piano
ChatGPT e spunta l’opzione per affidare a Envai Teams quel turno.

Nel relay la risposta del modello, il messaggio e i risultati degli strumenti
passano da Envai Teams. Le credenziali del modello restano sul client. Teams
orchestra il turno e decide quali strumenti chiamare; per gli strumenti client,
il manager accetta solo richieste firmate e legate al turno per binding locali
approvati nel roster. Il relay è in sola lettura a meno che si autorizzi
esplicitamente la modifica dei file per quel turno. Sono consentiti soltanto
i binding `write` e `edit` già presenti nel roster e confinati alla workspace;
la scrittura confinata è disponibile su Linux. Non è disponibile una shell. Senza la casella del relay, l’inferenza del Piano
ChatGPT rimane nel flusso locale esistente. Una richiesta relay non passa
automaticamente alla simulazione, alla modalità locale o al provider del
progetto.

## License

MIT. Every fork builds its own binaries; there is no central build authority.
