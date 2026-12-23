package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lokalhub/kloo/internal/session"
	"github.com/spf13/cobra"
)

// newSessionsCmd is the `kloo sessions` subcommand: list the saved sessions in
// the current workspace (id, /rename name when set, runs, last active, title) so
// a user can see what --resume accepts. It reads the store only — no model, no
// MCP, no TUI, no verify.
func newSessionsCmd(deps *Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "sessions",
		Short:         "List saved sessions in this workspace",
		Long:          "List the saved sessions in this workspace: id, name (from /rename), runs, last active and title. Resume one with `kloo --resume <name-or-id>`.",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			metas, err := session.NewStore(cwd).List()
			if err != nil {
				return err
			}
			writeSessionsList(deps.Out, metas)
			return nil
		},
	}
	return cmd
}

// writeSessionsList prints one line per session, newest-updated first. The name
// (when set) leads, followed by the id so a user can pass either to --resume.
func writeSessionsList(out io.Writer, metas []session.Meta) {
	if len(metas) == 0 {
		fmt.Fprintln(out, "no saved sessions in this workspace")
		return
	}
	fmt.Fprintf(out, "%d session(s) — resume with: kloo --resume <name-or-id>\n", len(metas))
	for _, m := range metas {
		name := ""
		if m.Name != "" {
			name = "  name=" + m.Name
		}
		title := m.Title
		if strings.TrimSpace(title) == "" {
			title = "(untitled)"
		}
		fmt.Fprintf(out, "  %s%s  %d run(s)  %s  %s\n",
			m.ID, name, m.Runs, m.Updated.Local().Format("2006-01-02 15:04"), title)
	}
}

// writeSessionsListForBareResume is the listing printed when `--resume` is given
// with no value: the user asked to resume but did not say which one, so show the
// options instead of silently starting fresh.
func writeSessionsListForBareResume(out io.Writer, metas []session.Meta) {
	if len(metas) == 0 {
		fmt.Fprintln(out, "no saved sessions in this workspace — run kloo to start one")
		return
	}
	writeSessionsList(out, metas)
	fmt.Fprintln(out, "\nresume one with:  kloo --resume <name-or-id>")
}
