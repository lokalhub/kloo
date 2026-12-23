package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/lokalhub/kloo/internal/session"
	"github.com/spf13/cobra"
)

// newExportCmd is the `kloo export` subcommand: render a saved session as JSONL
// (default) or HTML to a file, or print the default path when none is given.
// It is the CLI counterpart of the TUI's /export command and reads the store
// only — no model, no MCP, no TUI, no verify.
func newExportCmd(deps *Deps) *cobra.Command {
	var format string
	var out string
	cmd := &cobra.Command{
		Use:   "export [name-or-id]",
		Short: "Export a saved session as JSONL or HTML",
		Long: "Export a saved session (by id or /rename name) as JSONL (default) or HTML.\n\n" +
			"With no name-or-id the most recently updated session is exported.\n" +
			"With no --out the export is written under {workspace}/.kloo/exports/<label>.<ext>.\n" +
			"The format is inferred from the --out extension (.html/.htm ⇒ HTML) unless --format says otherwise.",
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			store := session.NewStore(cwd)
			sess, err := pickSessionForExport(store, args)
			if err != nil {
				return err
			}
			// --format wins; else infer from the --out extension; else JSONL.
			// An explicit --format always applies, even with no --out (so
			// `kloo export --format html` writes the .html default path).
			var f session.ExportFormat
			switch {
			case strings.TrimSpace(format) != "":
				f, err = session.ParseExportFormat(format)
				if err != nil {
					return err
				}
			case strings.TrimSpace(out) != "":
				f = session.FormatForPath(out)
			default:
				f = session.FormatJSONL
			}
			path := strings.TrimSpace(out)
			if path == "" {
				path = session.ExportPath(cwd, sess, f)
			}
			abs, err := session.WriteExport(path, sess, f)
			if err != nil {
				return err
			}
			fmt.Fprintf(deps.Out, "exported %s: %s\n", f.String(), abs)
			return nil
		},
	}
	cmd.Flags().StringVar(&format, "format", "", "export format: jsonl (default) or html (overrides the --out extension)")
	cmd.Flags().StringVarP(&out, "out", "o", "", "destination path (default {workspace}/.kloo/exports/<label>.<ext>)")
	return cmd
}

// pickSessionForExport resolves the session to export: the named id or /rename
// name when given, else the most recently updated saved session. With no
// sessions at all it says so rather than writing an empty export.
func pickSessionForExport(store *session.Store, args []string) (*session.Session, error) {
	if len(args) == 1 && strings.TrimSpace(args[0]) != "" {
		return store.Resolve(strings.TrimSpace(args[0]))
	}
	metas, err := store.List()
	if err != nil {
		return nil, err
	}
	if len(metas) == 0 {
		return nil, fmt.Errorf("no saved sessions in this workspace — nothing to export")
	}
	// List is newest-updated first.
	return store.Load(metas[0].ID)
}
