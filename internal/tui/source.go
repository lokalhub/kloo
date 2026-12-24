package tui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/session"
)

// SessionInfo is the snapshot /session prints: what the current session is
// (id, name, model, title) and how much has happened in it (runs, messages,
// transcript blocks, tokens spent this launch). Read-only, filled by the runner.
type SessionInfo struct {
	ID         string
	Name       string
	Label      string
	Title      string
	Model      string
	Provider   string
	Runs       int
	Messages   int  // model-facing carried messages (one recap per run)
	Transcript int  // human-facing display blocks (user/assistant/tool)
	TokensUsed int  // cumulative tokens spent for this session this launch (0 before any run)
	HasTokens  bool // true once a run report was folded in (a measured 0 is not "not measured")
	ParentID   string
	Created    string
	Updated    string
}

// TaskSource is the seam that feeds submitted task strings into the program as
// submitTaskMsg values. The interactive keyboard path is the ONE v1
// implementation; this abstraction exists so a future stdin/J1-provider source
// can be added by writing a new TaskSource — WITHOUT changing the model,
// Update, or View (design doc §5/§7; recorded in decisions.md).
//
// A future StdinTaskSource would implement Attach() to read tasks from stdin
// (one task per run) and emit submitTaskMsg per task; the eventual J1
// integration would, on a run's Report, emit a reportAgentResult to its sink.
// NEITHER the stdin reader NOR the reportAgentResult emission is wired in v1 —
// the seam is shape-only.
type TaskSource interface {
	// Attach returns a tea.Cmd that begins feeding tasks from this source, or nil
	// for the keyboard source (driven by the model's key handler).
	Attach() tea.Cmd
	// Name identifies the source (for status/diagnostics).
	Name() string
}

// keyboardSource is the v1 TaskSource: the textinput Enter handler emits the
// submitTaskMsg, so this source needs no background command.
type keyboardSource struct{}

func (keyboardSource) Attach() tea.Cmd { return nil }
func (keyboardSource) Name() string    { return "keyboard" }

// submitTaskMsg routes a non-slash task line through the submission path — the
// single channel every TaskSource (keyboard today, stdin tomorrow) feeds.
type submitTaskMsg struct{ task string }

// Runner launches the autonomous loop for a submitted task. The TUI is decoupled
// from internal/agent behind this interface: the runner translates the loop's
// streaming/tool/progress/report signals into the program's tea.Msg types
// (streamDeltaMsg, toolEventMsg, progressMsg, reportMsg, confirmRequestMsg) and
// sends them via the program. nil in unit tests that don't drive a real run.
type Runner interface {
	// Start runs task to completion under ctx using runtime, pumping messages into
	// the program; it returns when the run ends (it sends a terminal reportMsg).
	// runtime is the current model/client config (switchable via /model) applied
	// to this run so /model takes effect on the next task.
	// images are attachments for the task message, as data URLs; they travel
	// separately from task because they are sent as vision content parts, not text.
	Start(ctx context.Context, task string, runtime RuntimeConfig, mode Mode, contextFiles []string, images []string)

	// ContextGauge returns the window-occupancy measurement from the last assembled
	// prompt (agent.ContextGauge), for the /context command. It is a pure read of
	// what buildPrompt already measured — it assembles nothing and costs the prompt
	// nothing. ok is false when no prompt has been assembled yet (before the first
	// run), so /context can say so instead of printing zeros as if they were data.
	ContextGauge() (g agent.ContextGauge, ok bool)

	// MeasureResumed assembles the prompt a RESUMED session would send on its next
	// turn (carried SessionHistory + a placeholder task) and returns its occupancy.
	// It exists because ContextGauge is only populated after a run has assembled a
	// prompt, so on a freshly resumed session /context would otherwise report
	// "nothing assembled" even though the prior conversation is loaded and would be
	// re-sent. ok is false when there is no carried history (a fresh session), so
	// /context still says "submit a task first" rather than printing a turn-one
	// figure as if it were carried context. Assembles nothing on the wire and costs
	// the prompt nothing — no model call, no tool call, no write.
	MeasureResumed(ctx context.Context) (g agent.ContextGauge, ok bool)

	// RenameSession gives the current session a user-facing name and returns the
	// label now in effect (the name when set, else the id). It is the /rename
	// command: the name persists so --resume <name> finds the session after a
	// restart. On error the old name is still in effect — a bad name never costs
	// the conversation. A runner with no session returns an error.
	RenameSession(newName string) (string, error)

	// SessionID returns the id of the session this runner is attached to ("" when
	// there is none), so /rename can report the current name.
	SessionID() string

	// SessionLabel returns the label shown in the header and /rename output: the
	// user's /rename name when set, else the session id ("" with no session). It
	// is read LIVE from the runner so a rename made directly on the runner (or a
	// resumed session's saved name) is reflected without the TUI caching it.
	SessionLabel() string

	// ExportSession writes the current session to path (empty ⇒ the default
	// {workspace}/.kloo/exports/<label>.<ext>) in format (jsonl or html) and
	// returns the absolute path written. It is the /export command: the export is
	// the same session file the next launch resumes, rendered for sharing.
	ExportSession(path string, format session.ExportFormat) (string, error)

	// CloneSession duplicates the current session into a new independent
	// session (new id, parent recorded, full transcript) and makes it the
	// current one; returns the new session's label. /clone.
	CloneSession() (string, error)

	// ForkSession branches the current session at a user message (the
	// transcript index of a session.ForkPoint): the new session keeps the
	// transcript through that message and drops the rest, records the parent
	// and branch point, and becomes the current session. /fork.
	ForkSession(at int) (string, error)

	// ForkPoints lists the current session's user messages as branch points for
	// /fork. Empty when there is no session or no user turn yet.
	ForkPoints() []session.ForkPoint

	// SessionTranscript returns the current session's display transcript (the
	// conversation as it will be saved), for /clone and /fork to re-render the
	// TUI after switching to a new branch. A runner with no session returns nil.
	SessionTranscript() []session.DisplayItem

	// NewSession starts a FRESH session in the same workspace — new id, empty
	// transcript, empty model-facing carry — and makes it the current one, so
	// the next task is the first turn of a new conversation without restarting
	// kloo. It is the /new command: the in-session counterpart of `kloo --new`.
	// The session left behind is left untouched on disk. Returns the new
	// session's label.
	NewSession() (string, error)

	// SessionInfo returns a read-only snapshot of the current session's
	// metadata and statistics for /session: id, name, model, run count, message
	// and transcript counts, and the token spend measured so far. It is a pure
	// read (no I/O, no mutation); ok is false when no session is attached.
	SessionInfo() (info SessionInfo, ok bool)

	// Tree returns the saved session lineage for /tree: the tree rooted at the
	// family's common ancestor across all saved sessions, and the path from
	// that root down to the current session (marked wherever it sits in the
	// family). nil when no store or no saved sessions exist.
	Tree() (root *session.TreeNode, path []*session.TreeNode)

	// SwitchSession loads the saved session named by nameOrID (id or /rename
	// name) and makes it the current one — the /tree navigation step. Returns
	// the label now in effect. An unknown session is an error and leaves the
	// current session in place.
	SwitchSession(nameOrID string) (string, error)
}
