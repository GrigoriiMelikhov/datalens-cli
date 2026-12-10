package jobinstance

import (
	"fmt"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli/confirmation"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/spf13/cobra"
)

func deleteCommand(
	openSession func(*cobra.Command) (lakehouse.Session, error),
	prompter *confirmation.Prompter,
) *cobra.Command {
	var jobInstanceID string
	cmd := &cobra.Command{
		Use:     "delete --job-instance-id=JOB_INSTANCE_ID",
		Short:   "Delete a Lakehouse JobInstance",
		Long:    "Delete a completed Lakehouse JobInstance and wait for the deletion operation to finish.",
		Example: "  datalens lakehouse jobs instances delete --job-instance-id=JOB_INSTANCE_ID --confirm=yes",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDelete(cmd, jobInstanceID, openSession, prompter)
		},
	}
	cmd.Flags().StringVar(&jobInstanceID, "job-instance-id", "", "JobInstance ID returned by Execute (required)")
	confirmation.AddFlag(cmd, confirmation.DeferAllTimeouts)
	cmd.Flags().Duration("timeout", 10*time.Minute, "Time limit for authentication and JobInstance deletion")
	return cmd
}

func runDelete(
	cmd *cobra.Command,
	jobInstanceID string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
	prompter *confirmation.Prompter,
) error {
	if err := jobs.ValidateID(jobInstanceID, "--job-instance-id"); err != nil {
		return err
	}
	confirmed, err := confirmation.FromFlag(cmd)
	if err != nil {
		return err
	}
	if !confirmed {
		const warning = "Warning! Deleting this JobInstance will make its logs and output files inaccessible."
		if err := prompter.PromptDeletion(cmd, "JobInstance", jobInstanceID, warning); err != nil {
			return err
		}
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	return deleteInstance(cmd, session, jobInstanceID)
}

func deleteInstance(
	cmd *cobra.Command,
	session lakehouse.Session,
	jobInstanceID string,
) error {
	ctx := cmd.Context()
	operation, err := session.Client.DeleteJobInstance(ctx, jobInstanceID)
	operationID := strings.TrimSpace(operation.ID)
	session.Output.ErrorOperationID = operationID
	if err != nil {
		return err
	}
	if jobs.ShouldReportProgress(operation, session.Output.Format) {
		cmd.PrintErrf("Waiting for JobInstance deletion (operation %q).\n", operationID)
	}
	completed, err := jobs.WaitForCompletion(ctx, session.Client.GetOperationStatus, operation)
	if err != nil {
		return err
	}
	if completed.Error != nil {
		return jobs.OperationFailure(session.Client, completed.Error, "JOB_INSTANCE_DELETE_FAILED", "JobInstance deletion failed.")
	}
	result := struct {
		JobInstanceID string `json:"jobInstanceId"`
		OperationID   string `json:"operationId"`
	}{JobInstanceID: jobInstanceID, OperationID: operationID}
	return session.Output.Result(result, fmt.Sprintf("Deleted JobInstance %q.\n", jobInstanceID))
}
