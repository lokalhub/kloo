// Package config resolves kloo's runtime config (endpoint, model, profile, and
// core knobs) from a precedence chain: flags > env (KLOO_*) > user profile file >
// bundled per-model defaults > built-in defaults. The bundled layer
// (model_defaults.go) is the lowest meaningful layer — it only ever fills the
// flat built-in constants for a known model, never anything the user set.
//
// The package is pure: it performs no network I/O and reads only the profile
// JSON file. Callers (internal/cli) build a Flags from parsed CLI flags, pass
// os.Getenv for env, and a profile path (or "" for the default location).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Default values, used when nothing higher in the precedence chain sets a field.
const (
	// DefaultEndpoint is empty on purpose. kloo used to assume a llama.cpp
	// server at 127.0.0.1:8080, which meant a machine with no profile silently
	// dialed localhost and retried until the run died. There is no built-in
	// server. The CLI asks for an endpoint (and an optional API key) when no
	// profile, flag, or KLOO_ENDPOINT supplies one. Resolve stays
	// non-interactive and leaves the field empty in that case.
	DefaultEndpoint = ""
	// DefaultModel is a neutral placeholder, not a real model. A single-model
	// llama.cpp server ignores the model field (serves whatever's loaded), so
	// this runs out-of-the-box there; for Ollama / vLLM / OpenAI / OpenRouter,
	// set your actual model via --model or KLOO_MODEL.
	DefaultModel       = "local"
	DefaultTemperature = 0.1
	DefaultMaxSteps    = 500
	DefaultMode        = "auto"
	DefaultToolFormat  = "native" // native function-calling; XML is the fallback (Phase 02)
	// DefaultMaxContextTokens bounds the per-step repo-map/context window the
	// curator assembles (Phase 03). A conservative default for small local models.
	DefaultMaxContextTokens = 8000

	// DefaultCuratorBudgetTokens caps the per-step context kloo ASSEMBLES (the
	// repo map), independent of the model's window. 32K is generous for a repo
	// map and bounded enough that a million-token window doesn't turn every turn
	// into a quarter-million-token request. It is clamped to the usable window,
	// so a small-window model resolves exactly as it did before the split.
	DefaultCuratorBudgetTokens = 32768
	// DefaultMapPosition PINS the repo map at a fixed index (right after the task)
	// and FREEZES its content for the run.
	//
	// "tail" was the previous default, for a sound reason: the map is re-curated
	// every turn, and volatile content in front of the history invalidates a
	// provider's prompt cache for everything below it. But a block at the END is
	// displaced by every appended message, so the reusable prefix ends where the
	// map used to sit — and the map is ~22,000 tokens that changes by a MEDIAN OF
	// 2 LINES per turn. Neither a fixed position with volatile content nor stable
	// content at the tail is enough; caching needs both.
	//
	// Measured 2026-09-23 on kloo-bench through a logging proxy (muse-glimmer-30b):
	// reusable prefix 36.8% -> 95.2%, median 19.10s -> 2.66s per call, with
	// generation unchanged (199 vs 195 completion tokens). Paired n=8: C07 5/8 ->
	// 8/8, A16 3/8 -> 8/8 (p=0.0039). Full 20-case regression sweep: 25/30 -> 29/30
	// clean pairs, NO case regressed. For comparison, grok's reusable prefix on the
	// same seat is 98.9% and it carries no map at all.
	//
	// Set "tail" to restore the previous layout; KLOO_MAP_REFRESH=N re-curates the
	// pinned map every N turns if a frozen one proves too stale (each refresh costs
	// one full re-prefill).
	DefaultMapPosition = "pinned"
	// Autonomous-loop safety budgets (Phase 04). CHURN is the primary "stop when
	// stuck" guard; these are loose backstops (see internal/config/effort.go).
	// MaxTokens 0 ⇒ UNBOUNDED — cost is the endpoint/service's domain, and the
	// working-memory feature is meant to let small models run long; steps/wall-clock
	// are generous so a slow local model isn't cut off mid-progress.
	DefaultMaxTokens           = 0    // 0 ⇒ unbounded cumulative tokens (churn/steps/wall-clock guard)
	DefaultMaxWallClockSeconds = 3600 // 1 hour (final net for a churn-evading loop)
	DefaultChurnRounds         = 3    // repeated failure/edit rounds before halting (the primary guard)
	// DefaultMCPMaxExposedTools caps the total number of first-class MCP tools
	// exposed across all servers (overflow forces servers to lazy mode — Phase 02).
	// 0/absent in the profile ⇒ this default; small enough to protect a small
	// model's tool-selection quality (master plan §5).
	DefaultMCPMaxExposedTools = 16
	DefaultLLMMaxRetries      = 5
	DefaultLLMRetryBaseDelay  = 2 * time.Second
	DefaultLLMRetryMaxDelay   = 30 * time.Second
	DefaultLLMColdLoadTimeout = 120 * time.Second
	DefaultLLMStreamIdle      = 5 * time.Minute

	// DefaultVerifyTimeout is the ceiling the verify command runs under. It is 5
	// minutes because that is what verify ALREADY inherited from run_command when
	// nothing set a timeout — naming the knob must not retune a single existing
	// run, so the number is pinned equal to tools.DefaultCommandTimeout by a test
	// in internal/cli (internal/config stays dependency-free, so it cannot import
	// the constant itself).
	//
	// Why the knob exists: a 13m16s run produced a correct fix across nine files
	// and threw it away. The project's gate had to build seven Rust test binaries
	// into a cold CARGO_TARGET_DIR, crossed five minutes, and was killed — and the
	// error told the user to "re-run it with a larger timeout_seconds", a
	// run_command tool argument no user could set. The remedy the product
	// prescribed was the one remedy it did not offer.
	DefaultVerifyTimeout = 5 * time.Minute
)

// DefaultLLMRetryableStatusCodes are the HTTP statuses worth retrying.
//
// 520-524 are Cloudflare's origin-error family, and they matter because a great
// many hosted and self-hosted endpoints sit behind Cloudflare: 520 unknown
// error, 521 origin down, 522 connection timed out, 523 origin unreachable,
// 524 origin timeout. 524 in particular is what a COLD-STARTING model server
// produces — exactly the moment a retry is most likely to succeed.
//
// Omitting them meant a single transient blip ended an otherwise healthy run
// with `model_error`, mid-task, with no recovery attempt.
var DefaultLLMRetryableStatusCodes = []int{
	408, 429, 500, 502, 503, 504,
	// Cloudflare origin errors. 525/526 (SSL handshake / invalid certificate) are
	// as transient as the rest and were missing: a real run died mid-task on a 525
	// from an endpoint that answered 200 on the very next attempt, having retried
	// 503s from the same endpoint minutes earlier without trouble.
	520, 521, 522, 523, 524, 525, 526, 527, 530,
}

// Env var names (KLOO_-prefixed, SCREAMING_SNAKE). Extendable.
const (
	EnvEndpoint = "KLOO_ENDPOINT"
	EnvModel    = "KLOO_MODEL"
	// EnvProvider selects a named provider from the profile's "providers" block
	// (below the --provider flag). A provider bundles the endpoint + bearer key
	// under a short name so provider and model stay independent axes.
	EnvProvider = "KLOO_PROVIDER"
	// EnvAPIKey is the bearer token for the endpoint (needed for hosted providers
	// like OpenRouter; not needed for a local llama.cpp/Ollama server, which has no
	// auth). Falls back to the conventional OPENAI_API_KEY when KLOO_API_KEY is unset.
	EnvAPIKey       = "KLOO_API_KEY"
	EnvAPIKeyOpenAI = "OPENAI_API_KEY"
	// EnvMCP globally enables/disables MCP. "0"/"false" (case-insensitive) ⇒
	// disabled; unset or anything else ⇒ enabled. The --no-mcp flag (Phase 03)
	// overrides this; per-server "disabled" is the profile-level switch.
	EnvMCP = "KLOO_MCP"
	// EnvLint overrides the auto-detected fast advisory lint command (mirrors the
	// --lint flag). A value of "0"/"false" (case-insensitive) instead disables lint
	// — mirroring the EnvMCP truthiness convention — and is NOT treated as a command.
	EnvLint = "KLOO_LINT"
	// EnvNoLint disables the fast advisory lint step when "1"/"true" (case-insensitive),
	// mirroring the --no-lint flag. The --lint/--no-lint flags override both env vars.
	EnvNoLint = "KLOO_NO_LINT"
	// EnvContextTokens sets the per-step context window (same as --ctx). Useful for a
	// llama-swap/Ollama ALIAS the bundled defaults can't match by id (e.g. "snappy"),
	// so the window matches the server's real -c without editing a profile.
	EnvContextTokens = "KLOO_CONTEXT_TOKENS"
	// EnvCuratorBudget caps the per-step ASSEMBLED context (same as --curator-budget).
	EnvCuratorBudget = "KLOO_CURATOR_BUDGET"
	// EnvRepeatNudgeRounds / EnvRepeatAbortRounds tune the repetition rail (same as
	// --repeat-nudge-rounds / --repeat-abort-rounds). Raising the abort buys a model
	// that re-reads its way out of a spin more chances before the run is cut.
	EnvRepeatNudgeRounds = "KLOO_REPEAT_NUDGE_ROUNDS"
	EnvRepeatAbortRounds = "KLOO_REPEAT_ABORT_ROUNDS"

	// EnvExploreNudgeRounds / EnvExploreAbortRounds tune the exploration rail.
	// Raising the abort suits a large real repo, where locating a one-file change
	// legitimately takes many reads before the first edit.
	EnvExploreNudgeRounds = "KLOO_EXPLORE_NUDGE_ROUNDS"
	EnvExploreAbortRounds = "KLOO_EXPLORE_ABORT_ROUNDS"
	EnvExploreTotalCap    = "KLOO_EXPLORE_TOTAL_CAP"
	// EnvExploreTokenCap bounds a read-only span in TOKENS (0 ⇒ built-in backstop,
	// negative ⇒ disabled). Tokens scale with the window; turns do not.
	EnvExploreTokenCap = "KLOO_EXPLORE_TOKEN_CAP"
	// EnvExploreSaturationWindow/Min configure the new-ground saturation rail.
	EnvExploreSaturationWindow = "KLOO_EXPLORE_SATURATION_WINDOW"
	EnvExploreSaturationMin    = "KLOO_EXPLORE_SATURATION_MIN"

	// EnvUsableWindowFrac / EnvCompactTriggerFrac decide how much of --ctx kloo
	// actually works in. They MULTIPLY: at the defaults (0.80, 0.70) a declared
	// 131072 starts compacting at 73399 — 56% of it.
	EnvUsableWindowFrac   = "KLOO_USABLE_WINDOW_FRAC"
	EnvCompactTriggerFrac = "KLOO_COMPACT_TRIGGER_FRAC"
	// EnvWorkingSetTokens bounds the compaction trigger ABSOLUTELY, independent of
	// the window (0 ⇒ built-in 32768, negative ⇒ disabled, i.e. the fraction alone).
	// The fractions scale the trigger with the window; the useful working set does
	// not scale with it, so on a large window the fractions alone mean "accumulate
	// for thirty turns before shedding".
	EnvWorkingSetTokens = "KLOO_WORKING_SET_TOKENS"
	// EnvSummaryBudgetFrac is the running summary's share of the compaction trigger
	// (built-in 0.25). Out of (0,1] DISABLES the budget, restoring the unbounded
	// append-only summary in which compaction reclaims nothing on a long run.
	EnvSummaryBudgetFrac = "KLOO_SUMMARY_BUDGET_FRAC"
	// EnvPromptCache selects the prompt-caching mode (same as --prompt-cache).
	EnvPromptCache          = "KLOO_PROMPT_CACHE"
	EnvLLMMaxRetries        = "KLOO_LLM_MAX_RETRIES"
	EnvLLMRetryCodes        = "KLOO_LLM_RETRY_CODES"
	EnvLLMRetryBaseDelay    = "KLOO_LLM_RETRY_BASE_DELAY"
	EnvLLMRetryMaxDelay     = "KLOO_LLM_RETRY_MAX_DELAY"
	EnvLLMColdLoadTimeout   = "KLOO_LLM_COLD_LOAD_TIMEOUT"
	EnvLLMStreamIdleTimeout = "KLOO_LLM_STREAM_IDLE_TIMEOUT"
	// EnvVerifyTimeout is the verify gate's ceiling (same as --verify-timeout).
	EnvVerifyTimeout = "KLOO_VERIFY_TIMEOUT"

	// EnvDistill (compaction summariser) env knobs. EnvDistill is the long-standing
	// opt-OUT switch read by the agent package; the rest route the pass to a
	// SECOND model and bound the brief. All four are the env rung of the
	// "distill" profile block and the --distill-* flags.
	EnvDistill         = "KLOO_DISTILL"
	EnvDistillProvider = "KLOO_DISTILL_PROVIDER"
	EnvDistillModel    = "KLOO_DISTILL_MODEL"
	EnvDistillEndpoint = "KLOO_DISTILL_ENDPOINT"
	EnvDistillMaxWords = "KLOO_DISTILL_MAX_WORDS"

	// Pi-style compaction (agent/compaction.go). Opt-IN: KLOO_PI_COMPACT=1 swaps
	// the structural fold for Pi's reserve-token trigger + structured LLM
	// summary. The reserve/keep knobs are the Pi settings: reserveTokens is the
	// headroom below the window at which compaction starts, keepRecentTokens is
	// the tail kept verbatim.
	// EnvRunTokenBudget re-enables the computed run token ceiling (the default is
	// Pi parity: maxTokens 0 means UNBOUNDED). Off by default.
	EnvRunTokenBudget    = "KLOO_RUN_TOKEN_BUDGET"
	EnvPiCompact         = "KLOO_PI_COMPACT"
	EnvCompactReserve    = "KLOO_COMPACT_RESERVE_TOKENS"
	EnvCompactKeepRecent = "KLOO_COMPACT_KEEP_RECENT_TOKENS"

	// EnvSkills is the comma-separated list of explicit skill paths (files or
	// dirs) — the env rung of --skills / the profile "skills" key.
	EnvSkills = "KLOO_SKILLS"

	// EnvPrompts is the comma-separated list of explicit prompt-template paths
	// (files or dirs) — the env rung of --prompts / the profile "prompts" key.
	EnvPrompts = "KLOO_PROMPTS"

	// EnvTrustProject trusts the project in the current directory: its project
	// skills and prompt templates load, and the directory is saved to
	// ~/.kloo/settings.json so later runs from it are trusted too. Same as
	// --trust; flag beats env. A falsey value (0/false/no/off) turns the env rung
	// off without saving anything.
	EnvTrustProject = "KLOO_TRUST_PROJECT"
)

// ErrProfileParse wraps a malformed profile JSON file. A *missing* profile file
// is not an error (defaults are used); only an unreadable/unparseable one is.
var ErrProfileParse = errors.New("parse profile file")

// Config is kloo's fully resolved runtime configuration.
type Config struct {
	Endpoint string
	Model    string
	// ProviderSource records WHERE Provider came from: "flag", "env", "profile"
	// (the reserved "defaultProvider" key) or "" when no provider is in play. It is
	// diagnostic only — nothing keys off it — but `kloo doctor` showing "profile"
	// is what makes an inherited default visible instead of mysterious.
	ProviderSource string

	// Provider is the resolved provider name (--provider / KLOO_PROVIDER), or ""
	// when none was selected. It seeds Endpoint/APIKey; it is not sent to the
	// endpoint (informational/debug).
	Provider    string
	APIKey      string // bearer token for the endpoint (hosted providers); "" for local
	Temperature float64
	MaxSteps    int
	Mode        string
	ToolFormat  string
	// Effort is the resolved intensity tier (fast|medium|heavy) that seeded the
	// budgets + churn below (the model is a separate axis).
	Effort string
	// FewShotPath is an optional per-model few-shot prompt file (from the
	// profile); empty when none is configured.
	FewShotPath string
	// MaxContextTokens is the MODEL'S context window — what the endpoint can
	// accept. It drives the compaction trigger and the prompt budget.
	MaxContextTokens int
	// CuratorBudgetTokens caps what kloo ASSEMBLES per step (the repo map),
	// independent of what the model can hold. The two were one field, which meant
	// sizing the window correctly for a 900k model also authorised a 252k-token
	// repo map every turn. Capacity is discovered from the endpoint; appetite is
	// chosen here. 0 ⇒ no separate cap (falls back to the usable window).
	CuratorBudgetTokens int
	// MaxContextTokensExplicit records that the window was set DELIBERATELY (flag,
	// env, or a per-model profile entry) rather than inherited from the bundled
	// table or the built-in default. Endpoint auto-sizing honours it: a user who
	// capped the window for a reason (a Vulkan-limited local server) must not have
	// it silently raised from the model catalog.
	MaxContextTokensExplicit bool
	// StrictModel turns "model not in the endpoint's catalog" from a warning into
	// a startup error. Off by default because a single-model llama.cpp server
	// ignores the model field and may advertise an unrelated id; worth turning on
	// for unattended hosted runs, where a silent fallback costs real money.
	StrictModel bool
	// MapPosition places the curated repo map in the prompt: "pinned" (default —
	// a fixed index after the task, content frozen, so the WHOLE prompt stays a
	// cacheable prefix), "tail" (after the conversation; correct for volatile
	// content but displaced by every append) or "system" (the legacy
	// in-system-prompt layout, for an endpoint that rejects a non-leading system
	// message).
	MapPosition string
	// PromptCache is the prompt-caching mode: "auto" (default — on only for an
	// allowlisted provider), "off" or "on". Resolve it with PromptCacheEnabled.
	PromptCache string
	// Phase-04 autonomous-loop safety budgets.
	MaxTokens           int // cumulative tokens ceiling per run (0 ⇒ unbounded)
	MaxWallClockSeconds int // wall-clock ceiling per run in seconds (0 ⇒ unbounded)
	ChurnRounds         int // repeated failure/edit rounds before halting
	// RepeatNudgeRounds / RepeatAbortRounds tune the repetition rail (identical
	// consecutive tool calls before the corrective nudge, then the abort). 0 ⇒ the
	// agent package's defaults — there is deliberately no config-level default, so
	// an unset config builds a Loop byte-identical to the untuned one.
	RepeatNudgeRounds int
	RepeatAbortRounds int
	// ExploreNudgeRounds / ExploreAbortRounds tune the exploration rail; 0 ⇒ the
	// agent package default.
	ExploreNudgeRounds int
	ExploreAbortRounds int
	ExploreTotalCap    int
	ExploreTokenCap    int
	// RunTokenBudget opts in to the computed run token ceiling: when true and
	// MaxTokens is 0, Resolve derives a ceiling from the context window that bounds
	// UNPRODUCTIVE spend (tokens since the last file change). Off by default —
	// matching Pi, a run is not stopped by a token budget kloo inferred, because a
	// read-only review (no edits ⇒ no renewal) looks exactly like a stuck loop to
	// that counter. Set KLOO_RUN_TOKEN_BUDGET=1 or profile runTokenBudget to
	// restore the ceiling.
	RunTokenBudget bool
	// MaxTokensComputed reports that MaxTokens was DERIVED from the context window
	// rather than named by the user. A derived ceiling bounds unproductive spend
	// (tokens since the last file change); a named one bounds the whole run.
	MaxTokensComputed bool
	// MaxOutputTokens is the per-request completion cap: 0 ⇒ computed per request,
	// negative ⇒ never sent (kloo's historical behaviour).
	MaxOutputTokens int
	NoFinalAnswer   bool

	// ── Distiller ───────────────────────────────────────────────────────────────
	// The distiller rewrites the oldest half of the run's record into a short
	// brief at the compaction fold boundary instead of deleting it
	// (agent/distill.go). It has always been on, always on the RUN'S OWN model,
	// and tunable only through KLOO_DISTILL. These fields make the route and the
	// brief's size first-class config, resolvable from flags, env or the profile's
	// "distill" block.
	//
	// Nothing here names a model, a vendor or a tier: an unset DistillModel means
	// the run's own model, exactly as before. Deliberately so — kloo is open
	// source and must not ship a preference for anybody's backend.
	DistillEnabled bool
	// DistillProvider is a provider NAME from the profile's "providers" block,
	// resolved the same way --provider is. It exists as its own axis because the
	// usual reason to distil elsewhere is a local single-GPU server that can only
	// hold one model: pointing the pass at a different ENDPOINT is what avoids a
	// model swap on every fold, and a bare model id cannot express that.
	DistillProvider string
	// DistillModel is the model that writes the brief; "" ⇒ the run's own model
	// (unchanged behaviour). A provider alias is expanded like --model's.
	DistillModel string
	// DistillEndpoint / DistillAPIKey are the resolved route. Empty endpoint ⇒ the
	// run's endpoint; empty key ⇒ the run's key.
	DistillEndpoint string
	DistillAPIKey   string
	// DistillMaxWords bounds the brief the summariser is asked for; 0 ⇒ the agent
	// package's built-in (220). It is configurable because it is the control arm
	// for "would a bigger model help?" — a cap raised on the SAME model costs
	// nothing and must be ruled out first.
	DistillMaxWords int
	// NoChatGate disables the interactive conversational gate (the single no-tools
	// classifier call before the agent loop). On by default; this is the escape
	// hatch for a model that classifies the user's messages badly, which costs an
	// extra call per message and can answer instead of working.
	NoChatGate bool
	// ExploreSaturationWindow/Min: the sliding-window new-ground rail.
	ExploreSaturationWindow int
	ExploreSaturationMin    float64
	// UsableWindowFrac / CompactTriggerFrac: 0 ⇒ the agent package default.
	UsableWindowFrac   float64
	CompactTriggerFrac float64
	// WorkingSetTokens: absolute cap on the compaction trigger. 0 ⇒ built-in,
	// negative ⇒ disabled.
	WorkingSetTokens int
	// SummaryBudgetFrac: the summary's share of the trigger. 0 ⇒ built-in 0.25.
	SummaryBudgetFrac float64
	// ── Pi-style compaction (agent/compaction.go) ──────────────────────────────
	// PiCompact enables Pi's compaction model: an absolute reserve-token trigger
	// (contextTokens > window - reserveTokens), a keepRecentTokens cut point, and
	// ONE structured LLM summary. Off by default: the structural fold stays the
	// default until the Pi model has been measured.
	PiCompact bool
	// CompactReserveTokens is Pi's reserveTokens: the headroom below the window
	// at which compaction starts. 0 ⇒ the agent package default (16384).
	CompactReserveTokens int
	// CompactKeepRecentTokens is Pi's keepRecentTokens: the recent tail kept
	// verbatim. 0 ⇒ the agent package default (20000).
	CompactKeepRecentTokens int
	// MCPServers is the parsed mcpServers block (empty map when none configured).
	// internal/mcp consumes these to dial servers; internal/config never imports
	// the SDK. Path/env values in command/args/env are already expanded.
	MCPServers map[string]MCPServerEntry
	// MCPMaxExposedTools caps total first-class MCP tools across all servers
	// (DefaultMCPMaxExposedTools when unset).
	MCPMaxExposedTools int
	// MCPDisabled globally disables MCP (env KLOO_MCP / --no-mcp). When true the
	// cli wiring skips connecting any server.
	MCPDisabled bool
	// AllowedImportDirs are extra directories OUTSIDE the workspace root that an
	// AGENTS.md `@import` directive may read from (--allowed-dirs). Empty ⇒ imports
	// are confined to the workspace jail. This is read-only and load-time only: it
	// widens AGENTS.md import resolution, never the model's runtime file tools.
	AllowedImportDirs []string
	// Skills are explicit skill paths (files or directories) from --skills,
	// KLOO_SKILLS (comma-separated) or the profile "skills" key. Discovery from
	// the default locations (~/.kloo/skills, <cwd>/.kloo/skills, .agents/skills)
	// always runs; these are added on top.
	Skills []string
	// Prompts are explicit prompt-template paths (files or directories) from
	// --prompts, KLOO_PROMPTS (comma-separated) or the profile "prompts" key.
	// Discovery from ~/.kloo/prompts always runs; <cwd>/.kloo/prompts only when
	// the project is trusted. These are added on top.
	Prompts []string
	// TrustProject is --trust / KLOO_TRUST_PROJECT: load the current project's
	// skills and prompt templates and remember the project in
	// ~/.kloo/settings.json (the entry paths call trust.Trust once for the run).
	// Off by default — project resources stay unloaded until the user trusts the
	// project (flag, env, saved settings, or the TUI prompt).
	TrustProject bool
	// TrustSource records WHICH rung set TrustProject: "flag" (--trust=true),
	// "env" (KLOO_TRUST_PROJECT truthy), or "" (neither). Diagnostics (doctor)
	// report it; the trust store itself is consulted separately.
	TrustSource string
	// AllowedEnv are extra env var NAMES (--allow-env) forwarded from kloo's own
	// environment into run_command's otherwise least-privilege env — the user-granted
	// passthrough for a trusted deploy/CI secret (e.g. an admin password or CF token).
	// Empty ⇒ only the fixed allowlist (PATH/HOME/…) is exposed.
	AllowedEnv []string
	// JSONSummary, when true (--json), makes a headless run emit a compact
	// machine-readable JSON result line at the end (model/endpoint/ctx/reason/steps/
	// tokens/tokens-per-sec/verify/error/transcript-tail) for benchmarking harnesses.
	JSONSummary bool
	// JSONOnly, when true (--json-only), requires the final assistant answer to be
	// one valid JSON value with no surrounding prose or code fences.
	JSONOnly bool
	// Events, when true (--events or --mode json), makes a headless run emit a
	// JSONL event stream to stdout — a session header, then per-turn / per-tool /
	// per-message events, then a terminal result line — instead of the human log.
	// Machine-readable output only: no prose lines are interleaved.
	Events bool
	// StatusFile, when non-empty (--status-file), writes the run summary JSON after
	// a visible TUI run completes.
	StatusFile string
	// NoThink asks compatible OpenAI-style backends to disable thinking/reasoning
	// for this run by setting reasoning_effort:"none" on chat requests.
	NoThink bool
	// NoThinkExplicit is true when --no-think was explicitly provided. TUI runtime
	// alias switches use this to preserve CLI flag precedence over profile aliases.
	NoThinkExplicit bool
	// ScopeAllow/ScopeDeny/ScopeReadOnly are the raw CLI scope-glob overrides
	// (--allow/--deny/--read-only). nil ⇒ the flag was not set (the .kloo/scope.yaml
	// value for that key stands); a non-nil slice REPLACES the manifest list for that
	// key. The final policy (manifest overlaid with these) is resolved by the CLI via
	// ResolveScope, which needs the workspace dir; Resolve only carries the flags.
	ScopeAllow    []string
	ScopeDeny     []string
	ScopeReadOnly []string
	// PatchOnly (A4) restricts model file changes to edit_file/write_file and
	// withholds the model-facing run_command.
	PatchOnly bool
	// Prechecks/Postchecks (B5) are harness-owned command gates run around the
	// verify command (precheck → verify → postcheck). They are CLI-only, repeatable,
	// and NOT comma-split (a command may contain commas). Verify remains the only
	// positive success signal; a failing hook is non-success with distinct detail.
	Prechecks  []string
	Postchecks []string
	// StopOn (A7) is the resolved hard-stop policy (--stop-on): detectable early
	// terminations for off-scope edits, read-only writes, and repeated verify fails.
	StopOn StopPolicy
	// BenchmarkMode enables automation preset behavior in the CLI runner.
	BenchmarkMode           bool
	Memory                  MemoryConfig
	LLMMaxRetries           int
	LLMRetryableStatusCodes []int
	LLMRetryBaseDelay       time.Duration
	LLMRetryMaxDelay        time.Duration
	LLMColdLoadTimeout      time.Duration
	LLMStreamIdleTimeout    time.Duration
	// VerifyTimeout bounds the VERIFY command (and its --precheck/--postcheck
	// hooks, which run through the same jailed execution). It does NOT bound the
	// advisory lint: see --verify-timeout in docs/configuration.md.
	VerifyTimeout time.Duration
}

// MCPServerEntry is one entry of the profile's reserved "mcpServers" block. It is
// decoded by loadMCPServers and carried on Config; internal/mcp turns it into a
// connection. Exactly one of Command (stdio) or URL (HTTP) is valid — that
// invariant is enforced in internal/mcp (non-fatally), not here. Leading "~"/"~/"
// and "$VAR"/"${VAR}" in Command, each Args element, each Env value, and each
// Headers value are expanded by the loader so internal/mcp receives ready-to-use
// values. Header names are protocol keys and are left literal.
type MCPServerEntry struct {
	Command        string            `json:"command,omitempty"`        // stdio: executable
	Args           []string          `json:"args,omitempty"`           // stdio: args
	Env            map[string]string `json:"env,omitempty"`            // stdio: extra env (merged over os.Environ in internal/mcp)
	URL            string            `json:"url,omitempty"`            // HTTP: endpoint (mutually exclusive with Command)
	Headers        map[string]string `json:"headers,omitempty"`        // HTTP: static request headers; values are expanded
	ExposeMode     string            `json:"exposeMode,omitempty"`     // curated | lazy | all ("" ⇒ curated if Expose set else lazy)
	Expose         []string          `json:"expose,omitempty"`         // curated allowlist (original MCP tool names)
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"` // per-call CallTool timeout (0 ⇒ default)
	Disabled       bool              `json:"disabled,omitempty"`       // per-server kill-switch
}

type MemoryConfig struct {
	Enabled        bool
	Server         string
	RecallTool     string
	StoreTool      string
	MaxRecallBytes int
	StoreOnFailure bool
}

// Flags carries the explicitly-set CLI overrides. A nil field means "the flag
// was not provided" (so it does not win over env/profile); the CLI layer builds
// this from cobra's Changed() checks so an unset flag stays nil.
type Flags struct {
	Endpoint    *string
	Model       *string
	Provider    *string
	Temperature *float64
	MaxSteps    *int
	// MaxTokens (--max-tokens) caps CUMULATIVE tokens for the run. The budget
	// machinery has always supported it (runBudget.Check), but every effort tier
	// sets 0 and there was no way to reach it from the CLI — so in practice a run
	// had no token ceiling at all and could spend millions before any other rail
	// noticed. nil ⇒ not set on the CLI.
	MaxTokens *int
	// MaxOutputTokens (--max-output-tokens) is the PER-REQUEST completion cap.
	// Distinct from MaxTokens, which is the whole run's cumulative ceiling.
	MaxOutputTokens *int
	NoFinalAnswer   *bool
	// NoChatGate (--no-chat-gate) turns the conversational gate off. nil ⇒ unset.
	NoChatGate *bool
	Mode       *string
	Effort     *string
	// MaxContextTokens (--ctx) overrides the per-step context window above the
	// profile/bundled/built-in defaults. nil ⇒ not set on the CLI.
	MaxContextTokens *int
	// CuratorBudgetTokens (--curator-budget) caps the per-step assembled repo map,
	// independent of the model window. nil ⇒ not set on the CLI.
	CuratorBudgetTokens *int
	// MapPosition (--map-position) is "tail" or "system". nil ⇒ not set on the CLI.
	MapPosition *string
	// RepeatNudgeRounds / RepeatAbortRounds (--repeat-nudge-rounds /
	// --repeat-abort-rounds) tune the repetition rail. nil ⇒ not set on the CLI.
	RepeatNudgeRounds       *int
	RepeatAbortRounds       *int
	ExploreNudgeRounds      *int
	ExploreAbortRounds      *int
	ExploreTotalCap         *int
	ExploreTokenCap         *int
	ExploreSaturationWindow *int
	ExploreSaturationMin    *float64
	UsableWindowFrac        *float64
	CompactTriggerFrac      *float64
	WorkingSetTokens        *int
	// PromptCache (--prompt-cache) is "auto", "off" or "on". nil ⇒ not set on the CLI.
	PromptCache *string
	// StrictModel (--strict-model) fails a run whose model the endpoint doesn't list.
	StrictModel *bool
	// NoMCP, when non-nil, forces MCP on/off above env+profile (true ⇒ disabled).
	// The cobra --no-mcp flag is wired in Phase 03; this field is the resolve seam.
	NoMCP *bool
	// AllowedImportDirs (--allowed-dirs) whitelists dirs outside the workspace that
	// an AGENTS.md `@import` may read from. nil ⇒ not set on the CLI.
	AllowedImportDirs []string
	// Skills (--skills) are explicit skill paths. nil ⇒ unset.
	Skills []string
	// Prompts (--prompts) are explicit prompt-template paths. nil ⇒ unset.
	Prompts []string
	// TrustProject (--trust) trusts the project in the current directory for
	// project skills and prompt templates and saves it to ~/.kloo/settings.json.
	// nil ⇒ unset.
	TrustProject *bool
	// AllowedEnv (--allow-env) names env vars forwarded into run_command. nil ⇒ unset.
	AllowedEnv []string
	// JSONSummary (--json) emits a machine-readable headless result line. nil ⇒ unset.
	JSONSummary *bool
	// JSONOnly (--json-only) validates the final assistant answer as strict JSON.
	JSONOnly *bool
	// Events (--events / --mode json) emits the JSONL event stream.
	Events *bool
	// StatusFile (--status-file) writes the reusable run summary JSON. nil ⇒ unset.
	StatusFile *string
	// NoThink (--no-think) asks compatible backends to disable reasoning. nil ⇒ unset.
	NoThink *bool
	// ScopeAllow/ScopeDeny/ScopeReadOnly (--allow/--deny/--read-only) are the raw
	// scope-glob overrides. nil ⇒ flag not set (leaves the manifest key untouched).
	ScopeAllow    []string
	ScopeDeny     []string
	ScopeReadOnly []string
	// PatchOnly (--patch-only) restricts model file changes to the exact-edit tools.
	PatchOnly *bool
	// Prechecks/Postchecks (--precheck/--postcheck) are the harness-owned verify
	// gates. nil ⇒ flag not set.
	Prechecks  []string
	Postchecks []string
	// StopOn (--stop-on) carries the raw hard-stop rule tokens; parsed in Resolve so
	// a bad rule surfaces as a config error.
	StopOn                  []string
	BenchmarkMode           *bool
	LLMMaxRetries           *int
	LLMRetryableStatusCodes []int
	LLMRetryBaseDelay       *time.Duration
	LLMRetryMaxDelay        *time.Duration
	LLMColdLoadTimeout      *time.Duration
	LLMStreamIdleTimeout    *time.Duration
	// VerifyTimeout is --verify-timeout. nil ⇒ flag not set.
	VerifyTimeout *time.Duration
	// Distill (--distill / --no-distill), DistillProvider (--distill-provider),
	// DistillModel (--distill-model), DistillEndpoint (--distill-endpoint) and
	// DistillMaxWords (--distill-max-words) configure the compaction summariser.
	// nil ⇒ flag not set.
	Distill         *bool
	DistillProvider *string
	DistillModel    *string
	DistillEndpoint *string
	DistillMaxWords *int
	// RunTokenBudget opts in to the computed run token ceiling (see Config).
	// nil ⇒ not set on the CLI.
	RunTokenBudget *bool
	// PiCompact / CompactReserveTokens / CompactKeepRecentTokens configure the
	// Pi-style compactor (agent/compaction.go). nil ⇒ not set on the CLI.
	PiCompact               *bool
	CompactReserveTokens    *int
	CompactKeepRecentTokens *int
}

// profileEntry is the per-model override shape in the profile JSON file:
//
//	{ "qwen2.5-coder": {"toolFormat": "native", "temperature": 0.2, "fewShotPath": "..."} }
type profileEntry struct {
	ToolFormat              *string  `json:"toolFormat,omitempty"`
	Temperature             *float64 `json:"temperature,omitempty"`
	FewShotPath             *string  `json:"fewShotPath,omitempty"`
	MaxContextTokens        *int     `json:"maxContextTokens,omitempty"`
	CuratorBudgetTokens     *int     `json:"curatorBudgetTokens,omitempty"`
	MapPosition             *string  `json:"mapPosition,omitempty"`
	PromptCache             *string  `json:"promptCache,omitempty"`
	MaxTokens               *int     `json:"maxTokens,omitempty"`
	MaxWallClockSeconds     *int     `json:"maxWallClockSeconds,omitempty"`
	ChurnRounds             *int     `json:"churnRounds,omitempty"`
	RepeatNudgeRounds       *int     `json:"repeatNudgeRounds,omitempty"`
	RepeatAbortRounds       *int     `json:"repeatAbortRounds,omitempty"`
	ExploreNudgeRounds      *int     `json:"exploreNudgeRounds,omitempty"`
	ExploreAbortRounds      *int     `json:"exploreAbortRounds,omitempty"`
	ExploreTotalCap         *int     `json:"exploreTotalCap,omitempty"`
	ExploreTokenCap         *int     `json:"exploreTokenCap,omitempty"`
	ExploreSaturationWindow *int     `json:"exploreSaturationWindow,omitempty"`
	ExploreSaturationMin    *float64 `json:"exploreSaturationMin,omitempty"`
	UsableWindowFrac        *float64 `json:"usableWindowFrac,omitempty"`
	CompactTriggerFrac      *float64 `json:"compactTriggerFrac,omitempty"`
	WorkingSetTokens        *int     `json:"workingSetTokens,omitempty"`
	RunTokenBudget          *bool    `json:"runTokenBudget,omitempty"`
	PiCompact               *bool    `json:"piCompact,omitempty"`
	CompactReserveTokens    *int     `json:"compactReserveTokens,omitempty"`
	CompactKeepRecentTokens *int     `json:"compactKeepRecentTokens,omitempty"`
	NoThink                 *bool    `json:"noThink,omitempty"`
	NoChatGate              *bool    `json:"noChatGate,omitempty"`
	LLMMaxRetries           *int     `json:"llmMaxRetries,omitempty"`
	LLMRetryCodes           []int    `json:"llmRetryCodes,omitempty"`
	LLMRetryBaseDelay       *string  `json:"llmRetryBaseDelay,omitempty"`
	LLMRetryMaxDelay        *string  `json:"llmRetryMaxDelay,omitempty"`
	LLMColdLoadTimeout      *string  `json:"llmColdLoadTimeout,omitempty"`
	LLMStreamIdleTimeout    *string  `json:"llmStreamIdleTimeout,omitempty"`
	VerifyTimeout           *string  `json:"verifyTimeout,omitempty"`
}

// providerEntry is one entry of the reserved "providers" profile block, selected
// by name via --provider / KLOO_PROVIDER. It bundles the endpoint and bearer key
// for a service (OpenRouter, Together, a local server …) — the model id itself is
// supplied at runtime (--model / KLOO_MODEL / the /model command), so provider and
// model stay independent axes. APIKey is expandValue'd; prefer a "${ENV_VAR}"
// reference over an inline secret, since the profile file is a trust root (same
// guidance as mcpServers headers).
type providerEntry struct {
	Endpoint string `json:"endpoint,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
	// Models maps a short local alias to the provider's REAL model id, e.g.
	// {"dsv4": "deepseek/deepseek-v4-flash"}. Hosted ids are long and easy to
	// mistype, and a typo used to resolve to nothing and silently fall through to
	// the 8000-token built-in window. The alias is expanded BEFORE the per-model
	// profile lookup and the bundled-defaults table, so both see the real id.
	Models map[string]string `json:"models,omitempty"`
	// DefaultModel is the model to use when neither --model nor KLOO_MODEL names
	// one and THIS provider is selected. It belongs per provider rather than only
	// at the top level because the right model depends on who is serving: the
	// built-in fallback ("local") is meaningful to a llama.cpp server and
	// meaningless to a hosted endpoint, which rejects it outright. It may be an
	// alias from Models — it is resolved before expansion, so both work.
	DefaultModel string `json:"defaultModel,omitempty"`
}

// loadProviders reads the reserved "providers" block from the profile file. Like
// loadMCPServers/loadEffortOverride: a missing file or absent block ⇒ nil map and
// no error; a malformed file ⇒ an error wrapping ErrProfileParse. The block is an
// object, so its presence never disturbs the legacy top-level
// map[string]profileEntry decode in loadProfileEntry.
func loadProviders(profilePath string) (map[string]providerEntry, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return nil, err
	}
	var file struct {
		Providers map[string]providerEntry `json:"providers"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	return file.Providers, nil
}

// loadDefaultProvider reads the reserved top-level "defaultProvider" key: the
// provider to use when neither --provider nor KLOO_PROVIDER names one. It exists
// because a profile that defines exactly one provider still required the flag on
// every single invocation, and forgetting it failed in a way that pointed at the
// network rather than at the missing flag.
func loadDefaultProvider(profilePath string) (string, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return "", err
	}
	var file struct {
		DefaultProvider string `json:"defaultProvider"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	return strings.TrimSpace(file.DefaultProvider), nil
}

// loadDefaultModel reads the reserved top-level "defaultModel" key: the fallback
// model when no flag, env or provider default names one. It is the cross-provider
// rung, below a provider's own defaultModel.
func loadDefaultModel(profilePath string) (string, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return "", err
	}
	var file struct {
		DefaultModel string `json:"defaultModel"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	return strings.TrimSpace(file.DefaultModel), nil
}

// distillEntry is the reserved top-level "distill" profile block: the file rung
// of the same knobs --distill-* and KLOO_DISTILL_* set. A pointer field means
// "absent", so a block that sets only maxWords leaves the route alone.
//
//	{ "distill": {"enabled": true, "provider": "openrouter",
//	              "model": "qwen-32b", "maxWords": 400} }
type distillEntry struct {
	Enabled  *bool  `json:"enabled,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	// APIKey is expandValue'd — prefer "${SOME_TOKEN}" over an inline secret, as
	// with providers and mcpServers. Usually unset: a named provider carries its
	// own key, and without one the run's key is used.
	APIKey   string `json:"apiKey,omitempty"`
	MaxWords *int   `json:"maxWords,omitempty"`
}

// loadDistill reads the reserved top-level "distill" block. Like loadProviders:
// a missing file or absent block ⇒ nil and no error; a malformed file ⇒ an error
// wrapping ErrProfileParse.
func loadDistill(profilePath string) (*distillEntry, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return nil, err
	}
	var file struct {
		Distill *distillEntry `json:"distill"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	return file.Distill, nil
}

// resolveDistill layers the distiller settings onto cfg: flag > env > the
// profile's "distill" block > built-in. providerModels is the SELECTED provider's
// alias map, used to expand a distill model alias when no --distill-provider of
// its own is named — so `--provider openrouter --distill-model cheap` works
// without naming the provider twice.
//
// Every rung may be absent, and all-absent must resolve to today's behaviour
// exactly: enabled, no route, no word override. That is the whole contract — the
// feature is generic because "unset" is the shipping default, not a model name.
func resolveDistill(cfg *Config, flags Flags, getenv func(string) string, profilePath string, providerModels map[string]string) error {
	cfg.DistillEnabled = true

	entry, err := loadDistill(profilePath)
	if err != nil {
		return err
	}
	if entry != nil {
		if entry.Enabled != nil {
			cfg.DistillEnabled = *entry.Enabled
		}
		cfg.DistillProvider = strings.TrimSpace(entry.Provider)
		cfg.DistillModel = strings.TrimSpace(entry.Model)
		cfg.DistillEndpoint = strings.TrimSpace(entry.Endpoint)
		if entry.APIKey != "" {
			cfg.DistillAPIKey = expandValue(entry.APIKey)
		}
		if entry.MaxWords != nil {
			cfg.DistillMaxWords = *entry.MaxWords
		}
	}

	// Env rung. KLOO_DISTILL keeps the opt-out spelling the agent package has
	// always honoured (0/false/no/off ⇒ off) so an existing script keeps working.
	if v := strings.ToLower(strings.TrimSpace(getenv(EnvDistill))); v != "" {
		switch v {
		case "0", "false", "no", "off":
			cfg.DistillEnabled = false
		default:
			cfg.DistillEnabled = true
		}
	}
	if v := strings.TrimSpace(getenv(EnvDistillProvider)); v != "" {
		cfg.DistillProvider = v
	}
	if v := strings.TrimSpace(getenv(EnvDistillModel)); v != "" {
		cfg.DistillModel = v
	}
	if v := strings.TrimSpace(getenv(EnvDistillEndpoint)); v != "" {
		cfg.DistillEndpoint = v
	}
	if v := strings.TrimSpace(getenv(EnvDistillMaxWords)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("config: %s=%q is not a number", EnvDistillMaxWords, v)
		}
		cfg.DistillMaxWords = n
	}

	// Flag rung.
	if flags.Distill != nil {
		cfg.DistillEnabled = *flags.Distill
	}
	if flags.DistillProvider != nil {
		cfg.DistillProvider = strings.TrimSpace(*flags.DistillProvider)
	}
	if flags.DistillModel != nil {
		cfg.DistillModel = strings.TrimSpace(*flags.DistillModel)
	}
	if flags.DistillEndpoint != nil {
		cfg.DistillEndpoint = strings.TrimSpace(*flags.DistillEndpoint)
	}
	if flags.DistillMaxWords != nil {
		cfg.DistillMaxWords = *flags.DistillMaxWords
	}

	// A negative word cap has no meaning here. kloo's sign convention is
	// "0 ⇒ compute it, negative ⇒ disable", and a brief with no length guidance is
	// not a feature — it is an unbounded rewrite of the run's own memory. Refuse it
	// at startup rather than silently clamping, so a typo is visible.
	if cfg.DistillMaxWords < 0 {
		return fmt.Errorf("config: distill maxWords must be positive (got %d; 0 ⇒ built-in default)", cfg.DistillMaxWords)
	}

	// A named distill provider resolves exactly like --provider: endpoint, key and
	// alias map come from the profile, and an unknown name is a startup error
	// rather than a silent fall-through to the run's own model.
	if cfg.DistillProvider != "" {
		providers, err := loadProviders(profilePath)
		if err != nil {
			return err
		}
		p, ok := providers[cfg.DistillProvider]
		if !ok {
			return unknownDistillProviderError(cfg.DistillProvider, profilePath, providers)
		}
		if p.Endpoint != "" && cfg.DistillEndpoint == "" {
			cfg.DistillEndpoint = p.Endpoint
		}
		if p.APIKey != "" && cfg.DistillAPIKey == "" {
			cfg.DistillAPIKey = expandValue(p.APIKey)
		}
		if cfg.DistillModel == "" {
			cfg.DistillModel = strings.TrimSpace(p.DefaultModel)
		}
		providerModels = p.Models
	}
	if real, ok := providerModels[cfg.DistillModel]; ok && real != "" {
		cfg.DistillModel = real
	}

	// An endpoint with no model would send the run's own model id to a different
	// server, which is the one combination that is almost certainly a mistake: the
	// id a hosted provider rejects is exactly the one your local server serves.
	if cfg.DistillModel == "" && cfg.DistillEndpoint != "" {
		return fmt.Errorf("config: a distill endpoint needs a distill model (set --distill-model, or drop the endpoint to distil on the run's own model)")
	}
	return nil
}

// unknownDistillProviderError mirrors unknownProviderError for the distill axis,
// naming the flag the user actually typed.
func unknownDistillProviderError(name, profilePath string, providers map[string]providerEntry) error {
	known := make([]string, 0, len(providers))
	for n := range providers {
		known = append(known, n)
	}
	sort.Strings(known)
	msg := fmt.Sprintf("config: unknown --distill-provider %q", name)
	if len(known) == 0 {
		return fmt.Errorf("%s: the profile defines no \"providers\" block", msg)
	}
	return fmt.Errorf("%s (known: %s)", msg, strings.Join(known, ", "))
}

// ProviderInfo is a named provider's resolved endpoint + key, suitable for
// live provider switching in the TUI without re-parsing the full config.
type ProviderInfo struct {
	Name     string
	Endpoint string
	APIKey   string
}

// ListProviders returns all providers from the profile in sorted name order.
// Used by the TUI's /provider command to offer live endpoint+key switching.
// A missing or empty providers block returns nil without error.
func ListProviders(profilePath string, getenv func(string) string) ([]ProviderInfo, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	providers, err := loadProviders(profilePath)
	if err != nil || len(providers) == 0 {
		return nil, err
	}
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ProviderInfo, 0, len(names))
	for _, name := range names {
		p := providers[name]
		key := ""
		if p.APIKey != "" {
			key = expandValue(p.APIKey)
		}
		if v := getenv(EnvAPIKey); v != "" {
			key = v
		}
		out = append(out, ProviderInfo{Name: name, Endpoint: p.Endpoint, APIKey: key})
	}
	return out, nil
}

// applyModelTuning layers a per-model entry's non-nil tuning fields onto cfg
// (toolFormat, temperature, few-shot, context/budget knobs). The model id and the
// endpoint/key are resolved on separate axes; this applies tuning only, so it is
// shared by the provider-alias path and the legacy top-level path.
func applyModelTuning(cfg *Config, e profileEntry) {
	if e.ToolFormat != nil {
		cfg.ToolFormat = *e.ToolFormat
	}
	if e.Temperature != nil {
		cfg.Temperature = *e.Temperature
	}
	if e.FewShotPath != nil {
		cfg.FewShotPath = *e.FewShotPath
	}
	if e.MaxContextTokens != nil {
		cfg.MaxContextTokens = *e.MaxContextTokens
		cfg.MaxContextTokensExplicit = true
	}
	if e.CuratorBudgetTokens != nil {
		cfg.CuratorBudgetTokens = *e.CuratorBudgetTokens
	}
	if e.MapPosition != nil {
		cfg.MapPosition = *e.MapPosition
	}
	if e.PromptCache != nil && IsPromptCacheMode(*e.PromptCache) {
		cfg.PromptCache = *e.PromptCache
	}
	if e.MaxTokens != nil {
		cfg.MaxTokens = *e.MaxTokens
	}
	if e.MaxWallClockSeconds != nil {
		cfg.MaxWallClockSeconds = *e.MaxWallClockSeconds
	}
	if e.ChurnRounds != nil {
		cfg.ChurnRounds = *e.ChurnRounds
	}
	if e.RepeatNudgeRounds != nil {
		cfg.RepeatNudgeRounds = *e.RepeatNudgeRounds
	}
	if e.RepeatAbortRounds != nil {
		cfg.RepeatAbortRounds = *e.RepeatAbortRounds
	}
	if e.ExploreNudgeRounds != nil {
		cfg.ExploreNudgeRounds = *e.ExploreNudgeRounds
	}
	if e.ExploreAbortRounds != nil {
		cfg.ExploreAbortRounds = *e.ExploreAbortRounds
	}
	if e.ExploreTotalCap != nil {
		cfg.ExploreTotalCap = *e.ExploreTotalCap
	}
	if e.ExploreTokenCap != nil {
		cfg.ExploreTokenCap = *e.ExploreTokenCap
	}
	if e.ExploreSaturationWindow != nil {
		cfg.ExploreSaturationWindow = *e.ExploreSaturationWindow
	}
	if e.ExploreSaturationMin != nil {
		cfg.ExploreSaturationMin = *e.ExploreSaturationMin
	}
	if e.UsableWindowFrac != nil {
		cfg.UsableWindowFrac = *e.UsableWindowFrac
	}
	if e.WorkingSetTokens != nil {
		cfg.WorkingSetTokens = *e.WorkingSetTokens
	}
	if e.RunTokenBudget != nil {
		cfg.RunTokenBudget = *e.RunTokenBudget
	}
	if e.PiCompact != nil {
		cfg.PiCompact = *e.PiCompact
	}
	if e.CompactReserveTokens != nil {
		cfg.CompactReserveTokens = *e.CompactReserveTokens
	}
	if e.CompactKeepRecentTokens != nil {
		cfg.CompactKeepRecentTokens = *e.CompactKeepRecentTokens
	}
	if e.CompactTriggerFrac != nil {
		cfg.CompactTriggerFrac = *e.CompactTriggerFrac
	}
	if e.NoThink != nil {
		cfg.NoThink = *e.NoThink
	}
	if e.NoChatGate != nil {
		cfg.NoChatGate = *e.NoChatGate
	}
	if e.LLMMaxRetries != nil {
		cfg.LLMMaxRetries = *e.LLMMaxRetries
	}
	if e.LLMRetryCodes != nil {
		cfg.LLMRetryableStatusCodes = normalizeStatusCodes(e.LLMRetryCodes)
	}
	if e.LLMRetryBaseDelay != nil {
		if d, err := parseDurationSetting(*e.LLMRetryBaseDelay); err == nil {
			cfg.LLMRetryBaseDelay = d
		}
	}
	if e.LLMRetryMaxDelay != nil {
		if d, err := parseDurationSetting(*e.LLMRetryMaxDelay); err == nil {
			cfg.LLMRetryMaxDelay = d
		}
	}
	if e.LLMColdLoadTimeout != nil {
		if d, err := parseDurationSetting(*e.LLMColdLoadTimeout); err == nil {
			cfg.LLMColdLoadTimeout = d
		}
	}
	if e.LLMStreamIdleTimeout != nil {
		if d, err := parseDurationSetting(*e.LLMStreamIdleTimeout); err == nil {
			cfg.LLMStreamIdleTimeout = d
		}
	}
	if e.VerifyTimeout != nil {
		if d, err := parseDurationSetting(*e.VerifyTimeout); err == nil {
			cfg.VerifyTimeout = d
		}
	}
}

// Resolve computes the effective Config from the precedence chain
// flags > env > user profile-file > bundled per-model defaults > built-in
// defaults. The bundled layer (applyBundledDefaults) runs after the model id is
// resolved and before the user's per-model tuning, so a known model "just works"
// while the user profile, env, and flags still win.
//
// getenv looks up an environment variable (pass os.Getenv in production; a map
// closure in tests). profilePath points at the profile JSON; when empty the
// default (~/.config/kloo/profiles.json) is used. A missing profile file yields
// defaults with no error; a malformed one returns an error wrapping
// ErrProfileParse.
func Resolve(flags Flags, getenv func(string) string, profilePath string) (Config, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	cfg := Config{
		Endpoint:                DefaultEndpoint,
		Model:                   DefaultModel,
		Temperature:             DefaultTemperature,
		MaxSteps:                DefaultMaxSteps,
		Mode:                    DefaultMode,
		ToolFormat:              DefaultToolFormat,
		MaxContextTokens:        DefaultMaxContextTokens,
		CuratorBudgetTokens:     DefaultCuratorBudgetTokens,
		MapPosition:             DefaultMapPosition,
		PromptCache:             DefaultPromptCache,
		MaxTokens:               DefaultMaxTokens,
		MaxWallClockSeconds:     DefaultMaxWallClockSeconds,
		ChurnRounds:             DefaultChurnRounds,
		LLMMaxRetries:           DefaultLLMMaxRetries,
		LLMRetryableStatusCodes: slices.Clone(DefaultLLMRetryableStatusCodes),
		LLMRetryBaseDelay:       DefaultLLMRetryBaseDelay,
		LLMRetryMaxDelay:        DefaultLLMRetryMaxDelay,
		LLMColdLoadTimeout:      DefaultLLMColdLoadTimeout,
		LLMStreamIdleTimeout:    DefaultLLMStreamIdle,
		VerifyTimeout:           DefaultVerifyTimeout,
	}

	// Effort tier (flag > env > default): seeds the loop budgets + churn from a
	// named intensity level, replacing the flat defaults. It does NOT set the
	// model — that's a separate axis (--model / KLOO_MODEL / profile). A per-tier
	// "efforts" override in the profile file adjusts the tier; env/flags/per-model
	// profile still win on top (below). medium == the legacy defaults, so an unset
	// effort changes nothing.
	effort := DefaultEffort
	if v := getenv(EnvEffort); IsEffort(v) {
		effort = v
	}
	if flags.Effort != nil {
		effort = *flags.Effort
	}
	tier := lookupEffort(effort)
	if ov, err := loadEffortOverride(profilePath, effort); err != nil {
		return Config{}, err
	} else if ov != nil {
		applyEffortOverride(&tier, ov)
	}
	cfg.Effort = effort
	cfg.MaxSteps = tier.MaxSteps
	cfg.ChurnRounds = tier.ChurnRounds
	cfg.MaxTokens = tier.MaxTokens
	cfg.MaxWallClockSeconds = tier.MaxWallClockSeconds

	// Provider axis (flag > env). A provider bundles an endpoint + bearer key
	// under a short name, so `--provider openrouter --model deepseek/deepseek-v4-flash`
	// fully describes where to send which model — decoupling the provider from the
	// model (the same model is served by many providers). The endpoint/key land at
	// the PROFILE layer here, so KLOO_ENDPOINT/KLOO_API_KEY and --endpoint still win
	// in the env/flag layers below.
	provider := getenv(EnvProvider)
	providerSource := ""
	if provider != "" {
		providerSource = "env"
	}
	if flags.Provider != nil {
		provider, providerSource = *flags.Provider, "flag"
	}
	// Profile default, BELOW flag and env: a profile that defines one provider
	// should not need --provider on every invocation. Resolved before the provider
	// block is loaded so everything downstream — endpoint, key, alias expansion —
	// behaves exactly as if the flag had been passed.
	providerFromDefault := false
	if provider == "" {
		def, err := loadDefaultProvider(profilePath)
		if err != nil {
			return Config{}, err
		}
		if def != "" {
			provider, providerFromDefault, providerSource = def, true, "profile"
		}
	}
	cfg.Provider = provider
	cfg.ProviderSource = providerSource

	var providerModels map[string]string
	var providerDefaultModel string
	if provider != "" {
		// A provider can ONLY come from a profile — its endpoint, key and model
		// aliases have no other source. So this is the one axis where an absent
		// profile is fatal, and it must say so: before this check the run failed
		// with `unknown --provider "lokalai"`, which sent the user looking for a
		// typo in a file that was never found in the first place.
		if profilePath == "" {
			if found, candidates := FindProfile(workspaceDir()); found == "" {
				return Config{}, profileNotFoundError(
					fmt.Sprintf("--provider %q needs one", provider), candidates)
			}
		}
		providers, err := loadProviders(profilePath)
		if err != nil {
			return Config{}, err
		}
		p, ok := providers[provider]
		if !ok {
			if providerFromDefault {
				return Config{}, unknownDefaultProviderError(provider, profilePath, providers)
			}
			return Config{}, unknownProviderError(provider, profilePath, providers)
		}
		if p.Endpoint != "" {
			cfg.Endpoint = p.Endpoint
		}
		if p.APIKey != "" {
			cfg.APIKey = expandValue(p.APIKey)
		}
		providerModels = p.Models
		providerDefaultModel = strings.TrimSpace(p.DefaultModel)
	}

	// Resolve the model selector (flag > env > default). The model id is used
	// verbatim — a provider supplies only the endpoint+key, so the same raw id
	// (e.g. "deepseek/deepseek-v4-flash") describes which model to serve.
	// Model selector: flag > env > the selected provider's defaultModel > the
	// profile's top-level defaultModel > the built-in. Without the provider rungs,
	// selecting a provider and nothing else resolved the endpoint and key correctly
	// and then sent the built-in "local", which a hosted endpoint rejects — the
	// config was right and the run still failed.
	modelSel := DefaultModel
	if def, err := loadDefaultModel(profilePath); err != nil {
		return Config{}, err
	} else if def != "" {
		modelSel = def
	}
	if providerDefaultModel != "" {
		modelSel = providerDefaultModel
	}
	if v := getenv(EnvModel); v != "" {
		modelSel = v
	}
	if flags.Model != nil {
		modelSel = *flags.Model
	}
	// Expand a provider model alias to the real id BEFORE anything keys off the
	// model: the per-model profile entry and the bundled-defaults table both match
	// on the id, so an unexpanded alias silently misses both layers.
	// A model alias with no --provider is almost always a forgotten flag, and
	// until the guard it failed in the most confusing way available: the alias
	// stayed literal, the endpoint fell back to the built-in (then localhost),
	// the key stayed unset, and kloo retried against a server that was not
	// running. Real incident: `kloo --profile ~/etc/kloo.json --model glm`
	// (no --provider) spent 1m26s on "connection refused" while the endpoint
	// that serves glm was perfectly healthy. Catch it here, where the answer
	// is unambiguous.
	if provider == "" && getenv(EnvEndpoint) == "" && flags.Endpoint == nil {
		if owners := providersDefiningAlias(profilePath, modelSel); len(owners) > 0 {
			return Config{}, aliasNeedsProviderError(modelSel, owners)
		}
	}
	if real, ok := providerModels[modelSel]; ok && real != "" {
		modelSel = real
	}
	cfg.Model = modelSel

	// Distiller route + brief size. Resolved here, where the selected provider's
	// alias map is still in hand, so a distill model may be spelled as an alias.
	if err := resolveDistill(&cfg, flags, getenv, profilePath, providerModels); err != nil {
		return Config{}, err
	}

	// Capture the user's per-model tuning entry (legacy top-level per-model map,
	// keyed by model name) instead of applying it inline, so the bundled-defaults
	// layer can run between model-id resolution and user tuning.
	userTuning, err := loadProfileEntry(profilePath, cfg.Model)
	if err != nil {
		return Config{}, err
	}

	// BUNDLED defaults layer: below the user profile, above the flat built-ins.
	// Keyed by the *resolved* model id (post provider-alias), it overwrites only
	// the flat built-in fields (ToolFormat/Temperature/MaxContextTokens). An
	// unknown model gets the generic fallback (== built-ins ⇒ no change).
	applyBundledDefaults(&cfg, cfg.Model)

	// User profile tuning ALWAYS wins over bundled (non-nil fields overwrite).
	if userTuning != nil {
		applyModelTuning(&cfg, *userTuning)
	}

	// MCP servers + cap (reserved profile keys; never collide with model entries —
	// see loadMCPServers). The global enable/disable switch is applied in the
	// env/flag layers below so it honours flags > env > profile.
	servers, maxExposed, err := loadMCPServers(profilePath)
	if err != nil {
		return Config{}, err
	}
	cfg.MCPServers = servers
	if maxExposed > 0 {
		cfg.MCPMaxExposedTools = maxExposed
	} else {
		cfg.MCPMaxExposedTools = DefaultMCPMaxExposedTools
	}
	if profSkills, err := loadSkillsProfile(profilePath); err != nil {
		return Config{}, err
	} else if len(profSkills) > 0 {
		cfg.Skills = profSkills
	}
	if profPrompts, err := loadPromptsProfile(profilePath); err != nil {
		return Config{}, err
	} else if len(profPrompts) > 0 {
		cfg.Prompts = profPrompts
	}
	if mem, err := loadMemoryConfig(profilePath); err != nil {
		return Config{}, err
	} else if mem != nil {
		cfg.Memory = *mem
	}

	// Env layer (above profile).
	if v := getenv(EnvEndpoint); v != "" {
		cfg.Endpoint = v
	}
	if v := getenv(EnvMCP); v == "0" || strings.EqualFold(v, "false") {
		cfg.MCPDisabled = true
	}
	if v := getenv(EnvCuratorBudget); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.CuratorBudgetTokens = n
		}
	}
	if v := getenv(EnvPromptCache); v != "" {
		if m := strings.ToLower(strings.TrimSpace(v)); IsPromptCacheMode(m) {
			cfg.PromptCache = m
		}
	}
	if v := getenv(EnvContextTokens); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.MaxContextTokens = n
		}
	}
	if v := getenv(EnvRepeatNudgeRounds); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.RepeatNudgeRounds = n
		}
	}
	if v := getenv(EnvRepeatAbortRounds); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.RepeatAbortRounds = n
		}
	}
	if v := getenv(EnvExploreNudgeRounds); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.ExploreNudgeRounds = n
		}
	}
	if v := getenv(EnvExploreAbortRounds); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.ExploreAbortRounds = n
		}
	}
	// Signed: a NEGATIVE value disables these rails, so the usual ">0" guard would
	// silently swallow the only way to turn them off.
	if v := getenv(EnvExploreTokenCap); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.ExploreTokenCap = n
		}
	}
	if v := getenv(EnvExploreSaturationWindow); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.ExploreSaturationWindow = n
		}
	}
	if v := getenv(EnvExploreSaturationMin); v != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f > 0 {
			cfg.ExploreSaturationMin = f
		}
	}
	if v := getenv(EnvExploreTotalCap); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.ExploreTotalCap = n
		}
	}
	if v := getenv(EnvUsableWindowFrac); v != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f > 0 && f <= 1 {
			cfg.UsableWindowFrac = f
		}
	}
	if v := getenv(EnvCompactTriggerFrac); v != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f > 0 && f <= 1 {
			cfg.CompactTriggerFrac = f
		}
	}
	// No positivity guard: a NEGATIVE value is how the cap is switched off, and
	// rejecting it would swallow the only way to get the old fraction-only trigger.
	if v := getenv(EnvWorkingSetTokens); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.WorkingSetTokens = n
		}
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(EnvRunTokenBudget))); v != "" {
		switch v {
		case "1", "true", "yes", "on":
			cfg.RunTokenBudget = true
		case "0", "false", "no", "off":
			cfg.RunTokenBudget = false
		}
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(EnvPiCompact))); v != "" {
		switch v {
		case "1", "true", "yes", "on":
			cfg.PiCompact = true
		case "0", "false", "no", "off":
			cfg.PiCompact = false
		}
	}
	if v := getenv(EnvCompactReserve); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.CompactReserveTokens = n
		}
	}
	if v := getenv(EnvCompactKeepRecent); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.CompactKeepRecentTokens = n
		}
	}
	if v := strings.TrimSpace(getenv(EnvSkills)); v != "" {
		cfg.Skills = splitCSV(v)
	}
	if v := strings.TrimSpace(getenv(EnvPrompts)); v != "" {
		cfg.Prompts = splitCSV(v)
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(EnvTrustProject))); v != "" {
		switch v {
		case "1", "true", "yes", "on":
			cfg.TrustProject = true
			cfg.TrustSource = "env"
		case "0", "false", "no", "off":
			cfg.TrustProject = false
			cfg.TrustSource = ""
		}
	}
	// Again no positivity guard: an out-of-range value is how the summary budget is
	// switched off, so rejecting it would swallow the only way to back it out.
	if v := getenv(EnvSummaryBudgetFrac); v != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			cfg.SummaryBudgetFrac = f
		}
	}
	if v := getenv(EnvLLMMaxRetries); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.LLMMaxRetries = n
		}
	}
	if v := getenv(EnvLLMRetryCodes); v != "" {
		if codes, err := parseStatusCodes(v); err == nil {
			cfg.LLMRetryableStatusCodes = codes
		}
	}
	if v := getenv(EnvLLMRetryBaseDelay); v != "" {
		if d, err := parseDurationSetting(v); err == nil {
			cfg.LLMRetryBaseDelay = d
		}
	}
	if v := getenv(EnvLLMRetryMaxDelay); v != "" {
		if d, err := parseDurationSetting(v); err == nil {
			cfg.LLMRetryMaxDelay = d
		}
	}
	if v := getenv(EnvLLMColdLoadTimeout); v != "" {
		if d, err := parseDurationSetting(v); err == nil {
			cfg.LLMColdLoadTimeout = d
		}
	}
	if v := getenv(EnvLLMStreamIdleTimeout); v != "" {
		if d, err := parseDurationSetting(v); err == nil {
			cfg.LLMStreamIdleTimeout = d
		}
	}
	if v := getenv(EnvVerifyTimeout); v != "" {
		if d, err := parseDurationSetting(v); err == nil {
			cfg.VerifyTimeout = d
		}
	}
	if v := getenv(EnvAPIKey); v != "" {
		cfg.APIKey = v // explicit env override beats a provider-supplied key
	} else if cfg.APIKey == "" {
		// Conventional fallback, only when nothing higher (provider/KLOO_API_KEY)
		// already set a key — so OPENAI_API_KEY in the shell can't silently clobber
		// an explicit provider key.
		if v := getenv(EnvAPIKeyOpenAI); v != "" {
			cfg.APIKey = v
		}
	}

	// Flag layer (wins over everything).
	if flags.Endpoint != nil {
		cfg.Endpoint = *flags.Endpoint
	}
	if flags.Temperature != nil {
		cfg.Temperature = *flags.Temperature
	}
	if flags.MaxSteps != nil {
		cfg.MaxSteps = *flags.MaxSteps
	}
	if flags.MaxTokens != nil {
		cfg.MaxTokens = *flags.MaxTokens
	}
	if flags.MaxOutputTokens != nil {
		cfg.MaxOutputTokens = *flags.MaxOutputTokens
	}
	if flags.NoFinalAnswer != nil {
		cfg.NoFinalAnswer = *flags.NoFinalAnswer
	}
	if flags.NoChatGate != nil {
		cfg.NoChatGate = *flags.NoChatGate
	}
	if flags.CuratorBudgetTokens != nil {
		cfg.CuratorBudgetTokens = *flags.CuratorBudgetTokens
	}
	if flags.MapPosition != nil {
		cfg.MapPosition = *flags.MapPosition
	}
	if flags.RepeatNudgeRounds != nil {
		cfg.RepeatNudgeRounds = *flags.RepeatNudgeRounds
	}
	if flags.RepeatAbortRounds != nil {
		cfg.RepeatAbortRounds = *flags.RepeatAbortRounds
	}
	if flags.ExploreNudgeRounds != nil {
		cfg.ExploreNudgeRounds = *flags.ExploreNudgeRounds
	}
	if flags.ExploreAbortRounds != nil {
		cfg.ExploreAbortRounds = *flags.ExploreAbortRounds
	}
	if flags.ExploreTotalCap != nil {
		cfg.ExploreTotalCap = *flags.ExploreTotalCap
	}
	if flags.ExploreTokenCap != nil {
		cfg.ExploreTokenCap = *flags.ExploreTokenCap
	}
	if flags.ExploreSaturationWindow != nil {
		cfg.ExploreSaturationWindow = *flags.ExploreSaturationWindow
	}
	if flags.ExploreSaturationMin != nil {
		cfg.ExploreSaturationMin = *flags.ExploreSaturationMin
	}
	if flags.UsableWindowFrac != nil {
		cfg.UsableWindowFrac = *flags.UsableWindowFrac
	}
	if flags.WorkingSetTokens != nil {
		cfg.WorkingSetTokens = *flags.WorkingSetTokens
	}
	if flags.RunTokenBudget != nil {
		cfg.RunTokenBudget = *flags.RunTokenBudget
	}
	if flags.PiCompact != nil {
		cfg.PiCompact = *flags.PiCompact
	}
	if flags.CompactReserveTokens != nil {
		cfg.CompactReserveTokens = *flags.CompactReserveTokens
	}
	if flags.CompactKeepRecentTokens != nil {
		cfg.CompactKeepRecentTokens = *flags.CompactKeepRecentTokens
	}
	if flags.CompactTriggerFrac != nil {
		cfg.CompactTriggerFrac = *flags.CompactTriggerFrac
	}
	if flags.PromptCache != nil {
		cfg.PromptCache = *flags.PromptCache
	}
	if flags.StrictModel != nil {
		cfg.StrictModel = *flags.StrictModel
	}
	if flags.MaxContextTokens != nil {
		cfg.MaxContextTokens = *flags.MaxContextTokens
		cfg.MaxContextTokensExplicit = true
	}
	if flags.Mode != nil {
		cfg.Mode = *flags.Mode
	}
	if flags.NoMCP != nil { // flag wins over env+profile
		cfg.MCPDisabled = *flags.NoMCP
	}
	if flags.AllowedImportDirs != nil { // CLI-only (--allowed-dirs); never from profile
		cfg.AllowedImportDirs = flags.AllowedImportDirs
	}
	if flags.AllowedEnv != nil { // CLI-only (--allow-env); never from profile
		cfg.AllowedEnv = flags.AllowedEnv
	}
	if flags.Skills != nil { // --skills wins over env and profile
		cfg.Skills = splitCSV(strings.Join(flags.Skills, ","))
	}
	if flags.Prompts != nil { // --prompts wins over env and profile
		cfg.Prompts = splitCSV(strings.Join(flags.Prompts, ","))
	}
	if flags.TrustProject != nil { // --trust wins over KLOO_TRUST_PROJECT
		cfg.TrustProject = *flags.TrustProject
		cfg.TrustSource = ""
		if *flags.TrustProject {
			cfg.TrustSource = "flag"
		}
	}
	if flags.JSONSummary != nil {
		cfg.JSONSummary = *flags.JSONSummary
	}
	if flags.JSONOnly != nil {
		cfg.JSONOnly = *flags.JSONOnly
	}
	if flags.Events != nil {
		cfg.Events = *flags.Events
	}
	if flags.StatusFile != nil {
		cfg.StatusFile = *flags.StatusFile
	}
	if flags.NoThink != nil {
		cfg.NoThink = *flags.NoThink
		cfg.NoThinkExplicit = true
	}
	// Scope flags are CLI-only (never from the profile); the manifest overlay happens
	// in ResolveScope (needs the workspace dir). nil ⇒ unset (leave manifest key).
	if flags.ScopeAllow != nil {
		cfg.ScopeAllow = flags.ScopeAllow
	}
	if flags.ScopeDeny != nil {
		cfg.ScopeDeny = flags.ScopeDeny
	}
	if flags.ScopeReadOnly != nil {
		cfg.ScopeReadOnly = flags.ScopeReadOnly
	}
	if flags.PatchOnly != nil {
		cfg.PatchOnly = *flags.PatchOnly
	}
	if flags.Prechecks != nil {
		cfg.Prechecks = flags.Prechecks
	}
	if flags.Postchecks != nil {
		cfg.Postchecks = flags.Postchecks
	}
	if flags.StopOn != nil {
		sp, err := parseStopOn(flags.StopOn)
		if err != nil {
			return Config{}, err
		}
		cfg.StopOn = sp
	}
	if flags.BenchmarkMode != nil {
		cfg.BenchmarkMode = *flags.BenchmarkMode
		if *flags.BenchmarkMode {
			cfg.JSONSummary = true
		}
	}
	if flags.LLMMaxRetries != nil {
		cfg.LLMMaxRetries = *flags.LLMMaxRetries
	}
	if flags.LLMRetryableStatusCodes != nil {
		cfg.LLMRetryableStatusCodes = normalizeStatusCodes(flags.LLMRetryableStatusCodes)
	}
	if flags.LLMRetryBaseDelay != nil {
		cfg.LLMRetryBaseDelay = *flags.LLMRetryBaseDelay
	}
	if flags.LLMRetryMaxDelay != nil {
		cfg.LLMRetryMaxDelay = *flags.LLMRetryMaxDelay
	}
	if flags.LLMColdLoadTimeout != nil {
		cfg.LLMColdLoadTimeout = *flags.LLMColdLoadTimeout
	}
	if flags.LLMStreamIdleTimeout != nil {
		cfg.LLMStreamIdleTimeout = *flags.LLMStreamIdleTimeout
	}
	if flags.VerifyTimeout != nil {
		cfg.VerifyTimeout = *flags.VerifyTimeout
	}

	// The run's token ceiling is resolved LAST, because the computed ceiling is
	// derived from the resolved context window — which every layer above may have
	// changed.
	//
	//	0        ⇒ UNBOUNDED (the default; every effort tier ships 0), Pi parity
	//	negative ⇒ unbounded
	//	positive ⇒ used verbatim, from a flag, env or profile
	//
	// The computed ceiling (a window-derived UNPRODUCTIVE-token budget) is opt-in
	// via KLOO_RUN_TOKEN_BUDGET=1 / profile runTokenBudget. It is not the default:
	// a read-only review never edits a file, so it never renews the unproductive
	// allowance and is cut off mid-task — the exact stop Pi does not make.
	switch {
	case cfg.MaxTokens < 0:
		cfg.MaxTokens = 0 // unbounded
	case cfg.MaxTokens == 0 && cfg.RunTokenBudget:
		cfg.MaxTokens = ComputeRunTokenBudget(cfg.MaxContextTokens, cfg.UsableWindowFrac, cfg.CompactTriggerFrac, cfg.WorkingSetTokens)
		// Derived, so it bounds UNPRODUCTIVE spend only. Long agentic coding that
		// keeps changing files renews its allowance with every edit and is never cut
		// off by a number kloo inferred; a run that reads in circles is.
		cfg.MaxTokensComputed = cfg.MaxTokens > 0
	}

	return cfg, nil
}

func loadMemoryConfig(profilePath string) (*MemoryConfig, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return nil, err
	}
	var file struct {
		Memory *struct {
			Enabled        bool   `json:"enabled,omitempty"`
			Server         string `json:"server,omitempty"`
			RecallTool     string `json:"recallTool,omitempty"`
			StoreTool      string `json:"storeTool,omitempty"`
			MaxRecallBytes int    `json:"maxRecallBytes,omitempty"`
			StoreOnFailure bool   `json:"storeOnFailure,omitempty"`
		} `json:"memory"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	if file.Memory == nil {
		return nil, nil
	}
	return &MemoryConfig{
		Enabled:        file.Memory.Enabled,
		Server:         file.Memory.Server,
		RecallTool:     file.Memory.RecallTool,
		StoreTool:      file.Memory.StoreTool,
		MaxRecallBytes: file.Memory.MaxRecallBytes,
		StoreOnFailure: file.Memory.StoreOnFailure,
	}, nil
}

func parseDurationSetting(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if n, err := strconv.Atoi(s); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	return time.ParseDuration(s)
}

func parseStatusCodes(s string) ([]int, error) {
	parts := strings.Split(s, ",")
	codes := make([]int, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, err
		}
		codes = append(codes, n)
	}
	return normalizeStatusCodes(codes), nil
}

func normalizeStatusCodes(in []int) []int {
	out := append([]int(nil), in...)
	slices.Sort(out)
	return slices.Compact(out)
}

// readProfileFile reads the profile JSON bytes, or returns (nil, path, nil) when
// the file is absent or no home dir is available (→ defaults, not an error). An
// unreadable existing file is an error.
// loadSkillsProfile reads the reserved top-level "skills" key from the profile:
// an array of paths, or a single comma-separated string. Missing ⇒ nil.
func loadSkillsProfile(profilePath string) ([]string, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	body, ok := raw["skills"]
	if !ok {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal(body, &list); err == nil {
		return splitCSV(strings.Join(list, ",")), nil
	}
	var one string
	if err := json.Unmarshal(body, &one); err == nil {
		return splitCSV(one), nil
	}
	return nil, fmt.Errorf("config: %w %s: skills must be a string or array of strings", ErrProfileParse, path)
}

// loadPromptsProfile reads the reserved top-level "prompts" key from the
// profile: an array of paths, or a single comma-separated string. Missing ⇒ nil.
func loadPromptsProfile(profilePath string) ([]string, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	body, ok := raw["prompts"]
	if !ok {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal(body, &list); err == nil {
		return splitCSV(strings.Join(list, ",")), nil
	}
	var one string
	if err := json.Unmarshal(body, &one); err == nil {
		return splitCSV(one), nil
	}
	return nil, fmt.Errorf("config: %w %s: prompts must be a string or array of strings", ErrProfileParse, path)
}

// splitCSV splits a comma-separated list, trimming blanks and dropping empties.
func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func readProfileFile(profilePath string) ([]byte, string, error) {
	path := profilePath
	if path == "" {
		var err error
		path, err = defaultProfilePath()
		if err != nil {
			return nil, "", nil // no home dir → treat as "no profile"
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, path, nil // missing file → defaults
		}
		return nil, path, fmt.Errorf("config: read profile %s: %w", path, err)
	}
	return data, path, nil
}

// loadProfileEntry reads the profile JSON and returns the override entry for
// model, or nil when the file is absent or has no entry for that model. Returns
// an error (wrapping ErrProfileParse) only when the file exists but is invalid.
func loadProfileEntry(profilePath, model string) (*profileEntry, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return nil, err
	}
	// Decode the top level as raw values and parse ONLY the requested model's
	// entry. Decoding straight into map[string]profileEntry made every top-level
	// key a model entry, so a single scalar setting anywhere in the file — e.g.
	// "defaultProvider": "lokalai" — failed with `cannot unmarshal string into Go
	// value of type config.profileEntry` and took the whole profile down with it,
	// including the providers block that had nothing to do with it. Reserved keys
	// are settings, not models; skipping non-objects is what lets the two coexist.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	body, ok := raw[model]
	if !ok {
		return nil, nil
	}
	if len(body) == 0 || body[0] != '{' {
		// A non-object under a model name is a settings key, not tuning for a model
		// that happens to share its name. Ignore it rather than fail the run.
		return nil, nil
	}
	var entry profileEntry
	if err := json.Unmarshal(body, &entry); err != nil {
		return nil, fmt.Errorf("config: %w %s: per-model entry %q: %v", ErrProfileParse, path, model, err)
	}
	return &entry, nil
}

// loadEffortOverride reads the optional "efforts" section of the profile file and
// returns the override for the named tier, or nil when absent.
func loadEffortOverride(profilePath, effort string) (*effortOverride, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return nil, err
	}
	var file struct {
		Efforts map[string]effortOverride `json:"efforts"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	if ov, ok := file.Efforts[effort]; ok {
		return &ov, nil
	}
	return nil, nil
}

// loadMCPServers reads the reserved "mcpServers" block and the cap
// "mcp":{"maxExposedTools":N} from the profile file. It mirrors
// loadEffortOverride: a missing file/block ⇒ an empty map and 0, no error; a
// malformed file ⇒ an error wrapping ErrProfileParse. Both keys are objects, so
// they never break loadProfileEntry's map[string]profileEntry decode (a top-level
// *number* key would — which is exactly why the cap is nested under "mcp").
//
// Leading "~"/"~/" and "$VAR"/"${VAR}" in command/args/env/header values are
// expanded here (kloo runs stdio servers via a shell-less exec.Command, so the
// shell would otherwise never expand stdio values; HTTP header secrets need the
// same no-shell expansion). Header names are not expanded.
func loadMCPServers(profilePath string) (map[string]MCPServerEntry, int, error) {
	data, path, err := readProfileFile(profilePath)
	if err != nil || data == nil {
		return map[string]MCPServerEntry{}, 0, err
	}
	var file struct {
		MCPServers map[string]MCPServerEntry `json:"mcpServers"`
		MCP        struct {
			MaxExposedTools int `json:"maxExposedTools"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, 0, fmt.Errorf("config: %w %s: %v", ErrProfileParse, path, err)
	}
	servers := file.MCPServers
	if servers == nil {
		servers = map[string]MCPServerEntry{}
	}
	for name, e := range servers {
		e.Command = expandValue(e.Command)
		for i, a := range e.Args {
			e.Args[i] = expandValue(a)
		}
		for k, v := range e.Env {
			e.Env[k] = expandValue(v)
		}
		for k, v := range e.Headers {
			e.Headers[k] = expandValue(v)
		}
		servers[name] = e
	}
	return servers, file.MCP.MaxExposedTools, nil
}

// expandValue expands a config string the way a user expects from a shell, but
// without a shell: a *leading* "~" or "~/" becomes the user's home dir, then
// os.ExpandEnv resolves "$VAR"/"${VAR}". No globbing and no word-splitting — the
// result is forwarded literally to exec.Command. A non-leading "~" (e.g. "a~b")
// is left untouched. If the home dir can't be resolved, the "~" is left as-is.
func expandValue(s string) string {
	if s == "~" || strings.HasPrefix(s, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			s = home + s[1:]
		}
	}
	return os.ExpandEnv(s)
}
