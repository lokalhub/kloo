# kloo configuration reference

Every knob kloo reads, where it comes from, and what it does. Source of truth:
`internal/config/config.go` and `internal/config/effort.go`.

## Precedence

```
flags  >  env (KLOO_*)  >  profile file  >  bundled per-model defaults  >  built-in defaults
```

```mermaid
flowchart LR
    D[built-in<br/>defaults] --> B["bundled per-model<br/>defaults"]
    B --> P["profile file<br/>(found by search — see below)"]
    P --> E["env<br/>KLOO_*"]
    E --> F[CLI flags]
    F --> R([effective config])
    style F fill:#d4edda,stroke:#28a745
    style R fill:#cce5ff,stroke:#004085
```

Each layer overrides the one before it — the rightmost source that sets a field wins.

The **bundled per-model defaults** layer fills gaps for known coding models (see
[Bundled per-model defaults](#bundled-per-model-defaults)) so they work without a
hand-written profile. It sits **below** your profile, so the profile, env, and
flags **always** override it; an unmatched model just keeps the built-in defaults.

## Where the profile is found

Pass `--profile <path>` and that file is used, full stop. With `--profile` unset,
kloo searches these paths and uses the **first one that exists**, most specific
first:

| # | Path |
|---|---|
| 1 | `<workspace>/.kloo/kloo.json` |
| 2 | `<workspace>/.kloo/profiles.json` |
| 3 | `~/.kloo/kloo.json` |
| 4 | `~/.kloo/profiles.json` |
| 5 | `$XDG_CONFIG_HOME/kloo/kloo.json` *(only when `XDG_CONFIG_HOME` is set)* |
| 6 | `$XDG_CONFIG_HOME/kloo/profiles.json` |
| 7 | `~/.config/kloo/kloo.json` |
| 8 | `~/.config/kloo/profiles.json` |
| 9 | `~/etc/kloo.json` |
| 10 | `~/etc/profiles.json` |
| 11 | `/etc/kloo.json` |
| 12 | `/etc/profiles.json` |

Both basenames are accepted in every directory, so either name works wherever you
put it. `<workspace>` is the directory kloo is run in — a repo-local profile lets
one project pin a provider or a model alias without touching your own config, the
way `.editorconfig` does.

`kloo doctor` prints which file was chosen and how:

```
profile: /home/you/.kloo/kloo.json (exists=true, source=search)
```

`source` is `flag` when you passed `--profile`, `search` when it was discovered,
and `search-miss` when nothing exists — in which case doctor also prints every
path it looked at.

### When "not found" is an error

A missing profile is **not** an error on its own. kloo runs with no profile at all:
the built-in defaults plus `--endpoint` / `--model` are enough.

It is fatal for exactly one thing: **`--provider`**. A provider's endpoint, bearer
key and model aliases can only come from a profile, so with none found the run
stops and names every path searched:

```
$ kloo --provider lokalai "fix the test"
kloo: config: profile not found — --provider "lokalai" needs one, and no profile
exists at any of:
  /home/you/repo/.kloo/kloo.json
  ...
  /etc/profiles.json

Create one of those, or pass --profile <path>.
```

### A default provider

Setting `--provider` on every invocation gets old, and forgetting it fails
confusingly (see below). Name one in the profile instead:

```json
{
  "defaultProvider": "lokalai",
  "providers": {
    "lokalai": {
      "endpoint": "https://lokalai.example/v1",
      "apiKey": "${LOKALAI_API}",
      "models": { "glm": "glm-5.3-flash" }
    }
  }
}
```

```
kloo --model glm "fix the test"      # no --provider needed
```

It supplies everything the flag would: endpoint, bearer key and alias expansion.

Precedence is `--provider` > `KLOO_PROVIDER` > `defaultProvider`, so either still
redirects a single run. `kloo doctor` shows which one won:

```
provider: lokalai (source=profile)     # flag | env | profile
```

The key is optional — a profile without it behaves exactly as before. If it names
a provider the profile does not define, the run stops and blames the **file**,
not a flag you never passed:

```
kloo: config: "/home/you/etc/kloo.json" sets "defaultProvider": "typo", but defines no such provider
  it defines: lokalai

Fix "defaultProvider", or override it for this run with --provider.
```

### A default model

`defaultProvider` gets you the right endpoint and key, but the **model** still
falls back to the built-in `local`, which a hosted endpoint rejects:

```
kloo: model "local" is not in the endpoint's catalog
```

Name one per provider — the right model depends on who is serving it:

```json
{
  "defaultProvider": "lokalai",
  "providers": {
    "lokalai": {
      "endpoint": "https://lokalai.example/v1",
      "apiKey": "${LOKALAI_API}",
      "defaultModel": "glimmer",
      "models": { "glimmer": "muse-glimmer-30b", "glm": "glm-5.3-flash" }
    }
  }
}
```

```
kloo "fix the test"      # no flags at all
```

A top-level `"defaultModel"` applies when no provider is selected or the selected
one names none — useful for a plain llama.cpp setup that always serves the same
model. Either may be an alias from the provider's `models` block; it is resolved
before expansion, so short names work.

Full precedence:

```
--model  >  KLOO_MODEL  >  provider defaultModel  >  top-level defaultModel  >  built-in
```

With none of them set, the built-in default stands, so an existing setup is
unchanged.

### A model alias needs its provider

Model aliases live under a provider's `models` block, so the same short name can
mean different ids on different providers. That means an alias **only** resolves
when you also pass `--provider`:

```
$ kloo --profile ~/etc/kloo.json --model glm
kloo: config: --model "glm" is a model alias, but no --provider was given
  Aliases are defined per provider, so without one kloo would send "glm" verbatim
  with no endpoint of its own, instead of the provider's.

  Add: --provider lokalai

  Or pass --endpoint explicitly to use "glm" as a literal model id.
```

Before this check, that command ran: the alias stayed literal, the endpoint fell
back to `127.0.0.1:8080`, the key stayed unset, and kloo retried five times
against a server that was not running.

The guard fires **only** when all of these hold, so an ordinary llama.cpp or
Ollama run is untouched:

- no `--provider` / `KLOO_PROVIDER`, **and**
- no `--endpoint` / `KLOO_ENDPOINT` (an explicit endpoint means "this id is
  literal"), **and**
- the model name is actually defined as an alias by some provider in the profile.

### Shadowing

Because the search stops at the first **existing** file, a stale profile high in
the list silently hides one lower down. When the chosen profile does not define the
provider you asked for, the error names the file it read *and* any lower-precedence
candidate that does define it:

```
kloo: config: unknown --provider "lokalai" in /home/you/.config/kloo/profiles.json (found by search)
  that profile defines no providers at all

  /home/you/etc/kloo.json DOES define "lokalai", but
  /home/you/.config/kloo/profiles.json is searched first and shadows it.
  Use --profile /home/you/etc/kloo.json, or remove the shadowing file.
```

The **effort tier** is resolved first and seeds the loop budgets (steps/tokens/
churn/wall-clock). The **model is a separate axis** — flags/env/profile set it
independently of the tier. An unset effort is `medium` (generous budgets, with
churn detection as the primary guard).

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--effort` | `medium` | Effort tier (`fast`\|`medium`\|`heavy`) — seeds step/token budgets + churn patience (see table below). |
| `--model` | `local` | Model id your endpoint serves, used verbatim. `local` is a neutral placeholder — a single-model llama.cpp server ignores it; set a real id for Ollama/OpenAI/OpenRouter. With `--provider`, the provider supplies the endpoint+key while `--model` still names the model (see [providers](#providers--endpointkey)). It can also be changed at runtime with the `/model` command. |
| `--provider` | _(unset)_ | Named provider from the profile's `providers` block. Selecting one sets the endpoint + bearer key; the model is an independent axis you name with `--model`. |
| `--endpoint` | _(none)_ | OpenAI-compatible base URL. Set directly, or via `--provider` (a provider's `endpoint` loses to an explicit `--endpoint`/`KLOO_ENDPOINT`). With no profile and no `KLOO_ENDPOINT`, a terminal run asks for the URL and an optional API key and saves `~/.kloo/kloo.json`. A URL that does not already end in `/v1` is checked: when `/models` is not an API and `/v1/models` is, kloo uses the `/v1` form for that run and says so. A URL that already ends in `/v1` is used as given, with no request. The profile file is not rewritten on later runs; `kloo doctor` prints the URL actually used. |
| `--mode` | `auto` | Run mode (`auto`\|`manual`). |
| `--max-steps` | `500` | Max autonomous steps. Also seeded by `--effort` (fast 50 · medium 500 · heavy 1000); an explicit `--max-steps` overrides the tier. |
| `--run-token-budget` | off | Opt in to the **computed** run token ceiling: with `--max-tokens 0`, derive a ceiling from the context window that bounds **unproductive** spend (tokens since the last file change). Off by default (Pi parity) — a read-only review never edits a file, so it never renews the allowance. Same as `KLOO_RUN_TOKEN_BUDGET=1`. |
| `--ctx` | `8000` | The model's context window (`maxContextTokens`). Usually unnecessary now — kloo sizes it from the endpoint catalog — but setting it explicitly pins the value and disables auto-sizing. Match your server's `-c`/`num_ctx` for a local server that serves no catalog. |
| `--curator-budget` | `32768` | Cap on the repo map kloo assembles per step, separate from `--ctx`. |
| `--map-position` | `pinned` | Where the repo map sits: `pinned` (fixed index above the history, frozen for the run), `tail` (after the conversation) or `system` (legacy, inside the system prompt). Affects prompt-cache reuse in proportion to map size — see [map position](#map-position---map-position). |
| `--repeat-nudge-rounds` | `0` (⇒ `3`) | Identical consecutive tool calls (name + args) before the repetition rail injects a corrective nudge. `0` ⇒ the built-in default `3`. For a repeated **read-only** call the nudge re-arms and fires at every multiple of this number; for a repeated **mutating** call it is one-shot. |
| `--repeat-abort-rounds` | `0` (⇒ `6`) | Identical consecutive **mutating** tool calls (`edit_file`, `write_file`, `run_command`) before the repetition rail halts the run as churn. `0` ⇒ the built-in default `6`. Read-only calls are exempt — see [the repetition rail](#the-repetition-rail-and-repeated-reads). |
| `--prompt-cache` | `auto` | Ask the provider to cache the stable prompt prefix: `auto` (on only for a provider known to support it), `on` (force it — the escape hatch for a provider the allowlist does not know yet), `off`. See [prompt caching](#prompt-caching---prompt-cache). `kloo doctor` prints the resolved state. |
| `--strict-model` | off | Also fail on a single-model endpoint, the one case the default only warns about. |
| `--pi-compact` | off | Use **Pi-style compaction** instead of the structural fold: a reserve-token trigger (`contextTokens > window - reserve`), a `keepRecentTokens` cut point that never lands on a tool result, and ONE structured LLM summary (Goal / Constraints / Progress / Key Decisions / Next Steps / Critical Context + `<read-files>` / `<modified-files>`). Repeated compactions carry the previous summary and the cumulative file lists forward. Same as `KLOO_PI_COMPACT=1`. |
| `--compact-reserve-tokens` | `16384` | Pi compaction: headroom below the context window at which compaction starts. |
| `--compact-keep-recent-tokens` | `20000` | Pi compaction: recent tokens kept verbatim after the cut point. |
| `--no-distill` | off | Turn the [compaction distiller](#the-compaction-distiller) off: when the running summary overflows, drop the oldest entries instead of asking a model to rewrite them as a brief. |
| `--distill-provider` | _(unset)_ | Named provider from the profile used for the distiller's own calls. Sets its endpoint + key independently of the run's, which is how you keep compaction off a single-GPU local server. |
| `--distill-model` | _(unset)_ | Model that writes the compaction brief. A provider alias is expanded like `--model`'s. Unset ⇒ **the run's own model**, which is the shipping default. |
| `--distill-endpoint` | _(unset)_ | Base URL for the distiller's calls; unset ⇒ the run's endpoint. Requires `--distill-model`. |
| `--distill-max-words` | `0` (⇒ `220`) | Word budget for the brief. Raising it on the **same** model is the cheap control arm to try before routing the pass to a bigger one. |
| `--temperature` | `0.1` | Sampling temperature. |
| `--verify` | _(auto-detected)_ | Override the verify command run each step — **the real success signal**. When unset, kloo auto-detects the project's build/test (`package.json`→`npm run build`/`npm test`, `go.mod`→`go test ./...`, `Cargo.toml`→`cargo build`, `pyproject.toml`→`python -m pytest`). If nothing is recognised the run is **unverified** — `finish` stops it calmly, but no run is marked success. See [setup.md](setup.md#the-verify-command-is-the-spec). |
| `--benchmark` | `false` | Automation preset: task loop, final `KLOO_RESULT_JSON`, and stable benchmark exit codes. Requires a task argument. |
| `--json` | `false` | Emit a final `KLOO_RESULT_JSON ...` line for scripts and benchmarks. |
| `--json-only` | `false` | Require the final assistant answer to be one valid JSON value only. If the final answer contains prose, code fences, or trailing text, kloo reports a recoverable error in the human report and JSON summary. Existing model-call failures are preserved. |
| `--events` | `false` | Emit a JSONL event stream instead of the human log: a session header, then per-step / per-message / per-tool / retry events, then a terminal `result` event. Also spelled `--mode json` (Pi parity). See [JSON event stream](#json-event-stream---events--mode-json). |
| `--status-file` | _(unset)_ | After each visible TUI run completes, write the same structured result shape as `KLOO_RESULT_JSON` to this path. Write failures are shown in the TUI and do not leak bearer tokens. |
| `--llm-max-retries` | `2` | Extra model-call retry attempts after the first. Set `0` for no retry attempts. |
| `--llm-retry-codes` | `408,429,500,502,503,504` | HTTP status codes retried for model calls. Deterministic 400/401/403/404 failures are not retried unless explicitly listed. |
| `--llm-retry-base-delay` | `2s` | First retry backoff. |
| `--llm-retry-max-delay` | `30s` | Maximum exponential backoff. |
| `--llm-cold-load-timeout` | `2m` | Non-streaming model-call timeout. |
| `--llm-stream-idle-timeout` | `5m` | Streaming no-token idle timeout. |
| `--verify-timeout` | `5m` | Ceiling for the **verify command** and its `--precheck`/`--postcheck` hooks. Raise it when the *gate itself* is slow: a verify killed for exceeding this is an **error outcome**, so the run rolls back to its checkpoint and the work is discarded — one run lost a correct nine-file fix because its gate had to build seven Rust test binaries into a cold `CARGO_TARGET_DIR` on its first complete pass and crossed five minutes. `--verify-timeout 15m` is the fix for that shape of gate. It does **not** apply to the advisory lint, which stays on a short 20s leash on purpose (a hanging linter must degrade to silence, not stall every edit). Env: `KLOO_VERIFY_TIMEOUT`; profile key: `verifyTimeout`. |
| `--no-think` | `false` | Ask compatible OpenAI-style backends to disable thinking/reasoning by sending `reasoning_effort: "none"` on chat requests. |
| `--no-mcp` | `false` | Disable all [MCP servers](mcp.md) for this run (overrides `KLOO_MCP` and the profile's `mcpServers`). |
| `--no-chat-gate` | `false` | Disable the interactive **conversational gate**. The gate is one extra no-tools model call made before each interactive run: it replies `TASK` to hand an actionable message to the agent loop, and anything else is shown to you as the answer with the run stopping at `steps: 0 · ANSWERED`. It keeps a weak model from re-doing finished work on a "thanks". Turn it off when the model classifies your messages badly or you do not want the extra call per message. Profile key: `"noChatGate": true`. Headless runs and subagents never use the gate. |
| `--allowed-dirs` | _(unset)_ | Directories **outside** the workspace that an `AGENTS.md` [`@import`](#project-instructions-agentsmd) may read from. Repeatable or comma-separated. Read-only and load-time only — it never widens the model's file tools. |
| `--skills` | _(unset)_ | Extra skill paths — `SKILL.md` files or directories (repeatable/comma-separated) — added on top of the default skill locations (`~/.kloo/skills`, `<cwd>/.kloo/skills`, `.agents/skills`). Each skill's name+description+location goes in the system prompt; the model reads the body on demand. See [skills.md](skills.md). |
| `--prompts` | _(unset)_ | Extra prompt-template paths — `.md` files or directories (repeatable/comma-separated) — added on top of `~/.kloo/prompts` and `<cwd>/.kloo/prompts`. Each template becomes a `/<name>` slash command in the TUI. See [prompts.md](prompts.md). |
| `--trust` | `false` | Trust the current project: load its `.kloo/skills`, `.agents/skills` and `.kloo/prompts`, and remember the directory in `~/.kloo/settings.json` (`trustedProjects`). Without it, project skills and prompt templates stay unloaded until you trust the project in the TUI (`trust this project? [y/n]`) or run `kloo trust`. Env: `KLOO_TRUST_PROJECT`; `--trust=false` overrides a truthy env. See [Project trust](skills.md#project-trust). |
| `--allow-env` | _(unset)_ | Env var **names** to forward from kloo's own environment into `run_command` (repeatable/comma-separated). By default executed commands get a least-privilege env (`PATH/HOME/LANG/…`) so a model-proposed command can't exfiltrate secrets; this is the deliberate, user-granted passthrough for a **trusted deploy/CI step** that needs a specific secret (e.g. `--allow-env CLOUDFLARE_API_TOKEN,ADMIN_PASSWORD`). The value is read from kloo's env at run time — it never appears in the model's prompt or transcript. |
| `--allow` | _(unset)_ | Glob(s) the model **may edit** (repeatable/comma-separated). See [file scope](#file-scope---allow----deny----read-only). An empty allow set means all in-jail files are editable unless `--deny`/`--read-only` narrows it. **Setting any scope flag disables the model-facing `run_command`.** |
| `--deny` | _(unset)_ | Glob(s) the model **may not edit** (repeatable/comma-separated). `deny` wins over `--allow`. |
| `--read-only` | _(unset)_ | Glob(s) the model **may read but not edit** (repeatable/comma-separated). Wins over `--allow`; loses to `--deny`. |
| `--patch-only` | `false` | Restrict model changes to `edit_file`/`write_file` exact edits and **withhold the model-facing `run_command`** — even without a scope policy. See [patch-only](#patch-only-mode---patch-only). |
| `--stop-on` | _(unset)_ | Detectable hard-stop rule(s) (repeatable/comma-separated): `off-scope-edit`, `read-only-edit`, `repeated-verify=N`. See [stop rules](#hard-stop-rules---stop-on). |
| `--precheck` | _(unset)_ | Harness command run **before** verify each turn (repeatable; **not** comma-split — a command may contain commas). A failing precheck blocks verify+postcheck and is non-success. See [verifier hooks](#verifier-hooks---precheck----postcheck). |
| `--postcheck` | _(unset)_ | Harness command run **after** a passing verify (repeatable). A failing postcheck is non-success even though verify passed. |
| `--profile` | _(unset)_ | Path to the profile JSON. When unset, kloo searches the workspace, your home and `/etc` — see [Where the profile is found](#where-the-profile-is-found). |

For copy-pasteable benchmark harness commands and artifact capture recipes, see
[benchmarking.md](benchmarking.md).

## File scope (`--allow` / `--deny` / `--read-only`)

The workspace jail (kloo never reads or writes outside the launch directory) is
always on. **File scope** is a second, narrower layer *inside* the jail: it
constrains which in-jail files the model may **edit**, so a weak model can't quietly
modify lockfiles, generated output, tests, or unrelated source and still make verify
pass for the wrong reason. It is off by default — a bare `kloo` run has no scope.

```sh
# Only files under src/ (and cmd/) are editable; nothing else in the repo is.
kloo --allow 'src/**,cmd/**' "implement the parser"

# Everything editable except these; tests are read-only context.
kloo --deny '.env,dist/**' --read-only 'tests/**' "fix the bug"
```

- Patterns are **globs** on slash-normalized, workspace-relative paths:
  - `**` matches any number of path segments (a trailing `/**`, e.g. `src/**`,
    also matches the bare `src` directory).
  - `*` matches within a single path segment (does not cross `/`); `?` matches one
    non-`/` character.
- Flags are **repeatable and comma-separated** — `--allow a --allow b` and
  `--allow a,b` produce the same list.
- **Precedence is deterministic:** `deny` → `read_only` → `outside_allow`. `deny`
  wins over everything; a file matching both `--allow` and `--read-only` is
  read-only (writes are refused); an **empty allow** set means every in-jail file
  is editable unless `--deny`/`--read-only` narrows it.
- **Reads are unaffected:** `read_file`/`list_dir`/`search` can still read a
  `read-only` file — the point is to give the model context it may not weaken.
- A denied `edit_file`/`write_file` fails **before touching disk** (the target is
  byte-identical) with `failure_code:"off_scope_edit"` and a bounded
  `failure_detail` naming the path and matching rule (class
  `deny`/`outside_allow`/`read_only`).

**Shell is disabled while scope is active.** A shell command can mutate any in-jail
path (`sed -i`, `rm`, `mv`, generators) without going through `edit_file`/
`write_file`, so whenever any scope flag (or [`.kloo/scope.yaml`](#kloscopeyaml--per-workspace-scope-manifest))
is set, the model-facing `run_command` is **removed from the tool vocabulary**. If a
model emits `run_command` anyway (via a fallback adapter), kloo rejects it **before**
any process runs, with class `run_command_disabled_for_scope`. Harness-owned command
runners — **verify, lint, and internal probes** — build their own trusted
`run_command` and keep working; only the *model-facing* shell is withheld.

> Default-deny examples worth configuring per project: `.env`, `package-lock.json`,
> `go.sum`, `dist/**`, `generated/**`. kloo does **not** apply any deny globs unless
> you configure them.

### `.kloo/scope.yaml` — per-workspace scope manifest

Instead of flags, commit a manifest at `.kloo/scope.yaml` in the workspace root:

```yaml
allow:
  - "src/**"
deny:
  - ".env"
  - "dist/**"
read_only:
  - "tests/**"
```

- All three keys are optional; each holds a list of globs (block-list `- item`
  form or inline `[a, b]` form).
- **CLI flags override the manifest key-by-key**: passing `--allow` *replaces* the
  manifest's `allow` list (it is a replacement, never a silent append); a key with
  no flag keeps its manifest value.
- A missing manifest is not an error. (kloo parses this narrow, fixed shape itself
  — it adds no YAML dependency; see the phase `decisions.md`.)

## Patch-only mode (`--patch-only`)

`--patch-only` restricts the model to changing files **only** through the exact-edit
tools (`edit_file` SEARCH/REPLACE, or `write_file` full-content), and withholds the
model-facing `run_command` — the same no-shell rule as scope, but applied even when
no scope policy is set. Combine it with scope for a conservative, inspectable run:

```sh
kloo --patch-only --allow 'src/**' "refactor the tokenizer"
```

Verify/lint still run through the harness. A stray `run_command` in patch-only mode
is rejected with a patch-only error (`tool_call_invalid`,
`failure_detail.class:"patch_only_forbidden_tool"`). `kloo doctor` reports
`patch_only`.

## Hard-stop rules (`--stop-on`)

`--stop-on` adds **detectable** early terminations so a benchmark run stops as soon
as the harness has enough evidence, instead of looping to the step/token budget.
Rules are repeatable/comma-separated:

| Rule | Stops when… | Reported as |
|---|---|---|
| `off-scope-edit` | the first scope denial (an off-scope/denied/read-only write, **or** a rejected scoped `run_command`) | `failure_code:"off_scope_edit"` |
| `read-only-edit` | the first write to a `read-only` file | `off_scope_edit`, `failure_detail.class:"read_only"` |
| `repeated-verify=N` | the verifier fails `N` times in a row with no progress | `failure_code:"repetition_halt"`, `class:"repeated_verify_failure"` |

```sh
kloo --benchmark --allow 'src/**' --stop-on off-scope-edit,repeated-verify=3 "the task"
```

Every trigger is detectable — there are no subjective heuristics (no "architecture
invention", no "suspicious rewrite"). With no `--stop-on`, the existing churn/budget
behaviour is unchanged. An unknown rule name or a malformed threshold fails config
resolution with `failure_code:"config_error"`.

## Verifier hooks (`--precheck` / `--postcheck`)

Benchmarks often want cheap gates around the real verify command — a precheck for
scope/compile/test-integrity, a postcheck for an e2e or diff-contract check. kloo runs
them in a fixed order around the single verify seam:

```text
precheck(s) -> verify -> postcheck(s)
```

- **Verify stays the only positive success proof.** A run succeeds only when the
  verify command passes **and** every configured hook passes. Hooks add failure
  evidence; they never make a run succeed on their own.
- **Precheck** runs first. If a precheck fails, **verify and postcheck do not run**
  that turn — the run is non-success with `failure_code:"precheck_failed"` and
  `failure_detail.source:"precheck"`.
- **Verify** runs next. A failing verify keeps the existing `verify_failed` behaviour
  and skips postchecks.
- **Postcheck** runs only after verify exits 0. A failing postcheck makes the run
  non-success even though verify passed — `failure_code:"postcheck_failed"`,
  `failure_detail.source:"postcheck"`.
- Hooks are **repeatable** and each is run verbatim (not comma-split): `--precheck
  'go vet ./...' --precheck 'gofmt -l .'`.

```sh
kloo --benchmark --verify 'go test ./...' \
  --precheck 'gofmt -l . | (! grep .)' \
  --postcheck 'go build ./...' "implement the feature"
```

Hook commands run through the **same jailed, timeout-bounded** command execution as
verify (harness-owned) — this does **not** re-expose the model-facing `run_command`
in [scoped](#file-scope---allow----deny----read-only) or patch-only runs; A1's
restriction is on the model tool vocabulary only. In **unverified** mode (no verify
command detected and none passed via `--verify`), hooks are **ignored** with a logged
notice — with no verify there is no positive success signal for them to gate, and
kloo never marks a run success without one. The final `KLOO_RESULT_JSON` includes
`prechecks`/`postchecks` arrays (`command`/`passed`/`exit_code`) for the gates
attempted; both are omitted when no hooks are configured.

## Doctor dry-run

`kloo doctor` resolves the same config as a real run, then exits without building an
LLM client, launching the TUI/task loop, dialing MCP servers, fetching models,
or running verify:

```sh
kloo doctor --provider openrouter --model deepseek/deepseek-v4-flash
kloo doctor --json --provider openrouter --model deepseek/deepseek-v4-flash
```

Human output is stable, line-oriented text. `--json` emits one JSON object with:

- `provider`: the resolved provider and its `source` (`flag` / `env` / `profile`)
- `profile`: path, whether it exists, and `source` (`flag` / `search` / `search-miss`); on a miss, every path searched
- `provider`, `model`, `endpoint`, `ctx`, `effort`, budget knobs, `temperature`,
  `no_think`, and `tool_format`
- `api_key`: only `set` and `redacted`, never the value
- `verify`: resolved command and source (`override`, `auto-detect`, or `none`)
- `lint`: resolved advisory lint command and source
- `mcp`: disabled flag, configured server count, enabled server names, and max exposed tools
- `retry`: resolved model-call retry and timeout policy
- `memory`: resolved BYO memory hook state; doctor does not dial the MCP server
- `allowed_import_dirs_count` and `allowed_env_names`
- `patch_only`: whether patch-only mode is active
- `scope`: the resolved file scope (`active` plus the `allow`/`deny`/`read_only` globs, CLI flags overlaid on `.kloo/scope.yaml`)
- `stop_on`: the resolved hard-stop rules (`off_scope_edit`, `read_only_edit`, `repeated_verify`)

Secrets are never printed. Provider API keys and MCP header/env values are reduced
to set/unset metadata; `--allow-env` exposes only environment variable names.

## Capability probe

`kloo probe` runs three cheap checks in a temporary workspace and removes it before
returning:

```sh
kloo probe --model local --endpoint http://127.0.0.1:8080/v1
kloo probe --json --model local --endpoint http://127.0.0.1:8080/v1
```

Human output includes `tool_call`, `file_edit`, and `json_only` PASS/FAIL lines.
JSON output includes the same checks as booleans with `failure_code` and bounded
messages on failures. The probe never mutates the user's current workspace.

The `file_edit` check tolerates up to two **read-only** calls (`read_file`,
`list_dir`) before the edit: reading a file before changing it is correct
behaviour, and demanding a one-shot edit reported capable models as unfit. The
reads are dispatched and fed back as observations. Patience is bounded — a model
that only ever reads still fails with `tool_call_invalid`.

### Context window report

Probe also reports the per-step window it will use against the one the endpoint
advertises for the model, under `context`:

```json
"context": { "configured": 8000, "advertised": 32768, "source": "endpoint",
             "message": "endpoint advertises 32768 tokens; kloo is using 8000 — raise --ctx to use the full window" }
```

`source` is one of:

| Source | Meaning |
|---|---|
| `endpoint` | the listing carries a context length for this model (`advertised` is set) |
| `not-advertised` | the model is listed but reports no context length — kloo keeps `--ctx`, which is the silent over-compaction case |
| `not-listed` | the endpoint does not list this model id |
| `unavailable` | `/v1/models` could not be read; `message` carries the cause |

The report never fails the probe — an endpoint without `/v1/models` is common and
fine. It runs after the capability checks so an informational listing call cannot
delay or disturb them.

## Task size check

`kloo tokens` answers whether a task prompt fits the resolved window, without
starting a model, MCP, TUI, task loop or verify command:

```sh
kloo tokens "add a destination select to the queue page"
kloo tokens --json --ctx 32768 --file prompt.md
```

```json
{ "source": "prompt.md", "chars": 14530, "approx_tokens": 3633, "ctx": 8000,
  "usable_window": 6400, "compact_trigger": 5600, "headroom": 2767,
  "fits": true, "compacts_at_start": false, "estimate": "approx-4-chars-per-token" }
```

`usable_window` and `compact_trigger` come from the loop's own budget helpers, so
`fits` means "fits by the rule the loop applies" rather than a second estimate
that can disagree with it. `compacts_at_start` is true when the prompt already
exceeds the compaction trigger — it still fits, but the loop compacts on step one.
The count is kloo's own ~4-chars-per-token approximation, named in `estimate` so
it is never mistaken for a real tokenizer count. Pass the task as an argument or
via `--file`, not both. The command always exits 0; scripts read `fits`.

## Environment variables

| Var | Effect |
|---|---|
| `KLOO_ENDPOINT` | OpenAI-compatible base URL (same as `--endpoint`). |
| `KLOO_MODEL` | Model id (same as `--model`). |
| `KLOO_PROVIDER` | Named provider from the profile's `providers` block (same as `--provider`). |
| `KLOO_CONTEXT_TOKENS` | Per-step context window (same as `--ctx`). |
| `KLOO_EFFORT` | Effort tier (same as `--effort`). |
| `KLOO_LLM_MAX_RETRIES` | Extra model-call retry attempts after the first. |
| `KLOO_LLM_RETRY_CODES` | Comma-separated retryable HTTP status codes. |
| `KLOO_LLM_RETRY_BASE_DELAY` | First retry backoff (`500ms`, `2s`, or plain seconds). |
| `KLOO_LLM_RETRY_MAX_DELAY` | Maximum retry backoff. |
| `KLOO_LLM_COLD_LOAD_TIMEOUT` | Non-streaming model-call timeout. |
| `KLOO_LLM_STREAM_IDLE_TIMEOUT` | Streaming no-token idle timeout. |
| `KLOO_VERIFY_TIMEOUT` | Ceiling for the verify command (same as `--verify-timeout`). A bare number is seconds; `12m` also parses. |
| `KLOO_API_KEY` | Bearer token for the endpoint. Required for hosted providers (OpenRouter, OpenAI, …); not needed for a local llama.cpp / Ollama server, which has no auth. |
| `OPENAI_API_KEY` | Fallback bearer token used only when `KLOO_API_KEY` is unset. |
| `KLOO_MCP` | Set to `0` / `false` to disable all [MCP servers](mcp.md). `--no-mcp` overrides it; both override the profile. |
| `XDG_CONFIG_HOME` | If set, `$XDG_CONFIG_HOME/kloo/` joins the [profile search chain](#where-the-profile-is-found), between `~/.kloo` and `~/.config/kloo`. |
| `NO_COLOR` | Disables all TUI colour (see [tui.md](tui.md)). |
| `KLOO_CURATOR_BUDGET` | Cap on the per-step assembled repo map (same as `--curator-budget`). |
| `KLOO_RUN_TOKEN_BUDGET` | Set to `1` to opt in to the computed run token ceiling (same as `--run-token-budget`). Off by default; `--max-tokens 0` is unbounded. |
| `KLOO_REPEAT_NUDGE_ROUNDS` | Repetition-rail nudge threshold (same as `--repeat-nudge-rounds`). Only a value **greater than 0** is accepted; `0`, a negative number, or a non-integer is silently ignored and the built-in default `3` applies. |
| `KLOO_REPEAT_ABORT_ROUNDS` | Repetition-rail abort threshold for **mutating** calls (same as `--repeat-abort-rounds`). Same `> 0` rule as above; otherwise the built-in default `6` applies. |
| `KLOO_PROMPT_CACHE` | Prompt-caching mode: `auto`, `on` or `off` (same as `--prompt-cache`). An unrecognised value is ignored and the default `auto` applies. |
| `KLOO_CTX_AUTO_CAP` | Ceiling on automatic window sizing, for a server whose real limit is below what its catalog advertises. |
| `KLOO_RECALL_SCALE` | `1` to **scale the MCP recall (memory) budget with the context window** (~½ the window in bytes) instead of the fixed 4 KB, so a large-context model receives the whole recalled guide rather than a truncation. |
| `KLOO_TOOL_REPAIR` | `1` to **tolerantly recover a truncated tool call** — auto-close a trailing `</arg>`/`</tool>` the model dropped on a large content/diff block — instead of aborting the run (`tool_call_invalid`). A reliability lift for weak-but-capable models on XML tool format. |
| `KLOO_EDIT_RECOVER` | `1` to replace the bare "no such file" error when `edit_file` targets a **missing** file with a targeted corrective (use `write_file` to create it), so the model recovers in one turn instead of thrashing. |
| `KLOO_SUBAGENTS` | `1` to offer the **`task` tool**, letting the model delegate a subtask to a fresh child agent with its own context and budget. Off by default. See [subagents.md](subagents.md). |
| `KLOO_AUTO_DELEGATE` | `1` to let the **harness** hand off to a child when the model is stuck, without offering the tool or changing the prompt. |
| `KLOO_DELEGATE_AFTER_READS` | Hand off after this many read-only turns with no edit (`0` ⇒ the legacy trigger, the first explore nudge at 6). Measured best at **18**: at 6 it interrupts runs kloo already solves. |
| `KLOO_SUBAGENT_STEPS` | Cap a delegated child's steps (`0` ⇒ half the parent's). |
| `KLOO_SUBAGENT_MODEL` | Run delegated work on a **different model** than the parent. |
| `KLOO_SUBAGENT_ENDPOINT` | Endpoint for the routed child (defaults to the parent's). |
| `KLOO_PI_COMPACT` | `1` to use Pi-style compaction (reserve-token trigger, `keepRecentTokens` cut, structured LLM summary) instead of the structural fold. Off by default — same as `--pi-compact`. |
| `KLOO_SKILLS` | Comma-separated extra skill paths (same as `--skills`), added on top of the default skill locations. `--skills` overrides it; the profile `skills` key is the lower rung. See [skills.md](skills.md). |
| `KLOO_PROMPTS` | Comma-separated extra prompt-template paths (same as `--prompts`), added on top of `~/.kloo/prompts` and `<cwd>/.kloo/prompts`. `--prompts` overrides it; the profile `prompts` key is the lower rung. See [prompts.md](prompts.md). |
| `KLOO_TRUST_PROJECT` | `1`/`true`/`yes`/`on` trusts the current project (same as `--trust`): its project skills and prompt templates load and the directory is saved to `~/.kloo/settings.json`. A falsey value turns the env rung off and saves nothing; `--trust` overrides it. See [Project trust](skills.md#project-trust). |
| `KLOO_COMPACT_RESERVE_TOKENS` | Pi compaction: headroom below the window at which compaction starts (default `16384`). |
| `KLOO_COMPACT_KEEP_RECENT_TOKENS` | Pi compaction: recent tokens kept verbatim after the cut point (default `20000`). |
| `KLOO_DISTILL` | `0`/`false`/`no`/`off` to disable the [compaction distiller](#the-compaction-distiller). On by default. |
| `KLOO_DISTILL_PROVIDER` | Named provider for the distiller's calls (same as `--distill-provider`). |
| `KLOO_DISTILL_MODEL` | Model that writes the compaction brief (same as `--distill-model`). |
| `KLOO_DISTILL_ENDPOINT` | Endpoint for the distiller's calls (same as `--distill-endpoint`). |
| `KLOO_DISTILL_MAX_WORDS` | Word budget for the brief (same as `--distill-max-words`). |
| `KLOO_DISTILL_LOG` | Path to append each brief **next to the entries it was written from**. The only way to tell a brief that kept the facts from one that invented them. |
| `KLOO_MAX_HANDOFFS` | Ceiling on harness-initiated handoffs per run (`0` ⇒ 1). Children are sequential and never nested. |
| `KLOO_DELEGATE_ON_STOP` | `1` to hand off at the explore rail instead of stopping. Unproven. |
| `KLOO_DELEGATE_UNTIL_EDIT` | `1` so running a command no longer forfeits delegation. |
| `KLOO_MAP_SKIP_TESTS` | `1` to sort test files below every non-test file in the repo map. Measured **negative** — leave it off. |
| `KLOO_NO_MAP` | `1` to drop the repo map from the prompt entirely. Measured **negative**, and the mechanism is inverted — without the map kloo read *more*. |
| `KLOO_MAP_POSITION` | `pinned`, `tail` or `system` (same as `--map-position`). |
| `KLOO_MAP_REFRESH` | With `pinned`, re-curate the frozen map every N turns. `0` (default) freezes it for the run. Each refresh costs one full re-prefill of the map. |
| `KLOO_PIN_WINDOW` | `0`/`false`/`no`/`off` restores the **whole-file** pin. On by default since v0.37: the pin is re-sent every turn, so a long file under edit is the largest per-turn cost in the prompt. The window is centred on the last edit and always says what it withheld. |
| `KLOO_RESTART_ON_STALL` | `1` to restart a rail-stopped run once with a clean context. Measured **negative**. |
| `KLOO_RESTART_FIRST_S` | Cap the first attempt (seconds) so a restart has room. Measured **negative**: two capped attempts are worth less than one uncapped one. |
| `KLOO_SIMPLE_EDIT` | `1` to offer a three-field `search_replace` tool (`file_path`/`old_string`/`new_string`) **instead of** `edit_file`'s fenced SEARCH/REPLACE block. Untested on the bench — see the [beat-grok plan](../../../docs/apps/kloo/plans/beat-grok/README.md). |

## Reliability tuning

For **weak-but-capable, large-context models** (mid-tier hosted or big local models) on
**complex, multi-file tasks**, a few opt-in switches materially raise how reliably the model
converges to a passing solution. They are independent and composable — turn on what you need:

| Switch | Turn on when… |
|---|---|
| `KLOO_CTX_AUTO_CAP` | automatic window sizing is on by default (there is no longer a `KLOO_CTX_AUTO` switch to enable); set this only to CAP it, when the server's real limit is below what its catalog advertises. |
| `KLOO_RECALL_SCALE` | you inject a large reference/cheat-sheet via the [MCP recall hook](memory.md) and the default 4 KB truncates it. |
| `KLOO_TOOL_REPAIR` | the model emits **XML** tool calls and occasionally drops a closing tag on large writes (symptom: runs die with `failure_code: tool_call_invalid`). |
| `KLOO_EDIT_RECOVER` | the model reaches for `edit_file` to *create* files and stalls on "no such file". |

**Step budget for complex tasks.** `--max-steps` (env `KLOO_MAX_STEPS`) is the autonomous-step
ceiling — a **per-run** parameter, editable at launch, no code change. The default is `500`, but
`--effort fast` seeds it to `50`, which can cut a capable model off *mid-convergence* on a hard
task (observed: a complex solve converging at ~step 60). For complex multi-file work prefer
**`--max-steps 100`–`200`** (or `--effort medium`/`heavy`); churn detection still halts genuine
no-progress loops early, so a generous ceiling costs nothing on easy tasks.

**Unlimited steps (Claude Code / Codex-style).** Set **`--max-steps 0`** to remove the step cap
entirely — the run is then bounded only by **churn detection** (the primary no-progress stop), the
**wall-clock** cap (profile `maxWallClockSeconds`, default 1 hr), the **token** budget, and the
model finishing. This mirrors how Claude Code and the Codex CLI run — there is no step counter,
the agent goes until it's done or genuinely stuck. Recommended for open-ended real work with a
**capable, reliable** model. (Each budget ceiling is independent and disabled at `0`.)

> ⚠️ **Cap the steps when experimenting, benchmarking, or driving an unreliable/flaky model.**
> A weak or inconsistent model can *thrash* — churn-evading micro-changes that never converge — and
> with `--max-steps 0` it will run all the way to the wall-clock limit (default 1 hr), **burning
> tokens the whole way**. A finite ceiling (**`--max-steps 100`–`200`**, or lower for cheap probes)
> bounds the worst-case cost *per attempt* and keeps A/B runs reproducible. Also set a `maxTokens`
> budget and/or a shorter `maxWallClockSeconds` in the profile as a hard cost stop.

## Effort tiers

Selecting a tier seeds the loop budgets in one switch. **Churn detection (no
progress) is the primary "stop when stuck" signal**; the other budgets are loose
backstops — **tokens are unbounded** and steps/wall-clock are generous so a slow
local model isn't cut off mid-progress. A tier does **not** set the model — that's
a separate axis (`--model` / `KLOO_MODEL` / profile). Any field is overridable per
tier via the `efforts` section of the profile file.

| Tier | Max steps | Churn rounds | Max tokens | Wall-clock |
|---|---|---|---|---|
| `fast` | 50 | 2 | 0 (unbounded) | 900 s |
| `medium` _(default)_ | 500 | 3 | 0 (unbounded) | 3600 s |
| `heavy` | 1000 | 10 | 0 (unbounded) | 7200 s |

- **fast** — quick & decisive; low churn patience, bail early if stuck.
- **medium** — the balanced default; generous budgets.
- **heavy** — patient & thorough; for hard multi-file work.

Tokens default to **unbounded** because cost is the endpoint/service's domain (like
other CLI agents) and the working-memory feature is built to let small models run
long, many-step tasks — a token cap would cut those short. Set `maxTokens` in the
profile if you want a hard kloo-side cost cap.

`--max-tokens N` / `maxTokens: N` is a hard **total** cap for the run. The computed
ceiling (a window-derived budget on **unproductive** spend — tokens since the last
file change) is **opt-in**: `KLOO_RUN_TOKEN_BUDGET=1`, `--run-token-budget`, or
`runTokenBudget: true` in the per-model profile entry. It is off by default because
a read-only review never edits a file, so it never renews the allowance and would
be stopped mid-task — the stop Pi does not make.

## Budgets and context

| Knob | Default | Meaning |
|---|---|---|
| `maxContextTokens` | `8000` | The **model's context window** — what the endpoint can accept. Drives the prompt budget and the compaction trigger. Auto-sized from the endpoint catalog when you don't set it (see below). |
| `curatorBudgetTokens` | `32768` | Cap on what kloo **assembles** per step (the repo map), clamped to the usable window. Separate from the window on purpose — see below. |
| `mapPosition` | `pinned` | Where the curated repo map goes: `pinned` (fixed index above the history, frozen), `tail` (after the conversation) or `system` (legacy, inside the system prompt). |
| `promptCache` | `auto` | Prompt-caching mode for this model: `auto`, `on` or `off`. See [prompt caching](#prompt-caching---prompt-cache). |
| `maxTokens` | `0` (unbounded) | Cumulative prompt+completion tokens per run. `0` ⇒ unbounded — the default; cost is the service's domain, churn/steps/wall-clock guard runaways. |
| `maxWallClockSeconds` | `3600` | Wall-clock ceiling per run — the final net for a churn-evading loop. `0` ⇒ unbounded. |
| `piCompact` | `false` | Use Pi-style compaction instead of the structural fold (`--pi-compact`). |
| `compactReserveTokens` | `16384` | Pi compaction: headroom below the window at which compaction starts (`--compact-reserve-tokens`). |
| `compactKeepRecentTokens` | `20000` | Pi compaction: recent tokens kept verbatim after the cut (`--compact-keep-recent-tokens`). |
| `churnRounds` | `3` | Repeated-failure / repeated-edit rounds before the loop halts and reports. |
| `repeatNudgeRounds` | `0` (⇒ `3`) | Identical consecutive tool calls before the repetition rail nudges. Unset (`0`) means **use the agent package default** `3` — there is no config-level default, which is why `kloo doctor` resolves it before printing. |
| `repeatAbortRounds` | `0` (⇒ `6`) | Identical consecutive **mutating** tool calls before the repetition rail halts the run as churn. Unset (`0`) ⇒ the agent package default `6`. Read-only calls never reach this threshold. |

`maxTokens`, `maxWallClockSeconds`, and `churnRounds` are seeded by the effort tier;
`maxContextTokens` is a flat default. `repeatNudgeRounds`/`repeatAbortRounds` are **not**
tier-seeded — they default to `0`, which means "use the built-in". All are overridable
per-model in the profile.

### The repetition rail and repeated reads

The repetition rail watches for the model firing the **identical** tool call (name + arguments)
over and over — the classic small-model flail of re-reading one empty file forever. A *different*
call resets the streak, so a progressing run never trips it.

What happens at the thresholds depends on whether the repeated call **mutates**:

| Repeated call | At `repeatNudgeRounds` (3) | At `repeatAbortRounds` (6) |
|---|---|---|
| **Mutating** — `edit_file`, `write_file`, `run_command` | one corrective nudge, then silence | run halts, `failure_code:"repetition_halt"`, churn kind `repeated-call` |
| **Read-only** — `read_file`, `list_dir`, `read_dir`, `search`, `command_output`, `view_image`, `web_fetch` | a corrective nudge, re-armed: it fires again at every multiple (3, 6, 9 …) | **nothing — the run continues** |

**This changed after v0.16.7.** A repeated read used to end the run as churn with
`failure_detail.class: "repeated_read_file"`. A 220-case benchmark found that abort was ending
runs that were recovering: 11 of the 16 tasks a comparison agent solved and kloo did not died on
it while re-reading their way toward a fix. So the abort is **downgraded for read-only calls
only** — not removed. Consequences worth knowing:

- `failure_detail.class: "repeated_read_file"` is no longer emitted by any run.
- `tool_counters.repeated_read_file` still counts every identical repeated `read_file`. It is now
  purely a **diagnostic** signal — useful for spotting a model that reads in circles — and never
  terminates a run.
- `rail_fires["repeated-call"]` can exceed 1, because the read-only nudge re-arms.
- `run_command` stays **mutating** even when the command only inspects (`go test`, `git diff`).
  Re-running a shell command still executes a process, so it keeps the abort.

A read-only spin that never recovers is still bounded — just later, and after more chances to
break out. Three backstops still end it: the **exploration rail** (16 consecutive read-only
turns ⇒ a calm `answered` stop), the **stall backstop**, and the step/token/wall-clock
[budgets](#budgets-and-context).

Raise `repeatAbortRounds` for a model that legitimately retries a mutating call, or lower
`repeatNudgeRounds` to correct a spinning model sooner. `kloo doctor` prints the values a run
will actually use:

```text
repeat_rounds: nudge=3 abort=6
```

### `maxContextTokens` and working memory

As of the working-memory feature (P00), `maxContextTokens` governs **whole-prompt
compaction**, not just the repo map. Each turn kloo assembles a pin-hot set (the
task, the last verify result, the file under edit re-read fresh from disk, and the
recent turns) plus a running summary, and keeps the **entire** prompt under
`maxContextTokens`:

- When the projected prompt crosses **~70%** of the window, kloo folds the cold
  middle of the transcript into a deterministic running summary (keeping applied
  diffs and verify outcomes verbatim; stubbing raw file dumps — files are re-read
  from disk on demand). The fold itself involves no model call; when the running
  summary itself overflows, the [distiller](#the-compaction-distiller) makes one
  bounded call rather than deleting the oldest entries.
- The window is a **hard ceiling**: the repo map is capped at a fraction of it
  (so it can no longer consume the whole window), and content is shed in a fixed
  order to stay under it. The goal (the task) is never dropped.
- Set `maxContextTokens` to your model's real context size (e.g. match
  llama.cpp's `--ctx-size`). A larger window means later/less compaction; a small
  one means aggressive, early compaction — the manager manufactures a bigger
  effective window for small local models.

A task-loop run prints `compactions: N` in its report only when memory compacted
(`N > 0`); the TUI status line shows a `⟲N` indicator while it happens.

### Pi-style compaction (`--pi-compact`)

`--pi-compact` (or `KLOO_PI_COMPACT=1`) replaces the structural fold above with
the model [Pi](https://github.com/badlogic/pi-mono) uses for context management.
It is **opt-in** — the structural fold stays the default.

- **Trigger**: absolute headroom, not a fraction — compaction starts when
  `contextTokens > contextWindow - reserveTokens` (`--compact-reserve-tokens`,
  default `16384`).
- **Cut point**: walk back from the newest turn accumulating tokens until
  `keepRecentTokens` (`--compact-keep-recent-tokens`, default `20000`). The cut
  never lands on a tool result, and when it splits a turn the split is recorded
  so the kept tail still starts with a user message.
- **Summary**: ONE non-streaming LLM call at temperature 0, prompted for a
  structured markdown summary — `## Goal`, `## Constraints`, `## Progress`,
  `## Key Decisions`, `## Next Steps`, `## Critical Context`, plus
  `<read-files>` / `<modified-files>` lists. The conversation is serialized as
  labelled text (`[User]:`, `[Assistant]:`, `[Assistant tool calls]:`,
  `[Tool result]:`, tool output capped at 2000 chars) so the model summarises
  rather than continues the conversation.
- **Repeated compaction** starts at the previous kept boundary and passes the
  previous summary and the cumulative read/modified file lists forward.
- **Usage accounting**: the summarization call's tokens are counted in the run's
  token totals.
- **Manual trigger**: `/compact` in the TUI arms one compaction on the next
  assembly, even below the threshold.
- **Overflow recovery**: an endpoint context-overflow (`errContextShrunk`) arms a
  compaction before the rebuilt request is sent.
- **Fail open**: a failed summarization call leaves the previous state intact and
  falls back to the structural shed order.

The two file lists and the summary live in the working memory for the run; the
structural fold's `compactions: N` counter and `⟲N` indicator still report it.

### The compaction distiller

The running summary has a budget of its own. When it overflows, kloo used to
**delete** its oldest entries — the only record of the early run. The distiller
instead hands those entries to a model and keeps the brief it writes back.

It is **on by default**, and by default it runs on the run's own model and
endpoint: nothing to configure, nothing provider-specific. Three properties bound
the cost:

- It runs at the **fold boundary**, not per turn (~3 calls in a long run).
  Rewriting the head of a prompt invalidates the prefix cache, so this is
  deliberately rare.
- It **fails open**. An error, a timeout or an empty reply costs nothing but the
  old behaviour: the entries are dropped exactly as before. A run never dies
  because its own bookkeeping call did.
- The brief is capped (`--distill-max-words`, default 220) and the request is
  plain chat completion — temperature 0, a `max_tokens`, no tools, no streaming
  — so any OpenAI-compatible server can serve it.

Routing it to a **second model** is opt-in:

```bash
# A second model on the same server (Ollama, vLLM, a multi-model llama-swap):
kloo --distill-model qwen3:32b "fix the failing test"

# A different service entirely, with its own endpoint and key from the profile:
kloo --provider local --distill-provider openrouter --distill-model cheap "…"

# Cheapest experiment first: a longer brief on the model you already run.
kloo --distill-max-words 400 "…"
```

`kloo doctor` prints what it resolved to, including whether a configured route
fell back:

```
distill: on, model=qwen-32b via provider openrouter endpoint=https://… api_key=own key (redacted) (max_words=400)
distill: on, own model + endpoint (max_words=built-in 220)
distill: off (the oldest summary entries are dropped, not rewritten)
```

Two cautions:

- **A second model on a single-GPU local server causes a swap.** Ollama,
  llama-swap and LM Studio load one model at a time, so pointing the distiller at
  another model on the *same* endpoint can evict your run's model at every fold.
  That is what `--distill-provider` / `--distill-endpoint` are for: a different
  *server*, not just a different model id. Leaving it unset is always safe.
- **This pass rewrites the run's own memory.** A model that invents a fact in a
  brief hands that fact to the agent as history. Set `KLOO_DISTILL_LOG` and read a
  few briefs against their inputs before trusting a new route.

### Window vs curator budget

`maxContextTokens` is **capacity** — what the model can hold.
`curatorBudgetTokens` is **appetite** — what kloo chooses to build each turn.

They used to be one field, which meant sizing the window correctly for a
large-context model also authorised an enormous repo map:

```
maxContextTokens 900000  →  usable 720000  →  repo map cap 252000 tokens, every turn
```

Now the map is budgeted from `curatorBudgetTokens` (clamped to the usable window),
so a big window raises the compaction trigger without raising per-turn cost. Below
the cap the arithmetic is unchanged, so small local models see no difference.

Rule of thumb: raise `maxContextTokens` to match your model; leave
`curatorBudgetTokens` alone unless the repo map is visibly too thin or too costly.

### Automatic window sizing

kloo fetches the endpoint's `/models` catalog once at startup and uses it to:

- **validate the model id** — an id the endpoint doesn't list **fails the run
  immediately**, with near-match suggestions, whenever the id demonstrably
  matters: the endpoint authenticates (every hosted provider rejects an unknown
  id) or lists more than one model (a real selector). Warning and continuing was
  worse than useless — the request went out anyway and came back a 400 seconds
  later, with the provider's error instead of kloo's suggestions.
  A single-model llama.cpp server serves one entry and ignores the model field, so
  there it warns and continues; `--strict-model` fails there too. An endpoint
  serving no catalog is unaffected.
- **size the window** from the advertised `context_length`, minus output headroom
  (20%, floored at 8192).

Not every endpoint reports `context_length` — self-hosted gateways often return
only `{id, object, created, owned_by}`. There is then nothing to auto-size from,
so the window falls back to the 8000-token built-in default and kloo **says so**:

```
kloo: glm-5.3-flash — this endpoint does not report context lengths for any model,
so the window fell back to the 8000-token default. If the model's real window is
larger, set --ctx (or maxContextTokens in your profile); otherwise kloo will
over-compact and lose context it did not need to.
```

That silence used to be expensive and invisible: on one measured run the same
task against the same model took **9 compactions** at the 8000 default and **0**
once the window was set by hand. The warning is suppressed when you set the
window yourself, or when it already resolved above the default.

Auto-sizing never shrinks a window and never overrides one you set deliberately
via `--ctx`, `KLOO_CONTEXT_TOKENS`, or a per-model profile entry. Cap it with
`KLOO_CTX_AUTO_CAP` when the server's real limit is below what the catalog claims.

### Token estimation

kloo has to size a prompt *before* sending it, and it does not ship a tokenizer —
the models it targets (Qwen, DeepSeek, Llama, whatever the local server has
loaded) do not share one, so bundling any single tokenizer would be confidently
wrong for most of them.

Instead the estimate is a heuristic corrected against ground truth. Measured
against a real tokenizer, the old flat chars/4 was off by:

| Content | Real chars/token | chars/4 error |
|---|---|---|
| Go source | 3.75 | -6% |
| Prose / markdown | 3.62 | -10% |
| `go.sum` (hashes) | 1.78 | **-55%** |

The -55% is the dangerous one: BPE cannot merge random strings, so hashes,
base64, UUIDs and lockfiles cost roughly a token per two characters. A budget
built on chars/4 overflows the server's real window.

Two corrections:

- **Entropy-aware base estimate.** Words that look like hashes — long, with dense
  character-class transitions or a high digit ratio — are charged at ~1.8
  chars/token. Ordinary identifiers and import paths are deliberately left alone;
  over-charging those would shrink the usable prompt on every turn.
- **Self-calibration.** Every response reports `prompt_tokens` for a prompt whose
  size kloo already knows, so the real chars-per-token ratio is measured rather
  than assumed. It is persisted per model in
  `{workspace}/.kloo/token-calibration.json`, so later runs — and `kloo tokens`,
  which never touches the network — start from a measurement.

`kloo tokens` says which it used:

```
approx_tokens: 10 (calibrated - 3.59 chars/token, measured on a previous run)
approx_tokens:  9 (estimated - uncalibrated, assuming 4.00 chars/token)
```

A run's `--json` reports `token_ratio` (what was measured) and
`token_estimate_error` (how wrong flat chars/4 would have been), omitted when the
endpoint reports no usage.

### Map position (`--map-position`)

The repo map is the single biggest block kloo sends, and it is re-sent every
turn. Where it sits decides how much of the prompt a provider can serve from
cache.

| | Behaviour |
|---|---|
| `pinned` (default) | Fixed index above the history, **content frozen** after the first turn. The whole prompt stays a cacheable prefix. |
| `tail` | After the conversation. Correct for *volatile* content — but a block at the end is displaced by every appended message, so the reusable prefix ends where the map used to sit. |
| `system` | Legacy, inside the system prompt. For an endpoint that rejects a non-leading system message. |

**Why both halves are needed.** A fixed position with volatile content
invalidates everything *below* the map. Stable content at the tail still *moves*.
Only a fixed index **and** frozen content keeps the prefix intact.

**What it costs.** Measured on a 30B local model through a logging proxy, the
same task run with each placement:

| | median per model call | completion tokens/call | reusable prefix |
|---|---|---|---|
| `tail` | **19.10s** | 199 | 36.8% |
| `pinned` | **2.66s** | 199 | 95.2% |

Generation is identical — the same 199 completion tokens per call. The whole
difference is prefill: ~22,000 tokens of map re-processed on **every** call, to
deliver a map that changed by a median of **2 lines** per turn. End to end that
was roughly **40% off total run time**.

If the convergence rails (`explore-stop`, `churn`, `budget-exceeded`) fire often,
this is worth checking first: a run can exhaust its budget re-processing the map
rather than because the model is stuck.

**If a frozen map goes stale** (the agent creates files the map never lists),
`KLOO_MAP_REFRESH=N` re-curates it every N turns. Each refresh costs one full
re-prefill, so N is the dial between freshness and speed. Dropping the map
entirely (`KLOO_NO_MAP=1`) is **not** a win either: token use *rises*, because
without a map the model explores more, which eats most of the saving.

### Prompt caching (`--prompt-cache`)

Most of kloo's token spend is prompt, re-sent every turn. Providers that support
prompt caching will serve a repeated **prefix** from cache if you ask them to — but
you have to ask, by marking a breakpoint on the last message you want cached.

`--prompt-cache` / `KLOO_PROMPT_CACHE` / profile `promptCache` chooses the mode:

| Mode | Behaviour |
|---|---|
| `auto` (default) | On **only** for a provider known to accept the marker; off for everything else. An endpoint that has never heard of the field is never sent it speculatively. |
| `on` | Force it. The escape hatch for a provider the allowlist does not know yet. |
| `off` | Never ask. |

`kloo doctor` prints the mode **and what it resolved to**, which is the line to check
when you expect cache hits and are not getting them:

```text
prompt_cache: auto (resolved=off)      ← endpoint not on the allowlist
prompt_cache: auto (resolved=on)       ← allowlisted provider
prompt_cache: off (resolved=off)       ← forced off
prompt_cache: on (resolved=on)         ← forced on
```

**Where the breakpoint goes.** On the last message of the stable prefix — below the
conversation and above the per-turn pins (the last verify result and the current
file, both regenerated every turn). A breakpoint any lower would cache content that
changes every turn, which caches nothing and spends the slot. With the default
`--map-position pinned` the repo map sits *above* the conversation and is frozen, so
it falls inside the cached prefix rather than below the breakpoint.

**If the provider rejects it.** kloo retries the request **once** without the marker,
prints one line, and stops asking for the rest of the run:

```text
prompt cache rejected by endpoint (http 400: …) — retried without it; prompt caching is off for the rest of this run
```

The run is never failed for this, and the memory is per-endpoint: another endpoint in
the same process keeps asking.

**Off means unchanged.** With caching resolved off — the default everywhere except an
allowlisted provider — the request body kloo sends is byte-for-byte what it sent
before this feature existed. That identity is pinned by a test against a golden
captured from a v0.16.7 binary.

**No claim is made here about how much caching saves.** That is a property of a
provider and has to be measured against one; see the note on measuring rather than
reasoning in the section below.

### Prompt caching and map placement

Hosted providers bill a re-sent prompt **prefix** at a large discount when it is
byte-identical to a previous request, and cache invalidation is a clean cut from
the first differing token.

The repo map is re-curated every turn, so it is the volatile part of the prompt.
`mapPosition: tail` puts it **after** the append-only conversation rather than in
the system prompt, so that a change to the map cuts only the map instead of
cutting above the whole history.

**How much this is worth depends on how large the map is relative to the prompt,
and it has not been measured on a large repo.** A four-file project produces a
~322-character map — about 0.2% of a 40k-token prompt — and a measured A/B on one
showed no difference between the two layouts:

```
  9 steps -> 0.34   (tail)      matched pair:
 11 steps -> 0.41   (system)      16 steps tail   = 0.76
 16 steps -> 0.76   (tail)        17 steps system = 0.74
 17 steps -> 0.74   (system)
```

Hit rate tracked **conversation length**, not placement. On a large codebase the
map runs to thousands of tokens and the argument should carry more weight, but
treat that as untested rather than established.

Set `mapPosition: system` to restore the old layout if an endpoint rejects a
non-leading system message.

When a provider reports cache accounting, `--json` includes it (figures below are
from a real 16-step run against `deepseek/deepseek-v4-flash`):

```json
{ "prompt_tokens": 59665, "cached_prompt_tokens": 45312, "cache_hit_rate": 0.76 }
```

The fields are omitted entirely when the provider reports nothing, which is the
normal case for a local server.

## When verify runs

The verify command is kloo's only success signal, and it used to run after **every**
step — including steps that only read a file and so could not possibly have changed
its result. Measurement across an 83-run benchmark found `verify_attempts >= steps`
in 78 of them: 1,023 full test-suite invocations, most of them re-checking a tree
nothing had touched.

kloo now runs verify only when a step **may have changed the tree** since the last
verify:

| Step | Verify runs? |
|---|---|
| `read_file`, `list_dir`, `read_dir`, `search`, `command_output`, `view_image`, `web_fetch` | no |
| `run_command` whose command only inspects (`go test`, `git diff`, `ls`) | no |
| `edit_file` / `write_file` that APPLIED | yes |
| `edit_file` / `write_file` that failed to apply | no — nothing changed |
| `run_command` that ran (including one KILLED by its timeout) | yes |
| any other tool, including an [MCP](mcp.md) tool under a name kloo does not know | yes |

The last row is deliberate: mutation is defined as the **complement** of read-only,
not as a list of edit tools. An unrecognised tool might have changed anything, so it
is treated as though it did. A miss costs one extra verify; the opposite mistake
costs a missed regression.

A command killed by its timeout also counts. `run_command` returns the output it
captured before the kill, so a half-finished `npm install` has already written to the
tree even though the call reports an error.

**`finish` always verifies, unconditionally.** That is what makes skipping safe: no
run is ever called successful on a verify that predates the last change. If something
outside kloo breaks the tree after the last green, the finish verify catches it and
the run reports `answered`, not `success`.

Nothing else changed. The verify command, its timeout, and the
[precheck/postcheck hooks](#verifier-hooks---precheck----postcheck) all behave
exactly as before — this governs *when* verify runs, never *what* it runs. The churn,
stall, repeated-verify and exploration rails all stop on the same turn they did
before; a skipped verify is neutral to them rather than being read as a pass.

You will see this in `--json` as `tool_counters.verify_attempts` being well below
`steps` on a read-heavy run, and in the transcript as the verify line no longer
appearing after steps that only read.

## Choosing and changing models

There are two ways to set the model: **at launch** (a flag or profile) and **live
in the TUI** (a slash command, no restart).

**At launch.** Point kloo at any OpenAI-compatible endpoint and name the model id:

```sh
kloo --endpoint https://openrouter.ai/api/v1 --model deepseek/deepseek-v4-flash
# or, with a named provider from your profile's `providers` block (endpoint + key):
kloo --provider openrouter --model deepseek/deepseek-v4-flash
```

The model id is sent to the endpoint **verbatim** — there is no per-provider alias
map; a provider just supplies the endpoint+key (see [`providers`](#providers--endpointkey)).
The per-step context window is read from the endpoint's `/v1/models` when it reports
one, otherwise `--ctx` / the bundled per-model default / the built-in default.

**Live in the TUI** — switch the model for the **next** submitted task without
restarting. As you type a command, a small filterable menu of the available slash
commands (`/model`, `/models`, `/add`, `/mode`) appears above the input — Up/Down to
move, Enter or Tab to complete the highlighted command (a no-argument command like
`/models` runs immediately on Enter), Esc to dismiss.

| Command | Behavior |
|---|---|
| `/models` | Lists live `/v1/models` rows from the current endpoint. Rows include context length when the endpoint reports it. A live fetch failure is shown in the transcript and does not crash the TUI. |
| `/model` | Opens the model picker overlay above the input. It lists the live `/v1/models` rows. Type to filter, use Up/Down to move, Enter to select, and Esc to cancel. While the picker is open, keystrokes go to the picker instead of the normal task input. |
| `/model <id>` | Switches directly to a raw model id on the same endpoint. Its context window is read from `/v1/models` when present; if the id is not in the live model list, kloo warns but still allows the switch. |
| `/reload` | Re-discovers skills and prompt templates and re-resolves the config/profile (provider, endpoint, key, model tuning, context, temperature, tool-format) from the current files for subsequent runs — no restart. Refreshes the system prompt's `<available_skills>` index; a malformed profile leaves everything as it was and says why. |

Examples:

```sh
# TUI launch: a provider supplies the endpoint+key, --model names the model.
kloo --provider openrouter --model deepseek/deepseek-v4-flash

# Inside the TUI:
/models
/model
/model qwen2.5-coder-32b-instruct
/provider openrouter                 # switch endpoint+key within the loaded profile
/profile ~/.kloo/bench-profiles.json # reload a DIFFERENT profiles.json for later runs
```

The status line and transcript report the selected model, and the next run
rebuilds the LLM client from the current endpoint/key/model. API keys are never
printed in `/models`, `/provider`, `/profile`, status files, JSON summaries, or error
messages.

`/provider <name>` switches the endpoint+key within the **currently loaded** profile;
`/profile <path>` reloads a **different** `profiles.json` and re-resolves the runtime
for subsequent runs (preserving your launch flags, never writing to disk, keeping the
current runtime if the file fails to load). `/reload` re-reads the **current** profile
plus the skill and prompt locations (same resolution as a fresh launch), so editing
`profiles.json` or dropping a `SKILL.md` / prompt `.md` while kloo is open takes
effect on the next run. See **[profiles.md](profiles.md)** for
copy-paste provider/model entries.

Live context lengths are used when available, otherwise the bundled per-model
default for the model id, before falling back to the built-in default.

## Thinking controls

`--no-think` and per-model profile `noThink` ask compatible OpenAI-style
backends to disable reasoning for kloo requests by setting:

```json
{ "reasoning_effort": "none" }
```

This is a **request-level hint** sent by kloo. Some local servers also need
server-side thinking disabled when the model/runtime otherwise emits only hidden
reasoning. For llama.cpp, start the server with:

```sh
llama-server ... --reasoning off --reasoning-budget 0
```

If a thinking model produces a long reasoning-only response with no usable content
or tool call, kloo stops with a recoverable error that suggests `--no-think` or a
larger output budget instead of silently spinning.

`--no-think` has CLI precedence and is preserved across runtime `/model` switches
in the TUI (a raw model switch never changes the thinking setting).

## Task Loop And Benchmark Output

Passing a task argument runs the autonomous loop non-interactively. Use `--json`
when a harness needs the final parseable result line:

```sh
kloo --json "fix the failing test"
```

At the end of the run, kloo prints one line:

```text
KLOO_RESULT_JSON {"model":"...","endpoint":"...","ctx":8000,"reason":"...","success":false,"steps":1,"tokens":123,"elapsed_seconds":1.23,"tokens_per_sec":100,"compactions":0,"verify":{"command":"npm run build","passed":false,"exit_code":1},"failure_code":"verify_failed","failure_detail":{"source":"verify","reason":"answered","class":"verify_failed","message":"FAIL"},"tool_counters":{"invalid_tool_calls":0,"repeated_read_file":0,"repeated_edits":0,"failed_edits":0,"no_op_edits":0,"verify_attempts":1,"tool_errors":0},"error":"...","transcript_tail":"..."}
```

The JSON shape is:

| Field | Meaning |
|---|---|
| `benchmark_mode` | Present and true when `--benchmark` was used. |
| `model`, `endpoint`, `ctx` | Model id, endpoint base URL, and per-step context window used for the run. |
| `reason`, `success` | Terminal report reason and whether it was a verified success. |
| `steps`, `tokens`, `elapsed_seconds`, `tokens_per_sec`, `compactions` | Run counters for benchmark comparison. |
| `verify` | Optional final verify command, pass flag, and exit code. |
| `error` | Optional report/model/validation error. Upstream model errors include endpoint/model and a bounded upstream body tail, not API keys. |
| `failure_code` | Stable automation category for non-success outcomes. Omitted on verified success. |
| `failure_detail` | Sparse redacted detail for the category: source, reason, class, tool, HTTP status, and bounded message when available. |
| `tool_counters` | Optional tool-quality counters: `invalid_tool_calls`, `repeated_read_file` (**diagnostic only** — it counts identical repeated `read_file` calls and never terminates a run; see [the repetition rail](#the-repetition-rail-and-repeated-reads)), `repeated_edits`, `failed_edits`, `no_op_edits`, `verify_attempts`, `tool_errors`, `off_scope_edits` (scope-denied writes + rejected scoped `run_command`), and `read_only_edits` (the read-only subset). Omitted when all zero, except benchmark mode includes the object even when all counters are zero. The human footer prints a compact `tool counters:` line when any are non-zero. |
| `rail_fires` | Optional tally of the soft recovery rails that fired this run (corrective injected, run continued), keyed by rail name (`confirm-finish`, `promise-to-act`, `repeated-call`, `explore`). Omitted when none fired. Most rails are one-shot per streak, but `repeated-call` fires **once per `repeatNudgeRounds` rounds** while a read-only call keeps repeating (it re-arms rather than latching), so a count above 1 is expected on a read spin — see [the repetition rail](#the-repetition-rail-and-repeated-reads). Lets a benchmark assert a run's self-corrections — e.g. that an acted multi-step run was rescued by exactly one `confirm-finish` nudge — instead of parsing the transcript. The human footer prints the same as a `rails:` line. |
| `tool_counters` | Optional tool-quality counters: `invalid_tool_calls`, `repeated_read_file`, `repeated_edits`, `failed_edits`, `no_op_edits`, `verify_attempts` (real verify runs — see [when verify runs](#when-verify-runs), so this is normally LESS than `steps`), `tool_errors`, `off_scope_edits` (scope-denied writes + rejected scoped `run_command`), and `read_only_edits` (the read-only subset). Omitted when all zero, except benchmark mode includes the object even when all counters are zero. The human footer prints a compact `tool counters:` line when any are non-zero. |
| `rail_fires` | Optional tally of the soft recovery rails that fired this run (corrective injected, run continued), keyed by rail name (`confirm-finish`, `promise-to-act`, `repeated-call`, `explore`). Omitted when none fired. Lets a benchmark assert a run's self-corrections — e.g. that an acted multi-step run was rescued by exactly one `confirm-finish` nudge — instead of parsing the transcript. The human footer prints the same as a `rails:` line. |
| `prechecks`, `postchecks` | Optional arrays of the [verifier-hook](#verifier-hooks---precheck----postcheck) gates attempted for the final verify — each `{command, passed, exit_code}`. Omitted when no hooks are configured. |
| `files_changed` | Changed-file accounting for the run: `{count, paths, rolled_back}` with workspace-relative paths, sorted. Present in `--json`/`--benchmark`; `count:0` with an empty list for a clean tree or a non-git workspace. `rolled_back:false` means the paths are the git working tree vs HEAD plus untracked — they are ON DISK. `rolled_back:true` means the run was [rolled back](convergence-rails.md#kloo_keep_work_on_fail1--do-not-delete-work-you-did-correctly) and the paths are the run's own record of the files it created or modified before the restore, so the work is NOT on disk. Without that distinction a stopped run reported `count:0` for files it had really written, and a harness read it as "the model never did the work". |
| `off_scope_edits` | Count of model writes (and scoped `run_command` calls) the scope policy denied this run — from the counter, not transcript scraping. Incremented even when no file changed. Mirrors `tool_counters.off_scope_edits`. |
| `off_scope_writes` | The DISTINCT paths a scope denial refused this run: `{distinct, allow, paths}`, where `paths` is `{path, class, tool, rule}` in first-denial order and `allow` is the allow list that was in force. `off_scope_edits` counts attempts; this names the files. Omitted when nothing was denied. The human footer prints the same paths plus a paste-able `--allow` that extends the run's existing allow list. |
| `correction_count` | Deterministic sum of all `rail_fires` values (total soft corrections). `rail_fires` itself is unchanged. |
| `final_reason` | The most specific terminal class for the run: `failure_detail.class` when a failure was classified, else `reason` (e.g. `success`). One field a harness can read instead of composing `reason` + `failure_code` + `failure_detail.class`. |
| `transcript_tail` | A short role-prefixed tail of the run transcript for diagnostics. |

`failure_code` values are a stable public automation contract:

| Code | Meaning |
|---|---|
| `verify_failed` | A final verify command ran and failed. |
| `unverified` | The model finished but no verify command was available. |
| `model_error` | Model transport, API, streaming, or retry-exhaustion failure. |
| `tool_call_invalid` | Malformed tool call, unknown tool, or invalid tool arguments. |
| `tool_error` | Non-edit tool dispatch error that materially affected the run. |
| `edit_failed` | Failed edit/write application or edit-failed churn. |
| `off_scope_edit` | A model write (or a scoped `run_command`) was denied by the [file scope](#file-scope---allow----deny----read-only) policy — `failure_detail.class` is `deny`/`outside_allow`/`read_only`/`run_command_disabled_for_scope`. Emitted for a `--stop-on off-scope-edit`/`read-only-edit` hard stop and for a non-stop run that ended calmly after a denial. |
| `precheck_failed` | A [precheck](#verifier-hooks---precheck----postcheck) hook failed, so verify never ran (`failure_detail.source:"precheck"`). |
| `postcheck_failed` | Verify passed but a [postcheck](#verifier-hooks---precheck----postcheck) hook failed, so the run is still non-success (`failure_detail.source:"postcheck"`). |
| `repetition_halt` | Repetition/exploration/no-progress halt, incl. a `--stop-on repeated-verify=N` stop (`failure_detail.class:"repeated_verify_failure"`). The repetition rail reaches this only for a repeated **mutating** call; a repeated read-only call is nudged instead, so `failure_detail.class:"repeated_read_file"` is **no longer emitted** (it existed up to v0.16.7) — a never-recovering read spin ends via the exploration rail or a budget instead. |
| `context_too_small` | Configured context window cannot fit the irreducible prompt. |
| `json_invalid` | `--json-only` rejected the final answer. |
| `budget_exceeded` | Step/token/wall-clock budget stopped the run. |
| `interrupted` | User/context cancellation. |
| `config_error` | Config/profile/CLI setup failed before a run. |
| `internal_error` | Unexpected setup, dependency, marshal, or nil-report error. |
| `answered` | Calm prose answer with no better failure category. |

`--benchmark` implies `--json` and maps the final `failure_code` to stable process
exit codes:

| Exit | Meaning |
|---:|---|
| 0 | Verified success. |
| 10 | `verify_failed`, `unverified`, `precheck_failed`, or `postcheck_failed` (verify-family gate). |
| 11 | `model_error`. |
| 12 | `tool_call_invalid` or `tool_error`. |
| 13 | `context_too_small`. |
| 14 | `repetition_halt` or `edit_failed`. |
| 15 | `json_invalid`. |
| 16 | `budget_exceeded`. |
| 17 | `config_error` or CLI/profile usage error. |
| 18 | `interrupted`. |
| 19 | `internal_error`. |
| 20 | `answered`. |
| 21 | `off_scope_edit` (scope/read-only denial or scoped-shell rejection). |

`--json-only` is useful when a benchmark expects the final assistant answer to be
machine-readable:

```sh
kloo --json --json-only "return a JSON object with the diagnosis"
```

The final assistant answer must be exactly one JSON value after trimming
whitespace: an object, array, string, number, boolean, or `null`. Prose, Markdown
fences, and extra trailing text are rejected with a recoverable error. If the run
fails before producing a final assistant answer, for example because the endpoint
is unreachable, kloo preserves the original model-call error with endpoint/model
diagnostics instead of replacing it with a JSON-only validation error.

For visible TUI runs, `--status-file <path>` writes the same JSON object without
the `KLOO_RESULT_JSON` prefix after each run completes:

```sh
kloo --status-file /tmp/kloo-result.json
```

The write uses the normal OS path permissions and errors. A failure such as a
missing directory or permission denial is reported visibly in the TUI; the run
itself still completes.

### JSON event stream (`--events` / `--mode json`)

`--json` prints ONE line at the end of a run. `--events` (or the Pi-compatible
spelling `--mode json`) instead prints a **JSONL event stream** as the run
progresses — one JSON object per line, with no human log interleaved:

```sh
kloo --events "fix the failing test" | jq -c 'select(.type=="tool_call")'
kloo --mode json "fix the failing test" | jq -c 'select(.type=="result")'
```

The first line is always the `session` header and the last is always the
`result`; every line in between is one event. The event types are:

| `type` | When | Key fields |
|---|---|---|
| `session` | Once, first | `version`, `model`, `endpoint`, `task`, `ctx` |
| `step` | Each loop step | `step`, `max_steps`, `tokens`, `max_tokens` |
| `message` | One settled assistant turn (before its tool call, or the terminal `finish` reply) | `step`, `role`, `content`, `reasoning` |
| `tool_call` | Before a tool is dispatched | `step`, `tool`, `args` |
| `tool_result` | After dispatch | `step`, `tool`, `output`, `stderr`, `exit_code`, `timed_out`, `error` |
| `retry` | A transient model-call failure is about to be retried | `attempt`, `max_retries`, `wait_ms`, `error` |
| `subagent` | A delegated child finishes | `steps`, `reason`, `error` |
| `result` | Once, last | `result`: `{reason, success, steps, tokens, elapsed_seconds, summary, failure_code, error}` |

Every event carries `type` and a UTC `time` (`RFC3339Nano`). `step` is the
1-based loop step the event belongs to (absent on the `session` and `result`
lines). The `result` payload is built from the same summary `--json` prints, so
a stream consumer and a `KLOO_RESULT_JSON` consumer see the same verdict.

The stream is a view of the loop's existing hooks (the same ones the human log
and the TUI use), so it cannot drift from what the run actually did. It is
headless-only: a run with no task argument still opens the TUI. `--events` and
`--json` are independent — `--json` still adds its `KLOO_RESULT_JSON` line at
the end, and `--events` still emits the `result` event.

```jsonl
{"type":"session","time":"...","version":"kloo 0.1.0","model":"qwen2.5-coder","endpoint":"http://localhost:8080/v1","task":"fix the failing test","ctx":8000}
{"type":"step","time":"...","step":1,"max_steps":40,"max_tokens":200000}
{"type":"message","time":"...","step":1,"role":"assistant"}
{"type":"tool_call","time":"...","step":1,"tool":"read_file","args":{"path":"app.go"}}
{"type":"tool_result","time":"...","step":1,"tool":"read_file","output":"package app\n..."}
{"type":"result","time":"...","step":2,"result":{"reason":"success","success":true,"steps":2,"tokens":412,"elapsed_seconds":1.2,"summary":"fixed"}}
```

## Project instructions (`AGENTS.md`)

> Looking for **skills** (`SKILL.md`, `/skill:<name>`, `/skills`)? Those are
> opt-in per task and live in [skills.md](skills.md). `AGENTS.md` is the always-on
> rulebook; a skill is a procedure the model loads only when the task calls for it.

If your repo has an **`AGENTS.md`** (the open agent-instructions convention), kloo
loads it into the **system prompt** and applies it **every turn**. Unlike a file you
`read_file`, the system prompt is never compacted — so `AGENTS.md` content is
*pinned*: the model can't "forget" it on a long run. kloo looks in the **launch
directory and each immediate subdirectory** (skipping `node_modules`, `dist`,
`build`, `www`, … and dot-dirs), so a project that lives in `./myApp` still has its
rules applied. All discovered files are stacked and labelled with their path.

### `@import` — pull in other files

An `AGENTS.md` can pull another file's content in, pinned the same way, with an
import directive on its own line:

```md
# AGENTS.md
Follow the shared conventions:
@import lokal/agents/common/conventions/ui.md
@import lokal/agents/common/conventions/api.md
```

- **Syntax.** `@import <path>` (the rest of the line is the path), or a bare
  `@<path>` when the path is a single token and looks like a path (contains `/` or
  `.`). A bare non-path-like word on its own line (e.g. `@channel`) is left as prose.
- **Paths with spaces.** Use the explicit form, or quote the path:
  `@import "my docs/ui rules.md"`, `@import 'my docs/ui rules.md'`, or bare
  `@"my docs/ui rules.md"`.
- **Resolution.** Relative to the importing `AGENTS.md`'s own directory (or an
  absolute path). The content is expanded **in place**, labelled `### imported: <path>`.
- **Not recursive.** An imported file's own `@lines` stay literal — this sidesteps
  cycles. (Import the files you need directly from `AGENTS.md`.)
- **Jailed by default.** A path is read only if it resolves **inside the workspace**;
  one that escapes is skipped with a log line — unless its directory is whitelisted
  with `--allowed-dirs` (below).
- A missing/empty/oversize import is skipped (logged), never fatal. Each import is
  read up to 256 KiB; the total instructions budget still applies (below).

### `--allowed-dirs` — import from outside the workspace

When the file you want to import lives **outside** the workspace (e.g. a shared
convention library beside the project, not under it), whitelist its directory:

```bash
# launched inside the project; conventions are a sibling tree
kloo --allowed-dirs ../../../lokal/agents/common/conventions
```

with, in the project's `AGENTS.md`:

```md
@import ../../../lokal/agents/common/conventions/ui.md
```

- **Syntax.** Repeatable or comma-separated:
  `--allowed-dirs a,b` or `--allowed-dirs a --allowed-dirs b`. Each entry is a
  **directory** (any import resolving inside it, or a subdir, is permitted).
- Relative paths resolve against the launch cwd; absolute paths work too; symlinks
  are resolved before the containment check.
- A directory whose path contains a comma must use the **repeated-flag** form (the
  comma form splits on `,`); a path with spaces needs shell quoting.
- This is **read-only and load-time only**: it widens `@import` resolution, never
  the model's `read_file`/`edit_file`/`run_command`, which stay jailed to the
  workspace.

> Tip: if you launch kloo at a parent that already contains the shared tree (e.g. a
> monorepo root), the conventions are *inside* the workspace and you don't need
> `--allowed-dirs` at all — just `@import path/under/the/workspace.md`.

### Instructions budget

The pinned `AGENTS.md` block (including any `@import`-ed content) is re-sent on
**every** turn and never compacted, so it's deliberately bounded: **~3% of the
context window** (`maxContextTokens`), clamped to a **16 KiB floor** (so small
models keep a usable minimum) and a **64 KiB ceiling** (so a huge window can't pin a
giant rulebook every turn). Past the budget, the instructions are truncated with a
`…[truncated]` marker. On an 8k window that's the 16 KiB floor; on a 256k+ window
it's the 64 KiB ceiling.

## Bundled per-model defaults

kloo ships an **in-binary table of known-good defaults** for common coding models,
so a recognised model "just works" without a hand-written profile. Matching is by
**model-id substring**, case-insensitive, evaluated in declared order — **first
match wins** (so a specific key like `deepseek-coder` is tested before the
`deepseek` family key). A match seeds `toolFormat`, `temperature`, and
`maxContextTokens`.

This layer sits **below your profile** in the precedence chain (`flags > env >
profile > bundled defaults > built-in defaults`): the bundled values overwrite
only the flat built-in defaults, and **anything you set in your profile, env, or a
flag still wins**. A model that matches **no** row keeps the built-in defaults —
unchanged.

| Model (matched substring) | `toolFormat` | `temperature` | `maxContextTokens` |
|---|---|---|---|
| Qwen2.5-Coder (`qwen2.5-coder`, 7B/14B/32B) | `native` | `0.1` | `24576` |
| Qwen3-Coder-30B-A3B (`qwen3-coder`) | `native` | `0.1` | `32768` |
| Devstral-Small-2-24B (`devstral`) | `native` | `0.15` | `32768` |
| DeepSeek-Coder (`deepseek-coder`) | `native` | `0.1` | `16384` |
| DeepSeek v3 / chat (`deepseek`) | `native` | `0.1` | `32768` |
| _any unmatched model_ (generic fallback) | `native` | `0.1` | `8000` |

The generic fallback is pinned **equal to the built-in defaults**, so an unmatched
model is byte-for-byte unchanged.

> **`maxContextTokens` here is the curator's per-step budget, not the model's raw
> window.** The seeded values reflect each model's real context size *ordinally*
> (a bigger window gets a bigger budget) while staying **bounded** — pouring a
> model's full 128K/256K window into the per-step curator would blow memory. Set
> `maxContextTokens` in your profile to your model's real window if you want a
> larger (or smaller) per-step budget.

The table is the source of truth in `internal/config/model_defaults.go`.

## Profile file

Optional. Default location `~/.config/kloo/profiles.json` (or
`$XDG_CONFIG_HOME/kloo/profiles.json`). A **missing** file is not an error —
defaults apply. A malformed file is an error.

Common sections, all optional:

- **Per-model entries** (keyed by model name) — overrides applied when that model
  is the resolved model.
- **`efforts`** — per-tier budget overrides applied to the built-in tier before the
  env/flag layers.
- **`providers`**, **`mcpServers`**, **`mcp`**, and **`memory`** — reserved
  top-level integration/config blocks, never model names.
- **`skills`** — a top-level list of extra skill paths (array or comma-separated
  string), same as `--skills`/`KLOO_SKILLS` but the lowest-precedence rung. See
  [skills.md](skills.md).
- **`prompts`** — a top-level list of extra prompt-template paths (array or
  comma-separated string), same as `--prompts`/`KLOO_PROMPTS` but the
  lowest-precedence rung. See [prompts.md](prompts.md).

```jsonc
{
  // per-model overrides (key = model name as passed to --model / KLOO_MODEL)
  "qwen2.5-coder": {
    "toolFormat": "native",        // "" (auto) | "auto" | "native" | "trained" | "xml"
    "temperature": 0.2,
    "fewShotPath": "/path/to/fewshot.txt",  // optional gold examples for the system prompt
    "maxContextTokens": 8000,
    "maxTokens": 200000,
    "maxWallClockSeconds": 600,
    "churnRounds": 3,
    "repeatNudgeRounds": 3,        // 0 / omitted ⇒ built-in default 3
    "repeatAbortRounds": 12,       // mutating calls only; 0 / omitted ⇒ built-in default 6
    "promptCache": "auto",         // "auto" | "on" | "off"
    "llmMaxRetries": 2,
    "llmRetryCodes": [408, 429, 500, 502, 503, 504],
    "llmRetryBaseDelay": "2s",
    "llmRetryMaxDelay": "30s",
    "llmColdLoadTimeout": "2m",
    "llmStreamIdleTimeout": "5m",
    "verifyTimeout": "15m",         // raise when the GATE is slow (cold build); 5m default
    "noThink": true,                // ask compatible backends to disable reasoning
    "noChatGate": true              // skip the interactive conversational gate
  },
  "deepseek/deepseek-v4-flash": {
    "toolFormat": "native",
    "temperature": 0.1
  },

  // per-tier budget overrides (adjust a built-in effort tier)
  "efforts": {
    "heavy": {
      "maxSteps": 120,
      "churnRounds": 15,
      "maxTokens": 800000,
      "maxWallClockSeconds": 3600
    }
  }
}
```

Reserved top-level `memory` config enables optional MCP recall/store lifecycle
hooks around task runs:

```jsonc
{
  "skills": ["~/team-skills/pdf-tools", "/opt/skills/deploy"],
  "mcpServers": {
    "memory": {"command": "mempalace-mcp", "expose": ["recall", "store"]}
  },
  "memory": {
    "enabled": true,
    "server": "memory",
    "recallTool": "recall",
    "storeTool": "store",
    "maxRecallBytes": 4096,
    "storeOnFailure": true
  }
}
```

Per-model fields: `toolFormat`, `temperature`, `fewShotPath`, `maxContextTokens`,
`maxTokens`, `maxWallClockSeconds`, `churnRounds`, `repeatNudgeRounds`,
`repeatAbortRounds`, `llmMaxRetries`,
`maxTokens`, `maxWallClockSeconds`, `churnRounds`, `promptCache`, `llmMaxRetries`,
`llmRetryCodes`, `llmRetryBaseDelay`, `llmRetryMaxDelay`,
`llmColdLoadTimeout`, `llmStreamIdleTimeout`, `verifyTimeout`, `noThink`,
`runTokenBudget`.
Per-tier (`efforts`) fields: `maxSteps`, `churnRounds`, `maxTokens`,
`maxWallClockSeconds` (budgets only — no model).

**`toolFormat` accepted values:** `""` (unset → auto-select) · `"auto"` (an
explicit alias for unset/auto-select — **safe, never crashes a run**) · `"native"`
(native function-calling) · `"trained"` (the model's trained tool-call format, via
the native path) · `"xml"` (XML fallback, forced even on a tool-capable endpoint).
With `""`/`"auto"`, kloo picks native FC when the endpoint advertises tools, else
XML. Any other value (e.g. `"yaml"`) is rejected.

### `providers` — endpoint+key

A reserved top-level key, **`providers`**, decouples *where you send a request*
(endpoint + bearer key) from *which model* you ask for. The same model is served
by many providers (OpenRouter, Together, Fireworks, the direct vendor API…), so a
provider is just a named endpoint+key; the model is an independent axis.

Each entry is a provider you name (e.g. `or` for OpenRouter), holding only an
`endpoint` and an `apiKey`. You select one with `--provider <name>` /
`KLOO_PROVIDER`, and name the model with `--model <id>` (used verbatim — there is
no per-provider alias map):

```jsonc
{
  "providers": {
    "or": {
      "endpoint": "https://openrouter.ai/api/v1",
      "apiKey": "${OPENROUTER_API_KEY}"    // ${VAR}/~ expanded — never inline the raw secret
    },
    "together": {
      "endpoint": "https://api.together.xyz/v1",
      "apiKey": "${TOGETHER_API_KEY}"
    }
  }
}
```

```sh
kloo --provider or       --model deepseek/deepseek-v4-flash       # → OpenRouter
kloo --provider together --model deepseek-ai/DeepSeek-V4-Flash    # → Together
```

The model id is passed straight through to the endpoint; you can also switch it at
runtime with the `/model` command, and the context window is read from
`/v1/models` (overridable with `--ctx`). Notes:

- **Precedence is unchanged:** a provider sets endpoint/key at the *profile*
  layer, so `KLOO_ENDPOINT`/`KLOO_API_KEY` and `--endpoint` still override it
  (`flags > env > profile > defaults`). `KLOO_API_KEY` overrides a provider's key;
  the `OPENAI_API_KEY` fallback only applies when nothing else set a key.
- **`apiKey` is `expandValue`'d** (`${ENV_VAR}` / leading `~`), exactly like
  `mcpServers` headers — keep real secrets out of the committed file.
- **An unknown `--provider` is a hard error** (not a silent fallback).

Per-model tuning (`toolFormat`, `temperature`, `fewShotPath`, `maxContextTokens`,
…) still comes from the legacy top-level model-keyed entries, keyed by the model
id; these work with or without a `--provider`.

### `mcpServers` — external MCP tool servers

A third optional, reserved top-level key, **`mcpServers`**, declares external
[MCP](mcp.md) servers whose tools kloo consumes as builtins. Each entry is either a
stdio server (`command` + optional `args`/`env`) or an HTTP server (`url` +
optional HTTP-only `headers`), with an `exposeMode` (`curated`\|`lazy`\|`all`)
controlling how many of its tools enter the model's window. An optional sibling
`mcp` object holds the global cap (`maxExposedTools`, default 16).

```jsonc
{
  "mcpServers": {
    "mempalace": { "command": "mempalace-mcp", "args": ["--db", "~/.mempalace"],
                   "exposeMode": "curated", "expose": ["recall", "remember"] },
    "docs":      { "url": "https://mcp.example.com/mcp",
                   "headers": { "Authorization": "Bearer ${MCP_TOKEN}" },
                   "exposeMode": "lazy" }
  },
  "mcp": { "maxExposedTools": 16 }
}
```

`mcpServers` follows the same precedence as everything else (it's a profile-layer
block); the global on/off switch is `--no-mcp` / `KLOO_MCP` above it. Because kloo
**launches** the `command`/`args`/`env` you put here, MCP tools run outside the
workspace sandbox and your profile file is a trust root. Header values receive the
same `~` / `$VAR` expansion as stdio values, so prefer `${MCP_TOKEN}`-style
references instead of inline secrets; kloo never logs header values. The **full
reference, including the security model, curated-vs-lazy guidance, static header
auth details, and troubleshooting, is in [mcp.md](mcp.md)**.

See **[setup.md](setup.md)** for prerequisites and the local/hosted endpoint
recipes.
