package tui

import (
	"strings"
	"testing"
)

// TestSplashWordmarkKeepsItsSpacing: the splash banner is box-drawing art whose
// alignment depends on the runs of spaces between glyphs. It must render
// verbatim — wrapLines (strings.Fields) collapsed `┬┌─ ┬   ┌─┐ ┌─┐` to
// `┬┌─ ┬ ┌─┐ ┌─┐` and the letters fell apart on screen.
func TestSplashWordmarkKeepsItsSpacing(t *testing.T) {
	utf8 := func(k string) string {
		if k == "LANG" {
			return "en_US.UTF-8"
		}
		return ""
	}
	m := sized(New(Config{Model: "test-model", Getenv: utf8}), tw, th)
	v := m.View()
	for _, want := range []string{
		"┬┌─ ┬   ┌─┐ ┌─┐",
		"├┴┐ │   │ │ │ │",
		"┴ ┴ ┴─┘ └─┘ └─┘",
	} {
		if !contains(v, want) {
			t.Errorf("splash wordmark line %q missing or mangled:\n%s", want, v)
		}
	}
	if contains(v, "┬┌─ ┬ ┌─┐ ┌─┐") {
		t.Errorf("splash wordmark spacing was collapsed:\n%s", v)
	}
}

// TestTableBlockIsColumnAligned: a pipe table renders as an aligned grid — the
// cells of every row are padded to the block's column widths, the separator row
// becomes a ─┼─ rule, and the header is styled. The old per-line renderer joined
// each row's cells with " │ " without padding, so columns never lined up.
func TestTableBlockIsColumnAligned(t *testing.T) {
	in := "Here is the table:\n| Name | Value | Note |\n|---|---|---|\n| alpha | 1 | first |\n| b | 22 | second thing |\nafter"
	got := renderAssistantBody(in, 80)
	lines := strings.Split(got, "\n")
	var rows []string
	for _, l := range lines {
		if strings.Contains(l, "│") {
			rows = append(rows, l)
		}
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 table rows, got %d:\n%s", len(rows), got)
	}
	// Every row's column separators must sit at the SAME visual columns (the
	// last column is not right-padded, so total widths differ — separator
	// positions are what alignment means).
	sepPos := func(r string) []int {
		var pos []int
		col := 0
		for _, ch := range r {
			if ch == '│' {
				pos = append(pos, col)
			}
			col++
		}
		return pos
	}
	want := sepPos(rows[0])
	if len(want) != 2 {
		t.Fatalf("row 0 should have 2 column separators, got %v: %q", want, rows[0])
	}
	for i, r := range rows {
		if pos := sepPos(r); len(pos) != len(want) || (len(pos) == 2 && (pos[0] != want[0] || pos[1] != want[1])) {
			t.Errorf("table row %d separators at %v != row 0 at %v:\n%s", i, pos, want, got)
		}
	}
	if !contains(got, "─┼─") {
		t.Errorf("separator row should render as a ─┼─ rule:\n%s", got)
	}
	if !contains(got, "Here is the table:") || !contains(got, "after") {
		t.Errorf("text around the table should still render:\n%s", got)
	}
}

// TestActiveRunAnchorIsTheUserLineOnce: while a run is active the user's request
// is shown ONCE — as the pinned anchor above the thinking line (▸ <request>, no
// "Latest:" label), not again as a "▸ you: <request>" transcript line. When the
// run ends the transcript shows the user line again.
func TestActiveRunAnchorIsTheUserLineOnce(t *testing.T) {
	m := sized(New(Config{Model: "test-model", Effort: "medium", MaxSteps: 500, MaxTokens: 200000, Runner: noopRunner{}}), tw, 44)
	m = apply(m, submitTaskMsg{task: "check the repo layout"})
	v := m.View()
	if !contains(v, "▸ check the repo layout") {
		t.Errorf("active frame missing the anchored request:\n%s", v)
	}
	if contains(v, "▸ you: check the repo layout") {
		t.Errorf("active frame duplicates the request as a transcript you-line:\n%s", v)
	}
	if contains(v, "Latest:") {
		t.Errorf("active frame should not carry the Latest: label:\n%s", v)
	}
	if n := strings.Count(v, "check the repo layout"); n != 1 {
		t.Errorf("request should appear exactly once while running, got %d:\n%s", n, v)
	}

	// After the run ends, the transcript shows the user line again.
	m = apply(m, reportMsg{Reason: "answered", Steps: 1, Tokens: 100, MaxTokens: 8000})
	v = m.View()
	if !contains(v, "▸ you: check the repo layout") {
		t.Errorf("finished frame should show the transcript you-line again:\n%s", v)
	}
}
