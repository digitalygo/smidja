# Local-first two-repository interoperability harness

This harness proves the Smidja manager and the Envai Teams execution plane interoperate over their real wire protocols, without an account, staging, or any provider call. Run it from the Smidja repository root:

```bash
./scripts/test-local-first-interop.sh
```

The script starts the Teams harness, waits for its ready file, runs the Smidja harness against it over loopback HTTP and WebSocket, then collects the Teams verdict. Logs, ready and done files, and Go temporary files land under `$HOME/.cache/smidja-local-verify/run-<pid>-<timestamp>`. Set `ENVAI_TEAMS_ROOT` when the Teams worktree is not the sibling `envai-teams` checkout, and `SMIDJA_INTEROP_CACHE` to relocate the run directory.

## What runs for real

- Smidja manager HTTP: a real `httptest` server around the manager, driven with real HTTP requests (login bearer, session creation, chat posts, polling).
- Local provider adapter: the real `planinference.LiveClient` with a test-only `http.DefaultTransport` rewrite that redirects only `api.openai.com` requests to a loopback scripted provider. Production URL validation in `LiveClient` is unchanged and no runtime override exists.
- Envai client: the real `envai.Client` (capabilities, `GetTeam`, `GetAgent`, models, chat creation, local operations, local delegations WebSocket, events, tool output) against the loopback Teams server.
- Teams execution plane: the real gateway handlers for capabilities, local operations, local delegations, events, and tool output, backed by the real chat manager and orchestrator runtime, on a chi router with the production route shapes.

## Scenarios

- Local-only no-post: a direct `chatgpt_plan` turn completes locally and posts nothing to Teams. Read-only roster metadata requests may occur; the assertion is zero Teams POSTs.
- Forward delegation: a plan root delegates to a plan coder (content-free `client_assignment` descriptor, exact wire name and plan model pin), the coder runs locally with fresh context and confined workspace tools, then the root delegates to a paid project reviewer. The reviewer runs on Teams and uses signed `interop_read` and `interop_git_diff` client tools; the manager verifies each signature against the harness JWKS, executes only approved confined reads, and submits approved output with the turn proof.
- Reverse delegation: a project root turn enters through the manager, opens the bound local-delegations WebSocket, and delegates to the client coder by exact wire name and pin. Only the `done` receipt returns; neither the coder output nor any workspace content reaches Teams.
- Non-catalog models: a plan model outside the local catalog is rejected by the manager with `400`, and a wrong `expected_model` pin is rejected by Teams with `409 local_operation_conflict`, both with zero provider calls for the rejected work.
- Leak scans: sentinel secrets placed in parent history, outside the workspace, and in local child outputs must appear in no Teams-bound request body, no Teams provider history, and no Teams event. Workspace note and diff sentinels may appear only in approved tool-output submissions, their tool-result events, and the reviewer provider tool messages.

## Defined simulation boundaries

Mocks exist only at real external boundaries, and each one is named here so the coverage claim stays precise:

- Provider boundary on Teams: a scripted `orchestrator.Provider` stands in for the project model provider. It records every model and message set and scripts the reviewer tool calls and the project root delegation.
- Provider boundary on Smidja: a loopback HTTP server stands in for `https://api.openai.com` at the transport layer only. Request construction, catalog parsing, and SSE stream parsing all run in the real `LiveClient`.
- Database boundary on Teams: in-memory implementations of the team resolver, chat target resolver, model catalog, client-tool registry, admission checker, and signing key source stand in for Postgres rows. The resolver builds its team from the shared fixture, which is also validated against the Laravel resource shapes.
- Control plane boundary: the Laravel-shaped team, agent, and models responses are served from the shared fixture by the Teams harness. Actual Laravel/PHP execution is not part of this harness; the fixture field shapes mirror `TeamResource` and `AgentResource` exactly, and the Smidja fixture test validates them with the real `GetTeam` and `GetAgent` decoders.
- Authentication boundary: the harness router requires the harness bearer key and then injects the strongly authenticated in-process identity used by the existing Teams gateway tests (`WithInternalIdentity` with a reauthorization control). No production authentication path is changed or bypassed, and no secret endpoint exists outside the test processes.
- Billing boundary: an allow-all admission checker records calls; charging behavior is not asserted beyond admission being consulted for billable operations.

## Fixtures

Both repositories carry a byte-identical fixture at `testdata/local_first_interop_fixture.json` in their harness packages (`internal/manager` in Smidja, `internal/gateway` in the Teams execution plane). The script refuses to run when the SHA-256 hashes differ. Always-on decoder tests in each repository validate the fixture against that side's real decoders, so the default suites stay green without a sibling worktree: the gated end-to-end tests skip unless the script (or an equivalent manual environment) provides the coordination directory.

## Workspace location note

All run artifacts stay under `$HOME/.cache/smidja-local-verify`. The one exception is the temporary git workspace fixture: production workspace policy rejects any path containing a dot-prefixed component such as `.cache`, so the script sets `SMIDJA_INTEROP_WORKSPACE_PARENT` to the sibling directory `$HOME/smidja-local-verify-workspaces`, and the Smidja test removes each fixture workspace when it finishes. No production rule is relaxed to make this work.
