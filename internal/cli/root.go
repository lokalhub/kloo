// Package cli wires the cobra root command and flag parsing for kloo.
//
// The root parses the task argument + core flags, resolves config
// (internal/config), and routes to either the interactive TUI (no task) or the
// non-interactive autonomous loop (task).
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// SessionOpts is the user's session choice for an interactive launch: --new forces
// a fresh session, --resume <id> resumes a specific one; both unset uses the
// default policy (resume the single session, prompt when several, new when none).
type SessionOpts struct {
	New      bool
	ResumeID string
}

// lintOpts is the user's fast-advisory-lint configuration for a run, built from the
// --lint/--no-lint flags with KLOO_LINT/KLOO_NO_LINT as env fallbacks (flag beats
// env). resolveLintCommand turns it into the effective lint command. It is threaded
// into the entry points in Phase 02; this phase only parses and resolves it.
type lintOpts struct {
	Override string // --lint / KLOO_LINT — explicit command, wins over detection
	Disabled bool   // --no-lint / KLOO_NO_LINT (or KLOO_LINT "0"/"false") — forces lint off
}

// lintOptsFrom builds lintOpts from the flag state and env, mirroring the verify/MCP
// flag-beats-env shape. lintChanged/noLintChanged are the cobra Changed() bits for
// --lint/--no-lint. A changed flag wins over env; otherwise KLOO_LINT supplies the
// override and KLOO_NO_LINT (truthy) or KLOO_LINT ("0"/"false") disables.
func lintOptsFrom(lintChanged, noLintChanged bool, flagLint string, flagNoLint bool, getenv func(string) string) lintOpts {
	var o lintOpts

	switch {
	case lintChanged:
		o.Override = flagLint // explicit --lint wins over env
	default:
		if v := getenv(config.EnvLint); v != "" && !envLintDisables(v) {
			o.Override = v
		}
	}

	switch {
	case noLintChanged:
		o.Disabled = flagNoLint // explicit --no-lint (true or false) wins over env
	default:
		o.Disabled = envTruthy(getenv(config.EnvNoLint)) || envLintDisables(getenv(config.EnvLint))
	}

	return o
}

// envLintDisables mirrors the EnvMCP convention: "0"/"false" (case-insensitive)
// means "off". Used for KLOO_LINT, where such a value disables lint rather than
// being treated as a command.
func envLintDisables(v string) bool {
	return v == "0" || strings.EqualFold(v, "false")
}

// envTruthy reports whether v is an affirmative env value ("1"/"true"), used for
// the KLOO_NO_LINT disable switch.
func envTruthy(v string) bool {
	return v == "1" || strings.EqualFold(v, "true")
}

// Deps are the injectable dependencies of the root command, so tests can run
// offline (fake client) and capture output.
type Deps struct {
	// LaunchTUI starts the interactive TUI session (the autonomous loop wired
	// under the Bubble Tea UI). sess carries the user's session choice (--new /
	// --resume); lint carries the fast-advisory-lint config (--lint/--no-lint +
	// env). Injected so tests stay offline.
	LaunchTUI func(cfg config.Config, baseFlags config.Flags, verifyCmd string, lint lintOpts, sess SessionOpts, profilePath string, getenv func(string) string) error
	// RunHeadless runs the autonomous loop NON-interactively (no TTY), streaming
	// progress to out and returning the loop's terminal report. Used for the
	// Phase-06 acceptance benchmark and any scripted/CI autonomous run. lint carries
	// the fast-advisory-lint config. Injected so tests stay offline.
	RunHeadless func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error
	// Getenv looks up env vars (defaults to os.Getenv).
	Getenv func(string) string
	Out    io.Writer
	Err    io.Writer
	// Interactive reports whether kloo may ask the user a question. Nil means
	// stdin is a terminal. Tests set it false so a TTY cannot turn a missing
	// endpoint into a prompt that hangs the suite.
	Interactive func() bool
	// PromptSetup reads an endpoint and an optional API key. Nil means the
	// terminal prompt. Tests inject it.
	PromptSetup func(in io.Reader, out io.Writer) (endpoint, apiKey string, err error)
}

func (d *Deps) withDefaults() {
	if d.LaunchTUI == nil {
		d.LaunchTUI = defaultLaunchTUI
	}
	if d.RunHeadless == nil {
		d.RunHeadless = defaultRunHeadless
	}
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	if d.Out == nil {
		d.Out = os.Stdout
	}
	if d.Err == nil {
		d.Err = os.Stderr
	}
	if d.Interactive == nil {
		d.Interactive = stdinIsTerminal
	}
	if d.PromptSetup == nil {
		d.PromptSetup = promptSetup
	}
}

func (d *Deps) interactive() bool {
	if d.Interactive == nil {
		return stdinIsTerminal()
	}
	return d.Interactive()
}

// NewRootCmd builds the kloo root command with the given dependencies.
func NewRootCmd(deps Deps) *cobra.Command {
	deps.withDefaults()

	var (
		flagModel            string
		flagProvider         string
		flagEndpoint         string
		flagMode             string
		flagProfile          string
		flagMaxSteps         int
		flagMaxTokens        int
		flagMaxOutputTokens  int
		flagNoFinalAnswer    bool
		flagNoChatGate       bool
		flagTemp             float64
		flagVerify           string
		flagBenchmark        bool
		flagEffort           string
		flagNewSess          bool
		flagResume           string
		flagNoMCP            bool
		flagLint             string
		flagNoLint           bool
		flagCtx              int
		flagCurator          int
		flagMapPosition      string
		flagRepeatNudge      int
		flagRepeatAbort      int
		flagExploreNudge     int
		flagExploreAbort     int
		flagExploreTotal     int
		flagExploreTokenCap  int
		flagSaturationWindow int
		flagSaturationMin    float64
		flagUsableFrac       float64
		flagTriggerFrac      float64
		flagWorkingSet       int
		flagRunTokenBudget   bool
		flagPiCompact        bool
		flagCompactReserve   int
		flagCompactKeep      int
		flagPromptCache      string
		flagStrictModel      bool
		flagAllowedDirs      []string
		flagAllowEnv         []string
		flagSkills           []string
		flagPrompts          []string
		flagTrust            bool
		flagJSON             bool
		flagJSONOnly         bool
		flagEvents           bool
		flagStatusFile       string
		flagNoThink          bool
		flagAllow            []string
		flagDeny             []string
		flagReadOnly         []string
		flagPatchOnly        bool
		flagStopOn           []string
		flagPrecheck         []string
		flagPostcheck        []string
		flagRetryCodes       []int
		flagRetryBase        time.Duration
		flagRetryMax         time.Duration
		flagColdLoad         time.Duration
		flagStreamIdle       time.Duration
		flagVerifyTimeout    time.Duration
		flagMaxRetries       int
		flagNoDistill        bool
		flagDistillProvider  string
		flagDistillModel     string
		flagDistillEndpoint  string
		flagDistillWords     int
		flagPromptFile       string
	)

	cmd := &cobra.Command{
		Use:   "kloo [task]",
		Short: "Autonomous coding CLI for small local LLMs",
		Long: "kloo drives any OpenAI-compatible endpoint (llama.cpp, Ollama, vLLM, " +
			"OpenAI, OpenRouter, …) to edit and verify code autonomously.\n\n" +
			"Launch with no task for the interactive TUI session:  kloo\n" +
			"Or pass a task to run the autonomous loop non-interactively:  kloo \"fix the test\"\n" +
			"A long task need not go through argv:  kloo --prompt-file ./task.md",
		Args:          cobra.MaximumNArgs(1),
		Version:       versionString(), // enables `kloo --version`; stamped by goreleaser ldflags
		SilenceErrors: true,            // Execute() prints errors; avoids double-printing
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Build the override set: only flags the user actually changed win
			// over env/profile/defaults (config.Flags fields stay nil otherwise).
			flags := config.Flags{}
			fs := cmd.Flags()
			if fs.Changed("effort") {
				if !config.IsEffort(flagEffort) {
					return fmt.Errorf("invalid --effort %q (want one of: %s)", flagEffort, strings.Join(config.EffortNames(), ", "))
				}
				flags.Effort = &flagEffort
			}
			if fs.Changed("model") {
				flags.Model = &flagModel
			}
			if fs.Changed("provider") {
				flags.Provider = &flagProvider
			}
			if fs.Changed("endpoint") {
				flags.Endpoint = &flagEndpoint
			}
			if fs.Changed("mode") {
				flags.Mode = &flagMode
			}
			if fs.Changed("max-steps") {
				flags.MaxSteps = &flagMaxSteps
			}
			if fs.Changed("max-output-tokens") {
				flags.MaxOutputTokens = &flagMaxOutputTokens
			}
			if fs.Changed("no-final-answer") {
				flags.NoFinalAnswer = &flagNoFinalAnswer
			}
			if fs.Changed("no-chat-gate") {
				flags.NoChatGate = &flagNoChatGate
			}
			if fs.Changed("max-tokens") {
				flags.MaxTokens = &flagMaxTokens
			}
			if fs.Changed("ctx") {
				flags.MaxContextTokens = &flagCtx
			}
			if fs.Changed("curator-budget") {
				flags.CuratorBudgetTokens = &flagCurator
			}
			if fs.Changed("map-position") {
				flags.MapPosition = &flagMapPosition
			}
			if fs.Changed("repeat-nudge-rounds") {
				flags.RepeatNudgeRounds = &flagRepeatNudge
			}
			if fs.Changed("repeat-abort-rounds") {
				flags.RepeatAbortRounds = &flagRepeatAbort
			}
			if fs.Changed("explore-nudge-rounds") {
				flags.ExploreNudgeRounds = &flagExploreNudge
			}
			if fs.Changed("explore-abort-rounds") {
				flags.ExploreAbortRounds = &flagExploreAbort
			}
			if fs.Changed("explore-token-cap") {
				flags.ExploreTokenCap = &flagExploreTokenCap
			}
			if fs.Changed("explore-saturation-window") {
				flags.ExploreSaturationWindow = &flagSaturationWindow
			}
			if fs.Changed("explore-saturation-min") {
				flags.ExploreSaturationMin = &flagSaturationMin
			}
			if fs.Changed("explore-total-cap") {
				flags.ExploreTotalCap = &flagExploreTotal
			}
			if fs.Changed("usable-window-frac") {
				flags.UsableWindowFrac = &flagUsableFrac
			}
			if fs.Changed("compact-trigger-frac") {
				flags.CompactTriggerFrac = &flagTriggerFrac
			}
			if fs.Changed("working-set-tokens") {
				flags.WorkingSetTokens = &flagWorkingSet
			}
			if fs.Changed("run-token-budget") {
				flags.RunTokenBudget = &flagRunTokenBudget
			}
			if fs.Changed("pi-compact") {
				flags.PiCompact = &flagPiCompact
			}
			if fs.Changed("compact-reserve-tokens") {
				flags.CompactReserveTokens = &flagCompactReserve
			}
			if fs.Changed("compact-keep-recent-tokens") {
				flags.CompactKeepRecentTokens = &flagCompactKeep
			}
			if fs.Changed("prompt-cache") {
				if !config.IsPromptCacheMode(flagPromptCache) {
					return fmt.Errorf("invalid --prompt-cache %q (want one of: %s)", flagPromptCache, strings.Join(config.PromptCacheModes(), ", "))
				}
				flags.PromptCache = &flagPromptCache
			}
			if fs.Changed("strict-model") {
				flags.StrictModel = &flagStrictModel
			}
			// Distiller: --no-distill is the negated spelling, so invert it into
			// the positive config field the resolver layers.
			if fs.Changed("no-distill") {
				on := !flagNoDistill
				flags.Distill = &on
			}
			if fs.Changed("distill-provider") {
				flags.DistillProvider = &flagDistillProvider
			}
			if fs.Changed("distill-model") {
				flags.DistillModel = &flagDistillModel
			}
			if fs.Changed("distill-endpoint") {
				flags.DistillEndpoint = &flagDistillEndpoint
			}
			if fs.Changed("distill-max-words") {
				flags.DistillMaxWords = &flagDistillWords
			}
			if fs.Changed("temperature") {
				flags.Temperature = &flagTemp
			}
			if fs.Changed("no-mcp") {
				flags.NoMCP = &flagNoMCP // flag beats KLOO_MCP env and the profile
			}
			if fs.Changed("allowed-dirs") {
				flags.AllowedImportDirs = flagAllowedDirs
			}
			if fs.Changed("allow-env") {
				flags.AllowedEnv = flagAllowEnv
			}
			if fs.Changed("skills") {
				flags.Skills = flagSkills
			}
			if fs.Changed("prompts") {
				flags.Prompts = flagPrompts
			}
			if fs.Changed("trust") {
				flags.TrustProject = &flagTrust
			}
			if fs.Changed("json") {
				flags.JSONSummary = &flagJSON
			}
			if fs.Changed("json-only") {
				flags.JSONOnly = &flagJSONOnly
			}
			if fs.Changed("events") {
				flags.Events = &flagEvents
			}
			// --mode json is the Pi-compatible spelling of --events: the JSONL
			// event stream instead of the human log. --mode auto|manual keeps its
			// existing (inert) meaning; json is only ever the output mode.
			if fs.Changed("mode") && strings.EqualFold(strings.TrimSpace(flagMode), "json") {
				on := true
				flags.Events = &on
			}
			if fs.Changed("status-file") {
				flags.StatusFile = &flagStatusFile
			}
			if fs.Changed("no-think") {
				flags.NoThink = &flagNoThink
			}
			if fs.Changed("allow") {
				flags.ScopeAllow = flagAllow
			}
			if fs.Changed("deny") {
				flags.ScopeDeny = flagDeny
			}
			if fs.Changed("read-only") {
				flags.ScopeReadOnly = flagReadOnly
			}
			if fs.Changed("patch-only") {
				flags.PatchOnly = &flagPatchOnly
			}
			if fs.Changed("stop-on") {
				flags.StopOn = flagStopOn
			}
			if fs.Changed("precheck") {
				flags.Prechecks = flagPrecheck
			}
			if fs.Changed("postcheck") {
				flags.Postchecks = flagPostcheck
			}
			if fs.Changed("benchmark") {
				flags.BenchmarkMode = &flagBenchmark
			}
			if fs.Changed("llm-max-retries") {
				flags.LLMMaxRetries = &flagMaxRetries
			}
			if fs.Changed("llm-retry-codes") {
				flags.LLMRetryableStatusCodes = flagRetryCodes
			}
			if fs.Changed("llm-retry-base-delay") {
				flags.LLMRetryBaseDelay = &flagRetryBase
			}
			if fs.Changed("llm-retry-max-delay") {
				flags.LLMRetryMaxDelay = &flagRetryMax
			}
			if fs.Changed("llm-cold-load-timeout") {
				flags.LLMColdLoadTimeout = &flagColdLoad
			}
			if fs.Changed("llm-stream-idle-timeout") {
				flags.LLMStreamIdleTimeout = &flagStreamIdle
			}
			if fs.Changed("verify-timeout") {
				flags.VerifyTimeout = &flagVerifyTimeout
			}

			endpointGiven := fs.Changed("endpoint") || strings.TrimSpace(deps.Getenv(config.EnvEndpoint)) != ""
			providerGiven := fs.Changed("provider") || strings.TrimSpace(deps.Getenv(config.EnvProvider)) != ""
			written, err := prepareProfile(&deps, cmd.InOrStdin(), flagProfile, endpointGiven, providerGiven, flagBenchmark)
			if err != nil {
				if flagBenchmark {
					return exitError{code: benchmarkExitConfigError, err: err}
				}
				return err
			}
			if written != "" {
				flagProfile = written
			}

			cfg, err := config.Resolve(flags, deps.Getenv, flagProfile)
			if err != nil {
				if flagBenchmark {
					return exitError{code: benchmarkExitConfigError, err: err}
				}
				return err
			}
			if strings.TrimSpace(cfg.Endpoint) == "" {
				err := errProfileHasNoEndpoint()
				if flagBenchmark {
					return exitError{code: benchmarkExitConfigError, err: err}
				}
				return err
			}
			useDetectedEndpoint(cmd.Context(), &cfg, deps.Err)

			// Fast-advisory-lint knobs (--lint/--no-lint + KLOO_LINT/KLOO_NO_LINT),
			// threaded into the entry points alongside verifyCmd; resolved to a
			// command (or nil linter) downstream in defaultLaunchTUI/defaultRunHeadless.
			lopts := lintOptsFrom(fs.Changed("lint"), fs.Changed("no-lint"), flagLint, flagNoLint, deps.Getenv)

			// The task: positional, or read from --prompt-file. A 32 KB validation
			// prompt cannot practically go through argv, and pasting it into a
			// shell command line quotes-mangles it. Both at once is ambiguous, so
			// it is an error rather than a precedence rule.
			task := ""
			if len(args) > 0 {
				task = args[0]
			}
			if fs.Changed("prompt-file") {
				if len(args) > 0 {
					err := fmt.Errorf("--prompt-file cannot be combined with a positional task argument")
					if flagBenchmark {
						return exitError{code: benchmarkExitConfigError, err: err}
					}
					return err
				}
				data, err := os.ReadFile(flagPromptFile)
				if err != nil {
					if flagBenchmark {
						return exitError{code: benchmarkExitConfigError, err: fmt.Errorf("--prompt-file: %w", err)}
					}
					return fmt.Errorf("--prompt-file: %w", err)
				}
				task = strings.TrimSpace(string(data))
				if task == "" {
					err := fmt.Errorf("--prompt-file %q is empty", flagPromptFile)
					if flagBenchmark {
						return exitError{code: benchmarkExitConfigError, err: err}
					}
					return err
				}
			}

			if task == "" {
				if cfg.BenchmarkMode {
					return exitError{code: benchmarkExitConfigError, err: fmt.Errorf("--benchmark requires a task argument")}
				}
				// A bare `--resume` (no value, NoOptDefVal "-") lists the saved
				// sessions instead of resuming one — the user asked to resume but
				// did not say which.
				if flagResume == "-" {
					cwd, cerr := os.Getwd()
					if cerr != nil {
						return cerr
					}
					metas, lerr := session.NewStore(cwd).List()
					if lerr != nil {
						return lerr
					}
					writeSessionsListForBareResume(deps.Out, metas)
					return nil
				}
				// --trust / KLOO_TRUST_PROJECT promise to remember the directory:
				// save it before launching so the next run (and any subdirectory)
				// is trusted without the flag.
				if cwd, cerr := os.Getwd(); cerr == nil {
					persistProjectTrust(cwd, cfg, writerLogf(deps.Err))
				}
				// No task argument → launch the interactive TUI session (the
				// autonomous loop under the Bubble Tea UI).
				return deps.LaunchTUI(cfg, flags, flagVerify, lopts, SessionOpts{New: flagNewSess, ResumeID: flagResume}, flagProfile, deps.Getenv)
			}

			// --trust / KLOO_TRUST_PROJECT promise to remember the directory: save
			// it before the headless run so later runs from this project are
			// trusted without the flag.
			if cwd, cerr := os.Getwd(); cerr == nil {
				persistProjectTrust(cwd, cfg, writerLogf(deps.Err))
			}
			return deps.RunHeadless(cfg, task, flagVerify, lopts, deps.Out)
		},
	}

	f := cmd.Flags()
	f.StringVar(&flagEffort, "effort", config.DefaultEffort, "effort tier (fast|medium|heavy) — seeds step/token budgets + churn patience")
	f.StringVar(&flagModel, "model", config.DefaultModel, "model your endpoint serves (e.g. qwen2.5-coder, gpt-4o); with --provider, a model alias from the profile")
	f.StringVar(&flagProvider, "provider", "", "named provider from the profile's \"providers\" block (sets endpoint+key; scopes --model alias lookup)")
	f.StringVar(&flagEndpoint, "endpoint", "", "OpenAI-compatible base URL (a missing /v1 is added when /v1/models is the API; with no profile, a terminal run asks and saves ~/.kloo/kloo.json)")
	f.StringVar(&flagMode, "mode", config.DefaultMode, "run mode (auto|manual)")
	f.StringVar(&flagProfile, "profile", "", "path to the profile JSON; when unset kloo searches <workspace>/.kloo, ~/.kloo, ~/.config/kloo, ~/etc and /etc for kloo.json or profiles.json (see kloo doctor)")
	f.IntVar(&flagMaxSteps, "max-steps", config.DefaultMaxSteps, "max autonomous steps")
	f.IntVar(&flagMaxOutputTokens, "max-output-tokens", 0, "PER-REQUEST completion cap sent as max_tokens (0 ⇒ NOT SENT, the default; negative ⇒ computed from the window minus the estimated prompt). Not the same as --max-tokens, which is the whole run")
	f.BoolVar(&flagNoFinalAnswer, "no-final-answer", false, "do not make a closing tool-free call for an answer when a budget or rail cuts the run short (the last prose kloo produced is still shown)")
	f.BoolVar(&flagNoChatGate, "no-chat-gate", false, "disable the interactive conversational gate (the extra no-tools classifier call before each run; it answers chit-chat without launching work)")
	f.IntVar(&flagMaxTokens, "max-tokens", config.DefaultMaxTokens, "cap CUMULATIVE tokens for the run (0 ⇒ unbounded, the default; negative ⇒ unbounded; a positive number is a hard cap). The status line shows used/budget")
	f.IntVar(&flagCtx, "ctx", config.DefaultMaxContextTokens, "per-step context window (match your server's -c; needed for a llama-swap/Ollama alias the bundled defaults can't size)")
	f.IntVar(&flagCurator, "curator-budget", config.DefaultCuratorBudgetTokens, "cap on the context kloo ASSEMBLES per step (the repo map), separate from --ctx which is what the model can hold")
	f.StringVar(&flagMapPosition, "map-position", config.DefaultMapPosition, "where the repo map goes in the prompt: pinned (default; fixed index + frozen, so the whole prompt is cacheable), tail (after the conversation) or system (legacy)")
	f.IntVar(&flagRepeatNudge, "repeat-nudge-rounds", 0, "identical consecutive tool calls before the repetition rail nudges (0 ⇒ built-in default)")
	f.IntVar(&flagRepeatAbort, "repeat-abort-rounds", 0, "identical consecutive MUTATING tool calls before the repetition rail halts the run as churn (0 ⇒ built-in default)")
	f.IntVar(&flagExploreNudge, "explore-nudge-rounds", 0, "read-only turns covering no new ground before the exploration rail nudges (0 ⇒ built-in default)")
	f.Float64Var(&flagUsableFrac, "usable-window-frac", 0, "fraction of --ctx usable as PROMPT, reserving the rest for the completion and tool schemas (0 ⇒ built-in 0.80)")
	f.Float64Var(&flagTriggerFrac, "compact-trigger-frac", 0, "fraction of the usable window at which compaction STARTS (0 ⇒ built-in 0.70); multiplies with --usable-window-frac")
	f.IntVar(&flagWorkingSet, "working-set-tokens", 0, "hold the assembled prompt near this many TOKENS regardless of --ctx, by bounding the compaction trigger (0 ⇒ built-in 32768, negative ⇒ disabled: the --compact-trigger-frac fraction alone)")
	f.BoolVar(&flagRunTokenBudget, "run-token-budget", false, "opt in to the computed run token ceiling: with --max-tokens 0, derive a ceiling from the context window that bounds UNPRODUCTIVE spend (tokens since the last file change). Off by default (Pi parity); a read-only review is never stopped by it")
	f.BoolVar(&flagPiCompact, "pi-compact", false, "use Pi-style compaction: a reserve-token trigger (contextTokens > window - reserve), a keepRecentTokens cut point, and ONE structured LLM summary (same as KLOO_PI_COMPACT=1)")
	f.IntVar(&flagCompactReserve, "compact-reserve-tokens", 0, "Pi compaction: headroom below the window at which compaction starts (0 ⇒ built-in 16384)")
	f.IntVar(&flagCompactKeep, "compact-keep-recent-tokens", 0, "Pi compaction: recent tokens kept verbatim after the cut (0 ⇒ built-in 20000)")
	f.IntVar(&flagExploreTokenCap, "explore-token-cap", 0, "TOKENS a read-only span may spend before the exploration rail stops the run (0 ⇒ built-in backstop, negative ⇒ disabled) — the window-independent form of --explore-total-cap")
	f.IntVar(&flagSaturationWindow, "explore-saturation-window", 0, "read-only turns in the sliding window used to detect that reads have stopped covering new ground (0 ⇒ built-in, negative ⇒ disabled)")
	f.Float64Var(&flagSaturationMin, "explore-saturation-min", 0, "minimum share of that window which must cover NEW ground; below it the run is nudged, then stopped (0 ⇒ built-in)")
	f.IntVar(&flagExploreTotal, "explore-total-cap", 0, "consecutive read-only turns of ANY kind before the exploration rail stops the run (0 ⇒ built-in default)")
	f.IntVar(&flagExploreAbort, "explore-abort-rounds", 0, "read-only turns covering no new ground before the exploration rail stops the run (0 ⇒ built-in default)")
	f.StringVar(&flagPromptCache, "prompt-cache", config.DefaultPromptCache, "request provider prompt caching: auto (default; on only for a provider known to support prompt caching), on, or off")
	f.BoolVar(&flagStrictModel, "strict-model", false, "fail at startup when the endpoint does not list --model (default: warn and continue)")
	f.BoolVar(&flagNoDistill, "no-distill", false, "disable the compaction distiller: when the running summary overflows, drop the oldest entries instead of asking the model to rewrite them as a brief (same as KLOO_DISTILL=0)")
	f.StringVar(&flagDistillProvider, "distill-provider", "", "named provider from the profile's \"providers\" block used for the distiller's own calls (sets its endpoint+key; unset ⇒ the run's own provider)")
	f.StringVar(&flagDistillModel, "distill-model", "", "model that writes the compaction brief (a provider alias is expanded); unset ⇒ the run's own model, which is the default behaviour")
	f.StringVar(&flagDistillEndpoint, "distill-endpoint", "", "OpenAI-compatible base URL for the distiller's calls; unset ⇒ the run's endpoint. Requires --distill-model")
	f.IntVar(&flagDistillWords, "distill-max-words", 0, "word budget for the compaction brief (0 ⇒ built-in 220). Raising it on the SAME model is the cheap control arm before routing the pass to a bigger one")
	f.Float64Var(&flagTemp, "temperature", config.DefaultTemperature, "sampling temperature")
	f.StringVar(&flagVerify, "verify", "", "override kloo's auto-detected verify command; when unset, kloo infers the project's build/test")
	f.StringVar(&flagPromptFile, "prompt-file", "", "read the task from this file instead of the positional argument (for a task too long for argv)")
	f.BoolVar(&flagBenchmark, "benchmark", false, "automation preset: run task loop with JSON summary and stable benchmark exit codes")
	f.BoolVar(&flagNewSess, "new", false, "start a fresh session (the default; sessions are no longer auto-resumed)")
	f.StringVar(&flagResume, "resume", "", "resume a saved session by name or id (bare --resume lists the sessions; see `kloo sessions`)")
	// Allow a bare `--resume` with no value: it lists the sessions rather than
	// erroring, so a user who forgot the name can see the options.
	f.Lookup("resume").NoOptDefVal = "-"
	f.BoolVar(&flagNoMCP, "no-mcp", false, "disable all MCP servers for this run (overrides KLOO_MCP and the profile's mcpServers)")
	f.StringVar(&flagLint, "lint", "", "override kloo's auto-detected fast lint command (advisory; runs on edited files after each edit)")
	f.BoolVar(&flagNoLint, "no-lint", false, "disable the fast advisory lint step (lint is on by default when a linter is detected)")
	f.StringSliceVar(&flagAllowedDirs, "allowed-dirs", nil, "dirs OUTSIDE the workspace that AGENTS.md @import may read from (repeatable/comma-separated; read-only, load-time only)")
	f.StringSliceVar(&flagAllowEnv, "allow-env", nil, "env var NAMES to forward from kloo's env into run_command (repeatable/comma-separated) — the trusted-secret passthrough for a deploy/CI step; default exposes only PATH/HOME/…")
	f.StringSliceVar(&flagSkills, "skills", nil, "extra skill paths (SKILL.md files or directories; repeatable/comma-separated) — added on top of ~/.kloo/skills, <cwd>/.kloo/skills and .agents/skills")
	f.StringSliceVar(&flagPrompts, "prompts", nil, "extra prompt-template paths (.md files or directories; repeatable/comma-separated) — added on top of ~/.kloo/prompts and <cwd>/.kloo/prompts")
	f.BoolVar(&flagTrust, "trust", false, "trust this project: load its .kloo/skills, .agents/skills and .kloo/prompts, and remember the directory in ~/.kloo/settings.json (without it project resources stay unloaded until you trust the project in the TUI or run `kloo trust`)")
	f.BoolVar(&flagJSON, "json", false, "emit a compact machine-readable JSON result line at the end (model/reason/steps/tokens/tokens-per-sec/verify/error) for benchmarking")
	f.BoolVar(&flagJSONOnly, "json-only", false, "require the final assistant answer to be valid JSON only")
	f.BoolVar(&flagEvents, "events", false, "emit a JSONL event stream (session header, then per-turn/tool/message events, then a result line) instead of the human log; also --mode json")
	f.StringVar(&flagStatusFile, "status-file", "", "write the run summary JSON to this path after a visible TUI run completes")
	f.BoolVar(&flagNoThink, "no-think", false, "ask compatible OpenAI-style backends to disable thinking/reasoning for chat requests")
	f.StringSliceVar(&flagAllow, "allow", nil, "glob(s) the model MAY edit (repeatable/comma-separated); empty ⇒ all in-jail files unless narrowed. Any scope flag disables model-facing run_command")
	f.StringSliceVar(&flagDeny, "deny", nil, "glob(s) the model may NOT edit (repeatable/comma-separated); deny wins over --allow")
	f.StringSliceVar(&flagReadOnly, "read-only", nil, "glob(s) the model may READ but not edit (repeatable/comma-separated); wins over --allow")
	f.BoolVar(&flagPatchOnly, "patch-only", false, "restrict model changes to edit_file/write_file exact edits; withhold model-facing run_command")
	f.StringSliceVar(&flagStopOn, "stop-on", nil, "hard-stop rule(s) (repeatable/comma-separated): off-scope-edit, read-only-edit, repeated-verify=N")
	f.StringArrayVar(&flagPrecheck, "precheck", nil, "harness command run BEFORE verify each turn (repeatable); a failure blocks verify/postcheck and is non-success. Verify stays the only success signal")
	f.StringArrayVar(&flagPostcheck, "postcheck", nil, "harness command run AFTER a passing verify (repeatable); a failure is non-success even though verify passed")
	f.IntVar(&flagMaxRetries, "llm-max-retries", config.DefaultLLMMaxRetries, "extra model-call retry attempts after the first")
	f.IntSliceVar(&flagRetryCodes, "llm-retry-codes", config.DefaultLLMRetryableStatusCodes, "HTTP status codes retryable for model calls")
	f.DurationVar(&flagRetryBase, "llm-retry-base-delay", config.DefaultLLMRetryBaseDelay, "first model-call retry backoff")
	f.DurationVar(&flagRetryMax, "llm-retry-max-delay", config.DefaultLLMRetryMaxDelay, "maximum model-call retry backoff")
	f.DurationVar(&flagColdLoad, "llm-cold-load-timeout", config.DefaultLLMColdLoadTimeout, "non-streaming model call timeout")
	f.DurationVar(&flagStreamIdle, "llm-stream-idle-timeout", config.DefaultLLMStreamIdle, "streaming no-token idle timeout")
	f.DurationVar(&flagVerifyTimeout, "verify-timeout", config.DefaultVerifyTimeout, "ceiling for the VERIFY command (and its --precheck/--postcheck hooks); raise it when the gate itself is slow — a cold build whose first complete run exceeds it is killed and the run rolls back. Does NOT apply to the advisory lint")

	cmd.AddCommand(newDoctorCmd(&deps))
	cmd.AddCommand(newProbeCmd(&deps))
	cmd.AddCommand(newTokensCmd(&deps))
	cmd.AddCommand(newContextCmd(&deps))
	cmd.AddCommand(newSessionsCmd(&deps))
	cmd.AddCommand(newTrustCmd(&deps))
	cmd.AddCommand(newUntrustCmd(&deps))
	cmd.AddCommand(newExportCmd(&deps))
	cmd.SetVersionTemplate("kloo {{.Version}}\n")
	return cmd
}

func buildConfigFlagsFromCommand(cmd *cobra.Command, values configFlagValues) (config.Flags, error) {
	flags := config.Flags{}
	fs := cmd.Flags()
	if fs.Changed("effort") {
		if !config.IsEffort(values.Effort) {
			return flags, fmt.Errorf("invalid --effort %q (want one of: %s)", values.Effort, strings.Join(config.EffortNames(), ", "))
		}
		flags.Effort = &values.Effort
	}
	if fs.Changed("model") {
		flags.Model = &values.Model
	}
	if fs.Changed("provider") {
		flags.Provider = &values.Provider
	}
	if fs.Changed("endpoint") {
		flags.Endpoint = &values.Endpoint
	}
	if fs.Changed("mode") {
		flags.Mode = &values.Mode
	}
	if fs.Changed("max-steps") {
		flags.MaxSteps = &values.MaxSteps
	}
	if fs.Changed("max-output-tokens") {
		flags.MaxOutputTokens = &values.MaxOutputTokens
	}
	if fs.Changed("no-final-answer") {
		flags.NoFinalAnswer = &values.NoFinalAnswer
	}
	if fs.Changed("no-chat-gate") {
		flags.NoChatGate = &values.NoChatGate
	}
	if fs.Changed("max-tokens") {
		flags.MaxTokens = &values.MaxTokens
	}
	if fs.Changed("ctx") {
		flags.MaxContextTokens = &values.Ctx
	}
	if fs.Changed("curator-budget") {
		flags.CuratorBudgetTokens = &values.CuratorBudget
	}
	if fs.Changed("map-position") {
		flags.MapPosition = &values.MapPosition
	}
	if fs.Changed("repeat-nudge-rounds") {
		flags.RepeatNudgeRounds = &values.RepeatNudgeRounds
	}
	if fs.Changed("repeat-abort-rounds") {
		flags.RepeatAbortRounds = &values.RepeatAbortRounds
	}
	if fs.Changed("explore-nudge-rounds") {
		flags.ExploreNudgeRounds = &values.ExploreNudgeRounds
	}
	if fs.Changed("explore-abort-rounds") {
		flags.ExploreAbortRounds = &values.ExploreAbortRounds
	}
	if fs.Changed("explore-total-cap") {
		flags.ExploreTotalCap = &values.ExploreTotalCap
	}
	if fs.Changed("usable-window-frac") {
		flags.UsableWindowFrac = &values.UsableWindowFrac
	}
	if fs.Changed("compact-trigger-frac") {
		flags.CompactTriggerFrac = &values.CompactTriggerFrac
	}
	if fs.Changed("working-set-tokens") {
		flags.WorkingSetTokens = &values.WorkingSetTokens
	}
	if fs.Changed("run-token-budget") {
		flags.RunTokenBudget = &values.RunTokenBudget
	}
	if fs.Changed("pi-compact") {
		flags.PiCompact = &values.PiCompact
	}
	if fs.Changed("compact-reserve-tokens") {
		flags.CompactReserveTokens = &values.CompactReserveTokens
	}
	if fs.Changed("compact-keep-recent-tokens") {
		flags.CompactKeepRecentTokens = &values.CompactKeepRecent
	}
	if fs.Changed("prompt-cache") {
		if !config.IsPromptCacheMode(values.PromptCache) {
			return flags, fmt.Errorf("invalid --prompt-cache %q (want one of: %s)", values.PromptCache, strings.Join(config.PromptCacheModes(), ", "))
		}
		flags.PromptCache = &values.PromptCache
	}
	if fs.Changed("strict-model") {
		flags.StrictModel = &values.StrictModel
	}
	if fs.Changed("temperature") {
		flags.Temperature = &values.Temperature
	}
	if fs.Changed("no-mcp") {
		flags.NoMCP = &values.NoMCP
	}
	if fs.Changed("allowed-dirs") {
		flags.AllowedImportDirs = values.AllowedDirs
	}
	if fs.Changed("allow-env") {
		flags.AllowedEnv = values.AllowEnv
	}
	if fs.Changed("skills") {
		flags.Skills = values.Skills
	}
	if fs.Changed("prompts") {
		flags.Prompts = values.Prompts
	}
	if fs.Changed("trust") {
		flags.TrustProject = &values.Trust
	}
	if fs.Changed("json") {
		flags.JSONSummary = &values.JSON
	}
	if fs.Changed("json-only") {
		flags.JSONOnly = &values.JSONOnly
	}
	if fs.Changed("events") {
		flags.Events = &values.Events
	}
	if fs.Changed("mode") && strings.EqualFold(strings.TrimSpace(values.Mode), "json") {
		on := true
		flags.Events = &on
	}
	if fs.Changed("status-file") {
		flags.StatusFile = &values.StatusFile
	}
	if fs.Changed("no-think") {
		flags.NoThink = &values.NoThink
	}
	if fs.Changed("allow") {
		flags.ScopeAllow = values.Allow
	}
	if fs.Changed("deny") {
		flags.ScopeDeny = values.Deny
	}
	if fs.Changed("read-only") {
		flags.ScopeReadOnly = values.ReadOnly
	}
	if fs.Changed("patch-only") {
		flags.PatchOnly = &values.PatchOnly
	}
	if fs.Changed("stop-on") {
		flags.StopOn = values.StopOn
	}
	if fs.Changed("precheck") {
		flags.Prechecks = values.Prechecks
	}
	if fs.Changed("postcheck") {
		flags.Postchecks = values.Postchecks
	}
	if fs.Changed("benchmark") {
		flags.BenchmarkMode = &values.Benchmark
	}
	if fs.Changed("no-distill") {
		on := !values.NoDistill
		flags.Distill = &on
	}
	if fs.Changed("distill-provider") {
		flags.DistillProvider = &values.DistillProvider
	}
	if fs.Changed("distill-model") {
		flags.DistillModel = &values.DistillModel
	}
	if fs.Changed("distill-endpoint") {
		flags.DistillEndpoint = &values.DistillEndpoint
	}
	if fs.Changed("distill-max-words") {
		flags.DistillMaxWords = &values.DistillMaxWords
	}
	if fs.Changed("llm-max-retries") {
		flags.LLMMaxRetries = &values.LLMMaxRetries
	}
	if fs.Changed("llm-retry-codes") {
		flags.LLMRetryableStatusCodes = values.LLMRetryCodes
	}
	if fs.Changed("llm-retry-base-delay") {
		flags.LLMRetryBaseDelay = &values.LLMRetryBaseDelay
	}
	if fs.Changed("llm-retry-max-delay") {
		flags.LLMRetryMaxDelay = &values.LLMRetryMaxDelay
	}
	if fs.Changed("llm-cold-load-timeout") {
		flags.LLMColdLoadTimeout = &values.LLMColdLoadTimeout
	}
	if fs.Changed("llm-stream-idle-timeout") {
		flags.LLMStreamIdleTimeout = &values.LLMStreamIdleTimeout
	}
	if fs.Changed("verify-timeout") {
		flags.VerifyTimeout = &values.VerifyTimeout
	}
	return flags, nil
}

type configFlagValues struct {
	Model                string
	Provider             string
	Endpoint             string
	Mode                 string
	Profile              string
	MaxSteps             int
	MaxTokens            int
	MaxOutputTokens      int
	NoFinalAnswer        bool
	NoChatGate           bool
	Temperature          float64
	Effort               string
	NoMCP                bool
	Ctx                  int
	CuratorBudget        int
	MapPosition          string
	RepeatNudgeRounds    int
	RepeatAbortRounds    int
	ExploreNudgeRounds   int
	ExploreAbortRounds   int
	ExploreTotalCap      int
	UsableWindowFrac     float64
	CompactTriggerFrac   float64
	WorkingSetTokens     int
	RunTokenBudget       bool
	PiCompact            bool
	CompactReserveTokens int
	CompactKeepRecent    int
	PromptCache          string
	StrictModel          bool
	NoDistill            bool
	DistillProvider      string
	DistillModel         string
	DistillEndpoint      string
	DistillMaxWords      int
	AllowedDirs          []string
	AllowEnv             []string
	Skills               []string
	Prompts              []string
	Trust                bool
	JSON                 bool
	JSONOnly             bool
	Events               bool
	StatusFile           string
	NoThink              bool
	Allow                []string
	Deny                 []string
	ReadOnly             []string
	PatchOnly            bool
	StopOn               []string
	Prechecks            []string
	Postchecks           []string
	Benchmark            bool
	LLMMaxRetries        int
	LLMRetryCodes        []int
	LLMRetryBaseDelay    time.Duration
	LLMRetryMaxDelay     time.Duration
	LLMColdLoadTimeout   time.Duration
	LLMStreamIdleTimeout time.Duration
	VerifyTimeout        time.Duration
}

func addConfigFlags(f *pflag.FlagSet, v *configFlagValues) {
	f.StringVar(&v.Effort, "effort", config.DefaultEffort, "effort tier (fast|medium|heavy) — seeds step/token budgets + churn patience")
	f.StringVar(&v.Model, "model", config.DefaultModel, "model your endpoint serves (e.g. qwen2.5-coder, gpt-4o); with --provider, a model alias from the profile")
	f.StringVar(&v.Provider, "provider", "", "named provider from the profile's \"providers\" block (sets endpoint+key; scopes --model alias lookup)")
	f.StringVar(&v.Endpoint, "endpoint", "", "OpenAI-compatible base URL (no built-in default; with no profile, a terminal run asks and saves ~/.kloo/kloo.json)")
	f.StringVar(&v.Mode, "mode", config.DefaultMode, "run mode (auto|manual)")
	f.StringVar(&v.Profile, "profile", "", "path to the profile JSON; when unset kloo searches <workspace>/.kloo, ~/.kloo, ~/.config/kloo, ~/etc and /etc for kloo.json or profiles.json (see kloo doctor)")
	f.IntVar(&v.MaxSteps, "max-steps", config.DefaultMaxSteps, "max autonomous steps")
	f.IntVar(&v.MaxTokens, "max-tokens", config.DefaultMaxTokens, "cap CUMULATIVE tokens for the run (0 ⇒ unbounded, the default; negative ⇒ unbounded; a positive number is a hard cap)")
	f.IntVar(&v.MaxOutputTokens, "max-output-tokens", 0, "PER-REQUEST completion cap sent as max_tokens (0 ⇒ NOT SENT, the default; negative ⇒ computed)")
	f.BoolVar(&v.NoFinalAnswer, "no-final-answer", false, "do not make a closing tool-free call for an answer when a budget or rail cuts the run short")
	f.BoolVar(&v.NoChatGate, "no-chat-gate", false, "disable the interactive conversational gate (the extra no-tools classifier call before each run; it answers chit-chat without launching work)")
	f.IntVar(&v.Ctx, "ctx", config.DefaultMaxContextTokens, "per-step context window (match your server's -c; needed for a llama-swap/Ollama alias the bundled defaults can't size)")
	f.IntVar(&v.CuratorBudget, "curator-budget", config.DefaultCuratorBudgetTokens, "cap on the context kloo ASSEMBLES per step (the repo map), separate from --ctx which is what the model can hold")
	f.StringVar(&v.MapPosition, "map-position", config.DefaultMapPosition, "where the repo map goes in the prompt: tail (default; keeps the prefix cacheable) or system (legacy)")
	f.IntVar(&v.RepeatNudgeRounds, "repeat-nudge-rounds", 0, "identical consecutive tool calls before the repetition rail nudges (0 ⇒ built-in default)")
	f.IntVar(&v.ExploreNudgeRounds, "explore-nudge-rounds", 0, "read-only turns covering no new ground before the exploration rail nudges (0 ⇒ built-in default)")
	f.Float64Var(&v.UsableWindowFrac, "usable-window-frac", 0, "fraction of --ctx usable as PROMPT (0 ⇒ built-in 0.80)")
	f.Float64Var(&v.CompactTriggerFrac, "compact-trigger-frac", 0, "fraction of the usable window at which compaction starts (0 ⇒ built-in 0.70)")
	f.IntVar(&v.WorkingSetTokens, "working-set-tokens", 0, "hold the assembled prompt near this many TOKENS regardless of --ctx, by bounding the compaction trigger (0 ⇒ built-in 32768, negative ⇒ disabled: the --compact-trigger-frac fraction alone)")
	f.BoolVar(&v.RunTokenBudget, "run-token-budget", false, "opt in to the computed run token ceiling (bounds UNPRODUCTIVE spend; off by default — Pi parity)")
	f.BoolVar(&v.PiCompact, "pi-compact", false, "use Pi-style compaction (reserve-token trigger + keepRecentTokens cut + structured LLM summary)")
	f.IntVar(&v.CompactReserveTokens, "compact-reserve-tokens", 0, "Pi compaction: headroom below the window at which compaction starts (0 ⇒ built-in 16384)")
	f.IntVar(&v.CompactKeepRecent, "compact-keep-recent-tokens", 0, "Pi compaction: recent tokens kept verbatim after the cut (0 ⇒ built-in 20000)")
	f.IntVar(&v.ExploreTotalCap, "explore-total-cap", 0, "consecutive read-only turns of ANY kind before the exploration rail stops the run (0 ⇒ built-in default)")
	f.IntVar(&v.ExploreAbortRounds, "explore-abort-rounds", 0, "read-only turns covering no new ground before the exploration rail stops the run (0 ⇒ built-in default)")
	f.IntVar(&v.RepeatAbortRounds, "repeat-abort-rounds", 0, "identical consecutive MUTATING tool calls before the repetition rail halts the run as churn (0 ⇒ built-in default)")
	f.StringVar(&v.PromptCache, "prompt-cache", config.DefaultPromptCache, "request provider prompt caching: auto (default; on only for a provider known to support prompt caching), on, or off")
	f.BoolVar(&v.StrictModel, "strict-model", false, "fail at startup when the endpoint does not list --model (default: warn and continue)")
	f.Float64Var(&v.Temperature, "temperature", config.DefaultTemperature, "sampling temperature")
	f.BoolVar(&v.NoMCP, "no-mcp", false, "disable all MCP servers for this run (overrides KLOO_MCP and the profile's mcpServers)")
	f.StringSliceVar(&v.AllowedDirs, "allowed-dirs", nil, "dirs OUTSIDE the workspace that AGENTS.md @import may read from (repeatable/comma-separated; read-only, load-time only)")
	f.StringSliceVar(&v.AllowEnv, "allow-env", nil, "env var NAMES to forward from kloo's env into run_command (repeatable/comma-separated) — the trusted-secret passthrough for a deploy/CI step; default exposes only PATH/HOME/…")
	f.StringSliceVar(&v.Skills, "skills", nil, "extra skill paths (SKILL.md files or directories; repeatable/comma-separated) — added on top of ~/.kloo/skills, <cwd>/.kloo/skills and .agents/skills")
	f.StringSliceVar(&v.Prompts, "prompts", nil, "extra prompt-template paths (.md files or directories; repeatable/comma-separated) — added on top of ~/.kloo/prompts and <cwd>/.kloo/prompts")
	f.BoolVar(&v.Trust, "trust", false, "trust this project: load its project skills and prompts and remember the directory in ~/.kloo/settings.json")
	f.BoolVar(&v.JSON, "json", false, "emit JSON output")
	f.BoolVar(&v.JSONOnly, "json-only", false, "require the final assistant answer to be valid JSON only")
	f.BoolVar(&v.Events, "events", false, "emit a JSONL event stream instead of the human log (also --mode json)")
	f.StringVar(&v.StatusFile, "status-file", "", "write the run summary JSON to this path after a visible TUI run completes")
	f.BoolVar(&v.NoThink, "no-think", false, "ask compatible OpenAI-style backends to disable thinking/reasoning for chat requests")
	f.StringSliceVar(&v.Allow, "allow", nil, "glob(s) the model MAY edit (repeatable/comma-separated); any scope flag disables model-facing run_command")
	f.StringSliceVar(&v.Deny, "deny", nil, "glob(s) the model may NOT edit (repeatable/comma-separated); deny wins over --allow")
	f.StringSliceVar(&v.ReadOnly, "read-only", nil, "glob(s) the model may READ but not edit (repeatable/comma-separated); wins over --allow")
	f.BoolVar(&v.PatchOnly, "patch-only", false, "restrict model changes to edit_file/write_file exact edits; withhold model-facing run_command")
	f.StringSliceVar(&v.StopOn, "stop-on", nil, "hard-stop rule(s) (repeatable/comma-separated): off-scope-edit, read-only-edit, repeated-verify=N")
	f.StringArrayVar(&v.Prechecks, "precheck", nil, "harness command run BEFORE verify each turn (repeatable); a failure blocks verify/postcheck and is non-success")
	f.StringArrayVar(&v.Postchecks, "postcheck", nil, "harness command run AFTER a passing verify (repeatable); a failure is non-success even though verify passed")
	f.BoolVar(&v.NoDistill, "no-distill", false, "disable the compaction distiller: when the running summary overflows, drop the oldest entries instead of asking the model to rewrite them as a brief (same as KLOO_DISTILL=0)")
	f.StringVar(&v.DistillProvider, "distill-provider", "", "named provider from the profile's \"providers\" block used for the distiller's own calls (sets its endpoint+key; unset ⇒ the run's own provider)")
	f.StringVar(&v.DistillModel, "distill-model", "", "model that writes the compaction brief (a provider alias is expanded); unset ⇒ the run's own model, which is the default behaviour")
	f.StringVar(&v.DistillEndpoint, "distill-endpoint", "", "OpenAI-compatible base URL for the distiller's calls; unset ⇒ the run's endpoint. Requires --distill-model")
	f.IntVar(&v.DistillMaxWords, "distill-max-words", 0, "word budget for the compaction brief (0 ⇒ built-in 220). Raising it on the SAME model is the cheap control arm before routing the pass to a bigger one")
	f.BoolVar(&v.Benchmark, "benchmark", false, "automation preset: run task loop with JSON summary and stable benchmark exit codes")
	f.IntVar(&v.LLMMaxRetries, "llm-max-retries", config.DefaultLLMMaxRetries, "extra model-call retry attempts after the first")
	f.IntSliceVar(&v.LLMRetryCodes, "llm-retry-codes", config.DefaultLLMRetryableStatusCodes, "HTTP status codes retryable for model calls")
	f.DurationVar(&v.LLMRetryBaseDelay, "llm-retry-base-delay", config.DefaultLLMRetryBaseDelay, "first model-call retry backoff")
	f.DurationVar(&v.LLMRetryMaxDelay, "llm-retry-max-delay", config.DefaultLLMRetryMaxDelay, "maximum model-call retry backoff")
	f.DurationVar(&v.LLMColdLoadTimeout, "llm-cold-load-timeout", config.DefaultLLMColdLoadTimeout, "non-streaming model call timeout")
	f.DurationVar(&v.LLMStreamIdleTimeout, "llm-stream-idle-timeout", config.DefaultLLMStreamIdle, "streaming no-token idle timeout")
	f.DurationVar(&v.VerifyTimeout, "verify-timeout", config.DefaultVerifyTimeout, "ceiling for the VERIFY command (and its --precheck/--postcheck hooks); raise it when the gate itself is slow — a cold build whose first complete run exceeds it is killed and the run rolls back. Does NOT apply to the advisory lint")
}

// Execute builds the root command with production dependencies and runs it,
// exiting non-zero on error.
func Execute() {
	cmd := NewRootCmd(Deps{})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		var ee exitError
		if errors.As(err, &ee) {
			fmt.Fprintln(os.Stderr, "kloo:", ee.err)
			os.Exit(ee.code)
		}
		fmt.Fprintln(os.Stderr, "kloo:", err)
		os.Exit(1)
	}
}
