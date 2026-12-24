# kloo TUI — Claude-Code-style experience

This document describes the interactive TUI as delivered by the *tui-claude*
plan: a correct **live token counter**, a centralized **colour theme** with real
visual hierarchy, **progress reframed** as continuous activity, and airy polish.

The autonomous loop itself (its state machine, churn/effort tiers, budgets, and
tool adapters) is unchanged — the TUI only **reads** those signals and renders
them. Launch the TUI by running `kloo` with no task argument.

## At a glance

```
┌ kloo v0.2.0  qwen2.5-coder · medium     step 18/500 · 14.4k tok · auto ┐
└────────────────────────────────────────────────────────────────────────┘

  … transcript (scroll: wheel / PgUp · PgDn) — assistant prose, tool cards, diffs …

  ⠹ Moonwalking…  editing src/app/app.ts · 12s · 14.4k tok · esc to interrupt
```

The header leads with the build version (`kloo v0.2.0`), so you can always see
which kloo you're running. A plain `go build` / `make binary` shows `kloo dev`;
release binaries are stamped with their semver by goreleaser. (`kloo --version`
prints the full `version (commit, date)` line.)

## 1. Live token counter

Previously the token total was always `0` on the streaming path (the path the
TUI always uses). Two defects caused it; both are fixed:

- **The request now opts into usage.** `llm.ChatRequest` carries an optional
  `StreamOptions{IncludeUsage bool}` field, serialized as
  `stream_options.include_usage`. `Client.Stream` sets it to `true` (unless the
  caller already set its own options); `Complete` never sets it, so
  non-streaming requests serialize byte-identically to before.
  Under the OpenAI/llama.cpp streaming protocol a server only emits the final
  `usage` chunk when the client opts in this way.
- **The response now keeps usage.** The SSE reader parses the final
  `usage`-bearing chunk (which carries `choices: []` and a populated `usage`)
  and accumulates it into the returned `ChatResponse.Usage`.

### Estimate fallback

Some OpenAI-compatible endpoints ignore `include_usage` and still report no
usage. To keep the counter from freezing at zero, `internal/agent` substitutes a
**client-side estimate** *only when a turn reports `TotalTokens == 0`*:

- Real server usage is authoritative and is always used when present.
- The estimate is computed at the loop's result seam from the turn's prompt +
  completion text (including tool-call names/arguments) via the project's
  existing `repomap.ApproxTokens` heuristic.
- This computes a *number* only — the loop's decision logic (`Budget.AddTokens`,
  step/budget gating) is untouched; the fix only makes the number truthful.

The result is a non-zero, monotonically non-decreasing total that surfaces in
both the header and the thinking line.

## 2. Colour theme & degrade

All TUI colour lives in a single file, `internal/tui/theme.go` — the one place a
`lipgloss.Color` literal is written (a test guards that no other file in the
package constructs one). Callers reference **semantic styles**, not raw colours:

| Style | Colour | Used for |
|---|---|---|
| `accent` | pink/magenta (212) | brand accent, thinking verb, headings |
| `success` | green (2) | added diff lines, pass markers, inline code |
| `danger` | red (1) | removed diff lines, fail markers, error border |
| `warning` | amber (3) | attention/report border |
| `muted` | dim grey (244) | secondary text (paths, commands, metadata) |

Each tool also has a card accent + glyph (e.g. `run_command` → `⌘`,
`edit_file` → `✎`, `read_file` → `👁`, verify → `✓`); unknown tools fall back to
a muted bullet.

### `NO_COLOR` / non-TTY degrade

Colour resolves through the active `termenv` profile, so degrade is automatic.
At startup `kloo` forces the **ascii** profile (no ANSI escapes) when either:

- the `NO_COLOR` environment variable is present (any value, per
  [no-color.org](https://no-color.org)), or
- stdout is not a TTY (piped or redirected).

Layout and glyphs stay intact; only colour is dropped. Markdown markers strip to
plain text in this mode, which also keeps the golden-frame tests deterministic.

## 3. Transcript hierarchy

The transcript renders distinct, colour-coded surfaces instead of flat text.

### Tool cards
Each tool call becomes a bordered card with a chip header — the tool's glyph +
name in its accent colour — followed by dim secondary text (the path, command,
or one-line summary).

### Diff cards (`edit_file`)
A `✎ <path>` header in the edit accent, then the SEARCH/REPLACE blocks rendered
as a diff: red `- ` removed lines, green `+ ` added lines, with a dim rule
between consecutive hunks. An empty SEARCH is the new-file form (all `+`). The
raw fence/markers are never shown — only the clean diff.

### Command output (`run_command`)
A `⌘ run_command` chip, the dim command, and a coloured result marker:
green `exit 0 ✓` on success, red `exit N ✗` on failure (with a red border tint).
On failure a few dim stderr lines follow, **truncated** after 4 lines with a
`… +K more lines  ctrl+o to expand` hint. Press **`Ctrl-O`** to toggle the full
output.

### Scrolling the transcript
The transcript is a scrollable viewport: **mouse wheel** or **`PgUp`/`PgDn`** move
through history. Auto-scroll is **sticky-bottom** — new output follows the tail
only while you're already at the bottom; scroll up to read earlier turns and kloo
won't yank you back down.

### Copying text
**`Ctrl-Y`** (or the **`/copy`** slash command — same path) copies the **last
assistant reply** to the system clipboard via OSC 52
(no external tool, works over SSH; needs a terminal that honours OSC 52 — kitty,
iTerm2, WezTerm, Alacritty, recent VTE, tmux with `set-clipboard on`). With no
assistant reply yet, both say `nothing to copy yet`. For arbitrary
selections, or where OSC 52 isn't supported, hold **`Shift`** while click-dragging:
that bypasses kloo's mouse capture (which the wheel-scroll needs) and uses the
terminal's native selection + copy.

### Command history
**`Up`** recalls previously submitted lines (tasks and slash commands) from the
newest backwards; **`Down`** walks forward again, and past the newest restores
what you had typed before browsing. Consecutive duplicates are collapsed and the
history is bounded (200 entries). While the slash-command menu is open, `Up`/`Down`
navigate the menu instead — the menu always wins.

### Pasting an image
**`Ctrl-V`** attaches the image on your system clipboard to the next message. It
needs its own key because a terminal sends **no paste event at all** when the
clipboard holds a PNG — there is nothing for kloo to intercept, so kloo reads the
clipboard itself via `wl-paste` (Wayland), `xclip`/`xsel` (X11) or `pngpaste`
(macOS). If none is installed, or the clipboard holds no image, kloo says so
rather than doing nothing.

Two other routes work through ordinary paste: **dragging an image file** onto the
terminal (which pastes its path) and pasting a `data:image/…;base64,…` URL.

The input shows a short placeholder — `[#1 image png 410.2k]` — and that
placeholder *is* the attachment: delete it and the image isn't sent. On submit the
placeholder is stripped from your prompt and the image travels as an OpenAI
**`image_url` content part** on the task message, never as text. That distinction
is the whole feature: a data URL pasted into the prompt would be ~1.4 MiB of
base64 that the model reads as noise, the tokenizer charges for, and the working
set re-sends on **every turn**. As a content part it rides on the task message
alone. Attachments are per-submission and are cleared when the run starts; images
are capped at 5 MiB of base64, and anything larger is refused out loud.

The model has to be vision-capable. kloo can't know that in advance — it sends
the part and lets the endpoint answer, so a text-only model's complaint reaches
you verbatim rather than being guessed at.

### One answer, shown once

A prose answer is streamed into the transcript as the assistant item. Two guards
keep the same reply from appearing several times when the model answers in prose
with no tool call (the "here is what I found" ×5 report):

- **No malformed-call re-prompt for clean prose.** A prose reply is a
  conversational answer, not a botched tool call, so the loop accepts it as
  `ErrNoToolCall` on the first prose turn instead of re-asking with the
  "respond with exactly ONE tool_call" corrective (which re-streamed the same
  answer on every retry).
- **A repeated answer stops the nudges.** The promise / confirm-finish /
  no-edit-finish rails still get their one shot, but if the model just repeats
  the same answer (normalized text compare), the loop stops nudging and accepts
  it as `answered` — and the stop report drops its `Summary` when it equals the
  already-streamed assistant item, so the reply is rendered once, not again
  under the report.

### Assistant prose (light markdown)
Assistant text is run through a hand-rolled *light* markdown styler (not
glamour/CommonMark): `#`/`##`/`###` headers, `-`/`*` bullets, inline `**bold**`,
and inline `` `code` ``. Wrapping happens on plain text before styling so ANSI
escapes are never split mid-sequence. An unterminated inline marker (common
mid-stream) degrades to literal text rather than producing a dangling style.

## 4. Progress reframe

The header **leads** with the durable context — `kloo · model · effort` and the
live token total — and **demotes** `step N/max` to a dim secondary field. The
mechanical step index is no longer the primary signal.

The animated **thinking line** is the primary in-flight signal:

```
⠹ Moonwalking…  editing src/app/app.ts · 12s · 14.4k tok · esc to interrupt
```

- a rotating whimsical verb (changes every ~3s) + braille spinner,
- a compact **lead** segment: once the agent has spoken, its latest finalized
  prose (condensed to one line, clipped to fit the width) as progress detail;
  before that (or while a tool is running), the **activity** phrase derived from
  the current tool (e.g. *editing `<file>`*, *running `<cmd>`*, *reading `<path>`*).
  Both are display-only, sourced TUI-side, with no loop signal or
  `internal/agent` change,
- elapsed seconds, the live token total, and the interrupt hint.

The line self-terminates when a run ends.

## 5. Active-run layout

While a run is in flight, kloo pins compact panels between the transcript and
the thinking line so you can follow the run without scrolling:

```
… transcript (scrollable) …
┌ ✎ internal/tools/scope.go ┐   ← the transcript card: the ONE display of the edit
└ ─ old / + new ─────────────┘
┌ ⌘ run_command  go test ./internal/tools  exit 1 ✗ ┐
└ FAIL ─────────────────────────────────────────────┘
Latest: add per-file scope enforcement without weakening the workspace jail
⠋ Cooking…  running go test ./internal/tools · 12s · 14.4k tok · esc to interrupt
> ▏
```

- **Latest** — the anchor is the **user's latest request**, condensed to one line and
  kept above the input for the whole run. It answers "what am I waiting for?": the
  agent's last thinking/prose line ("I'll start by reading…") is progress detail and
  is shown on the thinking line below, never as the anchor.
- **Activity log** — transient notices (e.g. a model-call retry: `✓` done / `→`
  running / `✗` fail), a compact glance. Tool usage is **not** folded into it: each
  tool is shown once, as its transcript card, so the command/edit is not repeated
  twice above the spinner.

The panels appear only during a run and vanish at the stop report, so the idle layout
is unchanged. They respect `NO_COLOR`/non-TTY degrade and the existing
mouse/PgUp/PgDn scrollback, and the viewport shrinks to keep the header, input, and
hint from overlapping even at 80×24.

## 6. Switching model runtime live

- `/model` / `/models` — pick or list models (via the endpoint's `/v1/models`).
- `/provider <name>` — switch endpoint + key to another provider **within the loaded
  profile** for the next run.
- `/profile <path>` — **reload a different `profiles.json`** and re-resolve the model
  runtime (provider/endpoint/key/model tuning/context/temperature/tool-format) for
  subsequent runs. It never writes to disk, preserves your launch flags, keeps the
  current runtime if the file fails to load, and prints a redacted confirmation
  (never the API key). See **[profiles.md](profiles.md)**.
- `/reload` — **re-discover skills and prompt templates and re-resolve the config**
  for subsequent runs, without restarting kloo. It re-scans the skill and prompt
  locations (including any `--skills` / `--prompts` paths), re-resolves the
  runtime from the current profile + env + launch flags, and refreshes the
  `<available_skills>` index in the system prompt so the next run advertises what
  `/skills` now lists. A skill or template added or edited while kloo is open is
  picked up; one deleted since launch disappears from `/skills`, `/prompts`, the
  slash menu and the prompt. A failed reload (e.g. a malformed `profiles.json`)
  leaves the current skills, prompts and runtime intact and says why. `/reload`
  also re-reads the [project trust](skills.md#project-trust) decision: a project
  trusted since launch (the trust prompt's `y`, or `kloo trust` in another
  terminal) loads its project skills and prompts on the next `/reload`, and a
  project still untrusted with resources withheld re-asks `trust this project?`.
- **Project trust prompt.** Launching in a project that has project skills or
  prompt templates and is not trusted shows `trust this project? [y/n]` in the
  transcript. `y` saves the directory to `~/.kloo/settings.json` (then `/reload`
  loads the resources); `n` keeps them unloaded for the session. `--trust` or a
  saved entry skips the question. Other keys are ignored while the question is
  pending. See **[skills.md](skills.md#project-trust)**.
- `/export [path]` — **write the current session** as JSONL (default) or HTML
  and print the path written. The format is inferred from the path extension
  (`.html`/`.htm` ⇒ HTML, anything else ⇒ JSONL); with no path it goes to
  `{workspace}/.kloo/exports/<label>.<ext>` (under the self-ignored `.kloo`
  dir). See **[sessions.md](sessions.md#exporting-a-session)**.
- `/clone`, `/fork [n]` — branch the conversation: `/clone` duplicates the
  session; `/fork` creates a new session from an earlier user message (drops
  everything after it). The original is untouched; the new session becomes the
  current one. See **[sessions.md](sessions.md#branching-clone-and-fork)**.
- `/new` — **start a fresh session** without restarting kloo (Pi parity; the
  in-session counterpart of `kloo --new`): new id, empty transcript and empty
  model-facing carry, the visible conversation cleared back to the splash. The
  next task is the first turn of a new conversation; the session you left stays
  on disk and is still resumable with `kloo --resume <label>`. Refused while a
  run is active. See **[sessions.md](sessions.md#starting-fresh-new)**.
- `/tree [n | id | name | parent | child]` — list the session lineage recorded
  by `/clone` and `/fork` (parent/children, fork points, the current session
  marked) and switch to a related session: `/tree <n>` picks the depth-first
  position in the printed list, `/tree parent` and `/tree child` step along the
  lineage (`child` is the first child in the list), and an id or `/rename` name
  selects directly. The listing is rooted at the family's common ancestor, so
  sibling branches are visible and reachable from any leaf. Switching replaces the
  visible transcript with the selected session's and resets the status
  counters; it is refused while a run is active. See
  **[sessions.md](sessions.md#session-tree-tree)**.
- `/copy` — copy the last assistant reply to the clipboard (Pi parity; the slash
  twin of `Ctrl-Y`): the same `lastAssistantText()` source and the same OSC 52
  write, so tool-call syntax is stripped and the terminal needs OSC 52 support.
- `/thinking [level]` — set the **reasoning effort** for subsequent runs in the
  session (Pi parity): `off` (or `none`) sends `reasoning_effort: none`,
  `low`/`medium`/`high` send that level, and `default` clears the override back
  to the backend default. With no argument it reports the current level and the
  valid options. A launch `--no-think` is the hard off switch and cannot be
  overridden from `/thinking`. When the level is not the default the header
  shows `· thinking <level>`.
- `/session` — show the current session's info and statistics (Pi parity):
  id, `/rename` name, title, model, run count, carried-message and transcript
  block counts, and the token usage measured for this session this launch (the
  session file records no token total, so a freshly resumed session says "none
  measured yet" until its first run here; `/new`, `/clone` and `/fork` reset the
  counter). `model` is the active runtime model, so a `/model` switch shows at
  once. Read-only: no model call, no write. See
  **[sessions.md](sessions.md#session-info-session)**.
- `/skills`, `/prompts`, `/help` — list loaded skills, prompt templates, and all
  commands (including prompt templates as `/<name>`). Prompt templates are `.md`
  files in `~/.kloo/prompts/` or `<cwd>/.kloo/prompts/` that expand `$1`, `$@`,
  `$ARGUMENTS` and `${1:-default}` into the submitted task text. See
  **[prompts.md](prompts.md)**.

## Verifying

- Automated (offline, deterministic): `go test ./...` covers the SSE usage
  parsing and request-body opt-in, the agent estimate fallback, and TUI golden
  frames (`Model.View()` under the ascii profile) plus `teatest` for the
  `Ctrl-O` expand toggle and `NO_COLOR` degrade. The active-run layout has golden
  frames for standard / 80×24 / wide / no-color states (`active-run*.golden`) and a
  `teatest` scripted run (progress → edit → run_command → report); `/profile` and
  `/provider` switching are covered by slash-dispatch tests; `/reload` discovery,
  config re-resolution and failure rollback are covered by slash-dispatch tests.
- Live smoke: run `kloo "<small task>"` against a local OpenAI-compatible server
  (e.g. llama.cpp) and watch the header/thinking token count start non-zero and
  increase over the run.
