package jobinstance

import (
	"github.com/datalens-tech/datalens-cli/internal/cli/confirmation"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/spf13/cobra"
)

func NewCommand(
	openSession func(*cobra.Command) (lakehouse.Session, error),
	prompter *confirmation.Prompter,
) *cobra.Command {
	group := lakehouse.NewCommandGroup("instances", "Manage Lakehouse JobInstances")
	group.AddCommand(
		cancelCommand(openSession),
		getCommand(openSession),
		listCommand(openSession),
		logsCommand(openSession),
		deleteCommand(openSession, prompter),
		downloadFilesCommand(openSession),
	)
	return group
}
