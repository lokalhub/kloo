package tui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/edit"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/skills"
	"github.com/lokalhub/kloo/internal/tools"
)

// maxPinnedFileChars bounds how much of each /add-pinned file is injected into
// the loop's system prompt (keeps the per-request prompt small for local models).
const maxPinnedFileChars = 2000

// LoopRunner wires the Phase-04 autonomous loop into the TUI: it sets the loop's
// observation hooks (OnDelta/OnTool/OnProgress/OnBeforeEdit) to translate the
// loop's signals into the program's tea.Msg types, runs the loop, and emits the
// terminal reportMsg. It keeps the TUI's only dependency on internal/agent in
// this one file.
type LoopRunner struct {
	loop       *agent.Loop
	ws         tools.Workspace
	baseSystem string // the loop's system prompt without any pinned files
	maxTokens  int
	send       func(tea.Msg)
	// session is the conversation carried ACROSS submissions in one TUI session:
	// each run's transcript plus a compact outcome note, fed back as the loop's
	// SessionHistory so follow-ups ("what's the issue?", "now the other file") have
	// context. Working memory compacts it under the window each turn.
	session []llm.Message
	// store + sess persist that conversation to disk so it also survives a restart
	// (resume). Both nil ⇒ in-memory only (tests, or a workspace store that failed
	// to init); the in-session carry still works.
	store *session.Store
	sess  *session.Session
	now   func() time.Time // injectable clock for persistence timestamps
	// lastRun is what the PREVIOUS submission did, kept so a "continue" can resume
	// that thread instead of starting a fresh run with a one-line recap of it.
	lastRun      *runMemo
	statusWriter func(RuntimeConfig, *agent.Report, time.Duration) error
	beforeRun    func(context.Context, string, RuntimeConfig) string
	afterRun     func(context.Context, string, RuntimeConfig, *agent.Report, time.Duration)
	// rebuildSystem, when set, rebuilds the loop's base system prompt from the
	// freshly discovered skills — the /reload command calls it so the
	// <available_skills> index the model sees matches what /skills lists. nil ⇒
	// the system prompt keeps its launch-time skills (the TUI lists still refresh).
	rebuildSystem func([]skills.Skill, []skills.Diagnostic) string
	// skillsLoaded, when set, records the count of advertised skills after a
	// reload, so Report.SkillsLoaded keeps agreeing with the prompt.
	skillsLoaded func([]skills.Skill) int
	// tokensSpent is the cumulative token spend of the runs in THIS session
	// during this launch, summed from each run's Report.TokensUsed, for /session.
	// It is reset whenever the runner switches sessions (adoptSession) and is
	// not persisted: the session file records no token total (pre-existing
	// sessions load without one), so /session reports what THIS launch measured
	// for the current session and says so when no run has reported yet.
	tokensSpent int
	// hasTokens records that at least one run report was folded into tokensSpent
	// in this session. Without it a run that genuinely used 0 tokens (an instant
	// error, a cached reply) is indistinguishable from "no run yet" and /session
	// would say "none measured" after a real run.
	hasTokens bool
}

// runMemo is the previous run in the form a resume needs: what was asked, what the
// run actually did (the same one-line-per-action log the session file stores), and
// how it ended.
type runMemo struct {
	task string
	log  []session.DisplayItem
	rep  *agent.Report
}

// NewLoopRunner builds a runner over a pre-constructed loop (deps wired by the
// caller — internal/cli). ws is the workspace jail used to read /add-pinned
// files into the loop's context; maxTokens is the token budget shown in the
// status line / stop-report. The model is passed per-run to Start (so /model
// can switch it between runs) — not fixed at construction.
func NewLoopRunner(loop *agent.Loop, ws tools.Workspace, maxTokens int) *LoopRunner {
	return &LoopRunner{loop: loop, ws: ws, baseSystem: loop.System, maxTokens: maxTokens, now: time.Now}
}

// WithSession attaches a persistent session: the runner seeds its in-memory carry
// from the session's saved messages and writes the session back after each run, so
// the conversation survives a restart. Returns the runner for chaining.
func (r *LoopRunner) WithSession(store *session.Store, sess *session.Session) *LoopRunner {
	r.store, r.sess = store, sess
	if sess != nil {
		r.session = append([]llm.Message{}, sess.Messages...)
		// Seed the loop's carry at attach time, not only at Start: /context on a
		// freshly resumed session reads the loop, and before the first task this
		// launch Start has not run yet — so the gauge saw an empty history and
		// reported "no prompt assembled yet" even though resume had loaded it.
		if r.loop != nil && len(r.session) > 0 {
			r.loop.SessionHistory = r.session
		}
	}
	return r
}

// RenameSession gives the current session a user-facing NAME (the /rename
// command). The name is persisted in place (Session.Name) so --resume <name>
// finds it after a restart, while the file keeps its id — the id is what the
// exit hint prints and what an older resume command used, so renaming must not
// move the file out from under it.
//
// It returns the label now in effect (the name when set, else the id) and an
// error. On error the OLD name is still in effect, so a bad or colliding name
// can never cost the user their conversation.
func (r *LoopRunner) RenameSession(newName string) (string, error) {
	if r == nil || r.sess == nil {
		return "", fmt.Errorf("no session attached — nothing to rename")
	}
	if !session.ValidID(newName) {
		return r.sess.Label(), fmt.Errorf("%q is not a valid name (letters, digits, '-' and '_' only, max 64)", newName)
	}
	if r.store == nil {
		// In-memory only (tests / a store that failed to init): set the name on the
		// session object so the rest of this launch uses it.
		r.sess.Name = newName
		return r.sess.Label(), nil
	}
	if err := r.store.SetName(r.sess, newName); err != nil {
		return r.sess.Label(), err
	}
	return r.sess.Label(), nil
}

// SessionID returns the id of the session this runner is attached to ("" when
// there is none), so /rename can report the current name.
func (r *LoopRunner) SessionID() string {
	if r == nil || r.sess == nil {
		return ""
	}
	return r.sess.ID
}

// SessionLabel returns the name shown in the header and /rename output: the
// user's /rename name when set, else the session id. "" when there is no session.
func (r *LoopRunner) SessionLabel() string {
	if r == nil || r.sess == nil {
		return ""
	}
	return r.sess.Label()
}

// ExportSession writes the current session as JSONL or HTML and returns the
// absolute path written. It is the /export command. The session rendered is the
// one this launch is attached to (the same file the next --resume loads): the
// in-memory Transcript is already folded into r.sess after each run, so an
// export mid-session reflects the work done so far.
//
// path empty ⇒ the default {workspace}/.kloo/exports/<label>.<ext> (under the
// self-ignored .kloo dir, so an export never lands in the user's repo). The
// format is the caller's (the command infers it from the path extension).
func (r *LoopRunner) ExportSession(path string, format session.ExportFormat) (string, error) {
	if r == nil || r.sess == nil {
		return "", fmt.Errorf("no session attached — nothing to export")
	}
	if path == "" {
		root := ""
		if r.ws.Root() != "" {
			root = r.ws.Root()
		}
		path = session.ExportPath(root, r.sess, format)
	}
	return session.WriteExport(path, r.sess, format)
}

// CloneSession duplicates the current session into a new independent session
// (new id, parent recorded, the full transcript and carry) and switches the
// runner to it, so the next run persists to the clone and the parent file is
// never touched again. It is the /clone command: an experiment on a copy of the
// conversation without risking the original.
//
// The child is saved immediately (so it is listed and --resume-able even
// before the next run) when a store is attached; without a store it is
// in-memory only. Returns the new session's label.
func (r *LoopRunner) CloneSession() (string, error) {
	if r == nil || r.sess == nil {
		return "", fmt.Errorf("no session attached — nothing to clone")
	}
	now := r.now()
	id := session.NewID(now)
	if r.store != nil {
		id = r.store.FreshID(now)
	}
	child := session.CloneSessionWithID(r.sess, now, id)
	if child == nil {
		return "", fmt.Errorf("no session attached — nothing to clone")
	}
	if r.store != nil {
		if err := r.store.Save(child); err != nil {
			return "", err
		}
	}
	r.adoptSession(child)
	return child.Label(), nil
}

// ForkSession branches the current session at a user message (a transcript
// index from ForkPoints): the new session keeps the transcript through that
// message, drops everything after it, records the parent and branch point, and
// becomes the current session. The parent is left exactly as it was — a fork is
// a new branch beside it, not a rewrite of it.
//
// The runner's in-memory carry is reset to the forked session's (so the model
// sees only the retained turns) and the loop's SessionHistory is re-seeded, so
// the very next submission continues from the branch point. The child is saved
// immediately when a store is attached. Returns the new session's label.
func (r *LoopRunner) ForkSession(at int) (string, error) {
	if r == nil || r.sess == nil {
		return "", fmt.Errorf("no session attached — nothing to fork")
	}
	now := r.now()
	id := session.NewID(now)
	if r.store != nil {
		id = r.store.FreshID(now)
	}
	child, err := session.ForkSessionWithID(r.sess, at, now, id)
	if err != nil {
		return "", err
	}
	if r.store != nil {
		if err := r.store.Save(child); err != nil {
			return "", err
		}
	}
	r.adoptSession(child)
	return child.Label(), nil
}

// NewSession starts a FRESH session in this workspace and switches the runner
// to it — the /new command: a new id, an empty transcript and an empty
// model-facing carry, so the next task is the first turn of a new conversation
// and the model is not seeded with the one just left. It is the in-session
// counterpart of launching kloo with --new: no restart, no new process.
//
// The session left behind is NOT deleted or modified — its file stays exactly
// as the last run wrote it, so it can still be resumed with --resume. The new
// session is not saved until its first run completes (the same as a fresh
// launch: a /new with no task leaves no clutter); it inherits the workspace
// settings (verify/lint) and the model triple from the session being left.
//
// The loop is reset too (agent.Loop.ResetForNewSession): its SessionHistory and
// last prompt gauge belong to the old conversation and would otherwise leak
// into the new one. Returns the new session's label.
func (r *LoopRunner) NewSession() (string, error) {
	if r == nil || r.sess == nil {
		return "", fmt.Errorf("no session attached — nothing to reset")
	}
	now := r.now()
	id := session.NewID(now)
	if r.store != nil {
		id = r.store.FreshID(now)
	}
	fresh := session.NewSession(r.sess, now, id)
	r.adoptSession(fresh)
	if r.loop != nil {
		r.loop.ResetForNewSession()
	}
	return fresh.Label(), nil
}

// SessionTranscript returns the current session's display transcript, so a
// /clone or /fork can replace the TUI's visible conversation with the new
// branch's. It is a copy (the caller must not mutate the session).
func (r *LoopRunner) SessionTranscript() []session.DisplayItem {
	if r == nil || r.sess == nil {
		return nil
	}
	return append([]session.DisplayItem(nil), r.sess.Transcript...)
}

// SessionInfo returns a read-only snapshot of the current session for /session:
// id, name, model, run/message/transcript counts and the token spend measured
// for THIS session in this launch (zeroed on /new, /clone, /fork). ok is false
// when no session is attached.
func (r *LoopRunner) SessionInfo() (SessionInfo, bool) {
	if r == nil || r.sess == nil {
		return SessionInfo{}, false
	}
	s := r.sess
	return SessionInfo{
		ID:         s.ID,
		Name:       s.Name,
		Label:      s.Label(),
		Title:      s.Title,
		Model:      s.Model,
		Provider:   s.Provider,
		Runs:       s.Runs,
		Messages:   len(s.Messages),
		Transcript: len(s.Transcript),
		TokensUsed: r.tokensSpent,
		HasTokens:  r.hasTokens,
		ParentID:   s.ParentID,
		Created:    formatSessionTime(s.Created),
		Updated:    formatSessionTime(s.Updated),
	}, true
}

// formatSessionTime renders a session timestamp for /session, or "" when unset.
func formatSessionTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02 15:04")
}

// Tree returns the saved session lineage for /tree: the tree rooted at the
// family's common ancestor across all saved sessions (nil when no store or no
// saved sessions), and the path from that root down to the current session.
// The root is the one shared by every branch, so a sibling branch stays
// listed and reachable by number from any leaf. A store with only the current
// session still yields a one-node tree. It is a pure read — the session files
// are not modified.
func (r *LoopRunner) Tree() (*session.TreeNode, []*session.TreeNode) {
	if r == nil || r.store == nil {
		return nil, nil
	}
	all, err := r.store.All()
	if err != nil || len(all) == 0 {
		return nil, nil
	}
	rootID := ""
	if r.sess != nil {
		rootID = r.sess.ID
	}
	return session.Tree(all, rootID)
}

// SwitchSession makes the saved session named by nameOrID (an id or a /rename
// name) the current one — the /tree navigation step. The session is loaded
// from the store, its transcript and carried history become the runner's (the
// loop's SessionHistory is re-seeded, the last-run memo and per-session token
// spend are cleared exactly as on a fork/clone), so the next run persists to
// the session switched to and the one left behind is untouched. Refused while
// a run is active by the caller. Returns the label now in effect.
func (r *LoopRunner) SwitchSession(nameOrID string) (string, error) {
	if r == nil || r.sess == nil {
		return "", fmt.Errorf("no session attached — nothing to switch to")
	}
	if r.store == nil {
		return "", fmt.Errorf("no session store attached — cannot switch sessions")
	}
	target, err := r.store.Resolve(nameOrID)
	if err != nil {
		return "", err
	}
	if target.ID == r.sess.ID {
		return target.Label(), nil
	}
	r.adoptSession(target)
	return target.Label(), nil
}

// ForkPoints lists the current session's user messages as /fork branch points.
func (r *LoopRunner) ForkPoints() []session.ForkPoint {
	if r == nil || r.sess == nil {
		return nil
	}
	return session.ForkPoints(r.sess)
}

// adoptSession makes child the session this runner is attached to: the
// in-memory carry is replaced with the child's (a fork must not keep the
// parent's later turns), the loop's carried history is re-seeded, the last-run
// memo is cleared — a "continue" after a fork/clone/new must not resume the
// parent's last run — and the per-session token spend is zeroed so /session
// reports the new conversation's own usage rather than the one it was left
// from.
func (r *LoopRunner) adoptSession(child *session.Session) {
	r.sess = child
	r.session = append([]llm.Message{}, child.Messages...)
	r.lastRun = nil
	r.tokensSpent = 0
	r.hasTokens = false
	if r.loop != nil {
		r.loop.SessionHistory = r.session
	}
}

// WithSystemRebuilder attaches the /reload hook that rebuilds the loop's base
// system prompt from freshly discovered skills (the <available_skills> index is
// part of it), plus the counter that keeps Report.SkillsLoaded in step. Without
// it /reload still refreshes the TUI's own skill and prompt lists, but the model
// would keep advertising the launch-time skills.
func (r *LoopRunner) WithSystemRebuilder(rebuild func([]skills.Skill, []skills.Diagnostic) string, count func([]skills.Skill) int) *LoopRunner {
	r.rebuildSystem, r.skillsLoaded = rebuild, count
	return r
}

// ReloadContext refreshes the loop's base system prompt after /reload: the
// caller passes the skills and diagnostics it just discovered, and the rebuilder
// (the CLI's loggedSkillsInstructions) produces the new system prompt. The new
// base takes effect on the next run — Start rebuilds Loop.System from baseSystem
// every turn — and nothing about the in-flight conversation is touched. A runner
// without a rebuilder is a no-op (the TUI lists still refresh).
func (r *LoopRunner) ReloadContext(loaded []skills.Skill, diags []skills.Diagnostic) {
	if r == nil || r.loop == nil || r.rebuildSystem == nil {
		return
	}
	r.baseSystem = r.rebuildSystem(loaded, diags)
	if r.skillsLoaded != nil {
		r.loop.SkillsLoaded = r.skillsLoaded(loaded)
	}
}

// RequestCompact arms a Pi-style compaction (agent.Loop.ManualCompact) for the
// next prompt assembly — the /compact command. It only sets the latch; the
// compaction itself runs on the next turn's Assemble, so this is cheap and can
// be called between turns. A run that is not in progress has nothing to compact
// until the next task, which is why the command tells the user so.
func (r *LoopRunner) RequestCompact() {
	if r == nil || r.loop == nil {
		return
	}
	r.loop.ManualCompact = true
}

// WithStatusWriter attaches an optional completion hook used by the CLI to write
// the same structured JSON summary as headless runs after visible TUI runs.
func (r *LoopRunner) WithStatusWriter(fn func(RuntimeConfig, *agent.Report, time.Duration) error) *LoopRunner {
	r.statusWriter = fn
	return r
}

// WithRunHooks attaches optional lifecycle hooks around visible task runs. The
// before hook may return a system-prompt section for this run; the after hook is
// called once the loop has completed. Hook failures are handled by the caller so
// the TUI package stays unaware of specific integrations such as MCP memory.
func (r *LoopRunner) WithRunHooks(before func(context.Context, string, RuntimeConfig) string, after func(context.Context, string, RuntimeConfig, *agent.Report, time.Duration)) *LoopRunner {
	r.beforeRun, r.afterRun = before, after
	return r
}

// setSend connects the program's message sink (called by Run).
func (r *LoopRunner) setSend(send func(tea.Msg)) { r.send = send }

// ContextGauge exposes the last assembled prompt's occupancy to the TUI for the
// /context command. ok is false until a prompt has been assembled (Usable and Used
// both zero), so /context can say "no run yet" rather than print zeros as data.
func (r *LoopRunner) ContextGauge() (agent.ContextGauge, bool) {
	if r == nil || r.loop == nil {
		return agent.ContextGauge{}, false
	}
	g := r.loop.ContextGauge()
	return g, g.Usable > 0 && g.Used > 0
}

// MeasureResumed assembles the prompt a resumed session WOULD send on its next turn
// — the seeded SessionHistory plus a placeholder task — and returns its occupancy.
// It exists because ContextGauge is only populated once a run has assembled a prompt,
// so on a freshly resumed session /context reported "no prompt assembled yet" even
// though the prior conversation was carried and would be re-sent. That is the exact
// gap this closes: the gauge must reflect the context that resume actually loaded,
// not just the context a run has already paid for.
//
// It reuses the loop's own buildPrompt via BuildPromptForMeasurement, so it is the
// same assembly path a real turn takes — no second copy of the arithmetic. No model
// call, no tool call, no write. ok is false when there is no history to measure (a
// fresh session), so /context still says "submit a task first" rather than printing
// a turn-one figure as if it were carried context.
func (r *LoopRunner) MeasureResumed(ctx context.Context) (agent.ContextGauge, bool) {
	if r == nil || r.loop == nil {
		return agent.ContextGauge{}, false
	}
	// The carried conversation lives on the RUNNER (r.session, seeded from the saved
	// session by WithSession), not on the loop: Start only copies it into
	// loop.SessionHistory when a run begins. So on a freshly resumed session — before
	// any task this launch — loop.SessionHistory is still empty and measuring it
	// reported "no prompt assembled yet" even though the history was loaded. Seed the
	// loop from the runner's carry first, so the measurement sees what resume loaded.
	// An EMPTY carry means a fresh session (or /new): the loop's history is cleared
	// too, so a stale SessionHistory from the previous conversation is never measured.
	r.loop.SessionHistory = r.session
	if len(r.loop.SessionHistory) == 0 {
		// A session saved by an older kloo (or one whose runs produced no recap)
		// carries a human-facing Transcript but no model-facing Messages. The
		// conversation IS loaded — the TUI replays it — so measure it from the
		// transcript rather than claiming nothing is assembled. Without this the
		// gauge stayed empty on exactly the sessions users resume most.
		if carried := r.transcriptAsHistory(); len(carried) > 0 {
			r.loop.SessionHistory = carried
		}
	}
	if len(r.loop.SessionHistory) == 0 {
		return agent.ContextGauge{}, false
	}
	// A placeholder task stands in for the follow-up the user has not typed yet; the
	// carried history is what dominates the measurement, and the task string is a
	// single short message either way.
	if _, _, err := r.loop.BuildResumedPromptForMeasurement(ctx, "(resumed — next task)"); err != nil {
		return agent.ContextGauge{}, false
	}
	g := r.loop.ContextGauge()
	return g, g.Usable > 0 && g.Used > 0
}

// transcriptAsHistory rebuilds a model-facing history from the session's display
// transcript, for sessions whose Messages carry is empty. It is a measurement-only
// fallback: it never writes back to the session, so a resumed run still persists
// the recap it actually produced. Roles map user→user, assistant→assistant, and a
// tool line→assistant (a one-line action summary is what the model would have seen
// as its own turn), which is the same shape sessionRecap emits.
func (r *LoopRunner) transcriptAsHistory() []llm.Message {
	if r.sess == nil || len(r.sess.Transcript) == 0 {
		return nil
	}
	out := make([]llm.Message, 0, len(r.sess.Transcript))
	for _, it := range r.sess.Transcript {
		text := strings.TrimSpace(it.Text)
		if text == "" {
			continue
		}
		role := llm.RoleAssistant
		if it.Kind == "user" {
			role = llm.RoleUser
		}
		out = append(out, llm.Message{Role: role, Content: text})
	}
	return out
}

// Start runs the loop for task and pumps its signals into the program. In
// approve-each mode an edit is held via a confirmRequestMsg until the user
// answers. It blocks until the run ends, then sends the terminal reportMsg.
func (r *LoopRunner) Start(ctx context.Context, task string, runtime RuntimeConfig, mode Mode, contextFiles []string, images []string) {
	if r.send == nil {
		return
	}
	// Per-run, and cleared even when empty: an attachment from the LAST task must
	// not silently ride along with this one.
	r.loop.TaskImages = images

	// Apply the current runtime config to the loop so THIS run's requests use the
	// selected endpoint/key/model/tool adapter. Switches apply between runs only.
	r.applyRuntime(runtime)

	var runSystemSection string
	if r.beforeRun != nil {
		runSystemSection = r.beforeRun(ctx, task, runtime)
	}
	// Wire /add-pinned files into the loop's per-run context: read each (jailed)
	// and inject a bounded section into the system prompt so the model always
	// sees them. Rebuilt from the base each run so a removed pin does not linger.
	r.loop.System = r.baseSystem + runSystemSection + pinnedSection(r.ws, contextFiles)

	r.loop.OnProgress = func(step, maxSteps, tokens, maxTokens int) {
		r.send(progressMsg{Model: runtime.Model, Step: step, MaxSteps: maxSteps, Tokens: tokens, MaxTokens: maxTokens})
		// Forward the working-memory compaction count over the same plumbing
		// (nil-safe: no message when memory is off, so the indicator stays hidden).
		if r.loop.Memory != nil {
			r.send(memoryMsg{Compactions: r.loop.Memory.Stats().Compactions})
		}
		// Window occupancy from the last assembled prompt. A pure read of what
		// buildPrompt already measured — it assembles nothing and costs the prompt
		// nothing (agent/contextgauge.go).
		if g := r.loop.ContextGauge(); g.Usable > 0 && g.Used > 0 {
			r.send(contextMsg{
				Used: g.Used, Usable: g.Usable,
				// Trigger/Free/FreeToCompaction are copied, not recomputed from Usable: the
				// trigger is the working-set cap applied to a fraction, and a status bar that
				// multiplied the fraction itself would print the pre-v0.25.6 number.
				Trigger: g.Trigger, Free: g.Free, FreeToCompaction: g.FreeToCompaction,
			})
		}
	}
	// Capture a compact, human-readable display log of THIS run for resume: the
	// prompt, the assistant's prose per turn, and a one-line summary per tool call.
	// Separate from r.session (the model-facing recap) — this is what the TUI replays
	// so a resumed session shows the prior conversation instead of a bare banner.
	disp := []session.DisplayItem{{Kind: dispUser, Text: boundText(task)}}
	var prose strings.Builder
	flushProse := func() {
		if t := strings.TrimSpace(stripToolMarkup(prose.String())); t != "" {
			disp = append(disp, session.DisplayItem{Kind: dispAssistant, Text: boundText(t)})
		}
		prose.Reset()
	}

	r.loop.OnDelta = func(content string) {
		prose.WriteString(content)
		r.send(streamDeltaMsg{Content: content})
	}
	r.loop.OnTool = func(call tools.Call, res tools.Result, err error) {
		flushProse() // the prose streamed before this call belongs to this turn
		disp = append(disp, session.DisplayItem{Kind: dispTool, Text: toolSummary(call, res, err)})
		r.send(streamDoneMsg{}) // finalize any streamed assistant text for this turn
		r.send(toolEvent(call, res, err))
	}
	// A rail that rescued the run, or anything else the run did that the user would
	// otherwise only learn from a counter. Dim line in the transcript + the active-run
	// log, same plumbing as a retry notice.
	r.loop.OnNotice = func(text string) {
		r.send(noticeMsg{text: "• " + text})
	}
	r.loop.OnRetry = func(attempt, max int, err error, wait time.Duration) {
		// A transient model-call failure is being retried — show it as a dim line so a
		// slow/cold endpoint reads as "retrying", not a frozen run. A zero-wait
		// notice is NOT a retry (the loop reports a streamed failure after tokens
		// were emitted so it is visible, then returns); saying "retrying 1/1 in 0s"
		// for a call that will never happen is a lie.
		if wait <= 0 {
			r.send(noticeMsg{text: fmt.Sprintf("✗ model call failed — %s", humanizeError(err))})
			return
		}
		r.send(noticeMsg{text: fmt.Sprintf("⟳ retrying model call %d/%d in %s — %s",
			attempt, max, wait.Round(time.Second), humanizeError(err))})
	}
	// approve-each: hold each edit for a y/n confirm (debug mode); auto/accept-edits apply directly.
	if mode == ModeApproveEach {
		r.loop.OnBeforeEdit = func(call tools.Call) bool {
			return r.confirmGate(ctx, call)
		}
	} else {
		r.loop.OnBeforeEdit = nil
	}

	// Carry context across submissions: seed this run with the session so far, then
	// fold in ONE compact recap of this run for the next one. We deliberately do NOT
	// replay the raw prior transcript (assistant turns + tool observations): a small
	// model parrots a replayed assistant note and re-executes prior tool calls. A
	// single user-role context recap (task + outcome + the reply) gives a follow-up
	// what it needs without derailing the model.
	//
	// A resumed session saved by an older kloo (or one whose runs produced no recap)
	// carries a human-facing Transcript but an empty Messages carry: without this
	// fallback the model started blind even though the conversation was on screen.
	// The transcript is the SAME bounded display log the TUI replays, mapped to
	// user/assistant turns — not the raw tool observations.
	carry := r.session
	if len(carry) == 0 {
		carry = r.transcriptAsHistory()
	}
	r.loop.SessionHistory = carry
	// "continue" / "keep going" used to start a FRESH run whose only knowledge of the
	// last one was the one-line recap ("Outcome: churn after 6 steps") — so the model
	// re-derived the problem, often re-reading the same files, and sometimes redid
	// work that had already landed. A run that was stopped by a rail is exactly the
	// run a user says "continue" to, so that is the case this has to be good at: hand
	// it back what it was doing, step by step, and tell it not to start over.
	loopTask := task
	if isContinuation(task) && r.lastRun != nil {
		loopTask = resumeBrief(task, r.lastRun)
	}
	start := time.Now()
	rep, _ := r.loop.Run(ctx, loopTask)
	elapsed := time.Since(start)
	flushProse() // the final turn's answer (prose with no trailing tool call)
	// Finalize any streamed assistant text for the last turn. OnTool sends
	// streamDoneMsg after a tool call, but a run that ends on a prose answer
	// (chat-gate reply or a plain ReasonAnswered stop, no tool) never did — the
	// assistant item stayed "(streaming…)" and the thinking line stayed frozen
	// after the run had already finished.
	r.send(streamDoneMsg{})
	if rep != nil {
		r.lastRun = &runMemo{task: task, log: disp, rep: rep}
		r.tokensSpent += rep.TokensUsed
		r.hasTokens = true
		r.session = capSession(append(r.session, sessionRecap(task, rep)))
		if r.sess != nil {
			r.sess.Transcript = capDisplay(append(r.sess.Transcript, disp...))
		}
		r.persist(task)
	}
	if r.statusWriter != nil {
		if err := r.statusWriter(runtime, rep, elapsed); err != nil {
			r.send(noticeMsg{text: "status file write failed: " + err.Error()})
		}
	}
	if r.afterRun != nil {
		r.afterRun(ctx, task, runtime, rep, elapsed)
	}
	r.send(reportFor(rep, r.maxTokens))
}

func (r *LoopRunner) applyRuntime(runtime RuntimeConfig) {
	if runtime.Model != "" {
		r.loop.Model = runtime.Model
	}
	r.loop.Endpoint = runtime.Endpoint
	// Record the runtime TRIPLE on the session so a mid-session switch survives
	// --resume. This is the only place that sees a /model or /profile change, and
	// persist() writes whatever is here at the end of the run — so a switch that is
	// not captured here is a switch that is silently lost on resume, which is the
	// bug this fixes. Provider and Endpoint go with Model; see session.Session.
	if r.sess != nil && runtime.Model != "" {
		r.sess.Model = runtime.Model
		r.sess.Provider = runtime.Provider
		r.sess.Endpoint = runtime.Endpoint
	}
	if runtime.ContextTokens > 0 {
		r.loop.ContextTokens = runtime.ContextTokens
	}
	r.loop.Temperature = runtime.Temperature
	r.loop.NoThink = runtime.NoThink
	r.loop.ReasoningEffort = runtime.ReasoningEffort
	if runtime.NewClient != nil {
		r.loop.Client = runtime.NewClient(runtime.Endpoint, runtime.Model, runtime.APIKey)
	}
	if runtime.ToolFormat != "" {
		if adapter, err := tools.SelectAdapter(runtime.ToolFormat, tools.EndpointCaps{SupportsTools: true}); err == nil {
			r.loop.Adapter = adapter
		}
	}
}

// persist writes the updated session to disk (resume across restarts). No-op when
// there is no store (in-memory-only runs). A write error is non-fatal — the run
// already happened and the in-memory carry still works; we don't crash the TUI.
func (r *LoopRunner) persist(task string) {
	if r.store == nil || r.sess == nil {
		return
	}
	r.sess.Messages = r.session
	r.sess.Runs++
	r.sess.Updated = r.now()
	if r.sess.Title == "" {
		r.sess.Title = session.Title(task)
	}
	_ = r.store.Save(r.sess)
}

// maxSessionMessages bounds the carried session so a very long interactive session
// can't grow the in-memory transcript (re-assembled each turn) without limit.
// Working memory already summarises old turns under the window; this just caps the
// raw backlog, dropping the oldest beyond the limit.
const maxSessionMessages = 300

func capSession(s []llm.Message) []llm.Message {
	if len(s) <= maxSessionMessages {
		return s
	}
	return append([]llm.Message{}, s[len(s)-maxSessionMessages:]...)
}

// continuationWords are the ways a user says "pick up where you left off" rather
// than "here is a new task". Matched on the WHOLE message (reduced to letters and
// single spaces, like ackReply) so a real task that merely contains the word —
// "continue the migration in src/db" — is not mistaken for one.
var continuationWords = map[string]bool{
	"continue": true, "continue please": true, "please continue": true,
	"keep going": true, "carry on": true, "go on": true, "proceed": true,
	"resume": true, "continue the task": true, "finish it": true, "go ahead": true,
}

func isContinuation(line string) bool {
	var b strings.Builder
	prevSpace := false
	for _, ch := range strings.ToLower(strings.TrimSpace(line)) {
		switch {
		case ch >= 'a' && ch <= 'z':
			b.WriteRune(ch)
			prevSpace = false
		case ch == ' ' || ch == '\t':
			if !prevSpace && b.Len() > 0 {
				b.WriteRune(' ')
			}
			prevSpace = true
		}
	}
	return continuationWords[strings.TrimSpace(b.String())]
}

// maxResumeActions bounds how much of the previous run's action log is replayed: the
// TAIL, which is where it left off. The whole log of a 40-step run would crowd out
// the task it is supposed to be resuming.
const maxResumeActions = 15

// resumeBrief turns the previous run into the task text for a "continue": the
// original request, the actions it got through, how it ended, and the failing verify
// output if there was one — then an explicit instruction not to start over.
//
// It is a BRIEF, not a transcript replay. Replaying the raw prior assistant turns is
// what makes a small model parrot its own old message and re-issue the tool calls in
// it (the reason SessionHistory carries a recap and not the transcript); a
// third-person account of what happened does not read as something to continue
// saying.
func resumeBrief(ask string, prev *runMemo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s — resume the task below. It was interrupted, not finished, and you must NOT start it over.\n\n", strings.TrimSpace(ask))
	fmt.Fprintf(&b, "The task: %s\n\n", strings.TrimSpace(prev.task))

	actions := make([]string, 0, maxResumeActions)
	for _, d := range prev.log {
		if d.Kind == dispTool {
			actions = append(actions, d.Text)
		}
	}
	if len(actions) > maxResumeActions {
		actions = actions[len(actions)-maxResumeActions:]
	}
	if len(actions) > 0 {
		b.WriteString("What you already did, oldest first (do not repeat these):\n")
		for _, a := range actions {
			fmt.Fprintf(&b, "  - %s\n", a)
		}
		b.WriteString("\n")
	}
	if rep := prev.rep; rep != nil {
		fmt.Fprintf(&b, "How it ended: %s after %d step(s).\n", rep.Reason, rep.Steps)
		if rep.RolledBack {
			b.WriteString("The workspace was rolled back to its pre-run state, so those changes are GONE and must be made again.\n")
		}
		if v := rep.FinalVerify; v.Command != "" {
			fmt.Fprintf(&b, "Last %s: exit %d (passed=%t).\n", v.Command, v.ExitCode, v.Passed)
			if !v.Passed {
				if out := strings.TrimSpace(v.Stdout + "\n" + v.Stderr); out != "" {
					fmt.Fprintf(&b, "Its output:\n%s\n", truncate(out, 1500))
				}
			}
		}
		if ans := lastAssistantContent(rep.Transcript); ans != "" {
			fmt.Fprintf(&b, "The last thing you said: %s\n", oneLine(ans))
		}
	}
	b.WriteString("\nPick up from there: decide the NEXT action and take it this turn.")
	return b.String()
}

// sessionRecap builds the single context message carried to the NEXT submission so
// a follow-up ("what's the issue?", "continue", "why?") has what happened — the
// task, how the run ended (reason, error, failing verify), the files it changed,
// and the answer kloo gave.
//
// It is a USER-role context message, NOT an assistant turn: a small model replays
// an assistant note as its own output (parroting it verbatim). Framing it as
// bracketed background context the user is providing keeps the model responding to
// the current task instead of echoing or continuing the prior run.
//
// "What did you implement?" is the question this exists to answer. A run that ends
// on a rail (unverified, budget) typically produced its real explanation several
// turns before the last one, and its closing line is a one-sentence "done" — so
// the recap carries the last SUBSTANTIVE reply, not just the last line, and the
// paths the run changed (ChangedPaths) even when the model never restated them.
func sessionRecap(task string, rep *agent.Report) llm.Message {
	var b strings.Builder
	b.WriteString("(Background from earlier in this kloo session — context only, not a new request.)\n")
	fmt.Fprintf(&b, "Task: %s\n", oneLine(task))
	fmt.Fprintf(&b, "Outcome: %s after %d step(s).", rep.Reason, rep.Steps)
	if rep.Err != nil {
		fmt.Fprintf(&b, " Error: %s.", rep.Err.Error())
	}
	if rep.FinalVerify.Command != "" {
		fmt.Fprintf(&b, " Verify: %s exit=%d passed=%t.", rep.FinalVerify.Command, rep.FinalVerify.ExitCode, rep.FinalVerify.Passed)
		if !rep.FinalVerify.Passed {
			if out := strings.TrimSpace(rep.FinalVerify.Stdout + "\n" + rep.FinalVerify.Stderr); out != "" {
				fmt.Fprintf(&b, "\nVerify output:\n%s", out)
			}
		}
	}
	if rep.RolledBack {
		b.WriteString(" The workspace was rolled back to the pre-run checkpoint.")
	}
	if len(rep.ChangedPaths) > 0 {
		fmt.Fprintf(&b, "\nFiles changed: %s", strings.Join(rep.ChangedPaths, ", "))
	}
	if ans := recapReply(rep.Transcript); ans != "" {
		fmt.Fprintf(&b, "\nkloo's reply: %s", ans)
	}
	return llm.Message{Role: llm.RoleUser, Content: b.String()}
}

// recapReplyMaxChars bounds the reply text folded into the session recap. It has
// to be large enough to carry the explanation a substantive answer gives ("what
// was wrong", "what changed", the files) rather than the 240-char one-liner that
// used to truncate it away, and small enough that the recap stays one context
// message rather than a second transcript.
const recapReplyMaxChars = 800

// recapSubstantiveMinChars is the length at which an assistant message counts as
// the run's explanation rather than a closing "done" line. Below it the reply is
// kept as the last thing said, but the recap also looks further back for the
// answer the user would ask about.
const recapSubstantiveMinChars = 200

// recapReply picks the text to fold into the recap as "kloo's reply".
//
// It prefers the last SUBSTANTIVE assistant message (a real explanation) over the
// last line of the run, which on a rail-stopped run is usually a short "tests
// pass, done". When the two differ, the last line is kept too (bounded), because
// it is what the user saw last and a follow-up may refer to it.
//
// The result is bounded to recapReplyMaxChars IN TOTAL, suffix included — the
// whole reply is one context line, so the explanation and the closing line share
// the same budget rather than the suffix pushing the recap past it.
func recapReply(msgs []llm.Message) string {
	last, substantive := "", ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != llm.RoleAssistant {
			continue
		}
		c := strings.TrimSpace(msgs[i].Content)
		if c == "" {
			continue
		}
		if last == "" {
			last = c
		}
		if len(c) >= recapSubstantiveMinChars {
			substantive = c
			break
		}
	}
	if substantive == "" {
		return boundReply(last, recapReplyMaxChars)
	}
	out := boundReply(substantive, recapReplyMaxChars)
	if last != substantive {
		const label = " (last thing kloo said: "
		suffix := label + boundReply(last, 120) + ")"
		// Trim the explanation to make room for the suffix so the TOTAL stays
		// bounded: a capped explanation plus a capped suffix is up to 2x the cap.
		out = boundReply(out, recapReplyMaxChars-runeLen(suffix)) + suffix
	}
	return out
}

// boundReply collapses a reply to one line and caps it at max runes (an ellipsis
// marks the cut). max must be >= 1; smaller values are floored so the ellipsis
// itself never makes the result longer than the cap.
func boundReply(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max < 1 {
		max = 1
	}
	if r := []rune(s); len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}

// runeLen is the length of s in runes (the unit boundReply caps in).
func runeLen(s string) int { return len([]rune(s)) }

// lastAssistantContent returns the last assistant message's prose (the reply kloo
// gave), or "" if none — used to fold the answer into the next run's recap.
func lastAssistantContent(msgs []llm.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleAssistant {
			if c := strings.TrimSpace(msgs[i].Content); c != "" {
				return c
			}
		}
	}
	return ""
}

// oneLine collapses whitespace/newlines and bounds length for a compact recap.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 240 {
		s = s[:237] + "…"
	}
	return s
}

// Display-item kinds for the resumable transcript (session.DisplayItem.Kind).
const (
	dispUser      = "user"
	dispAssistant = "assistant"
	dispTool      = "tool"
)

// maxDisplayItems bounds the persisted display log so a long session's JSON stays
// small; the oldest items beyond the cap are dropped (resume shows the recent tail).
const maxDisplayItems = 400

func capDisplay(d []session.DisplayItem) []session.DisplayItem {
	if len(d) <= maxDisplayItems {
		return d
	}
	return append([]session.DisplayItem{}, d[len(d)-maxDisplayItems:]...)
}

// boundText trims and caps a display string so one turn can't bloat the session
// file. Newlines are preserved (readability); only length is bounded.
func boundText(s string) string {
	const max = 2000
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// toolSummary renders one tool call as a compact, readable line for the resume log
// (e.g. "ran: npm run build [exit 0]", "edited home.page.html", "read app.ts").
// It mirrors the live cards but flattens each to a single line.
func toolSummary(call tools.Call, res tools.Result, err error) string {
	switch call.Name {
	case "run_command":
		cmd := oneLine(str(call.Args["command"]))
		switch {
		case err != nil:
			return fmt.Sprintf("ran: %s [error]", cmd)
		default:
			return fmt.Sprintf("ran: %s [exit %d]", cmd, res.ExitCode)
		}
	case "edit_file", "write_file":
		verb := "edited"
		if call.Name == "write_file" {
			verb = "wrote"
		}
		if err != nil {
			return fmt.Sprintf("%s %s [error]", verb, str(call.Args["path"]))
		}
		return fmt.Sprintf("%s %s", verb, str(call.Args["path"]))
	case "read_file":
		return "read " + pathSummary(call, res.Output, "line", "lines")
	case "list_dir":
		return "listed " + pathSummary(call, res.Output, "entry", "entries")
	default:
		if err != nil {
			return call.Name + " [error]"
		}
		return call.Name
	}
}

// confirmGate sends a confirm request for an approve-each edit and waits for the
// user's y/n decision — OR the run's context being cancelled, whichever comes
// first. Selecting on ctx.Done() means an interrupt (Esc/Ctrl-C) unblocks a held
// edit (returning rejected) so the loop goroutine never deadlocks.
func (r *LoopRunner) confirmGate(ctx context.Context, call tools.Call) bool {
	decision := make(chan bool, 1)
	path := str(call.Args["path"])
	r.send(confirmRequestMsg{
		Path:    path,
		Edits:   parseDiffEdits(path, str(call.Args["diff"])),
		Respond: func(ok bool) { decision <- ok },
	})
	select {
	case d := <-decision:
		return d
	case <-ctx.Done():
		return false
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// pinnedSection reads each /add-pinned file through the workspace jail and
// renders a bounded "Pinned context files" block for the system prompt. Empty
// when no files are pinned; an unreadable file is noted, not fatal.
func pinnedSection(ws tools.Workspace, files []string) string {
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nPinned context files (the user added these with /add — keep them in mind):\n")
	for _, f := range files {
		content, err := tools.ReadFile(ws, f)
		if err != nil {
			fmt.Fprintf(&b, "--- %s (unreadable: %v) ---\n", f, err)
			continue
		}
		fmt.Fprintf(&b, "--- %s ---\n%s\n", f, truncate(content, maxPinnedFileChars))
	}
	return b.String()
}

// toolEvent translates a dispatched loop tool call into a card message. For
// edit_file the raw `diff` arg (a fenced SEARCH/REPLACE block) is PARSED into
// proper search/replace pairs so the card renders SEARCH as `-` and REPLACE as
// `+` (not the raw fence/markers).
func toolEvent(call tools.Call, res tools.Result, err error) toolEventMsg {
	ev := toolEventFor(call, res)
	// Carry the failure reason onto the card. Dropping it is what made a refused
	// write_file render as a bare chip with no path and no reason — the model is
	// told why, and the human watching was not.
	if err != nil {
		ev.Err = humanizeError(err)
	}
	return ev
}

func toolEventFor(call tools.Call, res tools.Result) toolEventMsg {
	switch call.Name {
	case "edit_file":
		path := str(call.Args["path"])
		return toolEventMsg{Name: "edit_file", Path: path, Edits: parseDiffEdits(path, str(call.Args["diff"]))}
	case "run_command":
		return toolEventMsg{Name: "run_command", Command: str(call.Args["command"]), ExitCode: res.ExitCode, Stderr: res.Stderr}
	case "read_file":
		// Read-only browsing is noise if it dumps the whole file: show the path and a
		// dim line count, not the contents.
		return toolEventMsg{Name: "read_file", Summary: pathSummary(call, res.Output, "line", "lines")}
	case "list_dir":
		return toolEventMsg{Name: "list_dir", Summary: pathSummary(call, res.Output, "entry", "entries")}
	case "read_dir":
		// Bulk folder read: show "<path> · N files" (N parsed from the result head
		// "read N file(s) …"), not the whole concatenated dump.
		n := "?"
		if f := strings.Fields(res.Output); len(f) >= 2 && f[0] == "read" {
			n = f[1]
		}
		p := str(call.Args["path"])
		return toolEventMsg{Name: "read_dir", Path: p, Summary: p + "  · " + n + " files"}
	case "search":
		// "<query> · N matches" (N from the result head "found N match(es) …").
		n := "0"
		if f := strings.Fields(res.Output); len(f) >= 2 && f[0] == "found" {
			n = f[1]
		}
		return toolEventMsg{Name: "search", Summary: str(call.Args["query"]) + "  · " + n + " matches"}
	default:
		return toolEventMsg{Name: call.Name, Summary: res.Output}
	}
}

// pathSummary renders the compact one-line summary for a read-only tool: its path
// argument (root "." shown as ".") plus a dim count of the result size — so the
// transcript reads "read_file src/app.ts · 48 lines" instead of dumping the file.
func pathSummary(call tools.Call, output, unit, units string) string {
	path := str(call.Args["path"])
	if path == "" {
		path = "."
	}
	n := 0
	for _, line := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	if n == 0 {
		return path
	}
	if n == 1 {
		return fmt.Sprintf("%s  · 1 %s", path, unit)
	}
	return fmt.Sprintf("%s  · %d %s", path, n, units)
}

// parseDiffEdits parses an edit_file `diff` arg (a bare fenced SEARCH/REPLACE
// block — no filename line) into editPairs using the Phase-01 engine. The path
// is prefixed as the engine's filename line (as the edit_file tool itself does),
// covering multi-block and empty-SEARCH (new-file) cases. A malformed/unparsable
// diff degrades to showing the raw text as a single removed block.
//
// Uses ParseFlexible (NOT strict Parse) — the SAME parser the edit_file tool uses
// to APPLY the edit. Small models often emit BARE (unfenced) SEARCH/REPLACE blocks;
// strict Parse rejected those, so the card fell back to dumping the whole raw block
// (markers and all) as red `-` lines while the edit still applied. Matching the
// apply parser keeps the card's diff in sync with what actually lands.
func parseDiffEdits(path, diff string) []editPair {
	blocks, err := edit.ParseFlexible(path + "\n" + diff)
	if err != nil || len(blocks) == 0 {
		return []editPair{{search: diff}}
	}
	out := make([]editPair, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, editPair{search: b.Search, replace: b.Replace})
	}
	return out
}

// humanizeError turns a raw run error into a short, natural-language reason with
// an actionable hint, so the stop-report reads like a sentence instead of a Go
// error dump. The common local-endpoint failures get a tailored message; anything
// unrecognized falls back to the raw error (still better than a bare "ERROR").
func humanizeError(err error) string {
	if err == nil {
		return ""
	}
	raw := err.Error()
	low := strings.ToLower(raw)
	switch {
	case strings.Contains(low, "connection refused"):
		return "Couldn't reach the model endpoint — is the server running at your --endpoint? (connection refused)"
	case strings.Contains(low, "no such host"), strings.Contains(low, "no route to host"):
		return "Couldn't reach the model endpoint — check the --endpoint address. (host unreachable)"
	case strings.Contains(low, "no router for requested model"),
		strings.Contains(low, "unknown model"), strings.Contains(low, "model not found"):
		return "The endpoint doesn't serve that model — set --model (or /model) to a name it has. Multi-model servers like llama-swap/Ollama route by name."
	case strings.Contains(low, "context deadline exceeded"),
		strings.Contains(low, "timeout"), strings.Contains(low, "timed out"):
		return "The model endpoint timed out — it may be loading or overloaded. Retry, or give it more time."
	case strings.Contains(low, "peg-native"),
		strings.Contains(low, "does not match the expected"):
		return "The model's reply wasn't a tool call kloo could parse — it may not support tool-calling. Serve it with --jinja, or try a more capable model."
	case strings.Contains(low, "missing required scope"),
		strings.Contains(low, "unauthorized"), strings.Contains(low, "forbidden"),
		strings.Contains(low, "401"), strings.Contains(low, "invalid api key"):
		return "Authentication failed — check your API key (KLOO_API_KEY, falls back to OPENAI_API_KEY)."
	case strings.Contains(low, "rate limit"), strings.Contains(low, "429"):
		return "The endpoint rate-limited the request — wait a moment and retry, or check your plan's limits."
	case strings.Contains(low, "below the irreducible prompt floor"),
		strings.Contains(low, "window too small"):
		return "The context window is too small for the task + system prompt — raise maxContextTokens."
	// A PARSE failure and a prose reply are different problems with different fixes,
	// and one message covering both sent the operator looking at the wrong one: this
	// fires when the model DID try to call a tool and kloo could not read the syntax.
	case strings.Contains(low, "tool call format unreadable"), strings.Contains(low, "no usable tool call"):
		return "The model kept writing tool calls in a format kloo can't parse, through every corrective re-prompt. It's the syntax, not the task — serve the model with --jinja (native tool-calling), or switch models. The run's work was kept."
	case strings.Contains(low, "no tool call"), strings.Contains(low, "without a tool call"):
		return "The model answered in prose instead of calling a tool. kloo runs actions, not chat — give it a concrete task."
	default:
		return raw
	}
}

// reportFor translates a Phase-04 Report into the terminal reportMsg.
func reportFor(rep *agent.Report, maxTokens int) reportMsg {
	if rep == nil {
		return reportMsg{Reason: "error", Detail: "no report"}
	}
	msg := reportMsg{
		Reason:          string(rep.Reason),
		Steps:           rep.Steps,
		Tokens:          rep.TokensUsed,
		MaxTokens:       maxTokens,
		Elapsed:         rep.Elapsed.Round(1e9).String(),
		VerifyCmd:       rep.FinalVerify.Command,
		VerifyExit:      rep.FinalVerify.ExitCode,
		RolledBack:      rep.RolledBack,
		Summary:         rep.Summary,
		SummarySalvaged: rep.SummarySalvaged,
		Rails:           railSummary(rep.RailFires),
	}
	switch {
	case rep.Err != nil:
		// Surface the failure as a short, natural-language reason with a hint
		// instead of a bare "ERROR" or a raw Go error dump.
		msg.Detail = humanizeError(rep.Err)
	case rep.Budget != nil:
		msg.Detail = string(rep.Budget.Kind) + " (" + rep.Budget.Observed + "/" + rep.Budget.Limit + ")"
	case rep.Churn != nil:
		msg.Detail = string(rep.Churn.Kind)
		if art := strings.TrimSpace(rep.Churn.Artifact); art != "" {
			if i := strings.IndexByte(art, '\n'); i >= 0 {
				art = art[:i]
			}
			msg.Detail += " (" + art + ")"
		}
	}
	return msg
}

// railSummary renders a Report's rail tally as "name×n, name×n" in a stable
// order, or "" when nothing fired.
func railSummary(fires map[string]int) string {
	if len(fires) == 0 {
		return ""
	}
	names := make([]string, 0, len(fires))
	for k := range fires {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		parts = append(parts, fmt.Sprintf("%s\u00d7%d", k, fires[k]))
	}
	return strings.Join(parts, ", ")
}
