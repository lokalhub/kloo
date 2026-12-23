package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSetNamePersistsInPlace: /rename sets the Name on the session and saves it in
// place — the file (and the id) does not move, so the exit hint's --resume id
// keeps working while the name is what --resume <name> finds.
func TestSetNamePersistsInPlace(t *testing.T) {
	ws := t.TempDir()
	st := NewStore(ws)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	sess := &Session{ID: "20260622-130000", Title: "rework tabs", Runs: 1, Created: now, Updated: now}
	if err := st.Save(sess); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := st.SetName(sess, "kloo-lokal"); err != nil {
		t.Fatalf("SetName: %v", err)
	}
	if sess.Name != "kloo-lokal" {
		t.Errorf("in-memory name = %q, want kloo-lokal", sess.Name)
	}
	if _, err := os.Stat(filepath.Join(ws, ".kloo", "sessions", "20260622-130000.json")); err != nil {
		t.Errorf("file should stay at the id, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, ".kloo", "sessions", "kloo-lokal.json")); !os.IsNotExist(err) {
		t.Errorf("SetName must not move the file to the name, stat err = %v", err)
	}
	got, err := st.Load("20260622-130000")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Name != "kloo-lokal" {
		t.Errorf("persisted name = %q, want kloo-lokal", got.Name)
	}
}

// TestSetNameRejectsBadAndColliding: an invalid name, another session's id, or
// another session's name is an error and leaves the old name in place.
func TestSetNameRejectsBadAndColliding(t *testing.T) {
	ws := t.TempDir()
	st := NewStore(ws)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	a := &Session{ID: "a", Created: now, Updated: now}
	b := &Session{ID: "b", Name: "taken", Created: now, Updated: now}
	for _, s := range []*Session{a, b} {
		if err := st.Save(s); err != nil {
			t.Fatalf("Save %s: %v", s.ID, err)
		}
	}
	if err := st.SetName(a, "bad name"); err == nil {
		t.Errorf("SetName with an invalid name should error")
	}
	if err := st.SetName(a, "b"); err == nil {
		t.Errorf("SetName onto another session's id should error")
	}
	if err := st.SetName(a, "taken"); err == nil {
		t.Errorf("SetName onto another session's name should error")
	}
	if a.Name != "" {
		t.Errorf("failed rename changed the name to %q", a.Name)
	}
}

// TestResolveByNameOrID: --resume accepts the id (file name) or the /rename name.
func TestResolveByNameOrID(t *testing.T) {
	ws := t.TempDir()
	st := NewStore(ws)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	sess := &Session{ID: "20260622-130000", Title: "rework tabs", Runs: 1, Created: now, Updated: now}
	if err := st.Save(sess); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := st.SetName(sess, "kloo-lokal"); err != nil {
		t.Fatalf("SetName: %v", err)
	}
	byID, err := st.Resolve("20260622-130000")
	if err != nil || byID.ID != "20260622-130000" {
		t.Fatalf("Resolve by id: %v, %+v", err, byID)
	}
	byName, err := st.Resolve("kloo-lokal")
	if err != nil || byName.ID != "20260622-130000" || byName.Name != "kloo-lokal" {
		t.Fatalf("Resolve by name: %v, %+v", err, byName)
	}
	if _, err := st.Resolve("nope"); err == nil {
		t.Error("Resolve of an unknown name/id should error")
	}
}

// TestListCarriesName: the listing (kloo sessions, bare --resume) shows the name.
func TestListCarriesName(t *testing.T) {
	ws := t.TempDir()
	st := NewStore(ws)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	sess := &Session{ID: "20260622-130000", Title: "t", Runs: 1, Created: now, Updated: now}
	if err := st.Save(sess); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := st.SetName(sess, "kloo-lokal"); err != nil {
		t.Fatalf("SetName: %v", err)
	}
	metas, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 1 || metas[0].Name != "kloo-lokal" || metas[0].Label() != "kloo-lokal" {
		t.Fatalf("List name mismatch: %+v", metas)
	}
	unnamed := &Session{ID: "plain", Created: now, Updated: now}
	if err := st.Save(unnamed); err != nil {
		t.Fatal(err)
	}
	if unnamed.Label() != "plain" {
		t.Errorf("Label with no name = %q, want the id", unnamed.Label())
	}
}
