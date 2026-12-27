---
title: Use Telos
description: Get started with building on Telos.
group: Getting started
---

Telos is a goal-oriented programming system.

A Telos program is a *goal specification*: a declarative description of a service's desired state. Telos agents build the service and keep reconciling its current state toward the goal.

This page takes you from installing Telos to launching your first Goal, then walks that Goal through the rest of its lifecycle.

## Install

Install Telos with:

```console
$ curl -fsSL https://usetelos.ai/install.sh | sh
```

This installs the `telos` binary and the `telos-cli` agent skill on your machine. Telos is built for the agent experience, and can be driven entirely through your coding agent of choice. Check the installed version with:

```console
$ telos --version
```

To update your installation later:

```console
$ telos update            # the latest release
$ telos update <version>  # a specific release
```

## Sign in

For first-time interactive setup, authenticate with Telos Cloud as shown below.

```console
$ telos login
Opening your browser to approve this login...
If it doesn't open, visit this link on any device: https://usetelos.ai/cli-auth?code=...
Waiting for approval...
Logged in to https://api.usetelos.ai as alice@example.com.
```

To validate your signed-in configuration, run:

```console
$ telos config
Config file      ~/.telos/config.yaml
Endpoint         https://api.usetelos.ai
Authentication   valid
Workspace model  telos/default
Credits          $50.00
Contexts
  * @alice (personal)
    @engineering
Inference
  telos  Managed  telos/default, telos/max
Credentials
  example-api-key
```

A context is the workspace your commands act in. Under `Contexts`, `*` marks the active workspace and `(personal)` identifies your personal workspace. You can select your personal workspace by its handle or by the alias `personal`.

`telos config` also shows the workspace's default model, remaining credits, [inference providers](models.md), and [credentials](environment.md#credentials).

## Write a spec

Start by writing a preliminary `SPEC.md` for your service:

```markdown
---
name: reading-list
version: 0.1.0
---

# Reading list

## Goal

Run a service for a shared reading list.

- `POST /books` adds a title.
- `GET /books` returns the current list.
- `DELETE /books/{id}` removes a title.
- Books remain available when the application restarts.

## Permissions

- Anyone can browse books.
- Only invited people, workspace members, and access tokens can add books.
- Only admins and owners can delete books.

## Acceptance

- Add a title, restart the application, and confirm that `GET /books` still
  returns it.
```

The rules under Permissions are plain language. The agent turns them into code that checks each visitor's [role](environment.md#what-they-can-do).

At a framework level, the above example covers the minimal required items. [Goals](goals.md) walks through everything else a goal specification can include: frontmatter, skills, rubrics, and packages.

## Preview

Before applying a spec, preview the changes with `--dry-run`:

```console
$ telos apply SPEC.md --dry-run
Would create reading-list

Context   personal
Package   @alice/reading-list:0.1.0
Model     telos/default (workspace default)
Thinking  cloud default (resolved on apply)
```

`--diff` shows spec and skill file changes for both apply and dry runs.

## Apply

Once the preview looks good, use `telos apply` to deploy the spec to Telos Cloud.

```console
$ telos apply SPEC.md -m "First version"
Created reading-list

Status    working
Goal      g_c7d2f0a4e8
Package   @alice/reading-list:0.1.0
Revision  1
Model     telos/default
Thinking  medium
Context   personal
Logs      telos logs g_c7d2f0a4e8
```

The `apply` command returns immediately and starts the Goal in the cloud with a unique ID.

To change the model or thinking effort, apply the same goal spec with the updated setting:

```console
$ telos apply SPEC.md -m "Use the max tier" --model telos/max --thinking high
```

If the goal spec and settings are unchanged, `apply` reports `No changes to <name>`.

## Watch

You can monitor your active Goal at different levels of detail and verbosity.

For a one-line overview of all running Goals:

```console
$ telos list
ID            NAME          STATUS   SERVICE
g_c7d2f0a4e8  reading-list  working  https://reading-list-c7d2f0a4e8.usetelos.ai
```

For a description of a specific Goal, run `telos describe g_c7d2f0a4e8`.

After a model or thinking change, `describe` shows the new settings. The running turn may still use the previous ones until it finishes.

For scripts and agents, `telos describe --json` returns the same information as JSON.

To follow the agent's work in detail:

```console
$ telos logs g_c7d2f0a4e8
...
[2026-10-08T17:02:11Z] [INFO] Working on the spec requirements
[2026-10-08T17:06:48Z] [INFO] Stood up POST /books and GET /books per goal requirements
[2026-10-08T17:11:23Z] [INFO] Stored the reading list in PostgreSQL backed by persistent storage
[2026-10-08T17:14:05Z] [INFO] Checking the result against the spec
...
```

Add `--follow` to keep printing new activity as it happens, until the Goal stops or you press Ctrl-C.

`telos list` shows one of six statuses. Here's how to interpret them:

| Status | Meaning |
|---|---|
| `working` | Telos is preparing the Goal's [environment](environment.md), implementing the current spec, or verifying it. |
| `ready` | Telos accepted the current Goal. |
| `blocked` | The harness has stopped due to client-side issues (for example, unsatisfiable spec or a billing problem). |
| `retrying` | Something failed (for example, Telos server error or inference provider down), and Telos is retrying. |
| `paused` | Someone in your workspace [paused](#pause) the Goal. |
| `stopped` | The Goal has stopped running, usually because you deleted it. |

To filter Goals by status, use `--filter`:

```console
$ telos list --filter status=blocked
```

For a blocked or retrying Goal, `telos list` also shows the reason:

```console
$ telos list
ID            NAME          STATUS                        SERVICE
g_c7d2f0a4e8  reading-list  blocked (SPEC_UNSATISFIABLE)  -
```

| Reason | Status | Meaning | What to do |
|---|---|---|---|
| `SPEC_UNSATISFIABLE` | `blocked` | The agents found that the spec can't be met as written. | Edit the spec and apply the new version. |
| `CREDITS_EXHAUSTED` | `blocked` | The workspace is out of Telos credits. | Add Telos credits. |
| `PAYMENT_PAST_DUE` | `blocked` | A payment failed. | Update the payment method. |
| `SPEND_CAP_REACHED` | `blocked` | The workspace reached its monthly spend cap. | Raise or remove the cap. |
| `WORKSPACE_ARCHIVED` | `blocked` | The workspace is archived. | Restore the workspace. |
| `INTERNAL_ERROR` | `blocked` | The Goal failed to deploy. | Re-apply with `telos apply SPEC.md -m "MSG"`. If it fails again, contact Telos support (hello@usetelos.ai) with the Goal ID. |
| `INTERNAL_ERROR` | `retrying` | Telos hit an error on its side. | Nothing at first. Telos keeps retrying. If it doesn't recover, contact Telos support (hello@usetelos.ai) with the Goal ID. |
| `INFERENCE_PROVIDER_ERROR` | `retrying` | The model provider is returning errors. | Check the Goal's API key or subscription, or wait for the model provider to recover. |

`telos describe` goes deeper into the error and shows what to do next. For a retrying Goal, it also shows when Telos will try again.

You can [pause](#pause) the Goal anytime to stop the retries. Billing and workspace blocks clear on their own once fixed.

When Telos is done working, `describe` reports the Goal as `ready`, with its service URL and what it has cost so far.

```console
$ telos describe g_c7d2f0a4e8
Name      reading-list
Status    ready
Goal      g_c7d2f0a4e8
Revision  1
Model     telos/default
Thinking  medium
Context   personal
Service   https://reading-list-c7d2f0a4e8.usetelos.ai
Cloud     $1.25 (compute $1.00, storage $0.25)
Inference $3.40 (Telos)
```

Costs come in two lines: `Cloud` (compute and storage) and `Inference` (through Telos, your own API key, or a subscription; see [Models](models.md)).

Once ready, open the service in your browser and verify that the behavior is as desired. Sign in if asked: a new service is private to your workspace.

## Share

The spec says anyone can browse books, but nobody outside your workspace can open the service yet. To let them in, open the Goal on the web, click **Share**, and set "Anyone with the link" to "Service only".

Then check both sides without signing in. Browsing works, and adding a book is refused:

```console
$ curl -i https://reading-list-c7d2f0a4e8.usetelos.ai/books
HTTP/2 200
...
$ curl -i https://reading-list-c7d2f0a4e8.usetelos.ai/books -d '{"title": "Dune"}'
HTTP/2 401
...
```

To let someone add books, invite them by email from the same menu. See [Access](environment.md#access) for every option.

Congratulations! Your first Goal is live.

## Update

Suppose the reading list now needs attribution. Edit the same `SPEC.md`, bump its version to `0.2.0`, and add "Every book records who added it" to the Goal.

`telos apply` updates the Goal with the same name in the selected workspace.

Preview the update against the existing Goal:

```console
$ telos apply SPEC.md --dry-run
Would update reading-list

Context   personal
Goal      g_c7d2f0a4e8
Package   @alice/reading-list:0.1.0 -> @alice/reading-list:0.2.0
Model     unchanged
Thinking  unchanged
```

Apply the update:

```console
$ telos apply SPEC.md -m "Record who added each book"
Updated reading-list

Status    working
Goal      g_c7d2f0a4e8
Package   @alice/reading-list:0.1.0 -> @alice/reading-list:0.2.0
Revision  2
Model     telos/default
Thinking  medium
Context   personal
Service   https://reading-list-c7d2f0a4e8.usetelos.ai
Logs      telos logs g_c7d2f0a4e8
```

This applies the update in place, and Telos begins reconciling toward the new desired state. Continue to monitor status from `working` to `ready`, then exercise the updated API behavior.

`-m "MSG"` describes the revision and is required.

If the Goal has been updated by someone else, you can fetch its current spec with:

```console
$ telos pull g_c7d2f0a4e8
Pulled reading-list into ./reading-list/.
```

This writes the spec and its skills to a directory named after the Goal. Use `--output <dir>` to override the directory name.

On a Goal that requires proposals, propose the change instead. See [Proposals](proposals.md).

## Pause

To stop the harness working on a Goal, you can pause it with:

```console
$ telos pause g_c7d2f0a4e8 -m "Pausing to review spending."
Paused g_c7d2f0a4e8
```

The service keeps running while the Goal is paused. To resume the harness, run:

```console
$ telos resume g_c7d2f0a4e8 -m "Resuming after spending review."
Resumed g_c7d2f0a4e8
```

Only workspace admins can pause or resume a Goal. A Goal can be paused while it's `working`, `ready` or `retrying`, and resumed while it's `paused` or blocked by its spec.

## Exec

While a Goal is [paused](#pause), you can run commands in its workspace with `telos exec`. Everything after `--` is the command.

> IMPORTANT: Use Exec as a last resort for investigations and hotfixes. Manual changes can cause state drift that conflicts with the goal spec. You as the user are responsible for communicating the reason for `exec` operations in the respective `pause` and `resume` invocations, and editing the goal spec as needed.


```console
$ telos exec g_c7d2f0a4e8 -- rm logs/debug.log
```

Each invocation runs one command (without a shell). To use pipes or `&&`, wrap it in one: `telos exec g_c7d2f0a4e8 -- sh -c 'npm test && npm run lint'`. Attaching an interactive terminal is currently unsupported.

| Option | What it does |
|---|---|
| `--timeout D` | How long the command can run, in seconds or minutes, such as `30s` or `1m`, from `1s` to `80s`. The default is `1m`. |
| `--stdin FILE` | Sends `FILE` to the command as its input. Use `-` to send your terminal's input. Up to 2 MiB. |
| `--json` | Prints the result as JSON. |

In your resume message, explain what you changed and why.

```console
$ telos resume g_c7d2f0a4e8 -m "logs/debug.log had filled the disk."
Resumed g_c7d2f0a4e8
```

## Delete

If you would like to delete your Goal, along with its environment and the code the agent wrote — you can run:

```console
$ telos delete g_c7d2f0a4e8
Requested deletion of reading-list

Status    stopped
Goal      g_c7d2f0a4e8
Context   personal
```

> Deleting a Goal is irreversible — please proceed with caution.

The Goal disappears from `telos list` as soon as you delete it.

## Advanced configuration

For advanced use — such as scripting, CI, or custom development setups — you can configure various defaults.

In terms of precedence, flags override environment variables, and environment variables override your saved config (in `telos config`). For example, to work in a team's workspace by default, save its context:

```console
$ telos config --context @acme
Context set to @acme.
```

A `--context` flag still overrides it for a single command.

| Variable | Purpose | Default |
|---|---|---|
| `TELOS_AUTH_TOKEN` | API token provisioned [on the web](https://usetelos.ai/account?tab=tokens) for agents, CI and other non-interactive use. | Your saved login |
| `TELOS_CONTEXT` | Context for every command, like `--context`. | Your saved context |
| `TELOS_CONFIG` | Path to the config file. | `~/.telos/config.yaml` |
| `TELOS_MODEL` | Model for new Goals, like `--model`. | Your workspace default |
| `TELOS_THINKING` | Thinking effort for new Goals: `low`, `medium`, `high` or `xhigh`. | `medium` |
| `TELOS_INSTALL_DIR` | Where the installer puts `telos`. | `~/.local/bin` |
| `TELOS_AGENT_SKILLS_DIR` | Where the installer puts the `telos-cli` skill. | `~/.agents/skills` |
