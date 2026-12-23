package session

import (
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ExportFormat is the serialization a /export or `kloo export` writes.
type ExportFormat string

const (
	// FormatJSONL writes one JSON object per conversation event (a header line
	// followed by one line per transcript item). It is the machine-readable
	// export: every line parses on its own, so `grep`/`jq`/an importer can stream
	// it without loading the whole file.
	FormatJSONL ExportFormat = "jsonl"
	// FormatHTML writes a self-contained, escaped HTML page — the human-readable
	// export for sharing or printing. No external assets, no scripts.
	FormatHTML ExportFormat = "html"
)

// ParseExportFormat normalizes a user-supplied format name ("jsonl", "html",
// "json"). An empty string means the default (JSONL). Unknown values are an
// error, never a silent fallback — writing the wrong format is worse than saying
// the name is wrong.
func ParseExportFormat(s string) (ExportFormat, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(FormatJSONL), "json":
		return FormatJSONL, nil
	case string(FormatHTML), "htm":
		return FormatHTML, nil
	default:
		return "", fmt.Errorf("unknown export format %q (want jsonl or html)", s)
	}
}

// FormatForPath infers the export format from a destination path's extension:
// .html/.htm ⇒ HTML, anything else ⇒ JSONL. It is the default when the caller
// names a path but not a format.
func FormatForPath(path string) ExportFormat {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".html", ".htm":
		return FormatHTML
	default:
		return FormatJSONL
	}
}

// exportLine is one JSONL record. The header (Kind "session") carries the
// metadata once; each following record (Kind "item") is one transcript entry in
// order. A flat shape keeps each line independently parseable.
type exportLine struct {
	Kind      string    `json:"kind"` // "session" | "item"
	ID        string    `json:"id,omitempty"`
	Name      string    `json:"name,omitempty"`
	Title     string    `json:"title,omitempty"`
	Model     string    `json:"model,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Endpoint  string    `json:"endpoint,omitempty"`
	Verify    string    `json:"verify,omitempty"`
	Runs      int       `json:"runs,omitempty"`
	Created   time.Time `json:"created,omitempty"`
	Updated   time.Time `json:"updated,omitempty"`
	Role      string    `json:"role,omitempty"` // item role: user | assistant | tool
	Content   string    `json:"content,omitempty"`
	Exported  time.Time `json:"exported,omitempty"`
	ItemCount int       `json:"items,omitempty"`
}

// ExportJSONL renders a session as JSONL: a session header line, then one line
// per display transcript item (user prompt, assistant prose, tool summary).
// When Transcript is empty (a session written by an older kloo, or one that has
// not run yet) it falls back to the model-facing Messages carry, so an export is
// never an empty file for a session that has content.
func ExportJSONL(sess *Session) ([]byte, error) {
	if sess == nil {
		return nil, fmt.Errorf("session: export: no session")
	}
	items := exportItems(sess)
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	header := exportLine{
		Kind:      "session",
		ID:        sess.ID,
		Name:      sess.Name,
		Title:     sess.Title,
		Model:     sess.Model,
		Provider:  sess.Provider,
		Endpoint:  sess.Endpoint,
		Verify:    sess.Verify,
		Runs:      sess.Runs,
		Created:   sess.Created,
		Updated:   sess.Updated,
		Exported:  time.Now().UTC(),
		ItemCount: len(items),
	}
	if err := enc.Encode(header); err != nil {
		return nil, err
	}
	for _, it := range items {
		if err := enc.Encode(exportLine{Kind: "item", Role: it.Kind, Content: it.Text}); err != nil {
			return nil, err
		}
	}
	return []byte(b.String()), nil
}

// ExportHTML renders a session as a self-contained HTML page: the session
// metadata as a header and the transcript as a list of escaped blocks, one
// class per role (user/assistant/tool). All user/model text is escaped; no
// script, no external stylesheet, so the file opens safely anywhere.
func ExportHTML(sess *Session) ([]byte, error) {
	if sess == nil {
		return nil, fmt.Errorf("session: export: no session")
	}
	items := exportItems(sess)
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n")
	title := strings.TrimSpace(sess.Title)
	if title == "" {
		title = sess.Label()
	}
	fmt.Fprintf(&b, "<title>kloo session — %s</title>\n", html.EscapeString(title))
	b.WriteString("<style>\n")
	b.WriteString("body{font-family:system-ui,-apple-system,Segoe UI,sans-serif;max-width:52rem;margin:2rem auto;padding:0 1rem;line-height:1.5;color:#222}\n")
	b.WriteString("header{border-bottom:1px solid #ddd;margin-bottom:1.5rem;padding-bottom:.75rem}\n")
	b.WriteString("h1{font-size:1.25rem;margin:0 0 .25rem}\n")
	b.WriteString(".meta{color:#666;font-size:.85rem}\n")
	b.WriteString(".item{margin:.75rem 0;padding:.6rem .8rem;border-radius:6px;white-space:pre-wrap;word-wrap:break-word}\n")
	b.WriteString(".user{background:#eef3fb}\n.assistant{background:#f4f4f4}\n.tool{background:#faf7e8;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.85rem;color:#555}\n")
	b.WriteString(".role{font-weight:600;margin-right:.4rem;text-transform:uppercase;font-size:.7rem;letter-spacing:.04em;color:#555}\n")
	b.WriteString("</style>\n</head>\n<body>\n<header>\n")
	fmt.Fprintf(&b, "<h1>%s</h1>\n", html.EscapeString(title))
	var meta []string
	if sess.Label() != "" {
		meta = append(meta, "session: "+sess.Label())
	}
	if sess.Model != "" {
		meta = append(meta, "model: "+sess.Model)
	}
	if sess.Runs > 0 {
		meta = append(meta, fmt.Sprintf("%d run(s)", sess.Runs))
	}
	if !sess.Updated.IsZero() {
		meta = append(meta, "last active "+sess.Updated.Format("2006-01-02 15:04"))
	}
	if len(meta) > 0 {
		fmt.Fprintf(&b, "<div class=\"meta\">%s</div>\n", html.EscapeString(strings.Join(meta, " · ")))
	}
	b.WriteString("</header>\n<main>\n")
	for _, it := range items {
		role := strings.TrimSpace(it.Kind)
		if role == "" {
			role = "assistant"
		}
		cls := "assistant"
		switch role {
		case "user":
			cls = "user"
		case "tool":
			cls = "tool"
		}
		fmt.Fprintf(&b, "<div class=\"item %s\"><span class=\"role\">%s</span>%s</div>\n",
			cls, html.EscapeString(role), html.EscapeString(it.Text))
	}
	b.WriteString("</main>\n</body>\n</html>\n")
	return []byte(b.String()), nil
}

// Export renders sess in format. It is the single dispatch both the TUI
// /export command and `kloo export` use.
func Export(sess *Session, format ExportFormat) ([]byte, error) {
	switch format {
	case FormatJSONL:
		return ExportJSONL(sess)
	case FormatHTML:
		return ExportHTML(sess)
	default:
		return nil, fmt.Errorf("unknown export format %q (want jsonl or html)", format)
	}
}

// WriteExport writes the rendered session to path atomically (temp + rename),
// creating the parent directory when needed, and returns the absolute path
// written. A failed write leaves any existing file at path untouched.
func WriteExport(path string, sess *Session, format ExportFormat) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("session: export: empty path")
	}
	data, err := Export(sess, format)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	if dir := filepath.Dir(abs); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	tmp := abs + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return abs, nil
}

// ExportPath is the default destination for a session export when the caller
// gave no path: {workspace}/.kloo/exports/<label>.<ext>. It lives under .kloo
// (which is self-ignored from git) so an export — like the transcript itself —
// never lands in the user's repo or a commit.
func ExportPath(workspace string, sess *Session, format ExportFormat) string {
	label := "session"
	if sess != nil {
		if l := sess.Label(); l != "" {
			label = l
		}
	}
	label = sanitizeExportLabel(label)
	ext := "jsonl"
	if format == FormatHTML {
		ext = "html"
	}
	return filepath.Join(workspace, ".kloo", "exports", label+"."+ext)
}

// sanitizeExportLabel keeps a session label usable as a file name: letters,
// digits, '-' and '_' pass through; anything else becomes '_'. A label that
// sanitizes to nothing falls back to "session".
func sanitizeExportLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "session"
	}
	return out
}

// exportItems picks the transcript to export: the human-facing display log when
// present, else the model-facing messages carry (older sessions saved before
// Transcript existed), so an export of a session with any content is never empty.
func exportItems(sess *Session) []DisplayItem {
	if len(sess.Transcript) > 0 {
		return sess.Transcript
	}
	out := make([]DisplayItem, 0, len(sess.Messages))
	for _, m := range sess.Messages {
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		kind := m.Role
		if kind != "user" && kind != "assistant" && kind != "tool" {
			kind = "assistant"
		}
		out = append(out, DisplayItem{Kind: kind, Text: m.Content})
	}
	return out
}

// String names the format for user-facing output ("jsonl", "html").
func (f ExportFormat) String() string {
	if f == "" {
		return string(FormatJSONL)
	}
	return string(f)
}
