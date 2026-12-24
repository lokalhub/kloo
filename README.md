<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/brand/wordmark-on-dark.png">
  <img src="docs/brand/wordmark-on-light.png" alt="kloo" width="196">
</picture>

Autonomous coding CLI for small **local** LLMs. kloo drives any OpenAI-compatible
endpoint (llama.cpp, Ollama, vLLM, OpenAI, OpenRouter…) to edit and verify code on
its own, in an interactive
[Bubble Tea](https://github.com/charmbracelet/bubbletea) TUI that aims for a
Claude-Code-style feel. (We test against [llama.cpp](https://github.com/ggml-org/llama.cpp)
with Qwen-Coder models.)

Single static Go binary, `CGO_ENABLED=0`, no runtime dependencies.

## How it works

The intelligence lives in the **harness**, not the model: kloo runs the loop and
verifies every step, while the model does one bounded thing per turn.

```mermaid
flowchart TD
    Task([your task]) --> Plan[plan one step]
    Plan --> Tool["one tool call<br/>read · edit · ls · run_command"]
    Tool --> Apply[apply edit / capture output]
    Apply --> Verify{{"verify<br/>auto-detected build/test"}}
    Verify -- passes --> Done([done ✓])
    Verify -- fails --> Rails{budget or churn<br/>exceeded?}
    Rails -- no --> Plan
    Rails -- yes --> Stop[stop &amp; report<br/>· optional git rollback]
    Tool <-->|OpenAI-compatible| Model[("your model<br/>llama.cpp · Ollama · OpenAI · OpenRouter")]
```

### Subagents (opt-in)

kloo can hand a subtask to a **child agent** with its own context, budget and churn
state, returning only a summary so the child's reads never enter the parent's
window. Off by default — `KLOO_SUBAGENTS=1` offers a `task` tool, or
`KLOO_AUTO_DELEGATE=1` lets the harness hand off when the model has read for many
turns without editing. The child can run on a **different model**
(`KLOO_SUBAGENT_MODEL`). See [docs/subagents.md](docs/subagents.md).

A real build/test exit code is the **only** success signal kloo trusts — not the
model's self-report. kloo auto-detects the project's command (e.g. an Ionic app →
`npm run build`); `--verify` overrides it, and an unrecognised project runs
unverified (finish stops it, but no run is marked success). See
[docs/setup.md](docs/setup.md#the-verify-command-is-the-spec).

To keep a small-context model (e.g. 8k) on-task while it auto-traverses the
codebase, kloo rebuilds the prompt each turn — pinning the goal, the current file
(re-read fresh), and the last verify result, while folding old exploration into a
running summary. **[docs/memory.md](docs/memory.md)** has the diagrams. The model
navigates with `search` (jailed regex grep → `file:line` results), `read_file`,
`list_dir`, and **`read_dir`** (bulk-reads a whole folder in one call). All are
skip-aware (deps/build dirs + `.gitignore`) and bounded — so `search` to locate →
`read_dir` the area → `edit_file` is the find-read-change loop, fast even for a
big-context model.

For UI/e2e work the agent can **bring up its own stack**: `run_command` with
`background: true` starts a long-running process (a dev server, worker sim, watcher)
**detached** and returns an id immediately, instead of blocking until it exits;
**`command_output`** then reads that process's new output (to wait until it is ready)
and stops it. Anything started this way is **auto-stopped when the run ends**, so a
server never leaks across runs. This is what lets kloo build → serve → run e2e →
report on its own.

If your repo has an **`AGENTS.md`**, kloo loads it into the system prompt and
follows it every turn — checked in the launch directory *and* immediate
subdirectories, so a project that lives in a subdir (`./myApp`) still has its rules
applied. An `AGENTS.md` can **`@import`** other files (shared convention docs, deep
project rules) so their content is pinned every turn too — by default within the
workspace, or from outside it with `--allowed-dirs`. See
**[docs/configuration.md](docs/configuration.md#project-instructions-agentsmd)**.

kloo also remembers the conversation **across runs and restarts**, per workspace,
so follow-ups ("what's the issue?", "continue") resume with context. Sessions live
in `{workspace}/.kloo/sessions/` (git-ignored automatically). Each `kloo` launch
starts a **fresh** session; on exit it prints the session id so you can reopen it
with `--resume <name-or-id>` (name it with `/rename`, list with `kloo sessions` or a bare `--resume`, inspect the current session with `/session`, export with `/export` or `kloo export`, branch with `/clone` and `/fork`, browse the lineage with `/tree`, start over in-session with `/new`). See **[docs/sessions.md](docs/sessions.md)**.

kloo is also an **MCP client**: declare external [MCP](https://modelcontextprotocol.io)
servers in your profile and their tools join the vocabulary as namespaced
builtins (`<server>__<tool>`) — with a small-model-safe default that keeps a big
server's many schemas out of the window until you curate them. MCP tools run
outside kloo's workspace sandbox, so only connect servers you trust; `--no-mcp`
disables it. See **[docs/mcp.md](docs/mcp.md)**.

## Quick start

**Requires [Go 1.25+](https://go.dev/dl/)** to build or `go install` from source —
make sure it's on your `PATH` (`go version` should print a version). Don't have Go?
Grab a prebuilt binary from [Releases](https://github.com/lokalhub/kloo/releases)
instead — no Go needed.

Install with Go:

```sh
go install github.com/lokalhub/kloo@latest   # → $(go env GOPATH)/bin/kloo
```

Or build from a checkout:

```sh
make binary          # build ./bin/kloo  (needs Go 1.25+ on PATH)
./bin/kloo           # interactive TUI session
./bin/kloo "fix the failing test"  # runs the autonomous loop
```

To put that build on your `PATH` (default `~/.local/bin`, override with `PREFIX=`
or `BINDIR=`):

```sh
make install         # prints the version before and after, so a stale
                     # install can't pass for a fresh one
```

A running TUI keeps the binary it started with — relaunch it to pick up a new one.

kloo talks to an OpenAI-compatible endpoint. There is no built-in server.
With no profile, a terminal run asks for the endpoint and an optional API key
and saves them to `~/.kloo/kloo.json`. Pass `--endpoint` / `KLOO_ENDPOINT` to
skip the question. The model defaults to `local` — a placeholder a single-model
llama.cpp server ignores. For a **hosted** provider (OpenRouter, OpenAI, …) the
API key you enter is that bearer token (or set `KLOO_API_KEY`):

```sh
export KLOO_API_KEY="$OPENROUTER_API_KEY"   # falls back to OPENAI_API_KEY
kloo --endpoint https://openrouter.ai/api/v1 --model deepseek/deepseek-v4-flash
```

Better, name your endpoints once in `profiles.json` under a **`providers`** block
(endpoint + optional key) and select one with `--provider`; the model id comes from
`--model` (or switch it live in the TUI with `/model`):

```sh
kloo --provider openrouter --model deepseek/deepseek-v4-flash   # endpoint + key from the profile
```

Switch the endpoint+key live in the TUI with `/provider <name>`, or reload a whole
different profile with `/profile <path>`.

(No `--verify` needed — kloo auto-detects the project's build/test; see below.) See
**[docs/setup.md](docs/setup.md)** for prerequisites and the local/hosted recipes,
**[docs/profiles.md](docs/profiles.md)** for copy-paste provider/model entries, and
**[docs/configuration.md](docs/configuration.md)** for the `providers` schema.

## Usage

| Invocation | What it does |
|---|---|
| `kloo` | Launch the interactive TUI session (autonomous loop under the UI). |
| `kloo doctor [--json]` | Print the resolved, redacted config without starting a model, MCP, TUI, task loop, or verify command. |
| `kloo probe [--json]` | Run cheap tool-call, temp edit, and JSON-only capability checks in a temporary workspace, and report the context window the endpoint advertises against the one kloo will use. |
| `kloo tokens [--json] "<task>"` | Estimate whether a task prompt fits the resolved context window. Reads the task from the argument or `--file`; starts nothing. |
| `kloo sessions` | List the saved sessions in this workspace (id, `/rename` name, runs, last active, title). |
| `kloo trust [path]` / `kloo untrust [path]` | Add or remove a project in `~/.kloo/settings.json`'s trusted list — project skills (`.kloo/skills`, `.agents/skills`) and prompt templates (`.kloo/prompts`) load only when the project is trusted. `--trust` trusts the current project and saves it to the trusted list; the TUI asks `trust this project? [y/n]` on first use. |
| `kloo export [name-or-id]` | Export a saved session as JSONL (default) or HTML (`--format`, `-o`); no name ⇒ the most recently updated session. |
| `kloo "<task>"` | Run the autonomous loop non-interactively, streaming progress to stdout. |
| `kloo --benchmark "<task>"` | Automation preset: task loop + JSON summary + stable exit codes. |

### Common flags

| Flag | Default | Meaning |
|---|---|---|
| `--effort` | `medium` | Effort tier (`fast`\|`medium`\|`heavy`) — seeds step/token budgets + churn patience. |
| `--model` | `local` | Model id your endpoint serves (placeholder `local` for single-model llama.cpp). With `--provider`, the id is sent to that provider's endpoint. Switch it live in the TUI with `/model`. |
| `--provider` | _(unset)_ | Named provider from the profile's `providers` block — sets the endpoint + key; the model id comes from `--model`. |
| `--endpoint` | _(none)_ | OpenAI-compatible base URL (or supplied by `--provider`). With no profile and no `KLOO_ENDPOINT`, a terminal run asks and saves `~/.kloo/kloo.json`. |
| `--mode` | `auto` | Run mode (`auto`\|`manual`). |
| `--max-steps` | `500` | Max autonomous steps (also seeded by `--effort`: fast 50 · medium 500 · heavy 1000). |
| `--ctx` | _(auto)_ | The model's context window. kloo sizes it from the endpoint's `/v1/models` catalog at startup (both TUI and headless); set this to pin a value and disable auto-sizing, or for a server that reports no context length (e.g. match your llama.cpp `-c`). |
| `--curator-budget` | `32768` | Cap on the repo map kloo **assembles** per step — separate from `--ctx`, which is what the model can **hold**. |
| `--map-position` | `pinned` | Where the repo map sits in the prompt: `pinned` (a fixed index above the history, content frozen for the run — the whole prompt stays a cacheable prefix), `tail` (after the conversation) or `system` (legacy, inside the system prompt). |
| `--repeat-nudge-rounds` | `0` (⇒ `3`) | Identical consecutive tool calls before the repetition rail nudges the model to try something else. `0` ⇒ the built-in default. |
| `--repeat-abort-rounds` | `0` (⇒ `6`) | Identical consecutive **mutating** calls (`edit_file`/`write_file`/`run_command`) before the run halts as churn. `0` ⇒ the built-in default. Repeated **read-only** calls are nudged, not halted — see [configuration.md](docs/configuration.md#the-repetition-rail-and-repeated-reads). |
| `--prompt-cache` | `auto` | Ask the provider to cache the stable prompt prefix: `auto` (on only for a provider known to support it), `on`, `off`. `kloo doctor` prints the resolved state — see [configuration.md](docs/configuration.md#prompt-caching---prompt-cache). |
| `--strict-model` | `false` | Fail at startup when the endpoint doesn't list `--model`. By default an unknown id fails anyway when the id demonstrably matters (hosted/multi-model endpoints) and only warns on a single-model server. |
| `--temperature` | `0.1` | Sampling temperature. |
| `--verify` | _(auto-detected)_ | Override the verify command the loop runs each step (the real success signal); auto-detected from the project when unset. |
| `--benchmark` | `false` | Automation preset: task loop, final `KLOO_RESULT_JSON`, and stable benchmark exit codes. |
| `--events` | `false` | Emit a JSONL event stream (session header, then per-step/message/tool events, then a result line) instead of the human log. Also spelled `--mode json`. See [configuration.md](docs/configuration.md#json-event-stream---events--mode-json). |
| `--lint` | _(auto-detected)_ | Override the fast **advisory** lint command run on edited files after each edit (see below); auto-detected from the project when unset. |
| `--no-lint` | `false` | Disable the fast advisory lint step (lint is on by default when a linter is detected). |
| `--new` | `false` | Start a fresh session (the default; saved sessions are no longer auto-resumed). |
| `--resume` | _(unset)_ | Resume a saved session by name or id (the id is printed on exit; a name comes from `/rename`). A bare `--resume` lists the sessions; `kloo sessions` does the same. |
| `--no-mcp` | `false` | Disable all [MCP servers](docs/mcp.md) for this run (overrides `KLOO_MCP` + profile). |
| `--profile` | _(unset)_ | Path to `profiles.json` (default `~/.kloo/profiles.json`, falls back to `~/.config/kloo/`). |

Config precedence is **flags > env (`KLOO_*`) > profile file > bundled per-model
defaults > built-in defaults**. kloo **bundles per-model defaults** for common
coding models (Qwen2.5-Coder, Qwen3-Coder, Devstral, DeepSeek…), so they run with
sensible `toolFormat`/`temperature`/`maxContextTokens` **without a hand-written
profile** — your profile/env/flags always win, and unknown models are unchanged.
`toolFormat` also accepts `"auto"` (a safe alias for unset/auto-select).
Env vars include `KLOO_ENDPOINT`, `KLOO_MODEL`, `KLOO_PROVIDER`, `KLOO_EFFORT`, `KLOO_CONTEXT_TOKENS` (= `--ctx`), and
`KLOO_API_KEY` (bearer token for hosted endpoints; falls back to
`OPENAI_API_KEY`); `KLOO_MCP=0` disables [MCP](docs/mcp.md); `KLOO_LINT=<cmd>`
overrides the advisory lint command and `KLOO_NO_LINT=1` disables it; `NO_COLOR`
disables all TUI colour (see below).

For benchmark automation, `kloo doctor --json` exposes the redacted resolved
config, and benchmark/status JSON includes stable `failure_code`,
`failure_detail`, and `tool_counters` fields. See
[docs/configuration.md](docs/configuration.md#doctor-dry-run) for the schemas.
For a copy-pasteable benchmark harness recipe, see
[docs/benchmarking.md](docs/benchmarking.md).

### Fast advisory lint

After each successful edit, kloo runs a **fast, auto-detected lint on the file(s)
you just edited** and feeds the output back to the model as a hint, so it can fix
obvious syntax/style mistakes on the next turn — a separate, quick signal from the
slower build/test **verify** gate (mirrors aider's lint-after-edit).

- **Advisory, not a gate.** Lint never decides success: a run still succeeds only
  on a green **verify** plus an edit, and lint output is never fed to the
  churn detector, so it can't stall a progressing run.
- **Auto-detected per project:** Go → `gofmt -l`; TypeScript → `tsc --noEmit`;
  JavaScript → `eslint`; Python → `ruff check` (else `flake8`). None detected ⇒ no
  lint step.
- **Configurable:** `--lint "<cmd>"` (or `KLOO_LINT`) overrides the detected
  command; `--no-lint` (or `KLOO_NO_LINT=1`) opts out. The resolved mode is logged
  once at startup. A repo with no linter, or `--no-lint`, behaves exactly as before.

Effort tiers seed the loop budgets in one switch (the model is independent).
**Churn detection is the primary "stop when stuck" guard**; tokens are unbounded
and steps/wall-clock are generous so long small-model runs aren't cut off:
`fast` (50 steps), `medium` (500 — the default), `heavy` (1000). Set `maxTokens`
in the profile for a hard cost cap.

Churn covers three degenerate patterns a small model can fall into: the same
**verify failure** repeated with no new edit, the same **edit** re-tried, and the
same **tool call** fired over and over (e.g. re-reading one empty file) — the last
catches read-only spins that leave no edit or verify signal, nudging the model
once before halting. kloo also **self-corrects edits**: when a `SEARCH/REPLACE`
doesn't match, it re-reads the file and hands the model the actual contents to
retry against — and when the target is empty, it tells the model to `write_file`
the contents instead of searching a void.

A **transient** model-call failure — an endpoint timeout, a cold model load, a 5xx,
or a dropped connection — is **retried** with exponential backoff (a couple of
attempts) rather than ending the run, so a local server that's slow or reloading
doesn't throw away a long session. Deterministic errors (4xx auth/bad-request) are
never retried. Common with `llama.cpp`/`llama-swap`, where the first call after a
model swap can be slow.

In the interactive TUI, a message that **isn't an actionable task** — a greeting,
"thanks", "looks good", or a question you can answer from the conversation — is
handled by a single **no-tools turn**: kloo replies directly instead of launching a
tool-driven run. This stops a small model from re-doing finished work when you just
say "thanks" on a resumed session. The most obvious acknowledgments are answered
instantly (no model call); everything else is classified by that one gated turn,
which has no tools and so *cannot* start work.
The **full reference** — every flag, env var, the effort table, and the
`profiles.json` schema — is in **[docs/configuration.md](docs/configuration.md)**.

## Interactive TUI

The TUI shows a live header (version · model · effort · running token total ·
step · mode), an animated thinking line, and a transcript of colour-coded tool cards,
diffs, command output, and assistant prose. Slash commands (type `/` for a
filterable menu): `/add`, `/model`, `/models`, `/mode`, `/skills`, `/prompts`, `/help`;
`Esc`/`Ctrl-C` interrupts;
`Ctrl-O` expands truncated command output. **Scroll** the transcript with the
mouse wheel or `PgUp`/`PgDn` — it sticks to the newest output unless you scroll
up. **Paste an image:** `Ctrl-V` attaches the clipboard's image to your next message
(via `wl-paste`/`xclip`/`pngpaste`), as a vision content part rather than text;
dragging an image file onto the terminal works too.
**Copy:** `Ctrl-Y` (or `/copy`) copies the last assistant reply to the clipboard (OSC 52,
works over SSH); or **`Shift`+drag** for native terminal selection (the mouse-wheel
scroll captures plain drag, so hold `Shift`). **Thinking:** `/thinking off|low|medium|high`
sets the reasoning effort for the next runs (`/thinking default` clears it; launch
`--no-think` remains the hard off switch). When a run stops on an error, the
report shows a plain-language reason (e.g. "Couldn't reach the model endpoint…"),
not a bare `ERROR`.

**Prompt templates:** drop a `.md` file in `~/.kloo/prompts/` or
`<cwd>/.kloo/prompts/` and it becomes a `/<name>` slash command that expands
`$1`/`$@`/`$ARGUMENTS` into your message — see **[docs/prompts.md](docs/prompts.md)**.

See **[docs/tui.md](docs/tui.md)** for the full TUI experience — the live token
counter, the semantic colour theme and `NO_COLOR` degrade, and the transcript
card/diff/output/markdown surfaces.

## Development

```sh
make          # build the binary → ./bin/kloo  (default target)
make check    # compile + vet + gofmt + test (mirrors CI; produces no binary)
make test
make run ARGS='"say hi"'
```

All automated gates are zero-lag: `go build ./...`, `go test ./...`,
`go vet ./...`, and `gofmt -l .` must be clean. Code lives under `internal/**`;
`main.go` is a thin entrypoint.
