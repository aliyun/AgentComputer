package main

import "github.com/spf13/cobra"

func newVersionCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the agc version",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			opts.out.printf("agc %s\n", cmd.Root().Version)
			return nil
		}),
	}
}
