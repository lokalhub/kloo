package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/prompts"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/skills"
)

// isSlash reports whether a submitted line is a slash command.
func isSlash(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "/")
}

// ackReplies maps a bare acknowledgment / closing to a short conversational reply.
// A weak model, handed a no-op input like "thanks" on a RESUMED session (where the
// finished task is still in context), tends to re-interpret it as "do the task
// again" and launches a fresh tool-driven run — even though the system prompt tells
// it to just finish. So kloo short-circuits the obvious cases deterministically:
// reply in one line, launch NO run. Kept to UNMISTAKABLE whole-message acks (a
// real request like "thanks, now add a tab" is longer and won't match), so we never
// swallow actual work.
var ackReplies = map[string]string{
	"thanks":           "You're welcome! Let me know if you'd like any changes or another task.",
	"thank you":        "You're welcome! Let me know if you'd like any changes or another task.",
	"thank u":          "You're welcome! Let me know if you'd like any changes or another task.",
	"thanks so much":   "You're welcome! Let me know if you'd like any changes or another task.",
	"thanks a lot":     "You're welcome! Let me know if you'd like any changes or another task.",
	"ty":               "You're welcome! Let me know if you'd like any changes or another task.",
	"thx":              "You're welcome! Let me know if you'd like any changes or another task.",
	"tysm":             "You're welcome! Let me know if you'd like any changes or another task.",
	"much appreciated": "Anytime! Happy to help with the next thing.",
	"appreciate it":    "Anytime! Happy to help with the next thing.",
	"appreciated":      "Anytime! Happy to help with the next thing.",
	"cheers":           "Anytime! Happy to help with the next thing.",
	"great":            "Glad it helped! Happy to make tweaks or take on the next thing.",
	"great work":       "Glad it helped! Happy to make tweaks or take on the next thing.",
	"nice":             "Glad it helped! Happy to make tweaks or take on the next thing.",
	"nice work":        "Glad it helped! Happy to make tweaks or take on the next thing.",
	"perfect":          "Glad it helped! Happy to make tweaks or take on the next thing.",
	"awesome":          "Glad it helped! Happy to make tweaks or take on the next thing.",
	"excellent":        "Glad it helped! Happy to make tweaks or take on the next thing.",
	"good job":         "Glad it helped! Happy to make tweaks or take on the next thing.",
	"well done":        "Glad it helped! Happy to make tweaks or take on the next thing.",
	"looks good":       "Glad it helped! Happy to make tweaks or take on the next thing.",
	"lgtm":             "Glad it helped! Happy to make tweaks or take on the next thing.",
	"ok":               "👍 I'm here whenever you want to continue.",
	"okay":             "👍 I'm here whenever you want to continue.",
	"k":                "👍 I'm here whenever you want to continue.",
	"kk":               "👍 I'm here whenever you want to continue.",
	"alright":          "👍 I'm here whenever you want to continue.",
	"got it":           "👍 I'm here whenever you want to continue.",
	"sounds good":      "👍 I'm here whenever you want to continue.",
	"all good":         "👍 I'm here whenever you want to continue.",
	"no thanks":        "👍 I'm here whenever you want to continue.",
	"that's all":       "👍 I'm here whenever you want to continue.",
	"bye":              "👋 Bye for now — reopen the session anytime to continue.",
	"goodbye":          "👋 Bye for now — reopen the session anytime to continue.",
}

// ackReply returns a canned reply if the line is a bare acknowledgment / closing,
// else ("", false). Matching is on the message reduced to lowercase letters +
// single spaces (so "Thanks!", "thank you :)", "thanks 🙏" all match), guarding
// against catching a real request by only honouring the exact whole-message acks.
func ackReply(line string) (string, bool) {
	var b strings.Builder
	prevSpace := false
	for _, r := range strings.ToLower(strings.TrimSpace(line)) {
		switch {
		case r >= 'a' && r <= 'z', r == '\'':
			b.WriteRune(r)
			prevSpace = false
		case r == ' ' || r == '\t':
			if !prevSpace && b.Len() > 0 {
				b.WriteRune(' ')
			}
			prevSpace = true
		}
		// everything else (punctuation, emoji, digits) is dropped
	}
	reply, ok := ackReplies[strings.TrimSpace(b.String())]
	return reply, ok
}

// runSlash parses and dispatches a slash command, taking effect on state. An
// unknown slash produces a clear visible message and submits nothing.
func (m Model) runSlash(line string) (tea.Model, tea.Cmd) {
	fields := strings.Fields(strings.TrimSpace(line))
	cmd := fields[0]
	arg := ""
	if len(fields) > 1 {
		arg = strings.Join(fields[1:], " ")
	}

	// /skill:<name> [args] — prefix dispatch before the switch, since the command
	// name is dynamic. The rest of the line (arguments) is preserved verbatim,
	// including any line breaks, so a multi-line argument reaches the model intact.
	if strings.HasPrefix(cmd, "/skill:") {
		name := strings.TrimPrefix(cmd, "/skill:")
		rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), cmd))
		return m.slashSkill(name, rest)
	}

	switch cmd {
	case "/add":
		return m.slashAdd(arg), nil
	case "/models":
		return m.slashModels(), nil
	case "/model":
		return m.slashModel(arg), nil
	case "/mode":
		return m.slashMode(arg), nil
	case "/provider":
		return m.slashProvider(arg), nil
	case "/profile":
		return m.slashProfile(arg), nil
	case "/reload":
		return m.slashReload(), nil
	case "/verbose":
		return m.slashVerbose(), nil
	case "/context":
		return m.slashContext(), nil
	case "/session":
		return m.slashSession(), nil
	case "/copy":
		return m.copyLastReply()
	case "/thinking":
		return m.slashThinking(arg), nil
	case "/rename":
		return m.slashRename(arg), nil
	case "/export":
		return m.slashExport(arg), nil
	case "/clone":
		return m.slashClone(), nil
	case "/fork":
		return m.slashFork(arg), nil
	case "/new":
		return m.slashNew(), nil
	case "/tree":
		return m.slashTree(arg), nil
	case "/compact":
		return m.slashCompact(), nil
	case "/skills":
		return m.slashSkills(), nil
	case "/prompts":
		return m.slashPrompts(), nil
	case "/help":
		return m.slashHelp(), nil
	}

	// /<prompt-name> [args] — a prompt template is a user-defined slash command.
	// Dispatched only AFTER the built-in switch above, so a template named
	// "help" or "model" can never shadow a built-in command. The rest of the
	// line (arguments) is preserved verbatim, including line breaks.
	if p, ok := prompts.Lookup(strings.TrimPrefix(cmd, "/"), m.prompts); ok {
		rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), cmd))
		return m.submitTask(prompts.Expand(p, rest))
	}
	return m.appendItem(infoItem{text: "unknown command: " + cmd}), nil
}

// slashSkill expands /skill:<name> [args] into the skill's <skill ...> block plus
// args and submits it as an ordinary task (a user message). Unknown names say so
// and submit nothing — the user typed a command, so silently sending it to the
// model as prose would just waste a turn on a typo.
func (m Model) slashSkill(name, args string) (tea.Model, tea.Cmd) {
	if name == "" {
		return m.appendItem(infoItem{text: "/skill:<name> needs a skill name — see /skills"}), nil
	}
	expanded, ok := skills.Expand(name, args, m.skills)
	if !ok {
		return m.appendItem(infoItem{text: "unknown skill: " + name + " (see /skills)"}), nil
	}
	return m.submitTask(expanded)
}

// slashSkills lists the skills loaded at launch: name, description, source and
// path, plus any discovery warnings/collisions. With none loaded it says where
// kloo looks, so the user knows where to drop a SKILL.md.
func (m Model) slashSkills() Model {
	if len(m.skills) == 0 && len(m.skillDiags) == 0 {
		return m.appendItem(infoItem{text: "skills: none loaded — add SKILL.md under ~/.kloo/skills, <repo>/.kloo/skills, .agents/skills, or pass --skills <path>"})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "skills: %d loaded\n", len(m.skills))
	for _, s := range m.skills {
		hidden := ""
		if s.DisableModelInvocation {
			hidden = " [disable-model-invocation]"
		}
		fmt.Fprintf(&b, "  %s (%s) — %s\n    %s%s\n", s.Name, s.Source, s.Description, s.FilePath, hidden)
	}
	for _, d := range m.skillDiags {
		fmt.Fprintf(&b, "  warning: %s: %s (%s)\n", d.Kind, d.Message, d.Path)
	}
	return m.appendItem(infoItem{text: strings.TrimRight(b.String(), "\n")})
}

// slashPrompts lists the prompt templates loaded at launch: name, description,
// argument-hint, source and path, plus any discovery warnings/collisions. With
// none loaded it says where kloo looks, so the user knows where to drop a .md.
func (m Model) slashPrompts() Model {
	if len(m.prompts) == 0 && len(m.promptDiags) == 0 {
		return m.appendItem(infoItem{text: "prompts: none loaded — add <name>.md under ~/.kloo/prompts or <cwd>/.kloo/prompts, or pass --prompts <path>"})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "prompts: %d loaded\n", len(m.prompts))
	for _, p := range prompts.Sorted(m.prompts) {
		line := fmt.Sprintf("  /%s (%s)", p.Name, p.Source)
		if p.ArgumentHint != "" {
			line += " " + p.ArgumentHint
		}
		if p.Description != "" {
			line += " — " + p.Description
		}
		fmt.Fprintf(&b, "%s\n    %s\n", line, p.FilePath)
	}
	for _, d := range m.promptDiags {
		fmt.Fprintf(&b, "  warning: %s: %s (%s)\n", d.Kind, d.Message, d.Path)
	}
	return m.appendItem(infoItem{text: strings.TrimRight(b.String(), "\n")})
}

// slashHelp prints the built-in command list plus the loaded prompt templates,
// each as /<name> with its argument hint and description — the same catalogue
// the inline slash menu shows.
func (m Model) slashHelp() Model {
	var b strings.Builder
	b.WriteString("commands\n")
	for _, c := range slashCommands {
		fmt.Fprintf(&b, "  %s — %s\n", c.name, c.desc)
	}
	if len(m.prompts) > 0 {
		b.WriteString("prompts\n")
		for _, p := range prompts.Sorted(m.prompts) {
			line := "  /" + p.Name
			if p.ArgumentHint != "" {
				line += " " + p.ArgumentHint
			}
			if p.Description != "" {
				line += " — " + p.Description
			}
			b.WriteString(line + "\n")
		}
	}
	return m.appendItem(infoItem{text: strings.TrimRight(b.String(), "\n")})
}

// compactRunner is the optional seam a Runner implements to arm a manual
// compaction. It is a separate interface rather than a Runner method so test
// fakes that only care about Start/ContextGauge do not grow a method they never
// use, and a runner without compaction degrades to a clear message.
type compactRunner interface{ RequestCompact() }

// slashCompact arms a Pi-style compaction for the next prompt assembly. The
// compaction itself is the LLM summarization call (agent/compaction.go): this
// command only sets the latch, so it is instant and never blocks the UI. If the
// runner does not support it, the message says so rather than silently doing
// nothing.
func (m Model) slashCompact() Model {
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/compact: no runner attached"})
	}
	c, ok := m.runner.(compactRunner)
	if !ok {
		return m.appendItem(infoItem{text: "/compact: this runner does not support compaction"})
	}
	c.RequestCompact()
	return m.appendItem(infoItem{text: "compaction armed — the next prompt assembly will summarize the cold prefix"})
}

// slashContext prints the window-occupancy breakdown for the last assembled prompt
// — the same measurement `kloo context` renders on the CLI, in the transcript where
// the user is already looking. It is a READ of agent.ContextGauge (what buildPrompt
// already measured), never a re-derivation: the section split, the trigger and the
// free-to-compaction figure are copied, not recomputed, because a second copy of the
// compaction arithmetic in the renderer is how `kloo doctor` came to print a number
// the loop disagreed with for three releases.
//
// Before the first run there is no assembled prompt, and the command says so rather
// than printing zeros as if they were data.
func (m Model) slashContext() Model {
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/context: no runner attached — nothing has been assembled yet"})
	}
	g, ok := m.runner.ContextGauge()
	if !ok {
		// No run has assembled a prompt yet. On a RESUMED session the prior
		// conversation is already carried (SessionHistory), so measure what the next
		// turn would send rather than claiming nothing is loaded — that mismatch is
		// what made /context look empty on resume despite the context being there.
		if rg, rok := m.runner.MeasureResumed(context.Background()); rok {
			return m.appendItem(infoItem{text: renderContextGauge(rg) +
				"\n  (resumed session — measured from carried history; no run yet this launch)"})
		}
		return m.appendItem(infoItem{text: "/context: no prompt assembled yet — submit a task first, then /context shows what it cost"})
	}
	return m.appendItem(infoItem{text: renderContextGauge(g)})
}

// slashSession prints the current session's identity and statistics — Pi
// parity for /session: id, /rename name, model, run count, message count and
// token usage. Everything is read from the runner's live session snapshot, so
// it reflects a /rename, /new, /clone or /fork made earlier in the launch
// without the TUI caching anything. It assembles nothing and calls no model.
//
// Token usage is the cumulative spend measured THIS launch: the session file
// records no token total, so a freshly resumed session shows "not measured"
// until its first run here rather than inventing a number.
func (m Model) slashSession() Model {
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/session: no session attached — nothing to show"})
	}
	info, ok := m.runner.SessionInfo()
	if !ok || info.ID == "" {
		return m.appendItem(infoItem{text: "/session: no session attached — nothing to show"})
	}
	var b strings.Builder
	b.WriteString("session: " + info.Label + "\n")
	fmt.Fprintf(&b, "  id: %s\n", info.ID)
	if info.Name != "" {
		fmt.Fprintf(&b, "  name: %s\n", info.Name)
	}
	if info.Title != "" {
		fmt.Fprintf(&b, "  title: %s\n", info.Title)
	}
	// The ACTIVE runtime model is what the next run will send, and /model, /provider,
	// /profile and /reload change it immediately while the session's saved triple
	// only catches up in applyRuntime at the next run. Prefer the live runtime so
	// /session never shows the model the user just switched away from; fall back to
	// the session's saved triple (then the launch model) when the runtime is empty
	// (e.g. a test fake runner with no runtime wired).
	model := m.runtime.Model
	provider := m.runtime.Provider
	if model == "" {
		model = info.Model
		provider = info.Provider
	}
	if model == "" {
		model = m.modelName
	}
	if provider != "" && model != "" {
		model = provider + "/" + model
	}
	if model == "" {
		model = "(none)"
	}
	fmt.Fprintf(&b, "  model: %s\n", model)
	fmt.Fprintf(&b, "  runs: %d\n", info.Runs)
	fmt.Fprintf(&b, "  messages: %d  transcript: %d\n", info.Messages, info.Transcript)
	if info.HasTokens {
		fmt.Fprintf(&b, "  tokens: %s used this session\n", human(info.TokensUsed))
	} else {
		b.WriteString("  tokens: none measured yet — no run has completed in this session\n")
	}
	if info.ParentID != "" {
		fmt.Fprintf(&b, "  branched from: %s\n", info.ParentID)
	}
	if info.Created != "" {
		fmt.Fprintf(&b, "  created: %s\n", info.Created)
	}
	if info.Updated != "" {
		fmt.Fprintf(&b, "  updated: %s\n", info.Updated)
	}
	return m.appendItem(infoItem{text: strings.TrimRight(b.String(), "\n")})
}

// slashRename gives the current session a user-facing name. The name is what
// `kloo --resume <name>` and the session list show, so a name like "kloo-lokal"
// lets a RESTARTED session pick the same conversation back up without knowing
// the clock-minted id from the exit hint.
//
// The name is validated by the runner/store (letters, digits, '-' and '_'), and a
// rejected or colliding name leaves the OLD name in effect: a typo must never cost
// the user their conversation. With no argument the command reports the current
// name (and id) instead of guessing one.
func (m Model) slashRename(arg string) Model {
	name := strings.TrimSpace(arg)
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/rename: no session attached — nothing to rename"})
	}
	old := m.sessionLabel()
	if name == "" {
		if old != "" {
			return m.appendItem(infoItem{text: "session: " + old + "\n  rename it with:  /rename <name>   (letters, digits, '-' and '_')"})
		}
		return m.appendItem(infoItem{text: "/rename needs a name:  /rename <name>   (letters, digits, '-' and '_')"})
	}
	label, err := m.runner.RenameSession(name)
	if err != nil {
		return m.appendItem(infoItem{text: "/rename: " + err.Error() + "\n  session is still " + label})
	}
	if old == label {
		return m.appendItem(infoItem{text: "session is already named " + label})
	}
	m.sessionName = label
	return m.appendItem(infoItem{text: "session renamed: " + old + " → " + label +
		"\n  resume it later with:  kloo --resume " + label})
}

// slashExport writes the current session as JSONL (default) or HTML — Pi
// parity for /export [path]. The format is inferred from the path extension
// (.html/.htm ⇒ HTML, anything else ⇒ JSONL); with no path it writes to
// {workspace}/.kloo/exports/<label>.<ext>, under the self-ignored .kloo dir,
// and prints the path so the user can open or share it. A failed write leaves
// any existing file untouched and says why — an export must never cost the
// session or overwrite a file with a partial one.
func (m Model) slashExport(arg string) Model {
	arg = strings.TrimSpace(arg)
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/export: no session attached — nothing to export"})
	}
	path := arg
	format := session.FormatJSONL
	if path != "" {
		format = session.FormatForPath(path)
	}
	written, err := m.runner.ExportSession(path, format)
	if err != nil {
		return m.appendItem(infoItem{text: "/export: " + oneLineErr(err)})
	}
	return m.appendItem(infoItem{text: "exported " + format.String() + ": " + written})
}

// sessionLabel is the current session's display label: the runner's LIVE label
// (the /rename name when set, else the id) when a runner is attached, falling
// back to the Config-seeded name only when there is no runner (unit tests).
// Reading the runner live — rather than a cached field — means a rename made
// directly on the runner, or a resumed session's saved name, is always reflected
// and the header can never go stale.
func (m Model) sessionLabel() string {
	if m.runner != nil {
		if label := m.runner.SessionLabel(); label != "" {
			return label
		}
		if id := m.runner.SessionID(); id != "" {
			return id
		}
	}
	return m.sessionName
}

// renderContextGauge formats a ContextGauge as the transcript's /context block: one
// line per consumer with its share of the usable window, then the totals. Percentages
// are of USABLE (the budget the prompt was built to) and are omitted when there is no
// window to divide by, so a --ctx of 0 prints counts instead of a nonsense percentage.
func renderContextGauge(g agent.ContextGauge) string {
	var b strings.Builder
	b.WriteString("context\n")
	fmt.Fprintf(&b, "  window %s  usable %s  compaction at %s (%s binding)\n",
		tokensShort(g.Window), tokensShort(g.Usable), tokensShort(g.Trigger), g.Binding)

	pct := func(n int) string {
		if g.Usable <= 0 {
			return ""
		}
		return fmt.Sprintf("%4.0f%%", 100*float64(n)/float64(g.Usable))
	}
	row := func(label string, n int, extra string) {
		fmt.Fprintf(&b, "  %-13s %8s  %s  %s\n", label, tokensShort(n), pct(n), extra)
	}
	row("system+schema", g.SystemTokens+g.SchemaTokens,
		fmt.Sprintf("(system %s + schemas %s)", tokensShort(g.SystemTokens), tokensShort(g.SchemaTokens)))
	mapNote := "(" + g.MapPlacement + ")"
	if g.MapBudget > 0 {
		mapNote = fmt.Sprintf("(%s; budget %s", g.MapPlacement, tokensShort(g.MapBudget))
		if g.MapOverBudget > 0 {
			mapNote += fmt.Sprintf(" — over by %s (%.2f%%)", tokensShort(g.MapOverBudget), g.MapOverBudgetPct)
		}
		mapNote += ")"
	}
	row("repo map", g.RepoMapTokens, mapNote)
	row("pinned/hot", g.PinnedHotTokens, "(task + pins + todos — re-sent every turn)")
	row("history", g.HistoryTokens, "(summary + recent tail — what compaction sheds)")
	if g.Unattributed != 0 {
		row("unattributed", g.Unattributed, "(estimator rounding; a large value here is a bug)")
	}
	if g.Usable <= 0 {
		row("used", g.Used, fmt.Sprintf("in %d messages", g.Messages))
		fmt.Fprintf(&b, "  %-13s %8s  (no window configured — set --ctx to measure occupancy)\n", "free", "n/a")
	} else {
		row("used", g.Used, fmt.Sprintf("of usable, in %d messages", g.Messages))
		row("free", g.Free, fmt.Sprintf("— %s before compaction", tokensShort(g.FreeToCompaction)))
	}
	if g.Usable > 0 && g.FreeToCompaction < 0 {
		b.WriteString("  note: already above the compaction trigger — the loop compacts on step one\n")
	}
	if g.Used > g.Usable {
		b.WriteString("  note: the first turn alone exceeds the usable window — the assembler will shed to fit\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// slashVerbose toggles kloo's own numbers on screen: the step/token counters in the
// header and the counter banner under each outcome. They are off by default because
// they are kloo's bookkeeping rather than the user's work; this is the switch for
// when the bookkeeping IS the question (a run that stopped early, a benchmark, a
// budget being tuned).
func (m Model) slashVerbose() Model {
	m.verbose = !m.verbose
	if m.verbose {
		return m.appendItem(infoItem{text: "verbose: on — step/token counters in the header and a full stop report per run"})
	}
	return m.appendItem(infoItem{text: "verbose: off — kloo shows the work, not its counters"})
}

func (m Model) slashAdd(path string) Model {
	if strings.TrimSpace(path) == "" {
		return m.appendItem(infoItem{text: "/add needs a path"})
	}
	m.contextFiles = append(append([]string{}, m.contextFiles...), path)
	return m.appendItem(infoItem{text: "added " + path + " to context"})
}

func (m Model) slashModel(name string) Model {
	name = strings.TrimSpace(name)
	if name == "" {
		return m.openModelPicker()
	}
	return m.selectModelName(name)
}

func (m Model) slashMode(value string) Model {
	value = strings.TrimSpace(value)
	switch Mode(value) {
	case ModeAuto, ModeAcceptEdits, ModeApproveEach:
		m.mode = Mode(value)
		m.status.mode = m.mode
		return m.appendItem(infoItem{text: "mode: " + value})
	default:
		return m.appendItem(infoItem{text: "invalid mode: " + value + " (valid: auto, accept-edits, approve-each)"})
	}
}

// thinkingLevels are the /thinking values, Pi parity: "off" maps to the "none"
// effort, the three named levels map straight to ReasoningEffort. "" clears the
// override (back to the backend default, which is what a fresh launch sends).
var thinkingLevels = []string{"off", "low", "medium", "high"}

// slashThinking sets the reasoning effort for subsequent runs (Pi parity for
// /thinking [level]). With no argument it reports the current level and lists
// the valid ones. "off" (and "none") sends reasoning_effort=none; low/medium/high
// send that level; "default" (or "reset") clears the override back to the
// launch baseline. A launch --no-think (NoThinkLocked) is the hard off switch
// and cannot be overridden here — the command says so instead of silently
// doing nothing.
func (m Model) slashThinking(value string) Model {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		cur := m.thinkingLabel()
		return m.appendItem(infoItem{text: fmt.Sprintf("thinking: %s (use /thinking %s, or /thinking default to clear)", cur, strings.Join(thinkingLevels, "|"))})
	}
	if m.runtime.NoThinkLocked {
		return m.appendItem(infoItem{text: "thinking: disabled for this session by --no-think (restart without the flag to change it)"})
	}
	// The launch/profile NoThink value is the off baseline: /thinking default
	// returns to it, and only an explicit level (off/none/low/medium/high)
	// turns thinking on. A profile's noThink:true sets NoThink without
	// NoThinkExplicit, so NoThinkLocked is false and it must not be cleared by
	// anything but a deliberate level.
	baseline := m.runtime.NoThinkBaseline || m.runtime.NoThinkLocked
	switch value {
	case "off", "none":
		m.runtime.ReasoningEffort = "none"
	case "low", "medium", "high":
		m.runtime.ReasoningEffort = value
	case "on", "default", "reset":
		m.runtime.ReasoningEffort = ""
	default:
		return m.appendItem(infoItem{text: fmt.Sprintf("thinking: invalid level %q (valid: %s, default)", value, strings.Join(thinkingLevels, ", "))})
	}
	m.runtime.NoThink = thinkingNoThink(m.runtime.NoThinkLocked, baseline, m.runtime.ReasoningEffort)
	return m.appendItem(infoItem{text: "thinking: " + m.thinkingLabel() + " — applies to the next run"})
}

// thinkingNoThink derives the loop's NoThink switch from the three inputs that
// decide whether thinking is off: a locked launch flag, the launch/profile
// noThink baseline, and the in-session /thinking level. An explicit level
// (low/medium/high) WINS over the baseline — a /reload or /profile against a
// config whose profile has noThink:true must not silently discard the level
// the user just chose; only "default" (effort "") returns to the baseline.
func thinkingNoThink(locked, baseline bool, effort string) bool {
	if locked {
		return true
	}
	if effort == "" {
		return baseline
	}
	// Any explicit level (including "none" for /thinking off) is the user's
	// choice: the baseline does not get to override it. "none" already sends
	// reasoning_effort=none through withThinkingControl.
	return false
}

// thinkingLabel is the current thinking level as shown in the header and by
// /thinking with no argument.
func (m Model) thinkingLabel() string {
	switch {
	case m.runtime.NoThinkLocked || m.runtime.NoThink:
		return "off"
	case m.runtime.ReasoningEffort != "":
		if m.runtime.ReasoningEffort == "none" {
			return "off"
		}
		return m.runtime.ReasoningEffort
	default:
		return "default"
	}
}

// slashProvider switches the active provider (endpoint+key) for the next run
// without restarting kloo. With no argument it lists available providers from
// the profile. With a name it applies that provider's endpoint+key immediately.
func (m Model) slashProvider(name string) Model {
	name = strings.TrimSpace(name)
	providers, err := config.ListProviders(m.profilePath, m.getenv)
	if err != nil {
		return m.appendItem(infoItem{text: "provider: could not load profile: " + err.Error()})
	}
	if len(providers) == 0 {
		return m.appendItem(infoItem{text: "provider: no providers defined in profile (add a \"providers\" block to your profiles.json)"})
	}
	if name == "" {
		// list available providers
		lines := []string{"providers:"}
		for _, p := range providers {
			active := ""
			if p.Name == m.runtime.Provider {
				active = " ← active"
			}
			lines = append(lines, fmt.Sprintf("  %s  %s%s", p.Name, p.Endpoint, active))
		}
		return m.appendItem(infoItem{text: strings.Join(lines, "\n")})
	}
	// find the named provider
	for _, p := range providers {
		if p.Name == name {
			endpoint := p.Endpoint
			if next, changed := llm.NormalizeBase(context.Background(), p.Endpoint, p.APIKey); changed {
				endpoint = next
			}
			m.runtime.Provider = p.Name
			m.runtime.Endpoint = endpoint
			m.runtime.APIKey = p.APIKey
			m.status.provider = p.Name
			return m.appendItem(infoItem{text: fmt.Sprintf("provider: %s (%s)", p.Name, endpoint)})
		}
	}
	// not found — show options
	names := make([]string, 0, len(providers))
	for _, p := range providers {
		names = append(names, p.Name)
	}
	return m.appendItem(infoItem{text: fmt.Sprintf("provider %q not found (available: %s)", name, strings.Join(names, ", "))})
}

// slashProfile reloads a DIFFERENT profiles.json for subsequent runs (C6). It
// re-resolves the runtime (provider/endpoint/key/model tuning/context/temperature/
// tool-format) preserving the launch CLI flags, and — on success — swaps the runtime,
// profile path, and model/provider status fields. `/provider` remains scoped to the
// loaded profile (it now lists the NEW profile's providers). A failed load leaves the
// current runtime fully intact and shows a clear info line. API keys are never printed.
func (m Model) slashProfile(path string) Model {
	path = strings.TrimSpace(path)
	if path == "" {
		return m.appendItem(infoItem{text: "/profile needs a path to a profiles.json"})
	}
	if m.reloadProfile == nil {
		return m.appendItem(infoItem{text: "/profile is not available in this session"})
	}
	rc, summary, err := m.reloadProfile(path)
	if err != nil {
		// Keep the current runtime/profile intact; surface a clear, secret-free error.
		return m.appendItem(infoItem{text: "profile: could not load " + path + " — " + oneLineErr(err)})
	}
	// The /thinking level is a session choice, not a profile knob: keep it
	// across a profile switch (the closure builds a fresh RuntimeConfig
	// without it). The noThink baseline follows the NEW profile, unless the
	// launch flag locked it.
	effort := m.runtime.ReasoningEffort
	locked := m.runtime.NoThinkLocked || rc.NoThinkLocked
	m.runtime = rc
	m.runtime.NoThinkLocked = locked
	m.runtime.NoThinkBaseline = rc.NoThink || locked
	m.runtime.ReasoningEffort = effort
	m.runtime.NoThink = thinkingNoThink(locked, m.runtime.NoThinkBaseline, effort)
	m.profilePath = path
	if rc.Model != "" {
		m.modelName = rc.Model
		m.status.model = rc.Model
	}
	m.status.provider = rc.Provider
	return m.appendItem(infoItem{text: fmt.Sprintf("profile: loaded %s (%s)", path, summary)})
}

// ReloadContextResult is what the CLI's /reload closure hands back: freshly
// discovered skills and prompt templates (plus their discovery warnings) and the
// re-resolved runtime for the next run. The model adopts it wholesale — the old
// lists are dropped, not merged, so a deleted skill or prompt disappears from the
// slash menu and /skills exactly as it would after a restart.
type ReloadContextResult struct {
	Runtime    RuntimeConfig
	Summary    string
	Skills     []skills.Skill
	SkillDiag  []skills.Diagnostic
	Prompts    []prompts.Prompt
	PromptDiag []prompts.Diagnostic
	// Trust is the project-trust state re-resolved at reload time (trust.go):
	// TrustStateUntrusted when the project still has withheld resources, so the
	// user is asked again; TrustStateTrusted when the reload now loads them;
	// "" when the project has no project resources (or the closure did not say).
	Trust string
}

// slashReload re-discovers skills and prompt templates and re-resolves the
// config/profile for subsequent runs, without restarting kloo — Pi parity for
// /reload. It is the in-session counterpart of a fresh launch: the user drops a
// SKILL.md or a prompt template (or edits the profile) while kloo is open, types
// /reload, and the next run sees it. The system prompt's <available_skills> index
// is refreshed on the runner too (the TUI's Runner seam), so a newly added skill
// is advertised to the model, not just listed by /skills.
//
// A failed reload (a malformed profile, say) leaves everything as it was and
// says why — a typo in profiles.json must never cost the user their skills or
// their runtime. It is a no-op with a clear message when no reload seam was
// wired (unit tests, or a launch path that could not discover skills).
func (m Model) slashReload() Model {
	if m.reloadContext == nil {
		return m.appendItem(infoItem{text: "/reload is not available in this session"})
	}
	res, err := m.reloadContext()
	if err != nil {
		return m.appendItem(infoItem{text: "/reload: could not reload — " + oneLineErr(err) + "\n  keeping the current skills, prompts and config"})
	}
	m.skills, m.skillDiags = res.Skills, res.SkillDiag
	m.prompts, m.promptDiags = res.Prompts, res.PromptDiag
	// Keep the session's /thinking level across the reload (the closure
	// builds a fresh RuntimeConfig without it); the noThink baseline follows
	// the reloaded config unless the launch flag locked it.
	effort := m.runtime.ReasoningEffort
	locked := m.runtime.NoThinkLocked || res.Runtime.NoThinkLocked
	m.runtime = res.Runtime
	m.runtime.NoThinkLocked = locked
	m.runtime.NoThinkBaseline = res.Runtime.NoThink || locked
	m.runtime.ReasoningEffort = effort
	m.runtime.NoThink = thinkingNoThink(locked, m.runtime.NoThinkBaseline, effort)
	if res.Runtime.Model != "" {
		m.modelName = res.Runtime.Model
		m.status.model = res.Runtime.Model
	}
	m.status.provider = res.Runtime.Provider
	// Refresh the loop's system prompt (the <available_skills> index lives in it)
	// through the optional runner seam, so the next run advertises what /skills
	// now lists. A runner without the seam (test fakes) simply skips this.
	if rr, ok := m.runner.(reloadContextRunner); ok {
		rr.ReloadContext(res.Skills, res.SkillDiag)
	}
	msg := fmt.Sprintf("reloaded: %d skill(s), %d prompt(s)", len(res.Skills), len(res.Prompts))
	if res.Summary != "" {
		msg += "\n  " + res.Summary
	}
	if n := len(res.SkillDiag) + len(res.PromptDiag); n > 0 {
		msg += fmt.Sprintf("\n  %d discovery warning(s) — see /skills and /prompts", n)
	}
	m = m.appendItem(infoItem{text: msg})
	// Trust may have changed since launch (the user trusted the project from
	// this prompt, or ran `kloo trust` in another terminal): the reloaded lists
	// above already reflect the new decision, and an untrusted project with
	// resources still withheld gets the question again rather than silently
	// staying empty.
	switch res.Trust {
	case TrustStateUntrusted:
		m = m.startTrustPrompt(m.trustDir, m.trustRespond)
	case TrustStateTrusted:
		m = m.appendItem(infoItem{text: "project trusted — its skills and prompts are loaded"})
	}
	return m
}

// reloadContextRunner is the optional seam a Runner implements to refresh the
// loop's system prompt after /reload (the <available_skills> index is baked into
// Loop.System at launch). Separate from the Runner interface so test fakes that
// never exercise /reload do not grow a method they never use; a runner without
// it degrades to the TUI-side lists only.
type reloadContextRunner interface {
	ReloadContext(skills []skills.Skill, diags []skills.Diagnostic)
}

// oneLineErr collapses an error message to a single bounded line for a TUI info
// line (config errors never contain secrets; this just keeps the line tidy).
func oneLineErr(err error) string {
	return oneLine(err.Error())
}

// submitTask appends the user line and, if a Runner is wired, launches an
// autonomous run under a cancelable context. Without a Runner (unit tests) it
// just records the submission.
//
// One run at a time: a non-slash submission is ignored (with a message) while a
// run is active — otherwise a second goroutine would race the first on the
// shared loop's hooks and overwrite the cancel func, leaving the first run
// uninterruptible (Esc interrupts the active run before a new one can start).
func (m Model) submitTask(line string) (tea.Model, tea.Cmd) {
	if m.running {
		return m.appendItem(infoItem{text: "a run is already active — press Esc to interrupt it first"}), nil
	}
	// A dropped run's goroutine is still live and still owns the shared Loop's hooks;
	// starting a second one here is the race the comment above describes.
	if m.abandoned {
		return m.appendItem(infoItem{text: "the run you dropped hasn't finished stopping yet — a moment, or Ctrl-C to quit kloo"}), nil
	}
	m = m.appendItem(userItem{text: line}) // transcript shows the line as typed (paste placeholders kept short)
	// Remember which user line belongs to this run: while it is active the line is
	// rendered as the pinned anchor (once) instead of twice in the transcript.
	m.userItemIdx = len(m.transcript) - 1
	// A bare "thanks"/"ok"/"nice" is not a task — reply in one line and launch NO
	// run, so a weak model can't mistake it for "redo the work" (which it did even
	// with the system prompt telling it to just finish).
	if reply, ok := ackReply(line); ok {
		return m.appendItem(assistantItem{content: reply}), nil
	}
	if m.runner == nil {
		return m, nil
	}
	task := m.expandPastes(line) // the model receives the full pasted text
	// Attached images leave the prompt text and travel as content parts.
	task, images := m.takeImages(task)
	m.pastes = nil // consumed by this submission
	m.images = nil
	// C8: start a fresh compact activity log + summary for the run (the full
	// transcript still records everything, including the request itself).
	// The Latest anchor is the user's latest request (not assistant prose); it
	// stays put for the whole run even after the model starts talking.
	m.userRequest = task
	m.latestSummary = ""
	m.activityLog = nil
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.running = true
	m.runStart = time.Now()
	m.verb = randomVerb()
	m.tickCount = 0
	// The run is active now, so the transcript must drop this run's user line
	// (it is shown as the pinned anchor instead) — refresh the cached viewport.
	m = m.refreshViewport()
	files := append([]string{}, m.contextFiles...)
	mode := m.mode
	runtime := m.runtime
	runner := m.runner
	return m, tea.Batch(
		func() tea.Msg {
			go runner.Start(ctx, task, runtime, mode, files, images)
			return nil
		},
		tickCmd(),
	)
}
