# kloo profiles

A **profile file** (`kloo.json` or `profiles.json`) names your endpoints once and tunes per-model
behaviour, so you don't repeat `--endpoint`/`--model`/`--ctx` on every run. kloo reads
the first file it finds under `~/.kloo`, `~/.config/kloo`, and the other locations in
[configuration.md](configuration.md#where-the-profile-is-found), or an explicit
`--profile <path>`. A terminal run with no profile asks for an endpoint and an
optional API key and writes `~/.kloo/kloo.json`.

Two independent axes:

- **`providers`** — a named `{endpoint, apiKey}` bundle. Select one with
  `--provider <name>` (or `KLOO_PROVIDER`); it sets the endpoint + bearer key. The
  model is chosen separately, so the same provider serves many models.
- **Top-level per-model entries** — keyed by the **real model id**, they tune
  `toolFormat`, `temperature`, `maxContextTokens`, retry policy, etc. for that model.

Plus two reserved top-level keys: `defaultProvider` / `defaultModel` (what to use
when no flag names one) and `distill` (the [compaction
distiller](#the-compaction-distiller-distill)).

> **Secrets:** put API keys in the environment and reference them as `${VAR}` — never
> paste a raw key into the file. kloo expands `${VAR}` (and a leading `~`) when it
> loads the profile. kloo never prints keys in the TUI, logs, `doctor`, or the
> `KLOO_RESULT_JSON` summary.

## Provider model aliases

Hosted model ids are long and easy to mistype, and a typo used to resolve to
nothing — no profile entry, no bundled row — and fall through to the 8000-token
built-in window without a word. Give a provider short names for the ids you use:

```json
{
  "providers": {
    "openrouter": {
      "endpoint": "https://openrouter.ai/api/v1",
      "apiKey": "${OPENROUTER_API_KEY}",
      "models": { "dsv4": "deepseek/deepseek-v4-flash" }
    }
  },
  "deepseek/deepseek-v4-flash": { "maxContextTokens": 900000 }
}
```

`--model dsv4` now expands to `deepseek/deepseek-v4-flash` **before** the per-model
profile lookup and the bundled defaults table, so both layers see the real id and
the tuning above applies.

Aliases are scoped to their provider: the same short name can mean different ids
under different providers, and with no `--provider` selected no alias applies.

kloo validates the resolved id against the endpoint's `/models` catalog at
startup. A short name with no alias behind it is not silently tolerated — it fails
immediately, names the near matches, and prints the profile line that fixes it:

```
model "dsv4" is not in the endpoint's catalog — did you mean
deepseek/deepseek-v4-pro, deepseek/deepseek-v4-flash, ...?

If "dsv4" was meant as a short name, alias it in your profile (point it at
whichever of the above you want):
  "providers": { "openrouter": { "models": { "dsv4": "deepseek/deepseek-v4-pro" } } }
```

The hint only appears when a `--provider` is selected (aliases are provider-scoped)
and when there is a near match worth pointing at.

## The compaction distiller (`distill`)

The reserved top-level `distill` block configures the pass that rewrites the
oldest summary entries into a brief instead of deleting them (full description in
[configuration.md](configuration.md#the-compaction-distiller)). Every key is
optional, and an **absent block is the shipping default**: on, the run's own
model, a 220-word brief.

```json
{
  "defaultProvider": "local",
  "providers": {
    "local":      {"endpoint": "http://127.0.0.1:8080/v1", "defaultModel": "my-coder"},
    "openrouter": {"endpoint": "https://openrouter.ai/api/v1",
                   "apiKey": "${OPENROUTER_API_KEY}",
                   "models": {"cheap": "qwen/qwen3-32b"}}
  },

  "distill": {
    "enabled": true,
    "provider": "openrouter",
    "model": "cheap",
    "maxWords": 400
  }
}
```

| Key | Meaning |
|---|---|
| `enabled` | `false` turns the pass off (same as `--no-distill` / `KLOO_DISTILL=0`). Default `true`. |
| `provider` | A name from `providers`, used **only** for the distiller's calls — its endpoint, key and model aliases. Unset ⇒ the run's own provider. |
| `model` | The model that writes the brief; a provider alias is expanded. Unset ⇒ the run's own model. |
| `endpoint` | Base URL for the distiller's calls, if you are not naming a provider. Requires `model`. |
| `apiKey` | Bearer token for that endpoint; `${VAR}` is expanded. Unset ⇒ the provider's key, else the run's. |
| `maxWords` | Word budget for the brief (default 220). |

Flags and `KLOO_DISTILL_*` env vars override the block, field by field.

A second model on a **single-GPU local server** will swap your run's model out at
every fold — that is why `provider`/`endpoint` exist here. Point the pass at a
different *server*, or leave the block out.

## Precedence

```
flags > env (KLOO_*) > loaded profile > bundled per-model defaults > built-in defaults
```

An explicit launch flag (e.g. `--model`) always wins over the profile — including
after a live `/profile` switch (see below).

## Switching profiles live in the TUI

Two slash commands, deliberately distinct:

| Command | Scope |
|---|---|
| `/provider <name>` | Switch the endpoint + key to another provider **within the currently loaded profile**, for the next run. |
| `/profile <path>` | **Reload a different `profiles.json`** and re-resolve provider, endpoint, key, model tuning, context, temperature, and tool format for subsequent runs. |

`/profile` never writes to disk — it is a runtime override for the rest of the
session. It preserves your launch flags (so a `--model` you started with still wins),
keeps the current runtime intact if the new file fails to load, and shows a redacted
confirmation (`provider=… model=… endpoint=… ctx=…`, never the key). After a
`/profile` switch, `/provider` lists the **new** file's providers.

## Reference entries (copy-paste)

A single file can hold every entry below; kloo uses only the provider/model you select
at runtime.

### OpenRouter — Qwen Next Coder

```json
{
  "providers": {
    "openrouter": {
      "endpoint": "https://openrouter.ai/api/v1",
      "apiKey": "${OPENROUTER_API_KEY}"
    }
  },
  "qwen/qwen-next-coder": {
    "maxContextTokens": 128000,
    "temperature": 0.1,
    "toolFormat": "native",
    "llmMaxRetries": 2
  }
}
```

```sh
kloo --provider openrouter --model qwen/qwen-next-coder "fix the failing test"
```

### Local Qwen Next — 32k context (llama.cpp / llama-swap)

```json
{
  "providers": {
    "local": { "endpoint": "http://127.0.0.1:8080/v1" }
  },
  "qwen-next-32k": {
    "maxContextTokens": 32000,
    "temperature": 0.1,
    "toolFormat": "native"
  }
}
```

```sh
# Match maxContextTokens to the server's -c / --ctx-size.
kloo --provider local --model qwen-next-32k "add a health endpoint"
```

### Local Qwen Next — 128k context

```json
{
  "providers": {
    "local": { "endpoint": "http://127.0.0.1:8080/v1" }
  },
  "qwen-next-128k": {
    "maxContextTokens": 128000,
    "temperature": 0.1,
    "toolFormat": "native"
  }
}
```

```sh
kloo --provider local --model qwen-next-128k "refactor the parser package"
```

### DeepSeek

```json
{
  "providers": {
    "deepseek": {
      "endpoint": "https://api.deepseek.com/v1",
      "apiKey": "${DEEPSEEK_API_KEY}"
    }
  },
  "deepseek-chat": {
    "maxContextTokens": 64000,
    "temperature": 0.1,
    "toolFormat": "native",
    "llmMaxRetries": 2
  }
}
```

```sh
kloo --provider deepseek --model deepseek-chat "write unit tests for internal/edit"
```

## See also

- [configuration.md](configuration.md#profile-file) — the full `profiles.json` schema
  (providers, per-model tuning, `efforts`, `mcpServers`, `memory`).
- [configuration.md](configuration.md#providers--endpointkey) — the `providers` block.
- [tui.md](tui.md) — the interactive session, including `/provider` and `/profile`.
