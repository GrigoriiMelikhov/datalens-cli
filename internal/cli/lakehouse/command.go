package lakehouse

import (
	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

type Session struct {
	ProfileName string
	Client      api.LakehouseClient
	Output      *output.Writer
}

func NewCommand(commands ...*cobra.Command) *cobra.Command {
	group := NewCommandGroup("lakehouse", "Manage Lakehouse resources")
	group.AddCommand(commands...)
	return group
}

func NewCommandGroup(name, short string) *cobra.Command {
	return &cobra.Command{
		Use:   name,
		Short: short,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return UsageError("unknown command; see " + cmd.CommandPath() + " --help")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
}

func NoArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(0)(cmd, args); err != nil {
		return UsageError(err.Error())
	}
	return nil
}

func UsageError(message string) *output.Error {
	return &output.Error{Code: "INVALID_USAGE", Message: message, ExitCode: 2}
}
