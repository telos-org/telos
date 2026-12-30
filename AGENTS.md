# Repository Instructions

## Runtime boundaries

- The CLI manages hosted Goals through Cloud's deployment API. Use the
  status and permissions Cloud returns. Keep host and Cell administration
  out of the public CLI.
- `telosd` owns the Sessions API, session state, workers, and Pi execution.
  Share execution logic between local and hosted runs. Keep command-line
  parsing and output formatting out of the worker path.
- `telosd` defines and validates its configuration. Cloud supplies hosted
  models, skills, and provider settings. Never hardcode hosted defaults,
  proxy addresses, or browser origins in the runtime.
- TEMU manages the hosted VM, disks, network, and workload replacement.
  Keep session recovery independent of the host and Kubernetes. On restart,
  resume the saved session even if the bootstrap config names an older spec.
- Only `telosd` can confirm that workers have drained and session state
  is durable. Expose that decision through the Sessions API.

## Documentation and user-facing prose

Follow [Google's developer documentation style guide](https://developers.google.com/style)
for documentation, CLI help, and error messages. This guidance applies to prose,
not code style.

### CLI messages

- `error:` and `warning:` are lowercase labels. The text after them is complete
  sentences in sentence case, each ending with a period: what went wrong, then
  how to fix it. Name the invalid value and the limit.
- Help headings are sentence case (`Usage:`, `Flags:`). Flag and command
  descriptions are phrases without a final period; show defaults as
  `(default X)`. Write "for example", not "e.g.".
- Placeholders are uppercase and match the synopses: `GOAL`, `MESSAGE`,
  `NAME/MODEL_ID`. Each value-taking flag names its placeholder in
  `flagPlaceholders`.
- Put a command the user should run in backticks: `telos login`. A command
  filled in with the user's own IDs or paths goes on its own indented line
  after "run:", ready to copy. Flags, environment variables, and placeholders
  take no backticks.
- Never put a period after a URL. End with a colon and the URL, or put the URL
  on its own indented line.
- One-line results and empty states are sentences: `Logged out.`, `No Goals.`
  A result heading above a summary table is a capitalized phrase without a
  period: `Created reading-list`, `Pulled @telos/demo:1.0.0`.
- Use contractions, "log in" (never "sign in"), and "Goal" for Telos Goals.
  Conflicting flags read "Use --json or --raw, not both."
- SPEC.md diagnostics keep the compiler form `path: lowercase message`.
- Wrapped errors keep Go's lowercase `context: %w` prefixes, and internal
  invariant errors stay lowercase. These rules cover what a user reads first.

## Compatibility code

Mark compatibility code with one line:

```go
// TODO(<github-user>): Remove once <condition>.
```

Find them with `git grep 'TODO(.*): Remove once'`.

## Do not edit the CLI guide

`skills/telos-cli/` is the Telos CLI guide, rendered at `usetelos.ai/docs`. It
is written by hand. **Agents do not add, edit, move, or delete anything in it,
or draft replacement prose for it**, including as part of a CLI change.

The only exception is an explicit request, from the person you are working
with, for a specific change there.

## Flag documentation impact

When a pull request changes anything a CLI user can see, including validation
and output, add a **Documentation impact** section to its description:

- each page and section the change makes inaccurate, by path and heading;
- the sentence or example that is now wrong, quoted;
- what is now true, as plain facts.

The change is not ready to release until the guide matches it.
