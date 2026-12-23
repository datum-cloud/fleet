package main

import (
	"github.com/spf13/cobra"
	"go.datum.net/datumctl/plugin"
)

// newRootCommand returns "datumctl metal". The plugin SDK's root command
// carries --org, --project and --output, defaulted from what datumctl
// selected.
func newRootCommand() *cobra.Command {
	root := plugin.NewRootCmd(pluginName, pluginDescription)
	root.Version = version
	root.SilenceUsage = true
	// run prints errors once, after mapping them to an exit code. The
	// activation SDK prints its own.
	root.SilenceErrors = true
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &usageError{err: err} })
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if gateExempt(cmd) {
			return nil
		}
		return runActivationGate(cmd)
	}
	root.AddCommand(newBMCCommand(), newPowerCommand(), newBootCommand(), newAccessCommand(),
		newImagesCommand(), newInstallCommand(), newReinstallCommand(), newInstallationsCommand())
	return root
}

// projectOf is the project the command acts on: --project, which defaults
// to the project datumctl selected.
func projectOf(cmd *cobra.Command) string {
	project, _ := cmd.Root().PersistentFlags().GetString("project")
	return project
}

// outputOf is the --output format.
func outputOf(cmd *cobra.Command) string {
	output, _ := cmd.Root().PersistentFlags().GetString("output")
	return output
}

// exactArgs is cobra.ExactArgs as a usage error.
func exactArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := cobra.ExactArgs(n)(cmd, args); err != nil {
			return &usageError{err: err}
		}
		return nil
	}
}
