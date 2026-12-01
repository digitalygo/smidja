# Simulated CEO Lid setup

This guide sets up and verifies a disposable simulation CEO team against Envai Teams. The team uses the local simulator for the root and coder, and a project-catalog model for the reviewer.

## What the fixture creates

`manager-setup` with `simulation_lid` (see [setup-simulation.example.json](setup-simulation.example.json)) creates three agents in one team:

- `smidr`, model `simulated-smidr`, `model_source` `chatgpt_plan`, permission exactly `{"calculator": true}`.
- `coder`, model `simulated-coder`, `model_source` `chatgpt_plan`, native tools exactly `calculator` and permission exactly `{"calculator": true}`.
- `reviewer`, an explicit model ID from the server model catalog (`GET /api/v1/models`), `model_source` `project`, no native tools and no calculator permission.

For staging tests, use a disposable project fixture where the `project` model is backed by a simulated provider for `reviewer` and real OAuth is disabled. Do not use real provider credentials or 1Password (`op`) secrets for this fixture.

The normal bootstrap still runs. It registers the installation-namespaced Smidr client tools and creates the provider CEO team as before. The simulated Lid is an additional team. Its `simulation_team_id` becomes `ceo_team_id` in the manager configuration.

The simulated Lid is narrower than the provider CEO team. Simulated agents get no client-side tools. The only tool authority granted is the one native tool the fixture selects: setup sends `permissions` `{"calculator": true}` to both the simulator root and the coder, so the parent grant can pass through Teams derived permissions to the child, and sends `tools_enabled` `calculator` only to the coder. The reviewer gets neither. No client-side tool executes for the simulated agents. `delegate_task` is not registered or enabled by setup. It is synthesized by the Teams orchestrator when the simulator root delegates, not by the client inference simulation protocol.

## Simulator device auth security fence

Simulation mode enforces a device-token security fence so simulation traffic cannot be enabled accidentally or exposed over an unauthenticated or non-loopback listener:

- **Loopback only**: `chatgpt_plan_simulation: true` requires a loopback `listen` address (such as `127.0.0.1:8787` or `localhost`) and rejects `behind_tls_proxy: true`.
- **Required token reference**: `simulator_device_token_env` is required when `chatgpt_plan_simulation` is `true`, and rejected when `chatgpt_plan_simulation` is `false`.
- **Setup separation**: `manager-setup` rejects `simulator_device_token_env` because setup does not open client inference simulation sessions.
- **Token format and isolation**: the environment variable named by `simulator_device_token_env` must hold an unpadded canonical base64url encoding of 32 random bytes (43 characters, no `\r` or `\n`). It must differ from both `envai_key_env` and `token_env`.
- **Transport scope**: Smidja sends the raw token only in the `X-Envai-Simulator-Device` header on the client inference WebSocket handshake to the configured `envai_url` origin (HTTPS required except on loopback). It is stripped from child process environments and never returned in HTTP API responses, SSE events, turn outputs, or state files.

### Generating and sharing the device token

Never paste raw tokens into JSON config files, commands, or chat, and never print environment variables or secrets to terminal output.

Generate 32 random bytes as unpadded base64url directly into an environment variable (sample variable names below are optional), and compute only its SHA-256 hash to share separately with Teams for server-side allowlisting:

```bash
export SMIDJA_SIMULATOR_DEVICE_TOKEN="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')"
printf '%s' "$SMIDJA_SIMULATOR_DEVICE_TOKEN" | sha256sum
```

Share only the resulting SHA-256 hash with the Teams operator or staging configuration. Keep the raw token solely in the local manager runtime environment.

## Prerequisites

- A disposable staging project fixture on Envai Teams with a simulated provider configured for the `reviewer` model and real OAuth disabled.
- An Envai server that advertises the `smidja_client_inference_simulation` capability. Setup prechecks only that gateway capability and the reviewer model catalog before it registers anything. Whether `calculator` is actually present at runtime is determined by Teams and the fixture grants above, not by a setup precheck.
- A reviewer model ID that appears in the server model catalog (`GET /api/v1/models`). In [setup-simulation.example.json](setup-simulation.example.json) this is `openai/gpt-6.1-terra`; replace it with the simulated-provider catalog ID for your disposable staging project.
- Required environment variables populated in your shell without printing their values (sample names: `ENVAI_API_KEY`, `SMIDJA_MANAGER_TOKEN`, `SMIDJA_LAPTOP_TOKEN`, and `SMIDJA_SIMULATOR_DEVICE_TOKEN`). Setup uses only `envai_key_env` and never prints keys.

Setup validates the exact fixture locally, then reads capabilities and the model catalog. If the capability is missing, the reviewer model is not in the catalog, or the fixture is not exact, setup fails before any remote registration or mutation. Partial failures after that point print the created IDs. Inspect them before retrying so you do not create duplicates.

## Setup

Build and run setup with your local copy of [setup-simulation.example.json](setup-simulation.example.json):

```bash
go build ./cmd/smidja
./smidja manager-setup --config setup-simulation.json
```

The command prints JSON with `team_id` for the provider CEO team and `simulation_team_id`, `simulation_agent_ids`, and `simulation_digest` for the simulated team. Copy `simulation_team_id` into the manager configuration. Setup prechecks the gateway capability and reviewer catalog, but does not precheck `calculator` presence. If Teams does not provide the native `calculator` tool for the fixture grants, agent creation or the later delegated call fails at Teams. Do not retry blindly. Inspect the printed partial resources first.

## Manager configuration

Start from [manager-simulation.example.json](manager-simulation.example.json) and set `ceo_team_id` to the printed `simulation_team_id`:

```json
{
  "listen": "127.0.0.1:8787",
  "state_dir": "/home/your-user/.smidja-manager",
  "token_env": "SMIDJA_MANAGER_TOKEN",
  "envai_url": "https://your-envai-instance.example",
  "envai_key_env": "ENVAI_API_KEY",
  "workspace_id": "your-workspace-id",
  "ceo_team_id": "simulation_team_id_from_manager_setup",
  "ceo_model": "openai/gpt-6.1-terra",
  "classifier_model": "openai/gpt-6-luna-decisions",
  "chatgpt_plan_simulation": true,
  "ceo_plan_model": "simulated-smidr",
  "simulator_device_token_env": "SMIDJA_SIMULATOR_DEVICE_TOKEN",
  "clients": [{"id": "laptop", "name": "My laptop", "token_env": "SMIDJA_LAPTOP_TOKEN"}]
}
```

Run the manager:

```bash
./smidja manager --config manager.json
```

## Normal staging test (after Teams PR approval)

Run this end-to-end staging check only after the corresponding Teams PR is approved and deployed to staging:

1. **Confirm staging prerequisites**: verify the Teams PR is deployed to staging, the disposable project fixture has a simulated provider configured for the reviewer with real OAuth disabled, and only the SHA-256 hash of `SMIDJA_SIMULATOR_DEVICE_TOKEN` is registered on the staging server.
2. **Prepare local environment**: export `ENVAI_API_KEY`, `SMIDJA_MANAGER_TOKEN`, `SMIDJA_LAPTOP_TOKEN`, and `SMIDJA_SIMULATOR_DEVICE_TOKEN` (32 random bytes, unpadded base64url) in the shell without printing any token values or pasting them into files or commands.
3. **Bootstrap the simulation Lid**: run `./smidja manager-setup --config setup-simulation.json` against the staging `envai_url` and record `simulation_team_id`.
4. **Start the manager**: update `manager.json` (based on [manager-simulation.example.json](manager-simulation.example.json)) with the staging `envai_url`, `workspace_id`, `state_dir`, and `ceo_team_id`, then run `./smidja manager --config manager.json` and confirm startup passes the loopback and device-token checks.
5. **Verify two-turn simulation flow**: open the manager on loopback, sign in, and start a Smidr chat with `source: "chatgpt_plan"` and `model: "simulated-smidr"`:
   - Turn 1: confirm `smidr` emits two `delegate_task` calls (`coder` and `reviewer`) with `Delegating to coder and reviewer.`, `coder` calls `calculator` with `{"expression":"1+1"}` and returns `Simulated coder final response.`, `reviewer` responds from the staging simulated provider, and `smidr` finishes with `Simulated Smidr final response.`.
   - Turn 2: send a second user message in the same conversation and confirm `smidr` delegates again and `coder` calculates again.
6. **Verify security fence negative cases**: confirm startup fails when `simulator_device_token_env` is omitted, points to a non-43-character or padded value, or matches `envai_key_env` or `token_env`, and confirm the raw device token does not appear in manager HTTP responses, SSE streams, or state files.
7. **Clean up**: discard the disposable staging project fixture and unset temporary shell secrets after the test.

## Expected simulator behavior

When you start a Smidr chat with source `chatgpt_plan` and model `simulated-smidr`, the expected simulator behavior is:

- On the first user message, the root emits two `delegate_task` calls, one for `coder` and one for `reviewer`, with text `Delegating to coder and reviewer.`
- After the delegate results return, the root answers with `Simulated Smidr final response.` instead of delegating again in the same turn.
- In a second user turn of the same conversation, the root delegates again. Tool signals are scoped to the latest user message, so results from an earlier turn no longer suppress delegation. This is covered by `TestSimulatorSecondUserTurnDelegatesAgain`.
- The coder emits one `calculator` call with `{"expression":"1+1"}` only when Teams makes the native calculator tool available through the fixture grants. After its result, the coder answers with `Simulated coder final response.`. On a second user turn, the coder calculates again. This is covered by `TestSimulatorCoderSecondUserTurnCalculatesAgain`.

## Limits and honest status

No live Envai staging test has been run yet; the staging test above is pending Teams PR approval and deployment. Current evidence in this repository is offline only: Go unit and integration tests against `httptest` fixtures for `manager-setup`, simulator device-token validation, fake remotes for the simulation bootstrap, and simulator unit tests. Quoted texts and the calculator expression are simulator-defined fixture outputs, not real provider results.

The `simulation_lid` field is optional. Omitting it keeps `manager-setup` backward compatible and creates only the provider CEO team. Setup cannot grant tool authority beyond the fixture. If your server lacks the simulation capability or the model catalog entry, use a supported server. Whether `calculator` is present is determined by Teams and the fixture grants, not by a setup precheck. There is no manual API shortcut that widens permissions without the same checks.
