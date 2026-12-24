// Package tui is kloo's Claude-Code-style terminal UI (Bubble Tea). It drives the
// Phase-04 autonomous loop: a header/status line, a scrolling transcript with
// streaming assistant text and tool/diff cards, and an input region with slash
// commands, a permission dial (default auto), and Esc/Ctrl-C interrupt.
//
// The input is abstracted behind a TaskSource seam (source.go) so a future
// stdin/J1-provider source can be added without changing the model; that source
// is designed, not wired, in v1.
package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/prompts"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/skills"
)

// Mode is the permission dial setting (dial.go owns its behaviour). The default
// is auto (design doc §2 / master plan §5).
type Mode string

const (
	ModeAuto        Mode = "auto"
	ModeAcceptEdits Mode = "accept-edits"
	ModeApproveEach Mode = "approve-each"
)

// Model is the root Bubble Tea model. It is a value type (Bubble Tea reassigns
// it each Update); slice fields are append-and-reassign so copies don't alias.
type Model struct {
	width, height int

	input   textinput.Model
	vp      viewport.Model
	vpReady bool

	// transcript is the ordered list of rendered items (user/assistant/cards/…).
	transcript []item
	// streamIdx is the index of the in-progress streaming assistant item, or -1.
	streamIdx int

	// Command history for the composer (Up/Down when the slash menu is closed).
	// history holds previously submitted lines, oldest first. histIdx is the
	// cursor: -1 means "at the live input" (not browsing); 0..len-1 indexes
	// history. histDraft keeps what the user had typed before starting to
	// browse, so Down past the newest entry restores it instead of losing it.
	history   []string
	histIdx   int
	histDraft string

	// status-line state (status.go).
	status statusData
	mode   Mode

	// run state (interrupt.go / wiring).
	running bool
	cancel  context.CancelFunc
	// interrupting: the run's context has been cancelled and kloo is waiting for
	// the loop to unwind. Shown on screen, and it arms the second-press keys
	// (Esc drops the run, Ctrl-C quits) — see handleInterruptKeys.
	interrupting bool
	interruptAt  time.Time
	// abandoned: a dropped run whose goroutine is still live. Its late signals are
	// discarded and its report prints nothing, and it blocks a new task until it
	// reports (one Loop is shared across submissions).
	abandoned bool

	// activity is the display-only in-flight phrase ("editing <file>", "running
	// <cmd>") shown in the thinking line, set from each tool event (task 06).
	activity string

	// C8 active-run visibility (view.go renderRunningRegions):
	//   userRequest   — the latest user message, pinned as the "Latest:" anchor for
	//                   the whole run (one line, so a long request does not eat the
	//                   region). The user's request is what the run is *about*; an
	//                   assistant "I'll start by reading…" line is progress, not the
	//                   anchor, and would replace the user's context the moment the
	//                   model says anything.
	//   latestSummary — the latest finalized assistant prose line, shown only as
	//                   progress detail while the run is in flight (never the anchor).
	//   activityLog   — a compact rolling log of per-tool/step entries (last few shown).
	// All are display-only, derived from existing loop signals; the full transcript
	// still records every card and assistant turn.
	//
	// There was an activeTask field here, pinned as a "Task: <request>" header. It
	// restated the transcript's own "you: <request>" line, so it was removed along
	// with the header; the request is in the transcript, which is where it belongs.
	// The Latest anchor now carries the same request text, but as the pinned anchor
	// the user needs when a long run scrolls their "you:" line out of view.
	userRequest string
	// userItemIdx is the transcript index of the userItem appended for the
	// CURRENT run (the line the user typed). While the run is active that line is
	// rendered as the pinned anchor above the thinking line instead of inside the
	// transcript, so the request is shown once, not twice. -1 when no run is
	// active (the transcript shows every user line again).
	userItemIdx   int
	latestSummary string
	activityLog   []activityEntry
	// expanded toggles full vs truncated run-command output (ctrl+o, task 03).
	expanded bool
	// verbose shows kloo's own numbers — step/token counters in the header, the
	// stop-report banner, the rail tally. OFF by default: those are kloo's internals,
	// not the user's task, and a header that leads with `step 18/500 · 1553.7k/480k
	// tok` makes every run look like it is racing a quota it will almost never reach.
	// Toggled with /verbose, or on at launch with KLOO_VERBOSE=1. The numbers are
	// unchanged in the headless JSON either way — that is what kloo-bench reads.
	verbose bool

	// thinking-line animation (verbs.go): a rotating verb + spinner shown while
	// a run is in flight, Claude-Code style.
	verb      string
	spinFrame int
	tickCount int
	runStart  time.Time

	// approve-each confirm state (dial.go).
	confirm *confirmState

	// trustPrompt is the pending project-trust question (trust.go): nil unless
	// the project is untrusted and the user has not answered yet.
	trustPrompt *trustPromptState
	// trustDir / trustRespond remember how to ask again after /reload finds the
	// project still untrusted (commands.go slashReload).
	trustDir     string
	trustRespond func(bool) (string, error)

	// version is the build version shown in the header lead (set from Config).
	version string

	// model name + context files (slash commands).
	modelName    string
	contextFiles []string
	modelLister  ModelLister
	modelOptions []ModelOption
	picker       *modelPicker
	runtime      RuntimeConfig

	// profilePath + getenv let /provider load the profile's providers block live
	// for switching endpoint+key without restarting kloo.
	profilePath string
	getenv      func(string) string

	// reloadProfile re-resolves the runtime from a DIFFERENT profiles.json for the
	// /profile command (C6). It preserves the launch CLI flags (flags > env > profile
	// precedence) and returns the new runtime plus a redacted one-line summary; on
	// error the caller keeps the current runtime intact. nil ⇒ /profile unavailable.
	reloadProfile func(path string) (RuntimeConfig, string, error)

	// reloadContext re-discovers skills and prompt templates and re-resolves the
	// runtime (profile/env) for the /reload command. Returns the fresh lists plus
	// the new runtime and a redacted summary, or an error when the config can no
	// longer be resolved (the caller then keeps the previous runtime intact).
	// nil ⇒ /reload is unavailable in this session (unit tests, or a caller that
	// did not wire the CLI's discovery).
	reloadContext func() (ReloadContextResult, error)

	// menu is the inline, filterable slash-command menu shown above the input when
	// the current line starts with "/" and no run is active (slash_menu.go); nil
	// when closed.
	menu *slashMenu

	// pastes holds long/multi-line pastes collapsed to placeholders in the input
	// (paste.go); expanded to full text when the task is submitted.
	pastes []pastedText
	// images are attachments for the NEXT submission, sent as vision content parts
	// rather than substituted into the prompt text (see pastedImage).
	images []pastedImage

	// source is the v1 task source (keyboard); the seam admits a future stdin
	// source (source.go).
	source TaskSource

	// runner launches the autonomous loop for a submitted task (wiring, task 09);
	// nil in unit tests that don't exercise a real run.
	runner Runner

	// skills are the skills discovered at launch, used by /skills (list) and
	// /skill:<name> (expand the SKILL.md body into the user message). Loaded once
	// by the CLI; empty in unit tests that don't exercise skills.
	skills []skills.Skill
	// skillDiags are the non-fatal discovery warnings/collisions /skills shows.
	skillDiags []skills.Diagnostic

	// prompts are the prompt templates discovered at launch: each is a /<name>
	// slash command that expands its body into the submitted task text. Loaded
	// once by the CLI; empty in unit tests that don't exercise prompts.
	prompts []prompts.Prompt
	// promptDiags are the non-fatal discovery warnings/collisions /prompts shows.
	promptDiags []prompts.Diagnostic

	// sessionName is the label shown in the header for the current session: the
	// user's /rename name when set, else the session id. Seeded from Config (the
	// CLI knows the session before the TUI starts) and refreshed by /rename. "" in
	// unit tests that don't exercise sessions, so the header is unchanged.
	sessionName string
}

// Config seeds the model's initial display state.
type Config struct {
	Version   string     // build version shown in the header ("dev" for a local build)
	Effort    string     // effort tier for the status line (fast|medium|heavy)
	Model     string     // model name for the status line
	MaxSteps  int        // step budget (status line "step N/max")
	MaxTokens int        // token budget (status line "used/budget")
	Runner    Runner     // optional: launches a real run on task submit
	Source    TaskSource // optional: defaults to the keyboard source
	Banner    string     // optional: a startup notice shown in the transcript (e.g. "resumed session …")
	ModelList ModelLister
	Provider  string
	Endpoint  string
	APIKey    string
	// Runtime knobs applied to the next run and updated by /model switches.
	ContextTokens int
	Temperature   float64
	ToolFormat    string
	NoThink       bool
	NoThinkLocked bool
	// ReasoningEffort is the /thinking level applied to subsequent runs.
	ReasoningEffort string
	NewClient       func(endpoint, model, apiKey string) llm.LLMClient
	// ProfilePath and Getenv let the TUI load the profile's providers block live
	// for the /provider command (switch endpoint+key without restarting kloo).
	ProfilePath string
	Getenv      func(string) string
	// ReloadProfile backs the /profile <path> command (C6): re-resolve the runtime
	// from a different profiles.json (preserving launch flags) for subsequent runs.
	// Returns the new runtime + a redacted summary; nil ⇒ /profile is unavailable.
	ReloadProfile func(path string) (RuntimeConfig, string, error)
	// ReloadContext backs the /reload command: re-discover skills and prompt
	// templates and re-resolve the runtime from the current profile/env, so a
	// running session picks up files added or edited since launch without a
	// restart. nil ⇒ /reload is unavailable.
	ReloadContext func() (ReloadContextResult, error)
	// History is the prior conversation to replay on resume (compact display items
	// from the saved session). Rendered above the banner so a resumed session shows
	// what happened before, not just a one-line notice. Empty for a fresh session.
	History []session.DisplayItem
	// Skills / SkillDiags are the discovered skills (and warnings) for /skills and
	// /skill:<name>. The CLI loads them once at launch; empty ⇒ commands say so.
	Skills     []skills.Skill
	SkillDiags []skills.Diagnostic
	// Prompts / PromptDiags are the discovered prompt templates (and warnings)
	// for the /<name> slash commands and the slash menu. Empty ⇒ no templates.
	Prompts     []prompts.Prompt
	PromptDiags []prompts.Diagnostic
	// SessionName is the label for the current session (the /rename name when set,
	// else the id) shown in the header. Empty ⇒ the header shows no session label.
	SessionName string
	// Trust is the launch project-trust state (trust.go): TrustStateUntrusted
	// shows the y/n prompt, TrustStateTrusted a one-line notice, "" nothing.
	Trust string
	// TrustProjectDir is the project directory being asked about (the cwd the
	// CLI resolved); shown in the prompt.
	TrustProjectDir string
	// TrustProject saves the trust decision (true ⇒ trust, false ⇒ decline) and
	// returns the saved path. Wired by the CLI; nil in unit tests.
	TrustProject func(bool) (string, error)
}

// New constructs the root model in its idle state.
func New(cfg Config) Model {
	in := textinput.New()
	in.Placeholder = "type a task…"
	// The composer prompt IS the logo (brand.go): you type at the mark.
	in.Prompt = composerPrompt
	in.PromptStyle = brand
	in.Focus()

	modelName := cfg.Model
	if modelName == "" {
		modelName = "local"
	}
	useNewClient := cfg.NewClient != nil
	newClient := cfg.NewClient
	if newClient == nil {
		newClient = func(endpoint, model, apiKey string) llm.LLMClient {
			return llm.New(endpoint, model, llm.WithAPIKey(apiKey))
		}
	}
	runtime := RuntimeConfig{
		Provider:        cfg.Provider,
		Endpoint:        cfg.Endpoint,
		APIKey:          cfg.APIKey,
		Model:           modelName,
		ContextTokens:   cfg.ContextTokens,
		Temperature:     cfg.Temperature,
		ToolFormat:      cfg.ToolFormat,
		NoThink:         cfg.NoThink,
		NoThinkLocked:   cfg.NoThinkLocked,
		ReasoningEffort: cfg.ReasoningEffort,
		NoThinkBaseline: cfg.NoThink || cfg.NoThinkLocked,
		NewClient:       newClient,
		UseNewClient:    useNewClient,
	}
	if runtime.ContextTokens == 0 {
		runtime.ContextTokens = config.DefaultMaxContextTokens
	}
	if runtime.ToolFormat == "" {
		runtime.ToolFormat = config.DefaultToolFormat
	}

	m := Model{
		input:       in,
		streamIdx:   -1,
		userItemIdx: -1,
		histIdx:     -1,
		mode:        ModeAuto,
		version:     cfg.Version,
		modelName:   modelName,
		status: statusData{
			effort:    cfg.Effort,
			model:     modelName,
			provider:  cfg.Provider,
			maxSteps:  cfg.MaxSteps,
			maxTokens: cfg.MaxTokens,
			mode:      ModeAuto,
		},
		runner:      cfg.Runner,
		modelLister: cfg.ModelList,
		runtime:     runtime,
		skills:      cfg.Skills,
		skillDiags:  cfg.SkillDiags,
		prompts:     cfg.Prompts,
		promptDiags: cfg.PromptDiags,
		sessionName: cfg.SessionName,
	}
	m.source = cfg.Source
	if m.source == nil {
		m.source = keyboardSource{} // the one v1 implementation of TaskSource
	}
	m.profilePath = cfg.ProfilePath
	m.getenv = cfg.Getenv
	if m.getenv == nil {
		m.getenv = func(string) string { return "" }
	}
	m.reloadProfile = cfg.ReloadProfile
	m.reloadContext = cfg.ReloadContext
	m.trustDir = cfg.TrustProjectDir
	m.trustRespond = cfg.TrustProject
	m.verbose = m.getenv("KLOO_VERBOSE") != ""
	// Splash on a FRESH session only: on a resume the replayed conversation is the
	// more useful thing to open with, and a masthead above it just pushes it away.
	if len(cfg.History) == 0 {
		m = m.appendItem(splashItem{
			text: renderBrandBanner(cfg.Version, localeSupportsUTF8(m.getenv)),
		})
	}
	// Replay the prior conversation (resume), then the banner as the boundary line
	// between "earlier" and the live prompt.
	for _, d := range cfg.History {
		m = m.appendItem(displayItemToTranscript(d))
	}
	if cfg.Banner != "" {
		m = m.appendItem(infoItem{text: cfg.Banner}) // e.g. "resumed session …"
	}
	// Project trust: ask once when the project has resources that were withheld,
	// or say so when it is trusted and they were loaded.
	switch cfg.Trust {
	case TrustStateUntrusted:
		m = m.startTrustPrompt(cfg.TrustProjectDir, cfg.TrustProject)
	case TrustStateTrusted:
		if cfg.TrustProjectDir != "" {
			m = m.appendItem(infoItem{text: "project trusted — loading skills and prompts from " + cfg.TrustProjectDir})
		}
	}
	return m
}

// displayItemToTranscript maps a saved session display item back to a rendered
// transcript block: prompts and assistant prose render as their live cards; a tool
// summary renders as a dim info line (the one-line action, not the live diff card).
func displayItemToTranscript(d session.DisplayItem) item {
	switch d.Kind {
	case dispUser:
		return userItem{text: d.Text}
	case dispAssistant:
		return assistantItem{content: d.Text}
	default: // dispTool (and any unknown kind) → a dim one-line action
		return infoItem{text: "↳ " + d.Text}
	}
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, m.source.Attach())
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		return m.resize(msg.Width, msg.Height)
	case tea.MouseMsg:
		// Mouse wheel scrolls the transcript viewport (scrollback).
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	// Signals from a run the user dropped are discarded: they describe work nobody
	// is waiting for any more, and appending them would grow the transcript (and
	// re-open a streaming assistant block) under the live prompt. A held edit is
	// released rejected so the orphaned loop cannot sit on its confirm forever.
	if m.abandoned {
		if nm, dropped := m.dropLateRunMsg(msg); dropped {
			return nm, nil
		}
	}
	switch msg := msg.(type) {
	case streamDeltaMsg:
		return m.handleStreamDelta(msg)
	case streamDoneMsg:
		return m.handleStreamDone(msg)
	case toolEventMsg:
		return m.handleToolEvent(msg)
	case noticeMsg:
		// C8: a transient notice (e.g. a model-call retry) also lands in the compact
		// active-run log so a slow/cold endpoint reads as progress, not a stall.
		if m.running {
			m = m.pushActivity(actInfo, msg.text)
		}
		return m.appendItem(infoItem{text: msg.text}), nil
	case progressMsg:
		return m.handleProgress(msg)
	case memoryMsg:
		return m.handleMemory(msg)
	case contextMsg:
		return m.handleContext(msg)
	case clipboardMsg:
		return m.appendItem(infoItem{text: fmt.Sprintf("copied %d chars to clipboard", msg.chars)}), nil
	case tickMsg:
		return m.handleTick(msg)
	case reportMsg:
		return m.handleReport(msg)
	case confirmRequestMsg:
		return m.handleConfirmRequest(msg)
	case submitTaskMsg:
		return m.submitTask(msg.task)
	}

	// Default: let the focused input handle the message.
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// resize lays out the regions for a new window size.
func (m Model) resize(w, h int) (tea.Model, tea.Cmd) {
	m.width, m.height = w, h
	// The input box spans the full line (the slash-command menu floats above it).
	m.input.Width = w - 6

	vpHeight := h - headerHeight - activityHeight - inputHeight - hintHeight
	if vpHeight < 1 {
		vpHeight = 1
	}
	if !m.vpReady {
		m.vp = viewport.New(w-2, vpHeight)
		m.vpReady = true
	} else {
		m.vp.Width = w - 2
		m.vp.Height = vpHeight
	}
	atBottom := m.vp.AtBottom()
	m.vp.SetContent(m.transcriptContent())
	if atBottom { // sticky bottom: a resize must not yank a scrolled-up user back down
		m.vp.GotoBottom()
	}
	return m, nil
}

// handleKey handles key input. The idle-vs-running distinction (Esc/Ctrl-C) is
// in interrupt.go; slash submission is in commands.go.
func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.picker != nil {
		return m.handleModelPickerKey(msg)
	}
	// The inline slash-command menu (slash_menu.go) consumes its navigation keys
	// before the interrupt/Esc path so Esc closes the menu (idle Esc is otherwise a
	// no-op). It only opens while !running, so this never shadows run interrupt.
	if m.menu != nil {
		if nm, cmd, handled := m.handleSlashMenuKey(msg); handled {
			return nm, cmd
		}
	}
	// Up/Down walk the composer's command history when the slash menu is closed
	// (shell-like: Up = older, Down = newer, past the newest restores what was
	// typed). The menu path above still wins while it is open.
	if m.menu == nil && (msg.Type == tea.KeyUp || msg.Type == tea.KeyDown) {
		delta := -1
		if msg.Type == tea.KeyDown {
			delta = 1
		}
		if nm, changed := m.historyStep(delta); changed {
			return nm, nil
		}
		return m, nil
	}
	// Interrupt / quit keys are mode-sensitive (interrupt.go).
	if handled, nm, cmd := m.handleInterruptKeys(msg); handled {
		return nm, cmd
	}
	// approve-each confirm consumes y/n while a confirm is pending (dial.go).
	if m.confirm != nil {
		return m.handleConfirmKey(msg)
	}
	// The project-trust question consumes y/n while it is pending (trust.go).
	if m.trustPrompt != nil {
		return m.handleTrustPromptKey(msg)
	}

	// A long/multi-line bracketed paste collapses to a placeholder instead of
	// flooding the input (paste.go). Short pastes fall through to the input.
	// An image paste (data URL) is stashed as a placeholder the model can read.
	if msg.Paste {
		text := string(msg.Runes)
		if nm, handled := m.handleImagePaste(text); handled {
			return nm, nil
		}
		if nm, handled := m.handlePaste(text); handled {
			return nm, nil
		}
	}

	switch msg.Type {
	case tea.KeyPgUp, tea.KeyPgDown:
		// Page the transcript viewport for scrollback (the input never uses these,
		// so they're safe to hijack even while typing). Mouse wheel also works.
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd
	case tea.KeyCtrlV:
		// Attach the clipboard's IMAGE. This needs its own key because a terminal
		// emits no paste event when the clipboard holds a PNG — there is nothing to
		// intercept, so kloo has to go and read it (clipimage.go). Text is unaffected:
		// Ctrl+Shift+V / middle-click still paste text through bracketed paste.
		return m.pasteClipboardImage(), nil
	case tea.KeyCtrlY:
		// Copy the last assistant reply to the system clipboard (OSC 52). No external
		// tool, works over SSH. Shift+drag native selection is the fallback where the
		// terminal doesn't support OSC 52.
		return m.copyLastReply()
	case tea.KeyEnter:
		return m.submit()
	case tea.KeyCtrlO:
		// Toggle truncated ↔ full run-command output (task 03) and refresh the
		// cached viewport content immediately, mirroring resize.
		m.expanded = !m.expanded
		if m.vpReady {
			m.vp.SetContent(m.transcriptContent())
		}
		return m, nil
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	// Typing/editing after recalling a history entry leaves browsing mode: the
	// next Up starts from the newest entry again instead of walking from a stale
	// index over edited text.
	if m.histIdx != -1 && msg.Type != tea.KeyUp && msg.Type != tea.KeyDown {
		m.histIdx = -1
		m.histDraft = ""
	}
	m = m.syncSlashMenu() // open/refilter/close the slash-command menu on input change
	return m, cmd
}

// submit routes the current input line: a slash command (commands.go) or a task
// submission via the active TaskSource.
func (m Model) submit() (tea.Model, tea.Cmd) {
	line := m.input.Value()
	m.input.Reset()
	if line == "" {
		return m, nil
	}
	m = m.recordHistory(line)
	if isSlash(line) {
		return m.runSlash(line)
	}
	// Route non-slash input through the task-submission seam (submitTaskMsg) —
	// the single channel every TaskSource feeds.
	return m, func() tea.Msg { return submitTaskMsg{task: line} }
}

// maxHistoryEntries bounds the in-memory command history (oldest dropped).
const maxHistoryEntries = 200

// recordHistory appends a submitted line to the composer history and resets the
// browsing cursor. Consecutive duplicates are collapsed (shell-like), and a
// blank line is ignored. Both tasks and slash commands are recorded, so Up
// recalls "/thinking high" as well as a task prompt.
func (m Model) recordHistory(line string) Model {
	line = strings.TrimSpace(line)
	if line == "" {
		return m
	}
	if n := len(m.history); n == 0 || m.history[n-1] != line {
		m.history = append(m.history, line)
		if len(m.history) > maxHistoryEntries {
			m.history = m.history[len(m.history)-maxHistoryEntries:]
		}
	}
	m.histIdx = -1
	m.histDraft = ""
	return m
}

// historyStep moves the browsing cursor by delta (-1 = older, +1 = newer).
// histIdx -1 is the live input. Moving older saves the live input in histDraft
// the first time; moving back past the newest entry restores it. Returns the
// model and whether the input was changed.
func (m Model) historyStep(delta int) (Model, bool) {
	n := len(m.history)
	if n == 0 {
		return m, false
	}
	if m.histIdx == -1 {
		if delta > 0 {
			return m, false // nothing newer than the live input
		}
		m.histDraft = m.input.Value()
		m.histIdx = n - 1
	} else {
		next := m.histIdx + delta
		if next < 0 {
			return m, false // already at the oldest entry: stay put
		}
		if next >= n {
			// Past the newest entry: back to the live draft, browsing ends.
			m.histIdx = -1
			m.input.SetValue(m.histDraft)
			m.input.CursorEnd()
			return m, true
		}
		m.histIdx = next
	}
	m.input.SetValue(m.history[m.histIdx])
	m.input.CursorEnd()
	return m, true
}
