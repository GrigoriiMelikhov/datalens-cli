package jobs

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func deleteJobCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var confirm string
	cmd := &cobra.Command{
		Use:     "delete JOB_ID",
		Short:   "Delete a Lakehouse Job",
		Long:    "Delete a Lakehouse Job and wait for the deletion operation to finish.",
		Example: "  datalens lakehouse jobs delete JOB_ID --confirm=yes",
		Args:    validateDeleteJobArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDeleteJob(cmd, args[0], confirm, openSession)
		},
	}
	cmd.Flags().StringVar(&confirm, "confirm", "", "Pass yes to delete without a prompt")
	cmd.Flags().Duration("timeout", 10*time.Minute, "Time limit for confirmation, authentication, and Job deletion")
	return cmd
}

func validateDeleteJobArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(1)(cmd, args); err != nil {
		return lakehouse.UsageError("Provide exactly one Job ID. See 'datalens lakehouse jobs delete --help'.")
	}
	return nil
}

func runDeleteJob(
	cmd *cobra.Command,
	jobID string,
	confirm string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if strings.TrimSpace(jobID) == "" {
		return lakehouse.UsageError("Provide a nonempty Job ID. See 'datalens lakehouse jobs delete --help'.")
	}
	if err := confirmJobDeletion(cmd, jobID, confirm); err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	return deleteJob(cmd, session, jobID)
}

func confirmJobDeletion(
	cmd *cobra.Command,
	jobID string,
	confirm string,
) error {
	if cmd.Flags().Changed("confirm") {
		if confirm == "yes" {
			return nil
		}
		return lakehouse.UsageError("use --confirm=yes to confirm deletion")
	}
	nonInteractive, _ := cmd.Flags().GetBool("non-interactive")
	format, _ := cmd.Flags().GetString("format")
	if nonInteractive || format == "json" {
		return &output.Error{
			Code:     "CONFIRMATION_REQUIRED",
			Message:  "pass --confirm=yes when deleting non-interactively or with --format=json",
			ExitCode: 2,
		}
	}
	return promptForJobDeletion(cmd, jobID)
}

func promptForJobDeletion(cmd *cobra.Command, jobID string) error {
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Delete Job %q? [y/N] ", jobID); err != nil {
		return err
	}
	ctx := cmd.Context()
	answer := make(chan bool, 1)
	go func() {
		answer <- readDeletionConfirmation(cmd.InOrStdin())
	}()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case confirmed := <-answer:
		if !confirmed {
			return &output.Error{Code: "CONFIRMATION_DECLINED", Message: "Job deletion cancelled", ExitCode: 1}
		}
		return context.Cause(ctx)
	}
}

func readDeletionConfirmation(in io.Reader) bool {
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return answer == "y" || answer == "yes"
}

func deleteJob(
	cmd *cobra.Command,
	session lakehouse.Session,
	jobID string,
) error {
	ctx := cmd.Context()
	operation, err := session.Client.DeleteJob(ctx, jobID)
	if err != nil {
		return err
	}
	operationID := strings.TrimSpace(operation.ID)
	if shouldReportDeletionProgress(operation, session.Output.Format) {
		cmd.PrintErrf("Waiting for Job deletion (operation %q).\n", operationID)
	}
	completed, err := WaitForCompletion(ctx, session.Client, operation)
	if err != nil {
		session.Output.ErrorOperationID = operationID
		return err
	}
	if completed.Error != nil {
		session.Output.ErrorOperationID = operationID
		return &output.Error{
			Code:       "JOB_DELETE_FAILED",
			Message:    "Job deletion failed.",
			APIMessage: completed.Error.DisplayMessage(*session.Client.ExplicitToken),
			ExitCode:   1,
		}
	}
	result := struct {
		JobID       string `json:"jobId"`
		OperationID string `json:"operationId"`
	}{JobID: jobID, OperationID: operationID}
	return session.Output.Result(result, fmt.Sprintf("Deleted Job %q.\n", jobID))
}

func shouldReportDeletionProgress(operation api.JobOperation, format string) bool {
	return strings.TrimSpace(operation.ID) != "" && !operation.Done && format == "text"
}
