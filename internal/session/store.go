// Package session persists a kloo conversation across runs AND across CLI
// invocations, so a follow-up ("what's the issue?", "continue") resumes with full
// context. Sessions are workspace-scoped: stored under
// {workspace}/.kloo/sessions/<id>.json, with the .kloo dir self-ignored from git
// (a generated .gitignore of "*") so transcripts — which can hold sensitive
// context — never get committed. The in-memory carry already exists (the TUI's
// session slice); this package is just the durable store + reload.
package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lokalhub/kloo/internal/llm"
)

// Session is one persisted conversation plus the metadata to list/resume it.
type Session struct {
	ID string `json:"id"`
	// Name is the user-chosen name from /rename (letters, digits, '-' and '_',
	// the same charset as an id). It is a LABEL, not the file name: renaming
	// sets Name and saves in place, so the session file (and the id printed on
	// exit, which keys the resume hint) never has to move. --resume accepts a
	// name or an id; Resolve tries the id first and then the name.
	Name  string `json:"name,omitempty"`
	Title string `json:"title"`
	Model string `json:"model"`
	// Provider and Endpoint travel WITH Model, because a model id is only meaningful
	// against the endpoint that serves it. Persisting Model alone is what made
	// restoring it unsafe: the saved id is the RESOLVED one (alias lookup is
	// provider-scoped), so a session recorded on openrouter stored
	// "deepseek/deepseek-v4-flash", and a resume that restored just the model sent
	// that id to whatever endpoint the default provider resolved to.
	//
	// omitempty ⇒ a session file written before this loads unchanged, with both
	// empty, which resume treats as "model not restorable" rather than guessing.
	Provider string `json:"provider,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Verify   string `json:"verify"`
	// Lint is the resolved fast advisory lint command for this session, persisted
	// for resume parity beside Verify. omitempty ⇒ pre-existing session JSON without
	// a "lint" key loads unchanged (back-compat).
	Lint    string    `json:"lint,omitempty"`
	Runs    int       `json:"runs"` // completed runs (submissions) — the friendly "N runs" count
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
	// Messages is the MODEL-facing carry: one compact recap per run, re-seeded as
	// the loop's SessionHistory so follow-ups have context without a small model
	// parroting/replaying the raw transcript.
	Messages []llm.Message `json:"messages"`
	// Transcript is the HUMAN-facing display log: a compact, readable replay of the
	// conversation (your prompt, the assistant's prose, one-line tool summaries) so a
	// resumed session re-renders the prior turns. Deliberately NOT the raw run
	// transcript — file dumps and command output are summarised to a line, so one
	// JSON file stays small. omitempty ⇒ pre-existing sessions resume as before.
	Transcript []DisplayItem `json:"transcript,omitempty"`

	// ParentID is the session this one was branched/cloned from (/fork, /clone).
	// It is provenance, not ownership: the child is an independent session with
	// its own file, id and future runs — the parent is never modified. Empty for
	// a root session, so pre-existing session JSON loads unchanged.
	ParentID string `json:"parent_id,omitempty"`
	// ForkAt is the index into the PARENT's Transcript where this branch starts
	// (a /fork from an earlier user message). 0 for a root session and for a
	// /clone (which copies the whole conversation), so an empty value means
	// "branched from the start / full copy".
	ForkAt int `json:"fork_at,omitempty"`
}

// DisplayItem is one readable block of the resumable conversation. Kind is
// "user" (a prompt), "assistant" (the model's prose), or "tool" (a one-line action
// summary like "npm run build [exit 0]"); Text is the already-rendered, bounded
// content the TUI replays on resume.
type DisplayItem struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Meta is the listing view (no messages) for the launch picker.
type Meta struct {
	ID      string
	Name    string
	Title   string
	Runs    int
	Updated time.Time
	// ParentID/ForkAt carry the branch provenance (/fork, /clone) so listings
	// and the /tree command can rebuild the lineage without loading every
	// transcript. Empty/0 for a root session.
	ParentID string
	ForkAt   int
}

// Label is the human-facing label for a session: its name when set, else its id.
func (m Meta) Label() string {
	if m.Name != "" {
		return m.Name
	}
	return m.ID
}

// Label is the human-facing label for a session: its name when set, else its id.
func (s *Session) Label() string {
	if s == nil {
		return ""
	}
	if s.Name != "" {
		return s.Name
	}
	return s.ID
}

// Store is the on-disk session store for one workspace.
type Store struct{ dir string } // {workspace}/.kloo/sessions

// NewStore builds the store rooted at {workspace}/.kloo/sessions.
func NewStore(workspace string) *Store {
	return &Store{dir: filepath.Join(workspace, ".kloo", "sessions")}
}

// klooDir is the workspace .kloo directory (parent of sessions/).
func (s *Store) klooDir() string { return filepath.Dir(s.dir) }

// NewID mints a sortable, human-readable id from the clock.
func NewID(now time.Time) string { return now.Format("20060102-150405") }

// FreshID mints an id that will not collide with a sibling session: the plain
// clock id, plus a -2, -3, … suffix when several sessions are created in the
// same second (a /clone or /fork right after the session it copies, or two
// forks from the same picker). The clock alone is second-resolution, so a clone
// or fork made in the same second as its parent would otherwise overwrite the
// parent's file. taken reports whether an id is already in use (normally the
// store's ids + names).
func FreshID(now time.Time, taken func(string) bool) string {
	base := NewID(now)
	if taken == nil || !taken(base) {
		return base
	}
	for n := 2; n < 1000; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if !taken(cand) {
			return cand
		}
	}
	return fmt.Sprintf("%s-%d", base, now.UnixNano())
}

// FreshID returns a collision-free id for a NEW session in this store: the
// clock id, suffixed when that id or name is already used by a saved session.
// It is what a fork/clone uses so the child can never overwrite its parent.
func (s *Store) FreshID(now time.Time) string {
	return FreshID(now, func(id string) bool {
		metas, err := s.List()
		if err != nil {
			return false
		}
		for _, m := range metas {
			if m.ID == id || m.Name == id {
				return true
			}
		}
		return false
	})
}

// Delete removes a session file by id. It is used to clean up a session that
// was never persisted or to drop an abandoned branch; an unknown id is not an
// error. It never touches .kloo itself.
func (s *Store) Delete(id string) error {
	if !ValidID(id) {
		return fmt.Errorf("session: delete: %q is not a valid id", id)
	}
	if err := os.Remove(filepath.Join(s.dir, id+".json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ValidID reports whether id is usable as a session id: non-empty, at most
// maxIDLen characters, and only letters, digits, '-' and '_'. The charset is
// deliberately narrow because the id IS the file name ({id}.json) — allowing
// '/', '.', or a space would let a rename escape the sessions directory or
// produce a file the listing can't round-trip.
func ValidID(id string) bool {
	if id == "" || len(id) > maxIDLen {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// maxIDLen bounds a session id so a rename can't mint a name longer than a
// filesystem comfortably takes (and so the exit hint stays one line).
const maxIDLen = 64

// Rename gives a session a new id, moving its file so the next launch can
// --resume the new name.
//
// LEGACY: /rename no longer uses this. A rename now sets the session's NAME
// (SetName) and leaves the id — the file name, and what the exit hint prints —
// stable, so an older `--resume <id>` keeps working. Rename stays for callers
// that want to move a session file to a new id (and for the tests that pin that
// behaviour); it is not on the /rename path.
//
// Errors are returned, never swallowed: an invalid id, a collision with an
// existing session, or a failed write must leave the OLD file intact so the
// conversation is never lost to a rename.
func (s *Store) Rename(sess *Session, newID string) error {
	if sess == nil {
		return fmt.Errorf("session: rename: no session")
	}
	if !ValidID(newID) {
		return fmt.Errorf("session: rename: %q is not a valid id (letters, digits, '-' and '_' only, max %d)", newID, maxIDLen)
	}
	if newID == sess.ID {
		return nil // nothing to do — not an error
	}
	if _, err := os.Stat(filepath.Join(s.dir, newID+".json")); err == nil {
		return fmt.Errorf("session: rename: %q already exists", newID)
	}
	oldID := sess.ID
	sess.ID = newID
	if err := s.Save(sess); err != nil {
		sess.ID = oldID // keep the in-memory session pointing at the file that exists
		return err
	}
	// Remove the old file only AFTER the new one is safely written, so a crash
	// between the two leaves a duplicate rather than a lost conversation.
	if oldID != "" && oldID != newID {
		_ = os.Remove(filepath.Join(s.dir, oldID+".json"))
	}
	return nil
}

// Title derives a one-line title from the first task (bounded).
func Title(task string) string {
	t := strings.TrimSpace(strings.ReplaceAll(task, "\n", " "))
	if len(t) > 60 {
		t = t[:57] + "…"
	}
	return t
}

// List returns session metas, newest-updated first. A corrupt file is skipped, not
// fatal — a bad session must never block launching.
func (s *Store) List() ([]Meta, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var metas []Meta
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		sess, err := s.load(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		metas = append(metas, Meta{ID: sess.ID, Name: sess.Name, Title: sess.Title, Runs: sess.Runs, Updated: sess.Updated, ParentID: sess.ParentID, ForkAt: sess.ForkAt})
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].Updated.After(metas[j].Updated) })
	return metas, nil
}

// Load reads a session by id.
func (s *Store) Load(id string) (*Session, error) { return s.load(filepath.Join(s.dir, id+".json")) }

// All loads every readable saved session (corrupt files skipped, like List),
// sorted by creation time then id so a tree built from them is stable.
func (s *Store) All() ([]*Session, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Session
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		sess, err := s.load(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, sess)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Resolve loads a session by id OR by its /rename name. The id is tried first
// (it is the file name, so it is unambiguous); a name is matched against the
// saved sessions' Name field, and the most recently updated match wins if two
// sessions were ever given the same name (SetName refuses a collision, so this
// only covers files edited by hand). The returned error names the lookup so a
// typo reads "no session named or id'd ...".
func (s *Store) Resolve(nameOrID string) (*Session, error) {
	if nameOrID == "" {
		return nil, fmt.Errorf("session: resolve: empty id")
	}
	if sess, err := s.Load(nameOrID); err == nil {
		return sess, nil
	}
	metas, err := s.List()
	if err != nil {
		return nil, err
	}
	for _, m := range metas {
		if m.Name == nameOrID {
			return s.Load(m.ID)
		}
	}
	return nil, fmt.Errorf("session: no session named or id'd %q (see: kloo sessions)", nameOrID)
}

// SetName gives a session a user-facing name and persists it in place (the file
// is not moved — the id stays the filename). A name must satisfy ValidID (the
// same letters/digits/'-'/'_' rule as an id) and must not collide with another
// session's name or id. An empty name clears it. On error the old name is kept.
func (s *Store) SetName(sess *Session, name string) error {
	if sess == nil {
		return fmt.Errorf("session: rename: no session")
	}
	if name == "" {
		sess.Name = ""
		return s.Save(sess)
	}
	if !ValidID(name) {
		return fmt.Errorf("session: rename: %q is not a valid name (letters, digits, '-' and '_' only, max %d)", name, maxIDLen)
	}
	if name == sess.Name {
		return nil
	}
	metas, err := s.List()
	if err != nil {
		return err
	}
	for _, m := range metas {
		if m.ID == sess.ID {
			continue
		}
		if m.ID == name {
			return fmt.Errorf("session: rename: %q is another session's id", name)
		}
		if m.Name == name {
			return fmt.Errorf("session: rename: %q is already the name of session %s", name, m.ID)
		}
	}
	old := sess.Name
	sess.Name = name
	if err := s.Save(sess); err != nil {
		sess.Name = old
		return err
	}
	return nil
}

func (s *Store) load(path string) (*Session, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return nil, fmt.Errorf("session: parse %s: %w", path, err)
	}
	return &sess, nil
}

// Save writes the session atomically, creating {workspace}/.kloo (self-ignored
// from git) and sessions/ on first use.
func (s *Store) Save(sess *Session) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	if err := ensureGitignore(s.klooDir()); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return err
	}
	final := filepath.Join(s.dir, sess.ID+".json")
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, final) // atomic replace
}

// ensureGitignore writes {workspace}/.kloo/.gitignore = "*" once, so session
// transcripts never land in the user's repo or a commit.
func ensureGitignore(klooDir string) error {
	p := filepath.Join(klooDir, ".gitignore")
	if _, err := os.Stat(p); err == nil {
		return nil // already present
	}
	return os.WriteFile(p, []byte("*\n"), 0o644)
}
