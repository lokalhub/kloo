# Prompt templates

A **prompt template** is a Markdown file that becomes a `/<name>` slash command in
the TUI. Typing `/review 42` expands the template's body with the arguments and
submits the result as an ordinary user message — the model never sees the template
until you invoke it, and there is no system-prompt index (unlike [skills](skills.md)).

Templates are patterned on Pi's prompt templates: a `.md` file with optional
frontmatter, invoked by its file name.

## Creating a template

Drop a `.md` file in `~/.kloo/prompts/` (user) or `<cwd>/.kloo/prompts/` (project).
The command name is the file's base name without the extension, so `review.md`
becomes `/review`.

```md
---
description: Review a pull request
argument-hint: "<pr-number> [focus]"
---

Review PR #$1. Focus: ${2:-the whole diff}.

Check for: correctness, tests, and anything the PR description claims but the
diff doesn't do.
```

### Frontmatter

Both fields are optional. A template with no frontmatter at all still loads — its
whole content is the body.

| Field | Notes |
|---|---|
| `description` | Shown next to the command in the slash menu and in `/help`. |
| `argument-hint` | Shown after the command name in the slash menu and `/help` (e.g. `<pr-number>`). |

The frontmatter parser is the same small flat YAML subset skills use: `key: value`
lines and quoted strings; nested blocks are skipped.

### Argument substitutions

| Placeholder | Expands to |
|---|---|
| `$1`, `$2`, … | The Nth positional argument. Missing arguments are left **literal** (`$3` with two args stays `$3`). |
| `$@` | The raw argument string, verbatim. |
| `$ARGUMENTS` | The raw argument string, verbatim. |
| `${1:-default}` | The Nth argument, or `default` when it is missing or empty. |
| `${@:-default}` | The raw arguments, or `default` when empty. |

Arguments are split on whitespace; double quotes group a phrase into one
positional argument (`/review 42 "security and perf"` gives `$1=42`,
`$2=security and perf`), single quotes group literally. Substitution is a single
pass — an argument that itself contains `$1` is not expanded again — and unknown
placeholders (`$FOO`, a dollar amount, `$ARGUMENTSX`) are left alone.

## Where templates are discovered

At launch kloo scans, in this order:

| Location | Source label |
|---|---|
| `~/.kloo/prompts/*.md` | `user` |
| `<cwd>/.kloo/prompts/*.md` | `project` (only when the project is trusted) |
| each path in `--prompts` / `KLOO_PROMPTS` / the profile `prompts` key | `path` |

- **Project templates are gated by [project trust](skills.md#project-trust).** A
  template in `<cwd>/.kloo/prompts` becomes a slash command whose body is
  submitted to the model, so it is not discovered until you trust the project
  (`--trust`, `KLOO_TRUST_PROJECT=1`, `kloo trust`, the TUI's `trust this
  project?` prompt, or a saved entry in `~/.kloo/settings.json`). User templates
  and explicit `--prompts` paths are always loaded.

- Discovery is **flat**: only `*.md` files directly in each directory are read
  (no recursion into subdirectories). Dotfiles and non-`.md` files are ignored.
- **Name collisions keep the first** (user beats project, which beats explicit
  paths) and emit a `collision` warning.
- A file whose base name is not a valid command name (lowercase `a-z0-9` and `-`,
  at most 64 characters, no leading/trailing or consecutive hyphens) is skipped
  with a warning. One bad template never hides the others.

### Explicit paths

Add templates from anywhere with `--prompts` (repeatable or comma-separated), the
`KLOO_PROMPTS` env var (comma-separated), or the profile's top-level `prompts`
key (array or comma-separated string):

```bash
kloo --prompts ~/team-prompts,/opt/prompts
KLOO_PROMPTS=~/team-prompts kloo
```

```jsonc
// ~/.config/kloo/profiles.json
{
  "prompts": ["~/team-prompts", "/opt/prompts"]
}
```

Precedence is **flag > env > profile**. A path that does not exist is a warning,
not an error. Each entry may be a directory of `.md` files or a single `.md` file.

## Using templates in the TUI

- Type `/` to open the slash menu — loaded templates appear after the built-in
  commands, with their `argument-hint` and `description`.
- Type `/<name> <args>` and press Enter: the template expands and is submitted as
  the user message (it shows in the transcript as the expanded text, not the raw
  command).
- `/help` lists the built-in commands and every loaded template.
- `/prompts` lists the loaded templates with source, path, argument hint and
  description, plus any discovery warnings.
- `/reload` re-discovers prompt templates (and skills, and the runtime config) for
  the rest of the session without restarting kloo — a template added or edited
  since launch appears in the slash menu and `/help` on the next `/reload`; one
  deleted disappears.
- A template whose name matches a built-in command (`/help`, `/model`, …) never
  shadows it — the built-in always wins.

An unknown `/command` still says `unknown command` and submits nothing.

## Inspecting discovery

`kloo doctor` reports the prompt templates it found from the cwd (name, source,
path, argument hint, description) and any warnings — in both human and `--json`
output — so you can tell a template that failed to load from one you mistyped.
