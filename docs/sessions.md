# Sessions

kloo remembers your conversation **across runs and across restarts**, per
workspace. Ask a follow-up — *"what's the issue?"*, *"now do the other file"*,
*"why did you do that?"* — and it resumes with the prior context instead of
starting blind. This builds on the working-memory layer ([docs/memory.md](memory.md)):
the session is just the durable conversation that working memory fits under the
window each turn.

## Where sessions live

```
{workspace}/.kloo/
  .gitignore          ← generated: "*"  (so transcripts are never committed)
  sessions/
    20260622-143012.json   ← one file per session: messages + metadata
```

- **Workspace-scoped:** each project gets its own sessions, under its own
  `.kloo/`. The dir is **self-ignored from git** (kloo writes `.kloo/.gitignore`
  = `*` on first use), so conversation transcripts — which can hold sensitive
  context — never land in your repo or a commit.
- **Global config** lives under `~/.kloo/` (e.g. `~/.kloo/profiles.json`). The
  older `~/.config/kloo/` path still works as a fallback.

A session file holds the message history plus `id`, `name` (the `/rename` label,
when set), `title` (from the first task), `model`, `verify`, run count, and
timestamps.

## Launch behavior

Running plain `kloo` in a workspace **always starts a fresh session** — saved
sessions are never auto-resumed (a bare `kloo` reloading a stale, possibly
polluted transcript was surprising, and it re-primed the model). On exit, kloo
prints the new session's id so you can pick the conversation back up:

```
session 20260622-173701 saved · resume it with:  kloo --resume 20260622-173701
```

Flags:

| Flag | Effect |
|---|---|
| `--resume <name-or-id>` | resume a specific session: either its id (the filename under `.kloo/sessions/`, printed on exit) or the name you gave it with `/rename` |
| `--resume` (no value) | list the saved sessions in this workspace and exit — same listing as `kloo sessions` |
| `--new` | start a fresh session — the default, kept for explicitness |

A new session isn't written until its first run completes, so launching and
quitting without doing anything leaves no clutter (and prints no resume hint).

## Naming a session: `/rename`

Inside the TUI, `/rename <name>` gives the current session a user-facing name
(letters, digits, `-` and `_`, max 64 characters). The name is persisted in the
session file and shown in the header, the session list, and the exit hint:

```
session renamed: 20260622-173701 → kloo-lokal
  resume it later with:  kloo --resume kloo-lokal
```

`--resume` accepts the **name or the id** — both resolve to the same session, and
the id still works after a rename. A name that is invalid or already taken is
rejected and the old name stays in effect: a typo never costs you the
conversation. `/rename` with no argument prints the current name.

## Session info: `/session`

`/session` inside the TUI prints the current session's identity and statistics —
the in-session counterpart of `kloo sessions`, and Pi parity for `/session`:

```
session: kloo-lokal
  id: 20260622-173701
  name: kloo-lokal
  title: rework tabs
  model: lokal/qwen2.5-coder
  runs: 2
  messages: 2  transcript: 6
  tokens: 12.4k used this session
  created: 2026-06-22 13:00
  updated: 2026-06-22 13:40
```

- `id` is the file name `--resume` accepts; `name` is the `/rename` label when
  set (the label line is the name when set, else the id); `branched from` shows
  the parent of a `/clone` or `/fork`.
- `runs`, `messages` (the model-facing carry, one recap per run) and `transcript`
  (the display blocks: user, assistant, tool) are read from the session as it
  stands now, so a `/rename`, `/new`, `/clone` or `/fork` earlier in the launch
  is reflected immediately.
- `tokens` is the cumulative spend measured for **the current session** this
  launch. The session file records no token total, so a freshly resumed session
  prints `none measured yet` until its first run here rather than inventing a
  number, and `/new`, `/clone` and `/fork` start the new conversation at zero
  instead of inheriting the spend of the session they branched from. A run that
  genuinely used 0 tokens still counts as measured (`tokens: 0 used this
  session`), distinct from no run yet.
- `model` is the **active runtime** model/provider (what the next run will
  send), so a `/model`, `/provider`, `/profile` or `/reload` switch is reflected
  immediately rather than only after the next run.
- `/session` is read-only: it assembles nothing, calls no model and writes
  nothing.

## Listing sessions

`kloo sessions` prints the saved sessions in the current workspace, newest-updated
first, with each session's id, `/rename` name (when set), run count, last-active
time and title:

```
2 session(s) — resume with: kloo --resume <name-or-id>
  20260622-130000  name=kloo-lokal  2 run(s)  2026-06-22 13:00  rework tabs
  20260622-140000  1 run(s)  2026-06-22 14:00  plain one
```

`kloo --resume` with no value prints the same listing (and launches nothing), so
you can see what to resume when you have forgotten the name. The TUI header also
shows the current session's name (or id) beside the model.

## Exporting a session

`/export [path]` inside the TUI writes the current session to a file and prints
the path — the same conversation `--resume` would load, rendered for sharing:

```
/export                        → {workspace}/.kloo/exports/<label>.jsonl
/export ~/notes/kloo.html      → HTML (inferred from the .html extension)
```

- **JSONL** (default) is a session header line followed by one line per
  transcript item (`user` / `assistant` / `tool`), each line independently valid
  JSON.
- **HTML** is a self-contained, escaped page (no scripts, no external assets).
- With no path the export lands under `.kloo/exports/`, which is self-ignored
  from git like the session files themselves.

The same export is available from the CLI, reading the store only:

```bash
kloo export                      # newest session → .kloo/exports/<label>.jsonl
kloo export kloo-lokal           # by /rename name or id
kloo export --format html        # force a format (overrides the extension)
kloo export -o out.html          # explicit destination
```

## Starting fresh: `/new`

`/new` inside the TUI starts a **fresh session without restarting kloo** — Pi
parity for `/new`, and the in-session counterpart of `kloo --new`:

```
/new
new session: 20260622-173701  (was kloo-lokal)
  starting fresh — the previous session is still saved; resume it with:  kloo --resume kloo-lokal
```

The new session gets a new id (collision-free: the same clock id plus a `-2`,
`-3`, … suffix if one is already taken), an empty transcript and an empty
model-facing carry, and the visible conversation is cleared back to the splash.
The next task you submit is the **first turn of a new conversation**: the model
is not seeded with the session you just left (its `SessionHistory` and last
prompt gauge are cleared too, so `/context` reports the new session, not the
old one's occupancy).

The session you left is **not deleted or modified** — its file stays exactly as
the last run wrote it, so it can still be resumed with `kloo --resume <label>`.
The fresh session is not written until its first run completes (the same as a
fresh launch: a `/new` with no task leaves no clutter); it inherits the
workspace settings (verify/lint) and the model triple from the session being
left. `/new` is refused while a run is active (press Esc first) — a run owns the
shared loop's hooks.

## Branching: `/clone` and `/fork`

Two commands let you branch a conversation without losing the original. Both
create a **new independent session** (own file, own id, recorded parent) and
switch the TUI to it; the session you branched from is never modified.

- `/clone` — duplicate the current session. The copy carries the full
  transcript and metadata, so you can try a different direction from here and
  still go back to the original.
- `/fork [n]` — branch from an **earlier user message**. With no argument it
  lists the user messages (numbered, with a preview):

  ```
  fork from which message?  /fork <n>   (n = position in this list)
    1  first task
    2  second task
  ```

  `/fork 2` creates a new session whose transcript stops at that message: the
  turns after it (including the model's replies) are dropped from the branch, so
  the conversation resumes from that point. A raw transcript index that names a
  user message is accepted too.

The new session records its provenance in the session file — `parent_id` (the
session it branched from) and `fork_at` (the transcript index where a fork
starts; absent for a root session and for a clone). Resume a branch with
`kloo --resume <id>` like any other session; rename it with `/rename <name>` if
you want a memorable label.

## Session tree: `/tree`

`/tree` lists the lineage the `/fork` and `/clone` commands record (`parent_id`
and `fork_at` in the session files) and switches between related sessions —
Pi parity for `/tree`. With no argument it prints the tree rooted at the
family's common ancestor across **all** saved sessions, numbered depth-first:

```
session tree — /tree <n> switches to a session
  0  root-name  (root task · 3 run(s))
  1  └─ clone-a  (root task · 3 run(s) · clone)
  2  └─ branch-b  (root task · 2 run(s) · forked at message 2)
  3    └─ fork-c  (root task · 1 run(s) · clone)  ← current
  lineage: root-name → branch-b → fork-c
```

Each row shows the session's label (its `/rename` name when set, else its id),
the title and run count, and how it came to be: `clone` for a full copy, or
`forked at message N` for a branch from an earlier user message (N is the
`fork_at` transcript index in the parent). The current session is marked
`← current` wherever it sits in the family; when it sits on a branch, the
`lineage:` line shows the chain from the root down to it. Because the listing
is rooted at the family's common ancestor, sibling branches stay listed and
reachable by number even when the current session is on another branch —
`/tree` from a sibling leaf still shows the whole family.

Navigation (a run in flight refuses the switch — press Esc first):

- `/tree <n>` — switch to the session at position `n` in the list (`0` is the
  root). The runner loads it from the store, replaces the visible transcript
  with its display log, re-seeds the model-facing carry, and resets the
  per-session status counters — the same switch `/clone` and `/fork` make. The
  session you left is untouched on disk.
- `/tree <id>` or `/tree <name>` — switch by session id or `/rename` name.
- `/tree parent` — step one level up the lineage.
- `/tree child` — step down into the session's first child: the one listed
  directly below the current row (children are ordered oldest first, the same
  order the printed numbers use). A session with several children resolves
  `/tree child` to that first one — pick another by its number instead.

An unknown number or name, a root asked for its parent, or a leaf asked for its
child is a clear message that leaves the current session in place. The tree is
built from every readable session file in the workspace store; a session whose
parent was deleted shows as its own root, and a hand-edited parent cycle is
broken rather than looping. When the store holds more than one root (an orphan
or a broken cycle next to a real family), the listing roots at the root whose
subtree contains the current session, so a corrupt neighbour never hides the
family you are in.

## What resuming gives the model

On resume, kloo replays the session's **full saved transcript** in the TUI (the
prompts, assistant prose and one-line tool summaries of every prior run) and
seeds the loop with the session's carried conversation plus a compact **outcome
note** for each prior run (stop reason + error + failing-verify output). A
session saved by an older kloo, which has a display transcript but no model-facing
carry, still reaches the model: the carried history is rebuilt from that
transcript. Working memory then folds older turns into a running summary while
pinning the current task and re-reading the file under edit fresh — so even a
small-context model stays anchored. See [docs/memory.md](memory.md) for how that
packing works.

The resumed session is identified in the transcript banner — `resumed session ·
<name-or-id> · <title> · N run(s) · last active <time>` — and its label appears in
the TUI header beside the model, so it is always clear which conversation was
resumed.

## Interaction with git checkpointing

A non-success stop in a **git** workspace rolls the working tree back to the
pre-run checkpoint. The *conversation* still persists (so you can ask "what
happened?"), but the *file changes* from that run are rolled back — resume
continues the dialogue, not a half-applied edit. In a non-git workspace there's
no checkpoint, so partial edits remain on disk.
