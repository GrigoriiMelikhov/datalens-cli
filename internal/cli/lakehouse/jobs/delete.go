package jobs

import (
	"fmt"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli/confirmation"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/spf13/cobra"
)

func deleteJobCommand(
	openSession func(*cobra.Command) (lakehouse.Session, error),
	prompter *confirmation.Prompter,
) *cobra.Command {
	var jobID string
	cmd := &cobra.Command{
		Use:     "delete --job-id JOB_ID",
		Short:   "Delete a Lakehouse Job",
		Long:    "Delete a Lakehouse Job and all of its JobInstances. Wait for the deletion operation to finish.",
		Example: "  datalens lakehouse jobs delete --job-id JOB_ID --confirm=yes",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDeleteJob(cmd, jobID, openSession, prompter)
		},
	}
	cmd.Flags().StringVar(&jobID, "job-id", "", "Job ID returned by Create (required)")
	confirmation.AddFlag(cmd, confirmation.DeferAllTimeouts)
	cmd.Flags().Duration("timeout", 10*time.Minute, "Time limit for authentication and Job deletion")
	return cmd
}

func runDeleteJob(
	cmd *cobra.Command,
	jobID string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
	prompter *confirmation.Prompter,
) error {
	if err := ValidateID(jobID, "--job-id"); err != nil {
		return err
	}
	confirmed, err := confirmation.FromFlag(cmd)
	if err != nil {
		return err
	}
	if !confirmed {
		const warning = "Warning! Deleting this Job will make all of its runs inaccessible."
		if err := prompter.PromptDeletion(cmd, "Job", jobID, warning); err != nil {
			return err
		}
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	return deleteJob(cmd, session, jobID)
}

func deleteJob(
	cmd *cobra.Command,
	session lakehouse.Session,
	jobID string,
) error {
	ctx := cmd.Context()
	operation, err := session.Client.DeleteJob(ctx, jobID)
	operationID := strings.TrimSpace(operation.ID)
	session.Output.ErrorOperationID = operationID
	if err != nil {
		return err
	}
	if ShouldReportProgress(operation, session.Output.Format) {
		cmd.PrintErrf("Waiting for Job deletion (operation %q).\n", operationID)
	}
	completed, err := WaitForCompletion(ctx, session.Client.GetOperation, operation)
	if err != nil {
		return err
	}
	if completed.Error != nil {
		return OperationFailure(session.Client, completed.Error, "JOB_DELETE_FAILED", "Job deletion failed.")
	}
	result := struct {
		JobID       string `json:"jobId"`
		OperationID string `json:"operationId"`
	}{JobID: jobID, OperationID: operationID}
	return session.Output.Result(result, fmt.Sprintf("Deleted Job %q.\n", jobID))
}
