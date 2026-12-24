package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// markdown.go is a hand-rolled *light* markdown styler for assistant prose
// (Phase 02 task 04) — NOT glamour/CommonMark. It handles the block constructs
// that actually show up in a coding reply: `#`/`##`/`###` headers, `-`/`*`/`+`
// bullets (including nested ones), `1.` ordered items, `>` blockquotes, `---`
// rules, fenced code blocks, and pipe tables; plus inline `**bold**`, `*italic*`,
// `` `code` ``, and `[text](url)` links. Under the ascii test profile the styles
// strip to plain text, so markers are simply removed/replaced and goldens stay
// deterministic; a real terminal gets the hierarchy. Everything else passes
// through unchanged, and an unterminated inline marker (common mid-stream)
// degrades to literal text.

// stylizeMarkdown applies the light styler to already-wrapped plain text.
// Wrapping must happen first (on plain text) so a real terminal's ANSI escapes
// are never split mid-sequence by the wrapper.
//
// Block state (inside a fenced code block, inside a table) is tracked across
// lines, so this is a line loop rather than a per-line map.
func stylizeMarkdown(wrapped string) string {
	lines := strings.Split(wrapped, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if fence, ok := fenceMarker(line); ok {
			inFence = !inFence
			// The fence itself is chrome: keep the language tag as a dim label,
			// drop the backticks so the block reads as a block, not as noise.
			if fence != "" {
				out = append(out, mdFence.Render(" "+fence))
			}
			continue
		}
		if inFence {
			// Code is verbatim: no inline styling, no marker stripping.
			out = append(out, mdCodeBlock.Render(line))
			continue
		}
		// A pipe-table block: a header row + separator + body rows. Render the
		// whole block together so the columns line up (each row's cells padded to
		// the block's column widths). A single row with no separator is not a
		// table — it falls through to the per-line path.
		if rows, next := tableBlock(lines, i); rows != nil {
			out = append(out, renderTableBlock(rows, 0)...)
			i = next - 1
			continue
		}
		out = append(out, styleMarkdownLine(line))
	}
	return strings.Join(out, "\n")
}

// renderAssistantBody renders an assistant reply body at the given width:
// table blocks are rendered column-aligned WITHOUT going through wrapLines
// (which would split a row mid-cell), fenced code blocks are kept verbatim, and
// everything else is wrapped on plain text first and then stylized.
func renderAssistantBody(body string, width int) string {
	lines := strings.Split(body, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if fence, ok := fenceMarker(line); ok {
			inFence = !inFence
			if fence != "" {
				out = append(out, mdFence.Render(" "+fence))
			}
			continue
		}
		if inFence {
			out = append(out, mdCodeBlock.Render(line))
			continue
		}
		if rows, next := tableBlock(lines, i); rows != nil {
			out = append(out, renderTableBlock(rows, width)...)
			i = next - 1
			continue
		}
		out = append(out, stylizeMarkdown(wrapLines(line, width)))
	}
	return strings.Join(out, "\n")
}

// tableBlock reports whether lines[i] starts a pipe table: a row of cells
// followed by a separator row (`|---|:--:|---|`). It returns the rows (raw
// trimmed cell text, separator flagged) and the index just past the block, or
// nil when lines[i] is not a table header.
func tableBlock(lines []string, i int) ([]tableLine, int) {
	if _, ok := tableCells(lines[i]); !ok {
		return nil, i
	}
	if i+1 >= len(lines) {
		return nil, i
	}
	if !isTableSeparator(lines[i+1]) {
		return nil, i
	}
	rows := []tableLine{{cells: mustTableCells(lines[i])}, {cells: mustTableCells(lines[i+1]), sep: true}}
	j := i + 2
	for j < len(lines) {
		if _, ok := tableCells(lines[j]); !ok {
			break
		}
		rows = append(rows, tableLine{cells: mustTableCells(lines[j])})
		j++
	}
	return rows, j
}

// tableLine is one row of a pipe table.
type tableLine struct {
	cells []string
	sep   bool
}

// isTableSeparator reports whether line is a markdown table separator row
// (`|---|---|` or `|:--:|---|`).
func isTableSeparator(line string) bool {
	cells, ok := tableCells(line)
	if !ok || len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		c = strings.TrimSpace(c)
		if c == "" || strings.Trim(c, "-: ") != "" {
			return false
		}
	}
	return true
}

// tableCells splits a pipe-table row into its trimmed cells, or ok=false when
// the line is not a table row (must start and end with `|`, and have at least
// two cells).
func tableCells(line string) ([]string, bool) {
	t := strings.TrimSpace(line)
	if len(t) < 3 || !strings.HasPrefix(t, "|") || !strings.HasSuffix(t, "|") {
		return nil, false
	}
	raw := strings.Split(strings.Trim(t, "|"), "|")
	if len(raw) < 2 {
		return nil, false
	}
	cells := make([]string, len(raw))
	for i, c := range raw {
		cells[i] = strings.TrimSpace(c)
	}
	return cells, true
}

func mustTableCells(line string) []string {
	cells, _ := tableCells(line)
	return cells
}

// renderTableBlock renders a pipe-table block as a boxed grid that fits the
// terminal width:
//
//	┌──────────┬─────────────┬──────────┐
//	│ Feature  │ What it is  │ Command  │
//	├──────────┼─────────────┼──────────┤
//	│ Skills   │ SKILL.md    │ /skills  │
//	└──────────┴─────────────┴──────────┘
//
// Column widths come from the plain (marker-stripped) text so ANSI escapes never
// skew the padding; the header row is bold. When the natural width exceeds the
// terminal, the widest columns are narrowed and their cell text is WRAPPED inside
// the cell (multi-line rows) rather than overflowing the screen.
func renderTableBlock(rows []tableLine, width int) []string {
	if len(rows) == 0 {
		return nil
	}
	cols := 0
	for _, r := range rows {
		if len(r.cells) > cols {
			cols = len(r.cells)
		}
	}
	if cols == 0 {
		return nil
	}

	// Natural column widths (plain text, markers stripped).
	widths := make([]int, cols)
	for _, r := range rows {
		if r.sep {
			continue
		}
		for c, cell := range r.cells {
			if w := lipgloss.Width(applyInline(cell)); w > widths[c] {
				widths[c] = w
			}
		}
	}
	for c := range widths {
		if widths[c] < 1 {
			widths[c] = 1
		}
	}

	// Fit to width: the box is 1+1 border/pad per column plus (cols-1) separators,
	// so the cells share width - (3*cols+1) content columns.
	if width > 0 {
		budget := width - (3*cols + 1)
		if budget < cols { // too narrow for a box — fall back to plain columns
			return renderTablePlain(rows, cols, widths)
		}
		if total := sumInts(widths); total > budget {
			widths = shrinkColumns(widths, budget)
		}
	}

	out := make([]string, 0, len(rows)+3)
	out = append(out, mdTableBorder(widths, "┌", "┬", "┐"))
	for ri, r := range rows {
		if r.sep {
			out = append(out, mdTableBorder(widths, "├", "┼", "┤"))
			continue
		}
		cells := make([]string, cols)
		for c := 0; c < cols; c++ {
			if c < len(r.cells) {
				cells[c] = r.cells[c]
			}
		}
		styled := make([]string, cols)
		for c := 0; c < cols; c++ {
			styled[c] = applyInline(cells[c])
			if ri == 0 {
				styled[c] = mdTableHeader.Render(styled[c])
			}
		}
		// Wrap each cell to its column width; the row is as tall as the tallest cell.
		wrapped := make([][]string, cols)
		for c := 0; c < cols; c++ {
			wrapped[c] = wrapCell(styled[c], widths[c])
		}
		rowH := 1
		for c := 0; c < cols; c++ {
			if len(wrapped[c]) > rowH {
				rowH = len(wrapped[c])
			}
		}
		for line := 0; line < rowH; line++ {
			var b strings.Builder
			b.WriteString(mdTable.Render("│"))
			for c := 0; c < cols; c++ {
				seg := ""
				if line < len(wrapped[c]) {
					seg = wrapped[c][line]
				}
				pad := widths[c] - lipgloss.Width(seg)
				if pad < 0 {
					pad = 0
				}
				b.WriteString(" ")
				b.WriteString(seg)
				b.WriteString(strings.Repeat(" ", pad+1))
				b.WriteString(mdTable.Render("│"))
			}
			out = append(out, b.String())
		}
	}
	out = append(out, mdTableBorder(widths, "└", "┴", "┘"))
	return out
}

// mdTableBorder draws a horizontal box rule with the given corner/tee glyphs.
func mdTableBorder(widths []int, left, mid, right string) string {
	var b strings.Builder
	b.WriteString(mdTable.Render(left))
	for i, w := range widths {
		b.WriteString(mdTable.Render(strings.Repeat("─", w+2)))
		if i < len(widths)-1 {
			b.WriteString(mdTable.Render(mid))
		}
	}
	b.WriteString(mdTable.Render(right))
	return b.String()
}

// renderTablePlain is the fallback when the terminal is too narrow for a boxed
// table: plain aligned columns without borders.
func renderTablePlain(rows []tableLine, cols int, widths []int) []string {
	out := make([]string, 0, len(rows))
	for ri, r := range rows {
		if r.sep {
			parts := make([]string, cols)
			for c := range parts {
				parts[c] = strings.Repeat("─", widths[c])
			}
			out = append(out, mdRule.Render(strings.Join(parts, "─┼─")))
			continue
		}
		parts := make([]string, cols)
		for c := 0; c < cols; c++ {
			cell := ""
			if c < len(r.cells) {
				cell = r.cells[c]
			}
			styled := applyInline(cell)
			if ri == 0 {
				styled = mdTableHeader.Render(styled)
			}
			pad := widths[c] - lipgloss.Width(styled)
			if pad < 0 {
				pad = 0
			}
			parts[c] = styled + strings.Repeat(" ", pad)
		}
		out = append(out, strings.TrimRight(" "+strings.Join(parts, " │ "), " "))
	}
	return out
}

func sumInts(xs []int) int {
	t := 0
	for _, x := range xs {
		t += x
	}
	return t
}

// shrinkColumns reduces the widest columns until the total fits budget, keeping
// every column at least 4 wide (a narrow column is unreadable).
func shrinkColumns(widths []int, budget int) []int {
	out := append([]int(nil), widths...)
	for sumInts(out) > budget {
		wi := 0
		for i := range out {
			if out[i] > out[wi] {
				wi = i
			}
		}
		if out[wi] <= 4 {
			break // cannot shrink further
		}
		out[wi]--
	}
	return out
}

// wrapCell wraps one already-styled cell to w columns at word boundaries. ANSI
// styling is preserved because wrapping happens per visual line on the styled
// string only when it is plain (the caller styles before wrapping; lipgloss
// Width ignores escapes so padding stays right).
func wrapCell(s string, w int) []string {
	if w < 1 {
		w = 1
	}
	if lipgloss.Width(s) <= w {
		return []string{s}
	}
	lines := strings.Split(wrapLines(s, w), "\n")
	if len(lines) == 0 {
		return []string{""}
	}
	return lines
}

// styleMarkdownLine classifies a single line (header / rule / quote / bullet /
// ordered item / table row / normal) — block markers are line-anchored — then
// applies inline styling to its text.
func styleMarkdownLine(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	lead := line[:len(line)-len(trimmed)]

	if isRule(trimmed) {
		return mdRule.Render(strings.Repeat("─", 3))
	}
	if text, ok := headerText(trimmed); ok {
		return lead + mdHeading.Render(applyInline(text))
	}
	if text, ok := quoteText(trimmed); ok {
		return lead + mdQuote.Render("│ ") + mdQuote.Render(applyInline(text))
	}
	if text, ok := bulletText(trimmed); ok {
		return lead + mdBullet.Render("• ") + applyInline(text)
	}
	if marker, text, ok := orderedText(trimmed); ok {
		return lead + mdBullet.Render(marker) + applyInline(text)
	}
	if cells, ok := tableRow(trimmed); ok {
		return lead + mdTable.Render(strings.Join(cells, " │ "))
	}
	return applyInline(line)
}

// fenceMarker reports whether line opens/closes a ``` fenced code block, and
// returns the info string (language tag) when it does.
func fenceMarker(line string) (string, bool) {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "```") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(t, "```")), true
}

// isRule reports whether a line is a horizontal rule (---, ***, ___).
func isRule(t string) bool {
	if len(t) < 3 {
		return false
	}
	c := t[0]
	if c != '-' && c != '*' && c != '_' {
		return false
	}
	n := 0
	for i := 0; i < len(t); i++ {
		switch t[i] {
		case c:
			n++
		case ' ', '\t':
		default:
			return false
		}
	}
	return n >= 3
}

// headerText returns the text of a `#`/`##`/`###` heading line (marker stripped),
// or ok=false for a non-heading.
func headerText(line string) (string, bool) {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n >= 1 && n <= 3 && n < len(line) && line[n] == ' ' {
		return strings.TrimSpace(line[n+1:]), true
	}
	return "", false
}

// quoteText returns the text of a `> ` blockquote line, or ok=false.
func quoteText(line string) (string, bool) {
	if strings.HasPrefix(line, "> ") {
		return line[2:], true
	}
	if line == ">" {
		return "", true
	}
	return "", false
}

// bulletText returns the item text of a `- ` / `* ` / `+ ` bullet line, or
// ok=false. A bare `-`/`*`/`+` with no text is not a bullet.
func bulletText(line string) (string, bool) {
	if len(line) >= 2 && (line[0] == '-' || line[0] == '*' || line[0] == '+') && line[1] == ' ' {
		return line[2:], true
	}
	return "", false
}

// orderedText returns the "1. " marker (kept, so numbering survives) and the
// item text of an ordered list line, or ok=false.
func orderedText(line string) (string, string, bool) {
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == 0 || i+1 >= len(line) {
		return "", "", false
	}
	if (line[i] == '.' || line[i] == ')') && line[i+1] == ' ' {
		return line[:i+1] + " ", line[i+2:], true
	}
	return "", "", false
}

// tableRow splits a pipe-table row into cells, or ok=false when the line is not
// a table row. A separator row (`|---|---|`) collapses to a rule.
func tableRow(line string) ([]string, bool) {
	if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") || len(line) < 3 {
		return nil, false
	}
	raw := strings.Split(strings.Trim(line, "|"), "|")
	cells := make([]string, 0, len(raw))
	sep := true
	for _, c := range raw {
		c = strings.TrimSpace(c)
		if strings.Trim(c, "-: ") != "" {
			sep = false
		}
		cells = append(cells, applyInline(c))
	}
	if sep {
		return []string{strings.Repeat("─", 3)}, true
	}
	return cells, true
}

// applyInline styles inline `**bold**`, `*italic*`, “ `code` “, and
// `[text](url)` links. Unterminated markers are left literal (streaming-safe).
func applyInline(s string) string {
	s = replacePaired(s, "**", mdBold)
	s = replacePaired(s, "`", mdCode)
	s = replaceItalic(s)
	s = replaceLinks(s)
	return s
}

// replaceItalic styles single-`*` emphasis. It runs AFTER bold so the `**` pairs
// are already gone, and it only pairs a `*` that is not part of a `**` run — an
// unterminated `**` (mid-stream) must stay literal rather than being eaten as
// two italic markers.
func replaceItalic(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "*")
		if i < 0 {
			b.WriteString(s)
			break
		}
		if i+1 < len(s) && s[i+1] == '*' {
			// A leftover `**` run: emit it literally and keep scanning past it.
			b.WriteString(s[:i+2])
			s = s[i+2:]
			continue
		}
		rest := s[i+1:]
		j := strings.Index(rest, "*")
		if j < 0 || (j+1 < len(rest) && rest[j+1] == '*') {
			b.WriteString(s) // unterminated — literal
			break
		}
		b.WriteString(s[:i])
		b.WriteString(mdItalic.Render(rest[:j]))
		s = rest[j+1:]
	}
	return b.String()
}

// replaceLinks rewrites `[text](url)` as styled text followed by the url in
// muted style — a terminal cannot follow a link, so the target stays visible.
func replaceLinks(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "[")
		if i < 0 {
			b.WriteString(s)
			break
		}
		close := strings.Index(s[i:], "](")
		if close < 0 {
			b.WriteString(s)
			break
		}
		close += i
		end := strings.Index(s[close:], ")")
		if end < 0 {
			b.WriteString(s)
			break
		}
		end += close
		b.WriteString(s[:i])
		b.WriteString(mdBold.Render(s[i+1 : close]))
		b.WriteString(muted.Render(" (" + s[close+2:end] + ")"))
		s = s[end+1:]
	}
	return b.String()
}

// replacePaired replaces each matched pair of delim with style.Render(inner). An
// unmatched (unterminated) delim and everything after it is emitted literally, so
// a partial stream never produces a dangling style or a panic.
func replacePaired(s, delim string, style lipgloss.Style) string {
	var b strings.Builder
	for {
		i := strings.Index(s, delim)
		if i < 0 {
			b.WriteString(s)
			break
		}
		rest := s[i+len(delim):]
		j := strings.Index(rest, delim)
		if j < 0 {
			b.WriteString(s) // unterminated — literal
			break
		}
		b.WriteString(s[:i])
		b.WriteString(style.Render(rest[:j]))
		s = rest[j+len(delim):]
	}
	return b.String()
}
