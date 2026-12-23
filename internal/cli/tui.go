package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/skills"
	"github.com/lokalhub/kloo/internal/tools"
	"github.com/lokalhub/kloo/internal/trust"
	"github.com/lokalhub/kloo/internal/tui"
)

// defaultLaunchTUI composes the full stack — P00 client, P01/P02 tools + jail,
// P03 repo-map context, the P04 autonomous loop + safety rails — and runs it
// under the Bubble Tea TUI (P05). verifyCmd is the deprecated --verify override
// ("" ⇒ kloo auto-detects the project's build/test); when it resolves to "" the
// loop runs unverified (the model's finish stops calmly, but nothing is success).
func defaultLaunchTUI(cfg config.Config, baseFlags config.Flags, verifyCmd string, lint lintOpts, opt SessionOpts, profilePath string, getenv func(string) string) error {
	// The context fractions multiply and decide how much of --ctx kloo actually
	// works in; apply them before anything budgets against the window.
	agent.SetContextFractions(cfg.UsableWindowFrac, cfg.CompactTriggerFrac)
	agent.SetWorkingSetTokens(cfg.WorkingSetTokens)
	agent.SetPiCompaction(cfg.PiCompact, cfg.CompactReserveTokens, cfg.CompactKeepRecentTokens)
	if cfg.SummaryBudgetFrac != 0 {
		agent.SetSummaryBudgetFrac(cfg.SummaryBudgetFrac)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ws, err := tools.NewWorkspace(cwd)
	if err != nil {
		return err
	}
	// Attach the A1/A2 scope policy + A4 patch-only flag (see headless.go).
	ws, err = applyScope(cfg, ws, cwd, writerLogf(os.Stderr))
	if err != nil {
		return err
	}

	// Resolve the verify command: the deprecated --verify flag (when set) overrides
	// kloo's project-aware auto-detection; "" ⇒ unverified mode (no verifier built).
	verifyCmd = resolveVerifyCommand(verifyCmd, cwd, writerLogf(os.Stderr))
	// Resolve the fast advisory lint command (--lint/--no-lint + env, else auto-detect,
	// else "" = no lint step). Advisory only — it never gates the run's success.
	lintCmd, lintPerFile := resolveLintCommand(lint.Override, lint.Disabled, cwd, writerLogf(os.Stderr))

	// Resolve which session this launch uses (fresh by default, or --resume <id>),
	// and the banner shown in the transcript when resuming.
	store := session.NewStore(cwd)
	sess, banner, err := chooseSession(store, cfg, verifyCmd, lintCmd, opt, time.Now())
	if err != nil {
		return err
	}
	// A resumed session runs on the model it was saved with. This must happen BEFORE
	// anything derived from cfg is built — the client, the adapter, the token
	// calibrator and runCfg all key off cfg.Model/Endpoint below.
	if msg := restoreSessionRuntime(&cfg, baseFlags, getenv, profilePath, sess, opt.ResumeID != ""); msg != "" {
		fmt.Fprintf(os.Stderr, "kloo: %s\n", msg)
	}

	adapter, err := tools.SelectAdapter(cfg.ToolFormat, tools.EndpointCaps{SupportsTools: true})
	if err != nil {
		return err
	}

	// MCP: connect configured servers (non-fatal) + register their tools alongside
	// the builtins; the startup/trust lines go to stderr. The context lives for the
	// whole TUI session and is cancelled (and sessions closed) on exit.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Load skills BEFORE wiring tools: the <available_skills> index advertises
	// absolute locations (user skills in ~/.kloo/skills, --skills paths) that sit
	// outside the jail, and the model loads a body with read_file. Attach each
	// skill's directory as a READ-ONLY allow so that read resolves instead of
	// failing with ErrPathEscape (writes stay jailed — see WithReadAllow).
	skillsList, skillDiags := loadSkills(cwd, cfg)
	ws = ws.WithReadAllow(skillReadDirs(skillsList)...)
	// Prompt templates are a TUI-only feature (Pi-style /name slash commands):
	// discovered at launch, expanded client-side, never sent to the model until
	// the user invokes one.
	promptsList, promptDiags := loadPrompts(cwd, cfg)
	// Project trust: a project with skills/prompts that has not been trusted has
	// them withheld, and the user is asked once in the TUI. --trust (or a saved
	// ~/.kloo/settings.json entry) answers the question up front.
	trustState := tuiTrustState(cwd, cfg)
	reg, mcpMgr, closeMCP := wireMCP(ctx, cfg, ws, writerLogf(os.Stderr))
	defer closeMCP()

	clientFactory := func(endpoint, model, apiKey string) llm.LLMClient {
		return llm.New(endpoint, model, llm.WithAPIKey(apiKey), llm.WithTimeout(cfg.LLMColdLoadTimeout), llm.WithStreamIdleTimeout(cfg.LLMStreamIdleTimeout))
	}
	client := llm.New(cfg.Endpoint, cfg.Model, llm.WithAPIKey(cfg.APIKey), llm.WithTimeout(cfg.LLMColdLoadTimeout), llm.WithStreamIdleTimeout(cfg.LLMStreamIdleTimeout), llm.WithLogf(writerLogf(os.Stderr)))

	// Validate the model against the endpoint catalog and size the window from its
	// advertised context_length. Same call as the headless path — the check used to
	// exist only there and behind an env var, which is why an unrecognised id could
	// run interactively at the 8000-token default without a word.
	// Validate the model against the endpoint catalog and size the window from its
	// advertised context_length. Same call as the headless path.
	//
	// The notice goes into the TUI BANNER, not stderr: Bubble Tea takes the screen
	// immediately after this and anything written to stderr is wiped before anyone
	// reads it. A warning nobody can see is the silent failure this check exists to
	// prevent, so it has to land in the transcript.
	var modelNotices []string
	if err := applyModelInfo(ctx, &cfg, client, cfg.StrictModel, func(format string, args ...any) {
		modelNotices = append(modelNotices, strings.TrimSpace(fmt.Sprintf(format, args...)))
	}); err != nil {
		return err
	}

	// /profile <path> (C6): re-resolve the runtime from a different profiles.json for
	// subsequent runs, preserving the launch CLI flags (flags > env > profile).
	reloadProfile := buildReloadProfile(baseFlags, getenv, clientFactory)
	// /reload: re-discover skills and prompt templates and re-resolve the runtime
	// from the CURRENT profile/env, so a running session picks up files added or
	// edited since launch without a restart.
	reloadContext := buildReloadContext(cwd, baseFlags, getenv, profilePath, clientFactory)

	loop := &agent.Loop{
		Client:   client,
		Adapter:  adapter,
		Registry: reg,
		// The verify ceiling is resolved config, not a constant: the TUI used to pass
		// NO timeout and inherit tools.DefaultCommandTimeout, so a gate whose first
		// complete run took longer than five minutes was killed and the run rolled
		// back with no knob anywhere to raise it (--verify-timeout).
		Verifier:   buildLayeredVerifier(ws, verifyCmd, cfg.Prechecks, cfg.Postchecks, writerLogf(os.Stderr), agent.WithVerifyTimeout(cfg.VerifyTimeout.Seconds())),
		Linter:     buildLinter(ws, lintCmd, lintPerFile),
		Budget:     agent.NewBudget(cfg, nil),
		Churn:      agent.NewChurnDetector(cfg.ChurnRounds),
		Checkpoint: agent.NewGitCheckpointer(cwd),
		Root:       ws.Root(),
		// VerifyCmd was missing here while headless set it, which silently disabled
		// every behaviour keyed on knowing the verify command in INTERACTIVE use:
		// protectedByVerify (the model could edit the very test it is graded on),
		// failingTestSource and subsetTestWarning. The TUI is the path a human
		// actually runs.
		VerifyCmd: verifyCmd,
		// The write scope the loop CONSULTS (the tools already enforce it) — see
		// agent/baseline.go.
		Scope:         ws.Scope(),
		ContextTokens: cfg.MaxContextTokens,
		CuratorTokens: cfg.CuratorBudgetTokens,
		MapPosition:   cfg.MapPosition,
		Tokens:        tokenCalibrator(cwd, cfg.Model),
		Memory:        agent.NewWorkingMemory(), // working memory on by default (P00); maxContextTokens governs compaction
		System:        tuiSystemPrompt(cwd, ws, cfg, skillsList, skillDiags, writerLogf(os.Stderr)),
		SkillsLoaded:  skillsCount(skillsList),
		// Interactive only: answer chit-chat without launching a run. Empty disables
		// the gate entirely (--no-chat-gate / "noChatGate"), as headless and
		// subagents already do.
		ChatSystem: chatGateSystem(cfg.NoChatGate),
		// A human is at the prompt here. Rails that END a run hand the model their
		// corrective and continue instead (bounded, announced) — the user can see it
		// is stuck and has Esc, so killing their task was the worse answer. Headless
		// and kloo-bench leave this false and keep the hard stops.
		Watched: true,

		StopOn:                  agentStopPolicy(cfg.StopOn),
		StallRounds:             cfg.ChurnRounds,
		RepeatNudgeRounds:       cfg.RepeatNudgeRounds,
		ExploreNudgeRounds:      cfg.ExploreNudgeRounds,
		ExploreAbortRounds:      cfg.ExploreAbortRounds,
		ExploreTotalCap:         cfg.ExploreTotalCap,
		ExploreTokenCap:         cfg.ExploreTokenCap,
		MaxOutputTokens:         cfg.MaxOutputTokens,
		NoFinalAnswer:           cfg.NoFinalAnswer,
		ExploreSaturationWindow: cfg.ExploreSaturationWindow,
		ExploreSaturationMin:    cfg.ExploreSaturationMin,
		// Subagents: opt-in, so the default tool vocabulary is unchanged.
		EnableSubagents: subagentsEnabled(),
		// Distiller: unset ⇒ the run's own model and the built-in word cap, i.e.
		// exactly what kloo did before these knobs existed. The CLI owns the
		// credentials, so it builds the routed summariser's client (same seam as
		// NewSubagentClient).
		DistillOff:      !cfg.DistillEnabled,
		DistillModel:    cfg.DistillModel,
		DistillEndpoint: cfg.DistillEndpoint,
		DistillMaxWords: cfg.DistillMaxWords,
		NewDistillClient: func(ep, model string) llm.LLMClient {
			key := cfg.DistillAPIKey
			if key == "" {
				key = cfg.APIKey
			}
			return llm.New(ep, model,
				llm.WithAPIKey(key),
				llm.WithTimeout(cfg.LLMColdLoadTimeout),
				llm.WithStreamIdleTimeout(cfg.LLMStreamIdleTimeout),
				llm.WithLogf(writerLogf(os.Stderr)))
		},
		RepeatAbortRounds:    cfg.RepeatAbortRounds,
		PromptCache:          cfg.PromptCacheEnabled(),
		Endpoint:             cfg.Endpoint,
		Model:                cfg.Model,
		Temperature:          cfg.Temperature,
		NoThink:              cfg.NoThink,
		LLMRetries:           cfg.LLMMaxRetries,
		RetryBaseDelay:       cfg.LLMRetryBaseDelay,
		RetryMaxDelay:        cfg.LLMRetryMaxDelay,
		RetryableStatusCodes: cfg.LLMRetryableStatusCodes,
	}

	runner := tui.NewLoopRunner(loop, ws, cfg.MaxTokens).WithSession(store, sess)
	// /reload rebuilds the <available_skills> index in the loop's system prompt from
	// the freshly discovered skills — the same loggedSkillsInstructions the launch
	// path used, so a reloaded prompt is byte-identical to a restarted kloo's.
	// It is built with a nil logf: this runs WHILE the bubbletea TUI owns the
	// terminal, and the launch-time logging (writerLogf(os.Stderr)) would land on
	// top of the rendered screen and corrupt the input box. The TUI already
	// reports the reload ("reloaded: N skill(s), M prompt(s)").
	runner.WithSystemRebuilder(func(loaded []skills.Skill, diags []skills.Diagnostic) string {
		return tuiSystemPrompt(cwd, ws, cfg, loaded, diags, nil)
	}, skillsCount)
	runner.WithRunHooks(
		func(ctx context.Context, task string, runtime tui.RuntimeConfig) string {
			runCfg := tuiRuntimeConfig(cfg, runtime)
			return memoryRecallSystemSection(memoryRecall(ctx, runCfg, mcpMgr, cwd, task, writerLogf(os.Stderr)))
		},
		func(ctx context.Context, task string, runtime tui.RuntimeConfig, rep *agent.Report, elapsed time.Duration) {
			runCfg := tuiRuntimeConfig(cfg, runtime)
			summary := buildRunSummary(runCfg, verifyCmd, rep, elapsed, nil)
			saveTokenCalibration(cwd, runCfg.Model, rep)
			memoryStore(ctx, runCfg, mcpMgr, cwd, task, summary, rep, writerLogf(os.Stderr))
		},
	)
	if cfg.StatusFile != "" {
		statusPath := cfg.StatusFile
		runner.WithStatusWriter(func(runtime tui.RuntimeConfig, rep *agent.Report, elapsed time.Duration) error {
			runCfg := tuiRuntimeConfig(cfg, runtime)
			summary := buildRunSummary(runCfg, verifyCmd, rep, elapsed, nil)
			withFilesChanged(&summary, ws.Root(), rep) // B3: changed-file accounting for the status file
			return writeRunSummaryFile(statusPath, summary)
		})
	}
	runErr := tui.Run(tui.Config{
		Version:       Version(),
		Effort:        cfg.Effort,
		Model:         cfg.Model,
		MaxSteps:      cfg.MaxSteps,
		MaxTokens:     cfg.MaxTokens,
		Runner:        runner,
		Banner:        joinNotices(banner, modelNotices),
		ModelList:     client,
		Provider:      cfg.Provider,
		Endpoint:      cfg.Endpoint,
		APIKey:        cfg.APIKey,
		ContextTokens: cfg.MaxContextTokens,
		Temperature:   cfg.Temperature,
		ToolFormat:    cfg.ToolFormat,
		NoThink:       cfg.NoThink,
		NoThinkLocked: cfg.NoThinkExplicit,
		NewClient:     clientFactory,
		ProfilePath:   profilePath,
		Getenv:        getenv,
		ReloadProfile: reloadProfile,
		ReloadContext: reloadContext,
		History:       sess.Transcript, // replay prior turns on resume (empty for a fresh session)
		Skills:        skillsList,
		SkillDiags:    skillDiags,
		Prompts:       promptsList,
		PromptDiags:   promptDiags,
		Trust:         trustState,
		// The trust question is about the directory kloo was launched in: the
		// same cwd the CLI resolved skills/prompts from. The responder saves the
		// answer to ~/.kloo/settings.json (trustProject) and returns the key.
		TrustProjectDir: cwd,
		// y saves the trust; n is a no-op on disk — declining "leaves it untrusted
		// for the session" (trust.go), it must not rewrite the shared settings
		// file or strip an existing saved trust.
		TrustProject: func(ok bool) (string, error) {
			if ok {
				return trustProject(cwd)
			}
			return trust.Normalize(cwd), nil
		},
		SessionName: sess.Label(),
	})
	// Sessions are fresh by default, so on exit print the label (only once
	// something was saved) so the user can pick this conversation back up with
	// --resume. When /rename named it, the name is what the hint shows — that is
	// what the user knows; the id still works too.
	if sess.Runs > 0 {
		fmt.Fprintf(os.Stderr, "\nsession %s saved · resume it with:  kloo --resume %s\n", sess.ID, sess.Label())
	}
	return runErr
}

// tuiTrustState decides what the TUI shows and does about project trust at
// launch. tui.TrustStateUntrusted when the project has skills/prompts but is not
// trusted (the TUI shows the prompt; the user's y saves the trust, n keeps it
// untrusted); tui.TrustStateTrusted when it is trusted AND has project
// resources (a trusted project with none has nothing to announce); "" when
// there is nothing to ask or announce.
func tuiTrustState(cwd string, cfg config.Config) string {
	if !projectHasResources(cwd) {
		return ""
	}
	if projectTrusted(cwd, cfg) {
		return tui.TrustStateTrusted
	}
	return tui.TrustStateUntrusted
}

// buildReloadProfile returns the /profile <path> reload closure (C6): it re-resolves
// the runtime from a DIFFERENT profiles.json preserving the launch CLI flags (flags >
// env > profile), maps it to a TUI RuntimeConfig reusing the client factory, and
// returns a SECRET-FREE one-line summary (provider/model/endpoint/ctx — never the API
// key). A resolution error is returned so the TUI keeps its current runtime intact.
func buildReloadProfile(baseFlags config.Flags, getenv func(string) string, clientFactory func(endpoint, model, apiKey string) llm.LLMClient) func(string) (tui.RuntimeConfig, string, error) {
	return func(path string) (tui.RuntimeConfig, string, error) {
		newCfg, err := config.Resolve(baseFlags, getenv, path)
		if err != nil {
			return tui.RuntimeConfig{}, "", err
		}
		if next, changed := llm.NormalizeBase(context.Background(), newCfg.Endpoint, newCfg.APIKey); changed {
			newCfg.Endpoint = next
		}
		rc := tui.RuntimeConfig{
			Provider:      newCfg.Provider,
			Endpoint:      newCfg.Endpoint,
			APIKey:        newCfg.APIKey,
			Model:         newCfg.Model,
			ContextTokens: newCfg.MaxContextTokens,
			Temperature:   newCfg.Temperature,
			ToolFormat:    newCfg.ToolFormat,
			NoThink:       newCfg.NoThink,
			NoThinkLocked: newCfg.NoThinkExplicit,
			NewClient:     clientFactory,
			UseNewClient:  true,
		}
		summary := fmt.Sprintf("provider=%s model=%s endpoint=%s ctx=%d",
			providerOrNone(newCfg.Provider), newCfg.Model, newCfg.Endpoint, newCfg.MaxContextTokens)
		return rc, summary, nil
	}
}

// tuiSystemPrompt assembles the loop's base system prompt for an interactive
// session: the kloo prompt, the scope suffix, AGENTS.md instructions and the
// <available_skills> index for the skills just discovered. Launch and /reload
// both go through this one function so a reloaded prompt is byte-identical to a
// restarted kloo's.
//
// logf receives the discovery log lines. The launch path passes
// writerLogf(os.Stderr) (the TUI has not taken the terminal yet); the /reload
// rebuilder passes nil — writing to stderr while bubbletea owns the screen
// corrupts the rendered input box, and the TUI already reports the reload.
func tuiSystemPrompt(cwd string, ws tools.Workspace, cfg config.Config, loaded []skills.Skill, diags []skills.Diagnostic, logf func(string, ...any)) string {
	return SystemPrompt() + scopeSystemPromptSuffix(ws) +
		agentsInstructions(cwd, cfg.AllowedImportDirs, cfg.MaxContextTokens, logf) +
		loggedSkillsInstructions(cwd, cfg, loaded, diags, logf)
}

// buildReloadContext returns the /reload closure: it re-discovers skills and
// prompt templates from the current filesystem state and re-resolves the runtime
// (provider/endpoint/key/model tuning/context/temperature/tool-format) from the
// CURRENT profile file + env + launch flags — the same resolution a fresh launch
// would do, so editing profiles.json and typing /reload behaves like a restart.
// The redacted summary never includes the API key.
//
// On a config resolution error the caller keeps the previous runtime, skills and
// prompts intact — a malformed profile must not cost the user their session.
func buildReloadContext(cwd string, baseFlags config.Flags, getenv func(string) string, profilePath string, clientFactory func(endpoint, model, apiKey string) llm.LLMClient) func() (tui.ReloadContextResult, error) {
	return func() (tui.ReloadContextResult, error) {
		newCfg, err := config.Resolve(baseFlags, getenv, profilePath)
		if err != nil {
			return tui.ReloadContextResult{}, err
		}
		if next, changed := llm.NormalizeBase(context.Background(), newCfg.Endpoint, newCfg.APIKey); changed {
			newCfg.Endpoint = next
		}
		rc := tui.RuntimeConfig{
			Provider:      newCfg.Provider,
			Endpoint:      newCfg.Endpoint,
			APIKey:        newCfg.APIKey,
			Model:         newCfg.Model,
			ContextTokens: newCfg.MaxContextTokens,
			Temperature:   newCfg.Temperature,
			ToolFormat:    newCfg.ToolFormat,
			NoThink:       newCfg.NoThink,
			NoThinkLocked: newCfg.NoThinkExplicit,
			NewClient:     clientFactory,
			UseNewClient:  true,
		}
		// Trust can have changed since launch (the TUI prompt saved it, or the
		// user ran `kloo trust` in another terminal), so re-read the settings on
		// /reload: a newly trusted project's skills appear without a restart.
		skillsList, skillDiags := loadSkills(cwd, newCfg)
		promptsList, promptDiags := loadPrompts(cwd, newCfg)
		summary := fmt.Sprintf("provider=%s model=%s endpoint=%s ctx=%d",
			providerOrNone(newCfg.Provider), newCfg.Model, newCfg.Endpoint, newCfg.MaxContextTokens)
		return tui.ReloadContextResult{
			Runtime:    rc,
			Summary:    summary,
			Skills:     skillsList,
			SkillDiag:  skillDiags,
			Prompts:    promptsList,
			PromptDiag: promptDiags,
			// The trust decision may have changed since launch (the TUI prompt
			// saved it, or the user ran `kloo trust` elsewhere): hand /reload the
			// fresh state so it can report what the reload actually did and
			// re-ask when the project is still untrusted.
			Trust: tuiTrustState(cwd, newCfg),
		}, nil
	}
}

// providerOrNone renders a provider name for the redacted /profile summary, using
// "none" when no provider is selected (a bare endpoint profile).
func providerOrNone(p string) string {
	if strings.TrimSpace(p) == "" {
		return "none"
	}
	return p
}

func tuiRuntimeConfig(base config.Config, runtime tui.RuntimeConfig) config.Config {
	runCfg := base
	runCfg.Provider = runtime.Provider
	runCfg.Endpoint = runtime.Endpoint
	runCfg.APIKey = runtime.APIKey
	runCfg.Model = runtime.Model
	runCfg.MaxContextTokens = runtime.ContextTokens
	runCfg.Temperature = runtime.Temperature
	runCfg.ToolFormat = runtime.ToolFormat
	runCfg.NoThink = runtime.NoThink
	return runCfg
}

// chooseSession resolves which session a TUI launch uses. Every launch is a FRESH
// session unless --resume <name-or-id> names one to reopen. (Auto-resuming the
// workspace's last session was surprising — a bare `kloo` reloaded a stale,
// possibly polluted transcript that also re-primed the model. The id to resume is
// printed on exit.)
//
// --resume accepts either the session id (the file name, printed on exit) or the
// /rename name: Store.Resolve tries the id first, then a saved session's Name.
func chooseSession(store *session.Store, cfg config.Config, verifyCmd, lintCmd string, opt SessionOpts, now time.Time) (*session.Session, string, error) {
	if opt.ResumeID != "" {
		s, err := store.Resolve(opt.ResumeID)
		if err != nil {
			return nil, "", fmt.Errorf("resume session %q: %w", opt.ResumeID, err)
		}
		return s, resumeBanner(s), nil
	}
	// Default (and --new): a clean session. Lint is persisted beside Verify for
	// resume parity.
	return &session.Session{ID: session.NewID(now), Model: cfg.Model,
		Provider: cfg.Provider, Endpoint: cfg.Endpoint,
		Verify: verifyCmd, Lint: lintCmd, Created: now, Updated: now}, "", nil
}

// resumeBanner is the transcript line shown at the top of a resumed session: it
// names WHICH session was resumed — the label (the /rename name when set, else
// the id) — plus its run count, last-active time and the first-task title, so a
// user who resumed the wrong one sees it immediately.
func resumeBanner(s *session.Session) string {
	label := s.Label()
	title := strings.TrimSpace(s.Title)
	line := fmt.Sprintf("resumed session · %s", label)
	if title != "" && title != label {
		line += " · " + title
	}
	return fmt.Sprintf("%s · %d run(s) · last active %s", line, s.Runs, s.Updated.Format("Jan 2 15:04"))
}

func titleOrSession(s *session.Session) string {
	if strings.TrimSpace(s.Title) == "" {
		return s.Label()
	}
	return s.Title
}
