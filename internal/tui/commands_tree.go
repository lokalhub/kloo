package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/lokalhub/kloo/internal/session"
)

// slashTree lists the session tree — the parent/child lineage that /fork and
// /clone record — and switches to a related session (Pi parity for /tree).
//
// With no argument it renders the tree rooted at the family's common ancestor
// across ALL saved sessions, marking the current session wherever it sits in
// the family and numbering every session in depth-first order so it can be
// picked by number — sibling branches stay listed and reachable even when the
// current session is on another branch. With an argument (/tree <n>,
// /tree <id|name>, /tree parent, /tree child) it switches to that session: the
// runner loads it, the transcript is replaced with its display log, and the
// status counters are reset (the same switch a /clone or /fork makes). A run
// in flight owns the loop's hooks, so switching is refused while one is active
// (press Esc first), the same rule /new follows.
func (m Model) slashTree(arg string) Model {
	arg = strings.TrimSpace(arg)
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/tree: no session attached — nothing to show"})
	}
	root, path := m.runner.Tree()
	if root == nil {
		return m.appendItem(infoItem{text: "/tree: no saved sessions yet — run a task first"})
	}
	if arg == "" {
		return m.appendItem(infoItem{text: renderTree(root, path)})
	}
	if m.running || m.abandoned {
		return m.appendItem(infoItem{text: "/tree: a run is still active — press Esc to interrupt it first, then /tree <n>"})
	}
	target, err := resolveTreeArg(arg, root, path)
	if err != nil {
		return m.appendItem(infoItem{text: "/tree: " + err.Error()})
	}
	if target.ID == m.runner.SessionID() {
		return m.appendItem(infoItem{text: "session is already " + target.Label})
	}
	old := m.sessionLabel()
	label, err := m.runner.SwitchSession(target.ID)
	if err != nil {
		return m.appendItem(infoItem{text: "/tree: " + oneLineErr(err) + "\n  session is still " + old})
	}
	m.sessionName = label
	m = m.resetStatus().replaceTranscript(m.runner.SessionTranscript())
	return m.appendItem(infoItem{text: "session switched: " + old + " → " + label +
		"\n  continue in it with:  kloo --resume " + label})
}

// renderTree draws the lineage as an indented tree. Each row shows the
// number (for /tree <n>), the label, the title, the run count, and the fork
// point for a branch (the user message the branch starts from, read from the
// PARENT's transcript when available — here the parent is not loaded, so the
// branch point is shown as its transcript index). The current session is
// marked with "← current". When the current session is on a branch, the
// lineage root → current path is printed first so it is clear where the user
// is.
func renderTree(root *session.TreeNode, path []*session.TreeNode) string {
	var b strings.Builder
	b.WriteString("session tree — /tree <n> switches to a session\n")
	index := map[*session.TreeNode]int{}
	for i, n := range flattenTree(root) {
		index[n] = i
	}
	var draw func(n *session.TreeNode, depth int)
	draw = func(n *session.TreeNode, depth int) {
		prefix := ""
		if depth > 0 {
			prefix = strings.Repeat("  ", depth-1) + "└─ "
		}
		line := fmt.Sprintf("  %d  %s%s", index[n], prefix, n.Label)
		var meta []string
		if n.Title != "" {
			meta = append(meta, n.Title)
		}
		if n.Runs > 0 {
			meta = append(meta, fmt.Sprintf("%d run(s)", n.Runs))
		}
		if n.ParentID != "" {
			if n.ForkAt > 0 {
				meta = append(meta, fmt.Sprintf("forked at message %d", n.ForkAt))
			} else {
				meta = append(meta, "clone")
			}
		}
		if len(meta) > 0 {
			line += "  (" + strings.Join(meta, " · ") + ")"
		}
		if n.Current {
			line += "  ← current"
		}
		b.WriteString(line + "\n")
		for _, c := range n.Children {
			draw(c, depth+1)
		}
	}
	draw(root, 0)
	if len(path) > 1 {
		names := make([]string, 0, len(path))
		for _, n := range path {
			names = append(names, n.Label)
		}
		b.WriteString("  lineage: " + strings.Join(names, " → ") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// resolveTreeArg maps a /tree argument to the node it names. Accepted:
//   - "parent" / "child": the current session's parent (one step up the path
//     root → current) or its first child. A session with several children
//     resolves "child" to the first one in depth-first order (oldest first,
//     since Store.All sorts by creation time) — the same order the printed
//     numbers use, so /tree child always agrees with the row right below the
//     current one in the list; pick another child by its number instead;
//   - a number: the depth-first position in the printed list (0 = the root);
//   - an id or a /rename name: the session itself.
//
// Anything else is an error naming the valid choices.
func resolveTreeArg(arg string, root *session.TreeNode, path []*session.TreeNode) (*session.TreeNode, error) {
	low := strings.ToLower(arg)
	switch low {
	case "parent", "up":
		if len(path) >= 2 {
			return path[len(path)-2], nil
		}
		return nil, fmt.Errorf("this session is the root — no parent to switch to")
	case "child", "children":
		cur := currentPathNode(path)
		if cur != nil && len(cur.Children) > 0 {
			return cur.Children[0], nil
		}
		return nil, fmt.Errorf("this session has no children — branch it with /fork or /clone")
	}
	if n, err := strconv.Atoi(arg); err == nil {
		// Numbers are the printed depth-first positions. Build the same
		// order as treeEntries so the index matches the list exactly.
		order := flattenTree(root)
		if n >= 0 && n < len(order) {
			return order[n], nil
		}
		return nil, fmt.Errorf("no session %d in the tree (valid: 0..%d — see /tree)", n, len(order)-1)
	}
	for _, n := range flattenTree(root) {
		if n.ID == arg || (n.Name != "" && n.Name == arg) {
			return n, nil
		}
	}
	return nil, fmt.Errorf("no session %q in the tree (see /tree for the list)", arg)
}

// flattenTree is the depth-first order the tree is printed and numbered in.
func flattenTree(root *session.TreeNode) []*session.TreeNode {
	var out []*session.TreeNode
	var walk func(n *session.TreeNode)
	walk = func(n *session.TreeNode) {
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

// currentPathNode returns the current session's node: the last node on the
// root → current path.
func currentPathNode(path []*session.TreeNode) *session.TreeNode {
	if len(path) == 0 {
		return nil
	}
	return path[len(path)-1]
}
