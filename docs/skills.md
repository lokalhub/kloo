# Skills

A **skill** is a directory of specialised instructions — a `SKILL.md` plus optional
supporting files (`scripts/`, `references/`, `assets/`) — that kloo can advertise
to the model and load **on demand**. Skills are patterned on Pi's skills and the
[Agent Skills specification](https://agentskills.io/specification).

A skill is **not a tool**. kloo advertises only its name, description and
absolute `location` in the system prompt; the model loads the body with its
normal `read_file` tool when a task matches, or you force it with
`/skill:<name>`. The tool vocabulary does not change.

Because user-level skills (`~/.kloo/skills/`, `~/.agents/skills/`) and explicit
`--skills` paths live **outside** the workspace jail, kloo adds each loaded
skill's directory to a **read-only allowlist** on the workspace. `read_file` (and
`list_dir`/`search`/`read_dir`/`view_image`) can therefore open the advertised
`SKILL.md` and its supporting files, while `write_file`/`edit_file` stay jailed —
the allowlist is never consulted for writes, and it does not widen reads to
sibling or parent paths.

## The difference from `AGENTS.md`

| | `AGENTS.md` ([configuration.md](configuration.md#project-instructions-agentsmd)) | A skill |
|---|---|---|
| When it applies | **Always** — pinned in the system prompt every turn | **On demand** — only when a task matches its description, or via `/skill:<name>` |
| What is in the prompt | The whole file (plus `@import`s), budget-capped | Only the **index**: name, description, absolute `location` |
| Where the body goes | System prompt — never compacted | A tool result (or a `/skill:` user message) — ordinary conversation, compaction may summarise it |
| Cost | Every turn, every task | One line per skill in the index; the body is read only when used |

Use `AGENTS.md` for rules that must **always** hold (build commands, house
style). Use a skill for a **procedure** the model should pull in only when the
task calls for it (e.g. "extract tables from a PDF", "deploy to staging").

The skill **index** lives in the system prompt (`Loop.System`), which is rebuilt
from the same string every turn and never compacted — so the model cannot
"forget" that a skill exists mid-run. A skill **body** the model reads is working
context, not a rulebook; compaction may summarise it, which is correct.

## Creating a skill

Put a `SKILL.md` in a directory whose name is the skill name:

```text
.kloo/skills/pdf-tools/
├── SKILL.md
├── scripts/extract.py
└── references/table-formats.md
```

`SKILL.md` starts with YAML frontmatter, then the body:

```md
---
name: pdf-tools
description: Extract text and tables from PDF files. Use when reading, converting, or inspecting PDFs.
---

# PDF tools

Run `scripts/extract.py <file>` to dump text, then `references/table-formats.md`
for the table schema. Resolve relative paths against this directory.
```

### Frontmatter

| Field | Required | Notes |
|---|---|---|
| `name` | yes | Lowercase `a-z0-9-`, at most 64 characters, no leading/trailing hyphen, no consecutive hyphens. If omitted in a `SKILL.md`, the directory name is used. An invalid name is a **warning**; the skill still loads. |
| `description` | yes | Up to 1024 characters. **A skill without a description is not loaded** (a `SKILL.md` gets a warning; a standalone `.md` is simply ignored). |
| `disable-model-invocation` | no | `true` hides the skill from the `<available_skills>` index — the model will not see it — but you can still load it by name with `/skill:<name>`. |
| `license`, `compatibility`, `metadata`, `allowed-tools` | no | Parsed and ignored (Pi behaviour). `allowed-tools` is **not** enforced in v1. |

The frontmatter parser is a small flat YAML subset: `key: value` lines, quoted
strings (`"…"`, `'…'`), and bare `true`/`false`. Nested blocks (e.g. a
`metadata:` map or an `allowed-tools` list) are skipped, not interpreted.
Invalid fields are **warnings, never fatal** — one bad skill never hides the
others.

## Where skills are discovered

At launch kloo scans, in this order:

| Location | Source label |
|---|---|
| `~/.kloo/skills/` | `user` |
| `~/.agents/skills/` | `user` |
| `<cwd>/.kloo/skills/` | `project` |
| `<cwd>/.agents/skills/` and `<parent>/.agents/skills/` … up to the repo root | `project` |
| each path in `--skills` / `KLOO_SKILLS` / the profile `skills` key | `path` |

Discovery rules (mirroring Pi's `loadSkillsFromDir`):

- A directory that contains a `SKILL.md` **is** a skill root — kloo does not
  recurse further into it.
- Otherwise kloo recurses into subdirectories and accepts **standalone `.md`
  files** that have frontmatter with a description (a plain notes `.md` without a
  description is ignored).
- `.git`, `node_modules`, `dist`, `build`, `out`, `target`, `vendor`, `www`,
  `.angular` and dot-directories are skipped. Unlike Pi, kloo does **not** parse
  `.gitignore`/`.ignore` in v1.
- Symlinks are followed.
- **Name collisions keep the first and emit a `collision` warning.** The order
  above is the priority: user skills beat project skills, which beat explicit
  paths.

### Explicit paths

Add skills from anywhere with `--skills` (repeatable or comma-separated), the
`KLOO_SKILLS` env var (comma-separated), or the profile's top-level `skills`
key (array or comma-separated string):

```bash
kloo --skills ~/team-skills/pdf-tools,/opt/skills/deploy
KLOO_SKILLS=~/team-skills/pdf-tools kloo
```

```jsonc
// ~/.config/kloo/profiles.json
{
  "skills": ["~/team-skills/pdf-tools", "/opt/skills/deploy"]
}
```

Each entry may be a skill directory (containing `SKILL.md`), a directory to scan
recursively, or a standalone `.md` file. Precedence is **flag > env > profile**.
A path that does not exist is a warning, not an error.

> **Trust.** A skill is text the model will read and act on, so project skills
> (`<cwd>/.kloo/skills` and `.agents/skills`) do **not** load until you trust the
> project — Pi parity. The decision is saved in `~/.kloo/settings.json`
> (`"trustedProjects": ["/abs/path"]`), covers the project root and every
> subdirectory, and can be made with `--trust` / `KLOO_TRUST_PROJECT` (this run),
> `kloo trust [path]`, or the TUI's `trust this project? [y/n]` prompt on first
> launch in an untrusted project with project resources. User skills
> (`~/.kloo/skills`, `~/.agents/skills`) and explicit `--skills` paths are always
> loaded. kloo logs every loaded skill and its path at startup (`skills: loaded
> <name> — <description> (<path>)`). See [Project trust](#project-trust).

## The `<available_skills>` index

With skills loaded, kloo appends a static block to the system prompt — after
`AGENTS.md` and before anything volatile, so it stays in the cacheable prefix:

```xml
<available_skills>
  <skill>
    <name>pdf-tools</name>
    <description>Extract text and tables from PDF files. Use when reading, converting, or inspecting PDFs.</description>
    <location>/home/you/.kloo/skills/pdf-tools/SKILL.md</location>
  </skill>
</available_skills>
When a task matches a skill's description, read its `SKILL.md` at the `location` shown, then follow it. Resolve relative paths against the skill's directory (the parent of `SKILL.md`).
```

- Only name, description and absolute location go in the prompt; the body is
  never injected there. The model reads the body with `read_file` when a task
  matches — the skill's directory is on the workspace's read-only allowlist, so
  a location outside the workspace resolves instead of failing with
  `path escapes workspace root`.
- Skills with `disable-model-invocation: true` are excluded.
- The index is capped at **4 KiB** (it is re-sent every turn and never
  compacted). Past the cap it is truncated with a `…[truncated]` marker and a
  log line. Keep descriptions short.
- With **no skills anywhere the system prompt is byte-identical to before** —
  the section is omitted entirely.

`kloo doctor` prints what was discovered, from where, and any warnings, in both
the human and JSON output.

## Using skills in the TUI

### `/skills` — list

Lists the skills loaded at launch with name, source, description and path, plus
any discovery warnings:

```text
skills: 2 loaded
  pdf-tools (project) — Extract text and tables from PDF files.
    /repo/.kloo/skills/pdf-tools/SKILL.md
  deploy (user) — Deploy to staging. [disable-model-invocation]
    /home/you/.kloo/skills/deploy/SKILL.md
  warning: collision: skill name pdf-tools collides with an earlier skill; keeping the first (/repo/.agents/skills/pdf-tools/SKILL.md)
```

With none loaded it says where kloo looks.

### `/skill:<name> [args]` — force a skill

Typing `/skill:<name>` expands the skill and sends it as your message, so the
model gets the full `SKILL.md` body (frontmatter stripped) without having to
decide to read it:

```text
<skill name="pdf-tools" location="/repo/.kloo/skills/pdf-tools/SKILL.md">
References are relative to /repo/.kloo/skills/pdf-tools.

# PDF tools

Run `scripts/extract.py <file>` …
</skill>

<args>
```

Anything after the name is appended as the `<args>` — e.g.
`/skill:pdf-tools extract the tables from report.pdf`.

An unknown name shows `unknown skill: <name> (see /skills)` and submits
nothing. `/skill:<name>` works for skills with `disable-model-invocation: true`
too — that flag only hides the skill from the model's index.

## Project trust

A cloned repository's `.kloo/skills`, `.agents/skills` and `.kloo/prompts` are
input to the model's context, so kloo treats them as untrusted until you say
otherwise:

- **Untrusted by default.** Project skills and project prompt templates are not
  loaded. User-level locations (`~/.kloo/skills`, `~/.agents/skills`,
  `~/.kloo/prompts`) and explicit `--skills` / `--prompts` paths are always
  loaded.
- **`--trust`** (or `KLOO_TRUST_PROJECT=1`) trusts the project and saves the
  directory to `~/.kloo/settings.json`, so later runs from it (or any
  subdirectory) are trusted without the flag. `--trust=false` overrides a
  truthy env and saves nothing.
- **`kloo trust [path]`** / **`kloo untrust [path]`** add or remove a project in
  `~/.kloo/settings.json` (`trustedProjects`). With no path, the current
  directory. A trusted root covers every directory under it.
- **TUI prompt.** Launching in a project that has project skills or prompts and
  is not trusted shows `trust this project? [y/n]` in the transcript. `y` saves
  the trust and points you at `/reload`; `n` keeps them unloaded for the session
  (`--trust` or `kloo trust` later). `/reload` re-reads the trust decision, so a
  project trusted mid-session loads its resources on the next `/reload`.
- **`kloo doctor`** reports the decision (`project_trust: trusted=… source=…
  has_project_resources=…`) and hints when project resources were withheld.
- A malformed `~/.kloo/settings.json` reads as **untrusted** (never "trust
  everything").

The trusted list is keyed by normalised absolute path (symlinks resolved), so a
symlinked checkout is the same project.

## Limits (v1)

- Loaded at launch; `/reload` in the TUI re-discovers skills (and prompt templates)
  without restarting — a new or edited `SKILL.md` is picked up on the next run,
  and the `<available_skills>` index is refreshed with it. See [tui.md](tui.md).
- No per-skill trust prompt (trust is per project), no per-skill budget.
- `allowed-tools` is parsed and ignored.
- No Pi packages / npm / git distribution of skills.

## See also

- [configuration.md](configuration.md) — `--skills`, `KLOO_SKILLS`, profile `skills`, `--trust`, `KLOO_TRUST_PROJECT`, `AGENTS.md`
- [tui.md](tui.md) — slash commands
