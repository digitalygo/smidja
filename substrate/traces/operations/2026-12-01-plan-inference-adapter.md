---
status: completed
created_at: 2026-12-01
updated_at: 2026-12-10
files_edited: [internal/planinference/adapter.go, internal/planinference/errors.go, internal/planinference/planinference_test.go]
rationale: [Verify one device inference call without adding a separate orchestration loop or relying on private OpenAI endpoints]
supporting_docs: [../../../docs/revamp/README.md, https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference]
---

# Local plan inference adapter

## Summary of changes

The new package adapts one inference request to a locally configured driver and returns text deltas, tool-call descriptors, and token counts. A hermetic test exercises the public Responses wire format and one tool continuation without using a real account or executing the requested tool.

## Technical reasoning

The caller cannot provide a URL, credential, or session state. The adapter checks its trusted local session source and exact catalog on each invocation, does not execute tools, rejects unvalidated history, and does not retry or fall back. Incomplete output is distinct from an exhausted plan. A security finding that caller-supplied thinking metadata could reach the Responses wire was corrected and independently reviewed.

## Impact assessment

The package is not wired into the manager, device transport, or Envai Teams. It does not add sign-in, user-facing plan selection, `managed_teams`, or a mixed delegation. OpenAI eligibility for the hosted integration is not confirmed, and the previous safety finding on the standalone model selector remains open. No source was committed or pushed, and no deployment or release was triggered.

## Validation steps

- Go `1.26.6`: the new package and the Responses, agent, Envai, manager, and manager state suites passed. The new package reports 95.9% statement coverage.
- The new package passed the race check. Vet, formatting, and `git diff --check` passed.
- Independent quality and security reviews passed for the new package only. The HTTP fixture used a synthetic credential and did not connect to OpenAI.

## Follow-up on 2026-12-01: simulator client and model selection

Smidja now opens a turn-bound simulation connection from its local manager using a separate simulator device credential and the project key. The source and model selectors affect only the next Smidr turn. A disposable mixed Lid can use synthetic responses for Smidr and coder and the configured project provider for reviewer. Teams authorizes and executes tools; Smidja returns tool calls and simulation usage without executing them. Ordinary project turns still work, and an unavailable explicit model or plan never falls back to a billable default.

Pinned Go package tests, targeted race tests, vet, and a binary build passed. Node checks and sandboxed Chromium keyboard tests passed with local fixtures; a real screen reader was not tested. Independent quality and security reviews passed on the completed simulator change. The user will run the combined staging test after the companion Teams PR is approved. No OpenAI account or deployment was used. The authorized publication for this repository is a direct fast-forward push to `alpha`, with no tag or stable release.

## Follow-up on 2026-12-10: local-first account and mixed turns

The live manager uses a dedicated local Sign in with ChatGPT account, the account model catalog and the public Responses API. Plan agents keep their conversation and generated output on the device. Only explicit server-tool arguments, an authorized reply from a local tool needed by a project model, or a status receipt for a server-initiated assignment cross the Teams boundary. These paths do not use the historical simulation relay. The [operator guide](../../../docs/revamp/local-first.md) covers setup, source and model selection, recovery and platform limits.

Verified a full Linux build, delta tests, bounded account and turn lifecycle tests, focused races, sandboxed Chromium keyboard flow, a real rootless Podman named command and a two-process manager/gateway test using fixture providers. Changed-block coverage was at least 82% in each affected Go package. No real subscription, remote inference, staging deployment or live billing was used in verification. A real screen reader was unavailable. The account owner must verify the live model grant on their own device.
