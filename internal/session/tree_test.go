package session

import (
	"testing"
	"time"
)

// treeSample builds a small family: a root with two children, one of which
// has its own child (a fork of a fork), plus a grandchild under the clone.
func treeSample() []*Session {
	t0 := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	root := &Session{ID: "root", Title: "root task", Runs: 3, Created: t0, Updated: t0}
	clone := &Session{ID: "clone-a", Title: "root task", Runs: 3, Created: t0.Add(time.Minute), Updated: t0.Add(time.Minute), ParentID: "root"}
	fork := &Session{ID: "fork-b", Name: "branch-b", Title: "root task", Runs: 2, Created: t0.Add(2 * time.Minute), Updated: t0.Add(2 * time.Minute), ParentID: "root", ForkAt: 2}
	grand := &Session{ID: "fork-c", Title: "root task", Runs: 1, Created: t0.Add(3 * time.Minute), Updated: t0.Add(3 * time.Minute), ParentID: "fork-b", ForkAt: 0}
	return []*Session{root, clone, fork, grand}
}

// Tree roots at the topmost ancestor and nests children under their parent,
// with the fork point and the current marker preserved.
func TestTreeBuildsLineageFromAnyBranch(t *testing.T) {
	all := treeSample()
	root, path := Tree(all, "fork-c")
	if root == nil || root.ID != "root" {
		t.Fatalf("root = %+v, want root session", root)
	}
	if len(root.Children) != 2 {
		t.Fatalf("root children = %d, want 2", len(root.Children))
	}
	var fork *TreeNode
	for _, c := range root.Children {
		if c.ID == "fork-b" {
			fork = c
		}
	}
	if fork == nil || fork.ForkAt != 2 || fork.Name != "branch-b" || fork.Label != "branch-b" {
		t.Fatalf("fork-b node = %+v, want ForkAt 2 label branch-b", fork)
	}
	if len(fork.Children) != 1 || fork.Children[0].ID != "fork-c" || !fork.Children[0].Current {
		t.Fatalf("fork-b children = %+v, want the current fork-c", fork.Children)
	}
	if len(path) != 3 || path[0].ID != "root" || path[1].ID != "fork-b" || path[2].ID != "fork-c" {
		t.Fatalf("path = %v, want root → fork-b → fork-c", path)
	}
	// Only the current node is marked.
	count := 0
	for _, n := range flattenTest(root) {
		if n.Current {
			count++
		}
	}
	if count != 1 {
		t.Errorf("current markers = %d, want 1", count)
	}
}

// Tree rooted at the common ancestor across ALL sessions: when the current
// session sits on a sibling branch (or a leaf of one), the other branches are
// still listed and reachable — never hidden because the current session is
// elsewhere in the family. This is the regression for PM's request_changes on
// PR-023: with root -> clone-a and root -> branch-b -> fork-c, /tree from
// fork-c must show all four sessions.
func TestTreeListsWholeFamilyFromSiblingLeaf(t *testing.T) {
	all := treeSample()
	root, path := Tree(all, "fork-c")
	if root == nil || root.ID != "root" {
		t.Fatalf("root = %+v, want root session", root)
	}
	ids := make([]string, 0, len(all))
	for _, n := range flattenTest(root) {
		ids = append(ids, n.ID)
	}
	want := []string{"root", "clone-a", "fork-b", "fork-c"}
	if len(ids) != len(want) {
		t.Fatalf("flattened ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("flattened ids = %v, want %v", ids, want)
		}
	}
	// The sibling clone-a is reachable by number and is not marked current.
	clone := flattenTest(root)[1]
	if clone.ID != "clone-a" || clone.Current {
		t.Errorf("clone-a node = %+v, want sibling not current", clone)
	}
	if len(path) != 3 || path[0].ID != "root" || path[1].ID != "fork-b" || path[2].ID != "fork-c" {
		t.Fatalf("path = %v, want root → fork-b → fork-c", path)
	}
	if !path[2].Current {
		t.Errorf("path tail = %+v, want current fork-c", path[2])
	}

	// From the sibling leaf clone-a the whole family is listed too.
	root, path = Tree(all, "clone-a")
	if root == nil || root.ID != "root" {
		t.Fatalf("from clone-a: root = %+v, want root session", root)
	}
	if got := len(flattenTest(root)); got != len(want) {
		t.Fatalf("from clone-a: flattened nodes = %d, want %d", got, len(want))
	}
	if len(path) != 2 || path[1].ID != "clone-a" || !path[1].Current {
		t.Fatalf("from clone-a: path = %v, want root → clone-a", path)
	}
	// The sibling branch fork-b and its child fork-c are still present and
	// not current.
	for _, n := range flattenTest(root) {
		if (n.ID == "fork-b" || n.ID == "fork-c") && n.Current {
			t.Errorf("from clone-a: %s marked current", n.ID)
		}
	}
}

// When several roots exist (an orphan or a broken cycle next to a real
// family), Tree roots at the one whose subtree contains the current session,
// so a corrupt neighbour never hides the family the session is in.
func TestTreePrefersRootContainingCurrent(t *testing.T) {
	t0 := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	// orphan sorts first (older) and is its own root; the real family follows.
	orphan := &Session{ID: "aaa-orphan", ParentID: "gone", Created: t0, Updated: t0}
	root := &Session{ID: "root", Created: t0.Add(time.Minute), Updated: t0.Add(time.Minute)}
	child := &Session{ID: "child", ParentID: "root", Created: t0.Add(2 * time.Minute), Updated: t0.Add(2 * time.Minute)}
	all := []*Session{orphan, root, child}
	gotRoot, path := Tree(all, "child")
	if gotRoot == nil || gotRoot.ID != "root" {
		t.Fatalf("root = %+v, want root (the root containing the current session)", gotRoot)
	}
	if len(path) != 2 || path[0].ID != "root" || path[1].ID != "child" || !path[1].Current {
		t.Fatalf("path = %v, want root → child", path)
	}
	if len(flattenTest(gotRoot)) != 2 {
		t.Errorf("family size = %d, want 2 (orphan not shown)", len(flattenTest(gotRoot)))
	}
	// With no current session in the store, the first root in store order is
	// the listing root.
	gotRoot, path = Tree(all, "unsaved")
	if gotRoot == nil || gotRoot.ID != "aaa-orphan" || len(path) != 0 {
		t.Errorf("unknown current: root=%v path=%v, want first root and empty path", gotRoot, path)
	}
}

// A session whose parent is not in the store (deleted or hand-edited) is a
// root, and a parent cycle is broken rather than looping forever.
func TestTreeHandlesOrphansAndCycles(t *testing.T) {
	t0 := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	orphan := &Session{ID: "orphan", ParentID: "gone", Created: t0, Updated: t0}
	root, _ := Tree([]*Session{orphan}, "orphan")
	if root == nil || root.ID != "orphan" {
		t.Fatalf("orphan root = %+v, want the orphan itself", root)
	}
	// a → b → a is a cycle; neither attachment may close it. One link is
	// refused, so the two sessions become two roots and the path from the
	// current session down is just itself — the walk terminates either way.
	a := &Session{ID: "a", ParentID: "b", Created: t0, Updated: t0}
	b := &Session{ID: "b", ParentID: "a", Created: t0.Add(time.Second), Updated: t0.Add(time.Second)}
	root, path := Tree([]*Session{a, b}, "a")
	if root == nil {
		t.Fatal("cycle: nil root")
	}
	if len(path) == 0 || path[len(path)-1].ID != "a" {
		t.Fatalf("cycle: path = %v, want it to end at a", path)
	}
	if root.ID == "a" && len(path) != 1 {
		t.Errorf("cycle: a is its own root but path = %v, want just a", path)
	}
	if root.ID == "b" && len(flattenTest(root)) != 2 {
		t.Errorf("cycle: b-root reachable nodes = %d, want 2", len(flattenTest(root)))
	}
	// Whatever the root, walking the whole tree from every node must not loop.
	for _, n := range flattenTest(root) {
		if len(flattenTest(n)) > 2 {
			t.Errorf("cycle: node %s reached %d nodes, want <= 2", n.ID, len(flattenTest(n)))
		}
	}
}

// Tree with a current session that is not saved (or no sessions at all)
// degrades cleanly: nil for no sessions, a saved tree otherwise.
func TestTreeUnknownCurrent(t *testing.T) {
	if root, path := Tree(nil, "x"); root != nil || path != nil {
		t.Errorf("empty store: root=%v path=%v, want nils", root, path)
	}
	all := treeSample()
	root, path := Tree(all, "unsaved")
	if root == nil || root.ID != "root" {
		t.Fatalf("unknown current: root = %+v, want first saved root", root)
	}
	if len(path) != 0 {
		t.Errorf("unknown current: path = %v, want empty", path)
	}
	for _, n := range flattenTest(root) {
		if n.Current {
			t.Errorf("unknown current: node %s marked current", n.ID)
		}
	}
}

// Store.All loads every readable session, and Store.List carries the branch
// provenance so a listing can rebuild the tree without loading transcripts.
func TestStoreAllAndListCarryProvenance(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	all := treeSample()
	for _, s := range all {
		if err := st.Save(s); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(all) {
		t.Fatalf("All() = %d sessions, want %d", len(got), len(all))
	}
	if got[0].ID != "root" || got[len(got)-1].ID != "fork-c" {
		t.Errorf("All() order = %s..%s, want created order root..fork-c", got[0].ID, got[len(got)-1].ID)
	}
	metas, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Meta{}
	for _, m := range metas {
		byID[m.ID] = m
	}
	if m := byID["fork-b"]; m.ParentID != "root" || m.ForkAt != 2 {
		t.Errorf("List() fork-b = %+v, want parent root fork_at 2", m)
	}
	if m := byID["clone-a"]; m.ParentID != "root" || m.ForkAt != 0 {
		t.Errorf("List() clone-a = %+v, want parent root fork_at 0", m)
	}
	if m := byID["root"]; m.ParentID != "" {
		t.Errorf("List() root = %+v, want no parent", m)
	}
}

// flattenTest is a tiny depth-first walker for assertions.
func flattenTest(root *TreeNode) []*TreeNode {
	var out []*TreeNode
	var walk func(n *TreeNode)
	walk = func(n *TreeNode) {
		out = append(out, n)
		for _, c := range n.Children {
			walk(c)
		}
	}
	if root != nil {
		walk(root)
	}
	return out
}
