package lakehouse

import (
	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

type Session struct {
	Client api.LakehouseClient
	Output *output.Writer
}

func NewCommand(openSession func(*cobra.Command) (Session, error)) *cobra.Command {
	lakehouse := newCommandGroup("lakehouse", "Manage Lakehouse resources")
	jobs := newCommandGroup("jobs", "Manage Lakehouse Jobs")
	jobs.AddCommand(createJobCommand(openSession), getJobCommand(openSession), listJobsCommand(openSession))
	lakehouse.AddCommand(jobs)
	return lakehouse
}

func newCommandGroup(name, short string) *cobra.Command {
	return &cobra.Command{
		Use:   name,
		Short: short,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usageError("unknown command; see " + cmd.CommandPath() + " --help")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
}

func noArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(0)(cmd, args); err != nil {
		return usageError(err.Error())
	}
	return nil
}

func usageError(message string) *output.Error {
	return &output.Error{Code: "INVALID_USAGE", Message: message, ExitCode: 2}
}
