# Local ChatGPT plan account CLI

## Commands

```bash
smidja auth login chatgpt-plan
smidja auth status chatgpt-plan
smidja auth models chatgpt-plan
smidja plan-models
smidja auth logout chatgpt-plan
smidja auth status
```

`auth login chatgpt-plan` runs the OAuth flow in the operating system
browser and stores the resulting account state under
`~/.smidja/plan-account` with owner-only permissions. On the first
sign-in (when no bound registration exists yet), the CLI requires an
interactive terminal, displays the verified email (or subject) of the
account, and prompts the operator to type `yes` and press Enter to
confirm binding that account. Non-interactive runs or any other input
decline and exit without saving credentials. Subsequent sign-ins for the
same bound account do not re-prompt, and mismatched accounts are
rejected. The printed output only reports sign-in state. It never prints
authorization URLs, codes, client identifiers, or tokens.

`auth status chatgpt-plan` prints only `signed in` or `not signed in`.
The full `auth status` table also contains a `chatgpt-plan` row of type
`plan`. A status check does not create account state when none exists.

`auth models chatgpt-plan` (and its alias `plan-models`) queries
`https://api.openai.com/v1/models` using the signed-in plan account and
prints only the available model slugs (and optional sanitized display
names), never printing tokens or credentials.

`auth logout chatgpt-plan` serializes under the account lock, revokes
the newest rotated refresh token (including any pending rotated refresh
token from an unverified refresh) with bounded retries, and clears the
local account state. If revocation cannot be confirmed, the command
still prints that the local sign-out happened, warns that revocation was
not confirmed, and exits with an error.

## Boundaries

- The plan account is separate from the provider credential store in
  `~/.smidja/auth.json`. Signing in or out of `chatgpt-plan` does not
  change the existing `codex` provider credential, and
  `auth login codex` keeps its previous behavior.
- There is no `--api-key` mode, environment variable, flag, or config
  field that accepts a plan token or overrides the plan endpoints. The
  command rejects `--api-key` for `chatgpt-plan`.
- The browser is opened directly with the operating system launcher
  (`open`, `xdg-open`, or the Windows protocol handler) without a shell.
  The authorization URL must be an HTTPS URL on `auth.openai.com` with
  the fixed authorize path before any launcher runs.
- The localhost OAuth callback exists only inside the foreground CLI
  process during login. Tokens from that callback are never sent to the
  manager web UI, a staging browser frontend, or any machine client.

## Manager configuration

Set `chatgpt_plan_enabled` in the manager config file to run the manager
with the local plan account. The option defaults to `false` and is
mutually exclusive with `chatgpt_plan_simulation`.

```json
{
  "chatgpt_plan_enabled": true,
  "local_workspace": "/home/operator/work/project",
  "local_first_team": "plan-team"
}
```

When `chatgpt_plan_enabled` is true, the manager requires:

- a loopback listen address without `behind_tls_proxy`
- an absolute `local_workspace` that is an existing, non-symlink,
  operator-owned directory, not the filesystem root, not the home
  directory, and not overlapping `~/.smidja`, the plan account
  directory, or the manager `state_dir`
- a `local_first_team` that names a team in `managed_teams` or an
  existing, unarchived `private:` team in the private roster
- a signed-in plan account: run `smidja auth login chatgpt-plan` first

When `chatgpt_plan_enabled` is absent or false, `local_workspace` and
`local_first_team` must be empty, and manager behavior is unchanged.

Local-first agents have no unrestricted shell. When `local_tasks` is
configured in `manager.json` with a pinned rootless Podman `image`
(`sha256:<64 lowercase hex>`) and named `commands`, `chatgpt_plan`
agents granted `bash` can request only an exact preconfigured command
name, with explicit operator approval on the controlling terminal
(`/dev/tty`) for each invocation. `project` agents (such as `reviewer`)
and remote Envai Teams callers never receive `bash`, `write`, or `edit`.
See the [local-first ChatGPT plan guide](local-first.md) for the
confinement, platform, and permission rules.
