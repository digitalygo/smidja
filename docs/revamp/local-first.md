# Local-first ChatGPT plan guide

This guide explains how to run Smidja in production local-first mode with a signed-in ChatGPT plan account, an Envai Teams project reviewer, and a loopback-only manager.

Local-first mode runs `smidr` and `coder` locally against your ChatGPT plan account, delegates code review to a paid `project` `reviewer` on Envai Teams, keeps local transcripts and workspace files off Teams, and does not publish or duplicate stable releases.

## Prerequisites

- Go toolchain to build `./cmd/smidja` on Linux (`amd64` or `arm64`). Per `internal/localworkspace/PLATFORMS.md`, Linux is the supported platform for safe pinned file writes (`write`, `edit`) and git operations (`git_status`, `git_diff`), and is covered by package tests. On macOS and the other BSD and Solaris platforms with verified file identity and link counts, confined `read`, `list`, and `grep` remain available. On every other platform, identity and hard link detection cannot be verified, so regular file reads are refused and no file content is returned, while `list` remains available through portable metadata only. On all non-Linux platforms, file modification and git status/diff return an unsupported platform error because the required descriptor-based mechanisms are unavailable through the standard library on those platforms. macOS support for file modification and git operations is not claimed. Optional `local_tasks` sandboxing also requires Linux with rootless Podman, seccomp, and cgroup v2.
- An existing, operator-owned `local_workspace` directory (not a symlink, not `/`, not your home directory, and not overlapping `~/.smidja`, `~/.smidja/plan-account`, or `state_dir`). Keep the manager `--config` file itself outside `local_workspace`: startup resolves canonical paths and fails closed if the config file is inside the workspace tree, is a symbolic link, or cannot be verified.
- An Envai Teams instance advertising the `local_first_operations` capability. Mixed-source configurations, which include project root switching, also require `local_first_delegations` in both directions. Every `project` agent model must exist in the server model catalog.
- Environment variables holding non-literal secrets (names are configurable):
  - `ENVAI_API_KEY`: Envai API key for `manager-setup` and `manager`.
  - `SMIDJA_MANAGER_TOKEN`: unique manager web UI token (at least 24 characters).
  - `SMIDJA_LAPTOP_TOKEN`: optional client token if you also pair a machine client (must differ from `SMIDJA_MANAGER_TOKEN`).

Never put literal API keys, tokens, or pasted credential logs in JSON files, documentation, or shell history.

## Step 1: Sign in to the ChatGPT plan account

Live local-first mode requires an active ChatGPT plan sign-in managed by the CLI:

```bash
./smidja auth login chatgpt-plan
./smidja auth status chatgpt-plan
./smidja auth models chatgpt-plan
./smidja auth status
```

Key behavior and boundaries (see [local-account-cli.md](local-account-cli.md)):

- **System browser OAuth with first-time terminal confirmation**: `auth login chatgpt-plan` validates an HTTPS authorization URL on `auth.openai.com/api/accounts/authorize` and opens it with the OS launcher (`open`, `xdg-open`, or the Windows protocol handler) without a shell. The localhost OAuth callback stays inside the foreground CLI process. On the first sign-in (before a registration is bound), the CLI requires an interactive terminal, displays the verified email (or subject), and prompts the operator to type `yes` and press Enter before saving credentials. Non-interactive runs or any other response abort without saving tokens.
- **No `--api-key` or token env override**: `--api-key` is rejected for `chatgpt-plan`, and no environment variable or config field can substitute for a plan login.
- **Owner-only local state**: Credentials are stored under `~/.smidja/plan-account` with owner-only permissions. The CLI prints only sign-in state and never prints authorization URLs, codes, client IDs, or tokens.
- **Separate from `codex`**: Signing in or out of `chatgpt-plan` does not alter `~/.smidja/auth.json` or `smidja auth login codex`.
- **Sign-out and newest rotating revocation**: `./smidja auth logout chatgpt-plan` serializes under the account lock, revokes the newest rotated refresh token (including any pending rotated refresh token from an unverified refresh) with bounded retries, and clears local state. If revocation cannot be confirmed, it still signs out locally, warns, and exits with an error.

## Step 2: Run `manager-setup` for local-first

Copy [setup-local-first.example.json](setup-local-first.example.json) to a local file (for example `setup-local-first.json`) and replace placeholders with your Envai URL, namespace, and exact models:

```json
{
  "envai_url": "https://your-envai-instance.example",
  "envai_key_env": "ENVAI_API_KEY",
  "namespace": "my_manager",
  "local_first_lid": {
    "name": "Local-first CEO",
    "description": "Local-first Lid with plan root and coder and a paid reviewer",
    "agents": [
      {
        "name": "smidr",
        "instructions": "Coordinate local-first work, delegate coding to coder and review to reviewer, and use the supplied tools only when selected. You may write and edit files in the local workspace with the confined local tools.",
        "model": "gpt-5.5",
        "model_source": "chatgpt_plan",
        "native_tools": ["wiki_read", "wiki_ls", "exa_search", "calculator"],
        "tools": ["read", "git_status", "write", "edit"]
      },
      {
        "name": "coder",
        "instructions": "Work in the local workspace with the supplied confined tools, including write and edit, and report the change you made.",
        "model": "gpt-5.5",
        "model_source": "chatgpt_plan",
        "native_tools": ["calculator"],
        "tools": ["read", "list", "grep", "git_status", "git_diff", "write", "edit"]
      },
      {
        "name": "reviewer",
        "instructions": "Review the local change using only the supplied read and diff tools. You are read-only.",
        "model": "openai/gpt-6.1-terra",
        "model_source": "project",
        "native_tools": ["wiki_read", "wiki_ls", "exa_search", "calculator"],
        "tools": ["read", "git_diff"]
      }
    ]
  }
}
```

Run setup:

```bash
./smidja manager-setup --config setup-local-first.json
```

Before mutating anything on Envai Teams, `manager-setup` validates:

- `local_first_lid` has a name and at least one agent. The first agent is the primary and every later agent is a subagent. Agent names are role labels chosen by the operator: they must be unique and exact, but no specific names or agent count are required. The example uses `smidr`, `coder`, and `reviewer`. Simulation models are rejected, and `simulation_lid` is mutually exclusive with `local_first_lid`.
- Every agent pins `model_source` explicitly to `chatgpt_plan` or `project` with an exact model ID. The alias `client` is not accepted as a manifest source. At least one agent must use `chatgpt_plan`, and the same model ID must not be used with both sources.
- Every `project` agent model must exist in the Envai server catalog (`GET /api/v1/models`) before anything is registered. `chatgpt_plan` agents send no server model and are checked against the signed-in account's `https://api.openai.com/v1/models` catalog when they run (reading each listed entry's `slug`, or `id` when `slug` is empty, where `visibility == "list"`). Operators can list the account's available `chatgpt_plan` model slugs safely with `./smidja auth models chatgpt-plan` (or `./smidja plan-models`), or inspect both `plan_models` and `models` via the authenticated manager endpoint `GET /api/chat-models` without printing tokens.
- `write` and `edit` are allowed only for `chatgpt_plan` agents. `project` agents are read-only and may list only `read`, `list`, `grep`, `git_status`, and `git_diff`. Only `chatgpt_plan` agents may list `bash`, and only as a local named-task grant. Unknown tools are rejected.
- Envai advertises `local_first_operations`. Mixed-source configurations also require `local_first_delegations`, because a project root can delegate to a `chatgpt_plan` child and a `chatgpt_plan` root can switch a turn to the project source.

Setup then registers only the selected reader and diff client tools (`<namespace>_read`, `<namespace>_list`, `<namespace>_grep`, `<namespace>_git_status`, `<namespace>_git_diff`), creates the agents and the team, and prints `team_id`, `local_first_team_id`, `roster`, `tool_bindings`, and `manager_instructions`. `write`, `edit`, and the optional named-task `bash` grant stay local to `chatgpt_plan` agents and are not registered on Teams. If a partial failure occurs, `manager-setup` prints the already-created IDs and stops; inspect them before retrying to avoid duplicate remote resources.

### Subagent instructions and `config.smidja_plan_model`

When `manager-setup` materializes `local_first_lid` onto Envai Teams (Laravel agents):

- Each agent's `instructions` field is stored as `system_prompt` on the Envai agent definition. For the primary agent, Smidja appends routing metadata mapping each subagent role label to its exact generated `agent_name` for `delegate_task`.
- For `model_source: "chatgpt_plan"` agents, Smidja sends an empty `model` and configures `config.smidja_plan_model` to the agent's exact plan model ID (for example `{"smidja_plan_model": "gpt-5.5"}`).
- For `model_source: "project"` agents, Smidja sends the exact catalog `model` ID directly and does not set `config.smidja_plan_model`.

### Server roster resolution

At runtime, `localFirstRoster` resolves `local_workspace` and loads the team manifest from `managed_teams[local_first_team]` or an unarchived `private:` team in `privateconfig`. When `ceo_team_id` is configured, the manager fetches the persisted team and its agent definitions from Envai Teams (`GetTeam` and `GetAgent`), resolving each member's source and model from `config.source` and `config.smidja_plan_model` (or `model` for `project` agents). Declared `chatgpt_plan` members must match an exact Teams definition (failing closed on mismatch or missing definition), and tool grants are intersected with `model_source` so `write`, `edit`, and named-task `bash` are stripped for `project` agents.

### Server tool permissions

The Teams execution plane does not check native tool names for these server tools. It checks derived permissions, and a subagent receives only the intersection of the primary permissions and its own permissions. Setup therefore maps each native tool to its exact permission and sends no `tools_enabled` entry for it:

| Native tool | Teams permission |
| --- | --- |
| `wiki_read` | `read` |
| `wiki_ls` | `list` |
| `exa_search` | `websearch` |
| `calculator` | `calculator` |

This mapping matches the canonical server validator for local operations. Laravel agent validation accepts `tools_enabled` entries only by shape, and project tool registration rejects reserved native names, so server tools cannot be stored as client tools and `tools_enabled` must not be used to grant them. Setup verifies the echoed agent exactly: permissions must equal the derived set, `tools_enabled` must be empty, and external tools must equal the registered reader and diff tools. Any extra grant on echo fails setup.

## Step 3: Configure the manager

Start from [manager-local-first.example.json](manager-local-first.example.json) and copy the `team_id`, `tool_bindings`, and `managed_teams` block from `manager_instructions` into your `manager.json`:

- Set `chatgpt_plan_enabled` to `true` (mutually exclusive with `chatgpt_plan_simulation`).
- Keep `listen` on a loopback address (such as `127.0.0.1:8787` or `localhost`) and do not set `behind_tls_proxy: true`.
- Set `ceo_team_id` to the printed `team_id` and, when the primary agent uses `chatgpt_plan`, set `ceo_plan_model` to its exact plan model.
- Set `local_workspace` to your existing, operator-owned project directory, and keep this `manager.json` outside that directory.
- Choose either a **managed company Lid** or a **personal private Lid** for `local_first_team`:
  - **Managed company Lid**: copy `local_first_lid` into `managed_teams` under `managed_team_key` (for example `my_manager_local_first`) and set `"local_first_team": "my_manager_local_first"`.
  - **Personal private Lid**: create an unarchived owner private team in the private roster holding the same `local_first_lid` manifest (for example `private:my_manager_local_first`) and set `"local_first_team": "private:my_manager_local_first"`.

### Optional named tasks

Named tasks are off by default. To enable them, add `"bash"` to `tools` for each intended `chatgpt_plan` agent in `local_first_lid`. Setup retains this grant in the returned local roster without creating a Teams tool or external tool permission. Copy the roster into the manager configuration as above, then add a separate `local_tasks` block to `manager.json`:

```json
{
  "local_tasks": {
    "image": "sha256:<64 lowercase hex characters>",
    "commands": {
      "readme-preview": {
        "argv": ["/usr/bin/head", "-n", "3", "README.md"],
        "paths": ["README.md"],
        "timeout_seconds": 10
      }
    }
  }
}
```

- Use Linux with local, rootless Podman, seccomp, and cgroup v2 with CPU, memory, and PID controllers. Choose an image you trust, make it available in the local Podman image store beforehand, and replace the placeholder with its full local ID from `podman images --no-trunc`. Tags and registry references are not accepted. The manager never pulls an image or falls back to another runner.
- Define fixed `argv` or a fixed `script` read by `/bin/bash` inside the image. The model can request only an exact command name. It cannot provide shell text, arguments, working directories, environment, paths, or timeouts. Avoid interactive tasks and runtime dependency downloads.
- List exact relative regular UTF-8 source files in `paths`. Omit `paths` for an empty `/work`. Directories, symlinks, hard links, hidden paths, and known credential paths are refused. Do not select files containing secrets or embed secrets in commands or images. The manager does not scan file contents for credentials.
- Start the manager in your controlling terminal. For every request, verify the displayed command, image ID, workspace, and source files, then type the fresh approval code and press Enter. There is no browser, API, or Teams approval. A detached manager cannot approve tasks. Only one request may be pending or running at a time.
- The container has no network, inherited host secrets, or live workspace mount. It sees only the read-only temporary source copy, and bounded scratch space is discarded. Tasks default to two minutes and can run for at most ten minutes. Output is capped at 256 KiB before sanitization and can be sent to the ChatGPT model.

## Step 4: Run tomorrow (step-by-step runbook)

1. Build the binary from the repository root:

```bash
go build ./cmd/smidja
```

2. Populate your environment variables without printing their values:

```bash
export ENVAI_API_KEY="<your-envai-api-key>"
export SMIDJA_MANAGER_TOKEN="<your-24-plus-char-manager-token>"
export SMIDJA_LAPTOP_TOKEN="<your-distinct-client-token>"
```

3. Sign in to your ChatGPT plan account and verify status:

```bash
./smidja auth login chatgpt-plan
./smidja auth status chatgpt-plan
```

4. Run `manager-setup` with your local `setup-local-first.json` (using placeholders or your real nonsecret config values):

```bash
./smidja manager-setup --config setup-local-first.json
```

5. Update `manager.json` with the printed `team_id` (`ceo_team_id`), `tool_bindings`, your chosen `local_first_team` (managed or `private:`), and your `local_workspace` path.

6. Start the manager:

```bash
./smidja manager --config manager.json
```

7. Open `http://127.0.0.1:8787` in your browser, sign in with `SMIDJA_MANAGER_TOKEN`, start a Smidr chat with source `chatgpt_plan` and your exact `smidr` model, and test:
   - A direct local turn on the primary agent, including a confined local `write` when the primary tool list contains it.
   - A delegation to `coder` (`chatgpt_plan` child) that can write and edit inside the workspace.
   - A delegation to `reviewer` (`project` child using `read` and `git_diff`), which stays read-only.

## Execution boundaries and privileges

- **Fresh context for project roots and client children**: Local `chatgpt_plan` turns run on the Smidja manager against `https://api.openai.com/v1/responses` after checking `https://api.openai.com/v1/models`. When `smidr` (or a `project` root via `local_first_delegations`) delegates to a `chatgpt_plan` client child (`coder`), the manager runs the child with fresh context (empty message history, only the member's `instructions` and the single task prompt). Neither local plan turns nor client-child runs send chat transcripts or automatic results to Envai Teams; only the returned text output goes back to the caller.
- **Signed, scoped project reviewer (`read` and `git_diff`)**: When the primary delegates to a `project` reviewer, the reviewer runs on Envai Teams. Any `agent.tool.request` from Teams is cryptographically verified (`VerifyToolRequest`), deduplicated by call ID, capped at 32 calls per local operation, bounded to 64 KiB arguments and 128 KiB output, and confined to `local_workspace` with repository config safety checks. Project agents stay read-only: only the reader and diff tools listed for that agent can execute, and `write`, `edit`, and `bash` requests are refused.
- **Server tools versus local files**: Native server tools (`wiki_read`, `wiki_ls`, `exa_search`, `calculator`) run on Envai Teams via `LocalOperation` with validated arguments and do not expose local files. They are granted by the derived permissions `read`, `list`, `websearch`, and `calculator`, not by `tools_enabled`. Local workspace reader and diff tools (`read`, `list`, `grep`, `git_status`, `git_diff`) run locally inside `local_workspace` for every agent that lists them. Local `write` and `edit` run locally only for `chatgpt_plan` agents that list them, under the same workspace confinement, and are never registered on Teams.
- **No unrestricted shell**: There is no unrestricted shell in local-first mode. The optional `bash` tool requests only owner-configured named tasks from `local_tasks`, with explicit controlling-terminal (`/dev/tty`) approval per invocation. It is never available to Teams tool callers, `project` agents (`reviewer`), or client children assigned by a server turn. Setup never registers it remotely or grants cron or blanket client tools.

## Verification status and plan eligibility

What is already verified by offline and mocked tests versus what requires your live run after sign-in or manual environment flags:

| Check | Status | Notes |
| --- | --- | --- |
| CLI `auth` and `chatgpt_plan_enabled` validation | Verified (mocked/offline) | Covered by `internal/cli/plan_account_test.go` and `internal/cli/manager_setup_test.go`. |
| `local_first_lid` materialization, derived permissions, and `config.smidja_plan_model` | Verified (mocked/offline) | Covered by `internal/manager/bootstrap_local_first_test.go`, `internal/manager/private_remote_test.go`, and `internal/cli/manager_setup_test.go`. |
| Setup to live manager roundtrip | Verified (mocked/offline) | `TestBootstrapLocalFirstProductionRoundTripStartsLiveManager` stores the setup agents and tools through the Teams contract, then starts a new live manager from the setup instructions and checks the roster, generic role names, and confined local writes. |
| Fresh-context client children and signed scoped reviewer `read`/`git_diff` | Verified (mocked/offline) | Covered by `internal/manager/live_plan_test.go`, `internal/manager/local_delegations_test.go`, and `internal/manager/local_first_tools_test.go`. |
| Privacy and ledger isolation (proof of life) | Verified (mocked/offline) | `TestLivePlanTurnExecutesLocallyWithoutTeamsTraffic`, `TestLivePlanSourceSwitchLocalProjectLocal`, `TestLocalFirstDelegateLocalRouteProofNeverReachesModelOrJournal`, and `TestLiveBoundDelegationStartBindsProofWithoutJournalLeak` verify that local transcripts never reach Teams and turn proofs never reach the model or persisted session JSONL ledger. |
| Real Podman sandbox image test | Manual / skipped by default | `TestPodmanRunnerRealImage` in `internal/localtask/podman_integration_test.go` skips unless `SMIDJA_LOCALTASK_TEST_IMAGE` is set to a locally present image. |
| Two-repository interop harness | Manual / skipped by default | `TestLocalFirstInteropHarness` in `internal/manager/local_first_interop_test.go` skips unless `SMIDJA_INTEROP_DIR` is set. |
| macOS pinned writes and git operations | Untested / unsupported | Per `internal/localworkspace/PLATFORMS.md`, no macOS tests have been run; non-Linux `write`, `edit`, `git_status`, and `git_diff` return an unsupported platform error. |
| Live `smidja auth login chatgpt-plan` OAuth flow | Pending user sign-in | Cannot be verified without your interactive browser sign-in and terminal `yes` confirmation. |
| ChatGPT plan eligibility and live OpenAI model catalog/responses | Pending user sign-in | Requires your live account token against `/v1/models` and `/v1/responses`. |
| Live Envai Teams `local_first_operations` and `reviewer` round-trip | Pending user sign-in | Requires your live Envai instance, API key, and signed-in manager session. |

### Compact formal model and invariant mapping

| Area | Model / test target | Verification command | Support status |
| --- | --- | --- | --- |
| Account binding, refresh rotation, and logout revocation | `internal/planaccount/model_test.go` (`TestBoundedModelBindingRefreshLogoutInterleavings`, `TestConformance*`) | `go test ./internal/planaccount/...` | Verified offline (state-machine + concurrency conformance) |
| Confined workspace reads, pinned writes, and git snapshots | `internal/localworkspace/snapshot_linux_test.go`, `snapshot_security_test.go` | `go test ./internal/localworkspace/...` | Verified on Linux; writes/git unsupported on non-Linux |
| Named sandboxed tasks and controlling TTY approval | `internal/localtask/approve_test.go`, `runner_test.go`, `service_test.go` | `go test ./internal/localtask/...` | Verified with fake runner; real Podman requires Linux + `SMIDJA_LOCALTASK_TEST_IMAGE` |
| Roster intersection, privacy, and proof ledger isolation | `internal/manager/local_first_*_test.go`, `live_plan_test.go`, `live_bound_tools_test.go` | `go test ./internal/manager -run TestLocalFirst` and `go test ./internal/manager -run TestLive` | Verified offline; live OAuth/Teams pending user run |

Running this workflow locally does not publish, tag, or duplicate any stable Smidja release or Homebrew formula.

### Return a local delegate's final reply to the project orchestrator

When the project orchestrator needs the answer to continue, set
`"local_delegation_share_final_result": true` in the manager configuration.
This allows the authorized project orchestrator to receive the local delegate's
final text as an ordinary tool result (up to 60,000 UTF-8 bytes). It can use that
text in subsequent model calls and conversation history. Intermediate stream
chunks, reasoning, and provider credentials are not sent by this protocol.
Leave the setting off to keep the existing status-only behavior. Enable it
only when the Envai Teams deployment supports explicit final-result sharing.
