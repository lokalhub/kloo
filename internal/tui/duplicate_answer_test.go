package tui

import (
	"strings"
	"testing"
)

// TestReportDoesNotRepeatStreamedAnswer is the ISSUE-026 TUI regression: the
// answer is streamed into the transcript as an assistant item, then the run's
// report arrives with the same text as its Summary (a salvage of that prose, or
// a closing answer restating it). Rendering the Summary again would show the
// answer twice — once streamed, once under the report. The report must keep its
// note/footer but drop the duplicate summary text.
func TestReportDoesNotRepeatStreamedAnswer(t *testing.T) {
	const answer = "Here is what I found: the repo has 3 packages and the build passes."
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000}), tw, th)
	m = apply(m, streamDeltaMsg{Content: answer}, streamDoneMsg{Content: answer})
	m = apply(m, reportMsg{Reason: "budget-exceeded", Steps: 4, Tokens: 900, MaxTokens: 8000, Elapsed: "12s", Summary: answer})

	// Exactly one rendered copy of the answer in the whole view.
	if got := strings.Count(m.View(), "Here is what I found: the repo has 3 packages"); got != 1 {
		t.Fatalf("answer rendered %d times, want 1:\n%s", got, m.View())
	}
	// The report itself is still there (its stop note, not swallowed with the summary).
	if !strings.Contains(m.View(), "kloo stopped itself before finishing this task") {
		t.Errorf("report stop note missing after dedupe:\n%s", m.View())
	}
}

// TestReportKeepsSummaryWhenNotStreamed: a report summary that was NOT already
// streamed (e.g. a finish-tool summary on a run whose last item is a tool card)
// must still render — the dedupe only suppresses an exact duplicate.
func TestReportKeepsSummaryWhenNotStreamed(t *testing.T) {
	const answer = "Your workspace is a multi-project tree with seven top-level areas."
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000}), tw, th)
	m = apply(m, reportMsg{Reason: "unverified", Steps: 8, Elapsed: "3m39s", Summary: answer})

	if got := strings.Count(m.View(), "Your workspace is a multi-project tree"); got != 1 {
		t.Fatalf("summary rendered %d times, want 1:\n%s", got, m.View())
	}
}

// TestReportKeepsSummaryWhenDifferent: a summary that differs from the streamed
// prose is new information and must still render.
func TestReportKeepsSummaryWhenDifferent(t *testing.T) {
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000}), tw, th)
	m = apply(m, streamDeltaMsg{Content: "let me look at the files"}, streamDoneMsg{})
	m = apply(m, reportMsg{Reason: "unverified", Steps: 2, Elapsed: "4s", Summary: "The build is green and the config is valid."})

	view := m.View()
	if !strings.Contains(view, "The build is green and the config is valid.") {
		t.Fatalf("distinct summary was dropped:\n%s", view)
	}
	if !strings.Contains(view, "let me look at the files") {
		t.Fatalf("streamed prose missing:\n%s", view)
	}
}
