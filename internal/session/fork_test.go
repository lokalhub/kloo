package session

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lokalhub/kloo/internal/llm"
)

func forkSample() *Session {
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	return &Session{
		ID: "20260622-130000", Name: "kloo-lokal", Title: "rework tabs", Model: "m",
		Runs: 2, Created: now, Updated: now,
		Transcript: []DisplayItem{
			{Kind: "user", Text: "first task"},
			{Kind: "assistant", Text: "first answer"},
			{Kind: "tool", Text: "edited a.go"},
			{Kind: "user", Text: "second task"},
			{Kind: "assistant", Text: "second answer"},
			{Kind: "user", Text: "third task"},
		},
	}
}

// ForkPoints lists the user messages in transcript order with their indices, so
// /fork can offer exactly the branch points.
func TestForkPointsListsUserMessages(t *testing.T) {
	pts := ForkPoints(forkSample())
	if len(pts) != 3 {
		t.Fatalf("ForkPoints = %d points, want 3: %+v", len(pts), pts)
	}
	wantIdx := []int{0, 3, 5}
	wantPrev := []string{"first task", "second task", "third task"}
	for i, p := range pts {
		if p.Index != wantIdx[i] || p.Preview != wantPrev[i] {
			t.Errorf("point[%d] = %+v, want index %d preview %q", i, p, wantIdx[i], wantPrev[i])
		}
	}
	if pts := ForkPoints(&Session{}); len(pts) != 0 {
		t.Errorf("empty session should have no fork points: %+v", pts)
	}
}

// A fork keeps the transcript THROUGH the chosen user message and drops
// everything after it — including the parent's later user turns and their
// answers — and records parent/branch provenance.
func TestForkSessionTruncatesAtUserMessage(t *testing.T) {
	src := forkSample()
	now := time.Date(2026, 6, 22, 14, 0, 0, 0, time.UTC)
	child, err := ForkSession(src, 3, now)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if len(child.Transcript) != 4 {
		t.Fatalf("forked transcript len = %d, want 4 (through 'second task'): %+v", len(child.Transcript), child.Transcript)
	}
	if child.Transcript[3].Text != "second task" {
		t.Errorf("last retained item = %+v, want 'second task'", child.Transcript[3])
	}
	for _, it := range child.Transcript {
		if it.Text == "second answer" || it.Text == "third task" {
			t.Errorf("fork leaked a post-branch item: %+v", it)
		}
	}
	if child.ParentID != src.ID || child.ForkAt != 3 {
		t.Errorf("provenance = parent %q at %d, want %q at 3", child.ParentID, child.ForkAt, src.ID)
	}
	if child.ID == src.ID {
		t.Errorf("fork must mint a new id, got %q", child.ID)
	}
	if child.Name != "" {
		t.Errorf("fork must not inherit the parent's name (would collide): %q", child.Name)
	}
	if child.Runs != 2 {
		t.Errorf("fork runs = %d, want 2 (user prompts retained)", child.Runs)
	}
	if len(child.Messages) != 4 || child.Messages[0].Role != "user" || child.Messages[0].Content != "first task" {
		t.Errorf("forked carry = %+v, want one message per retained item", child.Messages)
	}
	if child.Messages[3].Content != "second task" {
		t.Errorf("forked carry should end at the branch point: %+v", child.Messages[3])
	}
	// The parent is untouched: fork never mutates the session it branches from.
	if len(src.Transcript) != 6 || src.Name != "kloo-lokal" || src.ParentID != "" {
		t.Errorf("fork mutated the parent: %+v", src)
	}
}

// Forking from the FIRST user message keeps only that prompt (a clean restart
// from the beginning with the same title/model).
func TestForkSessionAtFirstMessage(t *testing.T) {
	child, err := ForkSession(forkSample(), 0, time.Now())
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if len(child.Transcript) != 1 || child.Transcript[0].Text != "first task" {
		t.Errorf("fork at 0 should keep only the first prompt: %+v", child.Transcript)
	}
	if child.Runs != 1 {
		t.Errorf("runs = %d, want 1", child.Runs)
	}
}

// Forking at a non-user item or out of range is an error — branching from an
// assistant/tool line would split a turn.
func TestForkSessionRejectsNonUserAndOutOfRange(t *testing.T) {
	src := forkSample()
	for _, at := range []int{1, 2, 4, -1, 99} {
		if _, err := ForkSession(src, at, time.Now()); err == nil {
			t.Errorf("ForkSession(at=%d) should error", at)
		}
	}
	if _, err := ForkSession(nil, 0, time.Now()); err == nil {
		t.Error("ForkSession(nil) should error")
	}
}

// Clone copies the whole conversation into a new independent session: same
// transcript and messages, new id, no name, parent recorded, ForkAt 0.
func TestCloneSessionCopiesWholeConversation(t *testing.T) {
	src := forkSample()
	now := time.Date(2026, 6, 22, 14, 0, 0, 0, time.UTC)
	child := CloneSession(src, now)
	if child == nil {
		t.Fatal("CloneSession returned nil")
	}
	if child.ID == src.ID || child.ID == "" {
		t.Errorf("clone id = %q, want a fresh id", child.ID)
	}
	if child.Name != "" {
		t.Errorf("clone must not inherit the parent's name: %q", child.Name)
	}
	if child.ParentID != src.ID || child.ForkAt != 0 {
		t.Errorf("clone provenance = parent %q at %d, want %q at 0", child.ParentID, child.ForkAt, src.ID)
	}
	if len(child.Transcript) != len(src.Transcript) {
		t.Errorf("clone transcript len = %d, want %d", len(child.Transcript), len(src.Transcript))
	}
	if child.Title != src.Title || child.Model != src.Model || child.Runs != src.Runs {
		t.Errorf("clone metadata = %+v, want the parent's", child)
	}
	// Deep copy: mutating the child must not touch the parent's slices.
	child.Transcript[0].Text = "changed"
	if src.Transcript[0].Text == "changed" {
		t.Error("clone shares the transcript backing array with the parent")
	}
	if CloneSession(nil, now) != nil {
		t.Error("CloneSession(nil) should be nil")
	}
}

// A fork/clone saved to the store is an independent file the store lists and
// resolves; the parent stays loadable and unchanged.
func TestForkAndClonePersistIndependently(t *testing.T) {
	ws := t.TempDir()
	st := NewStore(ws)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	src := forkSample()
	if err := st.Save(src); err != nil {
		t.Fatalf("Save parent: %v", err)
	}
	clone := CloneSession(src, now.Add(time.Minute))
	if err := st.Save(clone); err != nil {
		t.Fatalf("Save clone: %v", err)
	}
	fork, err := ForkSession(src, 3, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if err := st.Save(fork); err != nil {
		t.Fatalf("Save fork: %v", err)
	}

	loadedFork, err := st.Load(fork.ID)
	if err != nil {
		t.Fatalf("Load fork: %v", err)
	}
	if loadedFork.ParentID != src.ID || loadedFork.ForkAt != 3 || len(loadedFork.Transcript) != 4 {
		t.Errorf("persisted fork = %+v", loadedFork)
	}
	loadedClone, err := st.Load(clone.ID)
	if err != nil {
		t.Fatalf("Load clone: %v", err)
	}
	if loadedClone.ParentID != src.ID || len(loadedClone.Transcript) != len(src.Transcript) {
		t.Errorf("persisted clone = %+v", loadedClone)
	}
	// The parent file is intact.
	loadedSrc, err := st.Load(src.ID)
	if err != nil {
		t.Fatalf("Load parent: %v", err)
	}
	if len(loadedSrc.Transcript) != 6 || loadedSrc.Name != "kloo-lokal" || loadedSrc.ParentID != "" {
		t.Errorf("parent changed after fork/clone: %+v", loadedSrc)
	}
	metas, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 3 {
		t.Errorf("List = %d sessions, want 3 (parent, clone, fork)", len(metas))
	}
}

// A pre-existing session file (no parent_id/fork_at) loads unchanged and is a
// root session; the new fields are omitted from the JSON when empty.
func TestForkFieldsBackCompat(t *testing.T) {
	ws := t.TempDir()
	st := NewStore(ws)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	legacy := &Session{ID: "legacy", Title: "t", Created: now, Updated: now}
	if err := st.Save(legacy); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(ws + "/.kloo/sessions/legacy.json")
	if err != nil {
		t.Fatalf("read session file: %v", err)
	}
	if strings.Contains(string(data), "parent_id") || strings.Contains(string(data), "fork_at") {
		t.Errorf("empty parent/branch fields should be omitted from JSON:\n%s", data)
	}
	got, err := st.Load("legacy")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.ParentID != "" || got.ForkAt != 0 {
		t.Errorf("legacy session should be a root: %+v", got)
	}
}

// NewSession makes a fresh, empty session: a new id, no name, no transcript and
// no model-facing carry, and no parent — the /new command. The workspace
// settings that make a session a kloo session in this project (verify/lint and
// the model triple) are inherited so a fresh session does not silently lose
// the project's verify command or the model the user switched to.
func TestNewSessionIsEmptyAndInheritsWorkspaceSettings(t *testing.T) {
	now := time.Date(2026, 6, 22, 14, 0, 0, 0, time.UTC)
	src := forkSample()
	src.Model, src.Provider, src.Endpoint = "m", "prov", "http://x/v1"
	src.Verify, src.Lint = "go test ./...", "gofmt -l ."
	src.Messages = []llm.Message{{Role: llm.RoleUser, Content: "carried"}}

	fresh := NewSession(src, now, "20260622-140000")
	if fresh.ID != "20260622-140000" || fresh.Name != "" {
		t.Errorf("fresh session = %q/%q, want new id and no name", fresh.ID, fresh.Name)
	}
	if len(fresh.Transcript) != 0 || len(fresh.Messages) != 0 || fresh.Runs != 0 {
		t.Errorf("fresh session must be empty: transcript=%d messages=%d runs=%d",
			len(fresh.Transcript), len(fresh.Messages), fresh.Runs)
	}
	if fresh.ParentID != "" || fresh.ForkAt != 0 || fresh.Title != "" {
		t.Errorf("fresh session must not inherit provenance/title: %+v", fresh)
	}
	if fresh.Model != "m" || fresh.Provider != "prov" || fresh.Endpoint != "http://x/v1" {
		t.Errorf("fresh session should inherit the model triple: %+v", fresh)
	}
	if fresh.Verify != "go test ./..." || fresh.Lint != "gofmt -l ." {
		t.Errorf("fresh session should inherit verify/lint: %q/%q", fresh.Verify, fresh.Lint)
	}
	if !fresh.Created.Equal(now) || !fresh.Updated.Equal(now) {
		t.Errorf("fresh session timestamps = %v/%v, want %v", fresh.Created, fresh.Updated, now)
	}
	// A nil source (no previous session) still yields a usable empty session.
	if bare := NewSession(nil, now, "x"); bare == nil || bare.ID != "x" || len(bare.Transcript) != 0 {
		t.Errorf("NewSession(nil) = %+v", bare)
	}
}
