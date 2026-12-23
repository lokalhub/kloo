package tui

import "testing"

// TestAssistantMarkdownStyling (task 04): headers, bold, inline code, and bullets
// render with markers stripped/replaced under the ascii profile.
func TestAssistantMarkdownStyling(t *testing.T) {
	content := "# Plan\nI'll rename the **three** tabs. Run `npm run build`.\n- edit tab1\n* edit tab2"
	v := apply(tall(), streamDeltaMsg{Content: content}, streamDoneMsg{}).View()

	present := []string{"Plan", "three", "npm run build", "• edit tab1", "• edit tab2"}
	for _, s := range present {
		if !contains(v, s) {
			t.Errorf("markdown frame missing %q:\n%s", s, v)
		}
	}
	stripped := []string{"# Plan", "**three**", "`npm run build`", "- edit tab1", "* edit tab2"}
	for _, s := range stripped {
		if contains(v, s) {
			t.Errorf("markdown marker %q should be stripped/replaced:\n%s", s, v)
		}
	}
	requireGolden(t, "assistant-markdown.golden", v)
}

// TestAssistantPlainUnchanged (task 04): prose with no markers passes through the
// styler unchanged.
func TestAssistantPlainUnchanged(t *testing.T) {
	content := "Just plain prose with no markers at all.\nSecond line here."
	v := apply(tall(), streamDeltaMsg{Content: content}, streamDoneMsg{}).View()
	for _, want := range []string{"Just plain prose with no markers at all.", "Second line here."} {
		if !contains(v, want) {
			t.Errorf("plain prose altered, missing %q:\n%s", want, v)
		}
	}
	requireGolden(t, "assistant-plain.golden", v)
}

// TestAssistantPartialMarkerLiteral (task 04): a mid-stream unterminated marker
// degrades to literal text — no panic, no dangling style.
func TestAssistantPartialMarkerLiteral(t *testing.T) {
	// No streamDoneMsg: the item is still streaming with an unclosed **.
	v := apply(tall(), streamDeltaMsg{Content: "rename the **three"}).View()
	if !contains(v, "**three") {
		t.Errorf("unterminated bold should render literally:\n%s", v)
	}
	if !contains(v, "(streaming…)") {
		t.Errorf("partial assistant item should still show the streaming marker:\n%s", v)
	}
}

// TestStylizeMarkdownUnit exercises the styler directly for edge cases.
func TestStylizeMarkdownUnit(t *testing.T) {
	cases := []struct{ in, want string }{
		{"# Header", "Header"},                              // marker stripped (ascii: plain)
		{"## Sub", "Sub"},                                   // ## stripped
		{"- item", "• item"},                                // bullet replaced
		{"* item", "• item"},                                // alt bullet replaced
		{"plain line", "plain line"},                        // unchanged
		{"a **b** c", "a b c"},                              // bold markers stripped
		{"use `x` now", "use x now"},                        // code backticks stripped
		{"open **unterminated", "open **unterminated"},      // literal
		{"#nospace", "#nospace"},                            // not a header (no space)
		{"+ item", "• item"},                                // third bullet marker
		{"1. first", "1. first"},                            // ordered marker kept
		{"2) second", "2) second"},                          // ordered alt marker kept
		{"> quoted", "│ quoted"},                            // blockquote bar
		{"---", "───"},                                      // horizontal rule
		{"a *b* c", "a b c"},                                // italic markers stripped
		{"a *b* and *c*", "a b and c"},                      // two italic spans
		{"see [docs](http://x/y)", "see docs (http://x/y)"}, // link text + target
		{"| a | b |", "a │ b"},                              // table row
		{"|---|---|", "───"},                                // table separator
	}
	for _, tc := range cases {
		if got := stylizeMarkdown(tc.in); got != tc.want {
			t.Errorf("stylizeMarkdown(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestStylizeMarkdownFence: a fenced code block is verbatim — markers inside it
// are NOT styled, and the fence backticks are replaced by the language label.
func TestStylizeMarkdownFence(t *testing.T) {
	in := "Run this:\n```go\nx := **not bold**\n```\ndone"
	got := stylizeMarkdown(in)
	if !contains(got, "x := **not bold**") {
		t.Errorf("code body should be verbatim, got:\n%s", got)
	}
	if contains(got, "```") {
		t.Errorf("fence backticks should be replaced, got:\n%s", got)
	}
	if !contains(got, "go") {
		t.Errorf("fence language label missing, got:\n%s", got)
	}
	if !contains(got, "done") {
		t.Errorf("text after the fence should still render, got:\n%s", got)
	}
}

// TestAssistantMarkdownBlocks: the block constructs a real reply uses survive
// the full transcript path (wrap → stylize → indent) without markers leaking.
func TestAssistantMarkdownBlocks(t *testing.T) {
	content := "## Steps\n1. build\n2. test\n> note this\n---\n| a | b |\n|---|---|\n| 1 | 2 |"
	v := apply(tall(), streamDeltaMsg{Content: content}, streamDoneMsg{}).View()
	for _, want := range []string{"Steps", "1. build", "2. test", "│ note this", "a │ b", "1 │ 2"} {
		if !contains(v, want) {
			t.Errorf("block markdown missing %q:\n%s", want, v)
		}
	}
	for _, bad := range []string{"## Steps", "> note this", "| a | b |", "|---|---|"} {
		if contains(v, bad) {
			t.Errorf("block marker %q should be stripped:\n%s", bad, v)
		}
	}
}
