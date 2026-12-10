package jobs

import (
	"github.com/datalens-tech/datalens-cli/internal/cli/confirmation"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/spf13/cobra"
)

func NewCommand(
	openSession func(*cobra.Command) (lakehouse.Session, error),
	prompter *confirmation.Prompter,
) *cobra.Command {
	group := lakehouse.NewCommandGroup("jobs", "Manage Lakehouse Jobs")
	group.AddCommand(
		createJobCommand(openSession),
		getJobCommand(openSession),
		listJobsCommand(openSession),
		deleteJobCommand(openSession, prompter),
		downloadFilesCommand(openSession),
	)
	return group
}
