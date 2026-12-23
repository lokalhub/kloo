package cli

import (
	"fmt"
	"os"

	"github.com/lokalhub/kloo/internal/trust"
	"github.com/spf13/cobra"
)

// newTrustCmd is `kloo trust [path]`: save a project directory in
// ~/.kloo/settings.json so its project skills (<dir>/.kloo/skills,
// <dir>/.agents/skills) and prompt templates (<dir>/.kloo/prompts) load in
// every future run from that directory or any subdirectory. The same decision
// --trust makes for a single run, persisted.
func newTrustCmd(deps *Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trust [path]",
		Short: "Trust a project so its skills and prompt templates load",
		Long: "Trust a project directory: its project skills (.kloo/skills, .agents/skills) and\n" +
			"prompt templates (.kloo/prompts) load in kloo runs from that directory or any\n" +
			"subdirectory. The decision is saved in ~/.kloo/settings.json (trustedProjects).\n" +
			"With no path, trusts the current directory.",
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := ""
			if len(args) == 1 {
				dir = args[0]
			} else {
				cwd, err := os.Getwd()
				if err != nil {
					return err
				}
				dir = cwd
			}
			key, err := trust.Trust("", dir)
			if err != nil {
				return err
			}
			fmt.Fprintf(deps.Out, "trusted %s (saved in %s)\n", key, settingsPathForDisplay())
			return nil
		},
	}
	return cmd
}

// newUntrustCmd is `kloo untrust [path]`: remove a project from the trusted
// list so its project skills and prompts stop loading.
func newUntrustCmd(deps *Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "untrust [path]",
		Short: "Remove a project from the trusted list",
		Long: "Remove a project directory from ~/.kloo/settings.json's trustedProjects list,\n" +
			"so its project skills and prompt templates stop loading. With no path,\n" +
			"untrusts the current directory.",
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := ""
			if len(args) == 1 {
				dir = args[0]
			} else {
				cwd, err := os.Getwd()
				if err != nil {
					return err
				}
				dir = cwd
			}
			if err := trust.Untrust("", dir); err != nil {
				return err
			}
			fmt.Fprintf(deps.Out, "untrusted %s (removed from %s)\n", trust.Normalize(dir), settingsPathForDisplay())
			return nil
		},
	}
	return cmd
}

// settingsPathForDisplay is ~/.kloo/settings.json for messages (the literal
// path, not expanded — matches the docs).
func settingsPathForDisplay() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return trust.Path(home)
	}
	return "~/.kloo/settings.json"
}
