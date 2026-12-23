package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/exp/teatest"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/session"
)

// noopRunner is a Runner whose Start does nothing, so submitTask marks the model
// running (for a static active-run frame) without launching a real loop goroutine.
type noopRunner struct{}

func (noopRunner) Start(context.Context, string, RuntimeConfig, Mode, []string, []string) {}

func (noopRunner) ContextGauge() (agent.ContextGauge, bool) { return agent.ContextGauge{}, false }

func (noopRunner) MeasureResumed(context.Context) (agent.ContextGauge, bool) {
	return agent.ContextGauge{}, false
}

func (noopRunner) RenameSession(string) (string, error) { return "", nil }

func (noopRunner) SessionID() string { return "" }

func (noopRunner) SessionLabel() string { return "" }

func (noopRunner) ExportSession(string, session.ExportFormat) (string, error) {
	return "", nil
}

func (noopRunner) CloneSession() (string, error) { return "", nil }

func (noopRunner) ForkSession(int) (string, error) { return "", nil }

func (noopRunner) ForkPoints() []session.ForkPoint { return nil }

func (noopRunner) SessionTranscript() []session.DisplayItem { return nil }

func (noopRunner) NewSession() (string, error) { return "", nil }

func (noopRunner) SessionInfo() (SessionInfo, bool) { return SessionInfo{}, false }

func (noopRunner) Tree() (*session.TreeNode, []*session.TreeNode) { return nil, nil }

func (noopRunner) SwitchSession(string) (string, error) { return "", nil }

// activeModel builds a sized, RUNNING model with a task, a pinned summary, and a
// few activity entries — the C8 active-run state used by the frame goldens.
func activeModel(t *testing.T, w, h int) Model {
	t.Helper()
	m := sized(New(Config{Model: "test-model", Effort: "medium", MaxSteps: 500, MaxTokens: 200000, Runner: noopRunner{}}), w, h)
	m = apply(m,
		submitTaskMsg{task: "add per-file scope enforcement without weakening the workspace jail"},
		progressMsg{Model: "test-model", Step: 7, MaxSteps: 500, Tokens: 14400, MaxTokens: 200000},
		toolEventMsg{Name: "read_file", Summary: "internal/tools/workspace.go  · 118 lines"},
		streamDeltaMsg{Content: "Scope checks are wired before writes; fixing read-only precedence test."},
		streamDoneMsg{},
		toolEventMsg{Name: "edit_file", Path: "internal/tools/scope.go", Search: "old", Replace: "new"},
		toolEventMsg{Name: "run_command", Command: "go test ./internal/tools", ExitCode: 1, Stderr: "FAIL"},
	)
	// Pin the (otherwise random) thinking verb and a fixed elapsed so the frame
	// golden is deterministic (mirrors reframe_test / thinking-line.golden).
	m.verb = "Cooking"
	m.runStart = time.Now().Add(-12 * time.Second)
	return m
}

// TestActiveRunFrameStandard renders the active-run layout at the standard test size
// and checks the pinned summary and activity log appear with the input+hint still
// present (no overlap). It also pins the ABSENCE of the old "Task: <request>"
// header: it duplicated the transcript's own "you: <request>" line one row below
// it, and cost a transcript row on every running frame to do so.
func TestActiveRunFrameStandard(t *testing.T) {
	m := activeModel(t, tw, th)
	v := m.View()
	requireGolden(t, "active-run.golden", v)
	for _, want := range []string{
		"Latest: add per-file scope enforcement", // pinned anchor: the user's latest request
		"✎ internal/tools/scope.go",              // edit card (the one display of the edit)
		"⌘ run_command",                          // run card (the one display of the command)
		"> type a task",                          // input still present
		"Esc/Ctrl-C interrupt",                   // hint still present
	} {
		if !contains(v, want) {
			t.Errorf("active frame missing %q:\n%s", want, v)
		}
	}
	// Tool usage is shown ONCE (the transcript card). The compact activity log
	// must not repeat it as "✓ edited …" / "✗ ran …" above the spinner.
	for _, dup := range []string{"✓ edited internal/tools/scope.go", "✗ ran go test ./internal/tools"} {
		if contains(v, dup) {
			t.Errorf("active frame duplicates tool usage %q (already shown as a transcript card):\n%s", dup, v)
		}
	}
	if contains(v, "Task: ") {
		t.Errorf("active frame re-introduced the Task header (it duplicates the transcript):\n%s", v)
	}
}

// TestActiveRunFrameSmall: at 80x24 the header, task, summary, activity, input, and
// hint all fit with no overlap (the acceptance's small-terminal case).
func TestActiveRunFrameSmall(t *testing.T) {
	m := activeModel(t, 80, 24)
	v := m.View()
	requireGolden(t, "active-run-small.golden", v)
	// Height must not exceed the terminal: the composed view fits in 24 rows.
	if lines := strings.Count(v, "\n") + 1; lines > 24 {
		t.Fatalf("active frame at 80x24 is %d lines (must be ≤ 24):\n%s", lines, v)
	}
	for _, want := range []string{"Latest: add per-file scope enforcement", "> type a task", "Esc/Ctrl-C interrupt"} {
		if !contains(v, want) {
			t.Errorf("small active frame missing %q:\n%s", want, v)
		}
	}
}

// TestActiveRunFrameWide: a wide terminal uses the available width and keeps the
// transcript scrollable (viewport present).
func TestActiveRunFrameWide(t *testing.T) {
	m := activeModel(t, 120, 36)
	v := m.View()
	requireGolden(t, "active-run-wide.golden", v)
	if contains(v, "Task: ") {
		t.Errorf("wide frame should not restate the task — it is in the transcript:\n%s", v)
	}
}

// TestActiveRunNoColor: with the ascii profile (kloo's NO_COLOR/non-TTY degrade),
// the active frame carries no ANSI escape sequences and stays legible.
func TestActiveRunNoColor(t *testing.T) {
	m := activeModel(t, tw, th)
	v := m.View()
	if strings.Contains(v, "\x1b[") {
		t.Fatalf("active frame must carry no ANSI escapes under NO_COLOR/ascii:\n%q", v)
	}
	for _, want := range []string{"Latest: add per-file scope enforcement", "✎ internal/tools/scope.go", "⌘ run_command"} {
		if !contains(v, want) {
			t.Errorf("no-color active frame missing %q:\n%s", want, v)
		}
	}
}

// TestActivityLogShowsRecentEntries: at least the last 3 entries are visible, and the
// log is capped to the visible window (oldest beyond the window drop off the glance).
func TestActivityLogShowsRecentEntries(t *testing.T) {
	m := activeModel(t, tw, 44)
	// The compact log is for transient notices (e.g. model-call retries); tool
	// events are shown once as transcript cards and are NOT folded into the log.
	m = apply(m,
		noticeMsg{text: "a.go · retry 1"},
		noticeMsg{text: "b.go · retry 2"},
		noticeMsg{text: "c.go · retry 3"},
		noticeMsg{text: "d.go · retry 4"},
	)
	rr := m.renderRunningRegions()
	// The newest entries must be present…
	for _, want := range []string{"c.go · retry 3", "d.go · retry 4"} {
		if !contains(rr, want) {
			t.Errorf("activity log should show recent %q:\n%s", want, rr)
		}
	}
	// …and no more than activityLogVisible log lines are shown.
	logLines := 0
	for _, ln := range strings.Split(rr, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "✓") || strings.HasPrefix(strings.TrimSpace(ln), "✗") || strings.HasPrefix(strings.TrimSpace(ln), "→") {
			logLines++
		}
	}
	if logLines > activityLogVisible {
		t.Fatalf("activity log shows %d lines, want ≤ %d:\n%s", logLines, activityLogVisible, rr)
	}
}

// TestRunningRegionsHiddenWhenIdle: idle (not running) renders none of the C8 panels,
// so the idle layout is unchanged.
func TestRunningRegionsHiddenWhenIdle(t *testing.T) {
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000}), tw, th)
	if rr := m.renderRunningRegions(); rr != "" {
		t.Fatalf("idle model must render no running regions, got:\n%s", rr)
	}
}

// TestActiveRunViaProgram drives a scripted run through the real program (teatest):
// progress → edit → run_command → report. While running the task header + activity
// are visible; after the report the run returns to idle.
func TestActiveRunViaProgram(t *testing.T) {
	tm := teatest.NewTestModel(t,
		New(Config{Model: "test-model", Effort: "medium", MaxSteps: 80, MaxTokens: 200000, Runner: noopRunner{}}),
		teatest.WithInitialTermSize(tw, th))

	tm.Send(submitTaskMsg{task: "rename the tabs"})
	for _, msg := range []tea.Msg{
		progressMsg{Model: "test-model", Step: 1, MaxSteps: 80, Tokens: 400, MaxTokens: 200000},
		streamDeltaMsg{Content: "Renaming the tabs now."},
		streamDoneMsg{},
		toolEventMsg{Name: "edit_file", Path: "a.ts", Search: "x", Replace: "y"},
		toolEventMsg{Name: "run_command", Command: "npm test", ExitCode: 0},
	} {
		tm.Send(msg)
	}
	teatest.WaitFor(t, tm.Output(), func(b []byte) bool {
		s := string(b)
		return contains(s, "✎ a.ts")
	}, teatest.WithDuration(3*time.Second))

	// The report ends the run → the pinned regions hide and the outcome lands. A
	// finished run prints no banner any more, so the elapsed footer is the signal.
	tm.Send(reportMsg{Reason: "success", Steps: 2, Tokens: 400, MaxTokens: 200000, Elapsed: "3s", VerifyCmd: "npm test", VerifyExit: 0})
	teatest.WaitFor(t, tm.Output(), func(b []byte) bool {
		return contains(string(b), "3s")
	}, teatest.WithDuration(3*time.Second))

	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
	tm.WaitFinished(t, teatest.WithFinalTimeout(3*time.Second))
}

// TestLatestAnchorIsTheUserRequest: the pinned "Latest:" line anchors on the user's
// latest message for the whole run — assistant prose (thinking / "I'll start by
// reading...") is progress detail, never the anchor.
func TestLatestAnchorIsTheUserRequest(t *testing.T) {
	cases := []struct {
		name    string
		msgs    []tea.Msg
		want    string
		notWant string
	}{
		{
			name: "assistant thinking does not replace the user request",
			msgs: []tea.Msg{
				submitTaskMsg{task: "fix the flaky scope test"},
				streamDeltaMsg{Content: "I'll start by reading the brief and the failing test."},
				streamDoneMsg{},
			},
			want:    "Latest: fix the flaky scope test",
			notWant: "I'll start by reading",
		},
		{
			name: "assistant prose after a tool call does not replace the anchor",
			msgs: []tea.Msg{
				submitTaskMsg{task: "fix the flaky scope test"},
				streamDeltaMsg{Content: "Reading the file first."},
				streamDoneMsg{},
				toolEventMsg{Name: "read_file", Summary: "internal/tools/scope.go"},
				streamDeltaMsg{Content: "Now editing it."},
				streamDoneMsg{},
			},
			want:    "Latest: fix the flaky scope test",
			notWant: "Now editing it",
		},
		{
			name: "the anchor is condensed to one line",
			msgs: []tea.Msg{
				submitTaskMsg{task: "first line\nsecond line\tthird"},
			},
			want: "Latest: first line second line third",
		},
		{
			name: "a run with no request shows no anchor (no assistant fallback)",
			msgs: []tea.Msg{
				streamDeltaMsg{Content: "thinking out loud"},
				streamDoneMsg{},
			},
			notWant: "Latest:",
		},
		{
			name: "a new run re-anchors on its own request",
			msgs: []tea.Msg{
				submitTaskMsg{task: "first request"},
				reportMsg{Reason: "success", Steps: 1, Tokens: 100, MaxTokens: 8000},
				submitTaskMsg{task: "second request"},
			},
			want:    "Latest: second request",
			notWant: "first request",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := sized(New(Config{Model: "test-model", Effort: "medium", MaxSteps: 500, MaxTokens: 200000, Runner: noopRunner{}}), tw, 44)
			m = apply(m, tc.msgs...)
			rr := m.renderRunningRegions()
			if tc.want != "" && !contains(rr, tc.want) {
				t.Errorf("running regions missing anchor %q:\n%s", tc.want, rr)
			}
			if tc.notWant != "" && contains(rr, tc.notWant) {
				t.Errorf("running regions must not contain %q:\n%s", tc.notWant, rr)
			}
			if tc.want == "" && contains(rr, "Latest:") {
				t.Errorf("running regions should have no anchor:\n%s", rr)
			}
		})
	}
}

// TestLatestAnchorIsNotTheThinkingLine: the agent's last thinking/prose stays
// visible as progress detail on the THINKING LINE itself (not the transcript, not
// the "Latest:" anchor). The thinking line must carry the prose — checking the
// whole View would pass on the transcript copy alone.
func TestLatestAnchorIsNotTheThinkingLine(t *testing.T) {
	m := sized(New(Config{Model: "test-model", Effort: "medium", MaxSteps: 500, MaxTokens: 200000, Runner: noopRunner{}}), tw, 44)
	m = apply(m,
		submitTaskMsg{task: "add a --dry-run flag"},
		progressMsg{Model: "test-model", Step: 1, MaxSteps: 500, Tokens: 1200, MaxTokens: 200000},
		streamDeltaMsg{Content: "I'll start by reading the CLI entrypoint."},
		streamDoneMsg{},
	)
	m.verb = "Cooking"
	m.runStart = time.Now().Add(-12 * time.Second)

	// The anchor is the user's request.
	if got := m.latestAnchor(); got != "add a --dry-run flag" {
		t.Errorf("anchor = %q, want the user's request", got)
	}
	rr := m.renderRunningRegions()
	if !contains(rr, "Latest: add a --dry-run flag") {
		t.Errorf("running regions missing user anchor:\n%s", rr)
	}
	if contains(rr, "I'll start by reading") {
		t.Errorf("assistant prose must not be the Latest anchor:\n%s", rr)
	}

	// The prose is on the thinking line (the line renderThinking produces).
	line := m.renderThinking()
	if !contains(line, "I'll start by reading the CLI entrypoint.") {
		t.Errorf("thinking line should carry the agent's latest prose as progress detail: %q", line)
	}
	for _, want := range []string{"12s", "1.2k tok", "esc to interrupt"} {
		if !contains(line, want) {
			t.Errorf("thinking line lost metadata %q when carrying prose: %q", want, line)
		}
	}
	if contains(line, "Latest:") {
		t.Errorf("thinking line must not repeat the Latest anchor: %q", line)
	}
}
