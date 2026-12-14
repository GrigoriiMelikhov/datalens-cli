package jobinstance

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func followExecution(
	cmd *cobra.Command,
	session lakehouse.Session,
	operation api.JobOperation,
) error {
	instanceID := operation.JobInstanceID()
	reader := logReader{client: session.Client, instanceID: instanceID, follow: true}
	defer func() {
		if context.Cause(cmd.Context()) != nil {
			profile, _ := cmd.Flags().GetString("profile")
			session.Output.ResumeCommand = reader.generateAttachUserCommand(profile)
		}
	}()
	writer := logOutput{Writer: *session.Output}
	writer.Err = cmd.ErrOrStderr()
	if writer.Format == "text" {
		if _, err := fmt.Fprintf(writer.Err, "Started JobInstance %q (operation ID: %q).\n", instanceID, operation.ID); err != nil {
			return err
		}
	}
	err := watchExecution(cmd.Context(), &reader, &writer, operation)
	session.Output.ErrorWarning = writer.ErrorWarning
	session.Output.ExecutionError = writer.ExecutionError
	if err != nil {
		return err
	}
	return writer.reportSuccess(executionIDs{JobInstanceID: instanceID, OperationID: operation.ID})
}

// Build a copyable command using the first offset that has not been fully printed.
func (reader *logReader) generateAttachUserCommand(profile string) string {
	if strings.IndexFunc(reader.instanceID, unicode.IsControl) >= 0 {
		return ""
	}
	command := "datalens lakehouse jobs instances attach"
	if profile != "" {
		command += " --profile=" + shellArgument(profile)
	}
	return fmt.Sprintf("%s --job-instance-id=%s --offset=%d", command, shellArgument(reader.instanceID), reader.offset)
}

var simpleArgument = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

func shellArgument(value string) string {
	if simpleArgument.MatchString(value) {
		return value
	}
	// In a POSIX shell, close the quoted string, escape each apostrophe and reopen it.
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func watchExecution(
	parent context.Context,
	reader *logReader,
	writer *logOutput,
	operation api.JobOperation,
) error {
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)

	// Poll the operation in the background while this goroutine prints log batches.
	executionDone := make(chan error, 1)
	go func() {
		err := waitForExecutionResult(ctx, reader.client, operation)
		// A failed job can still have pending logs. Only a failed status request stops reading.
		if err != nil && executionFailure(err) == nil {
			stop(err)
		}
		executionDone <- err
	}()

	readErr := reader.read(ctx, writer)
	if readErr != nil {
		stop(readErr)
	}
	runErr := <-executionDone
	result := combineExecutionErrors(&writer.Writer, readErr, runErr)
	return writer.finish(parent, result)
}

func waitForExecutionResult(
	ctx context.Context,
	client api.LakehouseClient,
	operation api.JobOperation,
) error {
	if operation.Error == nil && !operation.Done {
		completed, err := jobs.PollOperation(ctx, client, operation.ID, func(current api.JobOperation) bool {
			return !current.Done && current.Error == nil
		})
		if err != nil {
			return err
		}
		if id := completed.JobInstanceID(); id != "" && id != operation.JobInstanceID() {
			return jobs.InvalidOperationResponse()
		}
		operation = completed
	}
	if operation.Error != nil {
		return jobs.OperationFailure(client, operation.Error, "JOB_EXECUTE_FAILED", "Job execution failed.")
	}
	return checkExecutionResult(operation)
}

func checkExecutionResult(operation api.JobOperation) error {
	status := operation.ExecutionStatus()
	if status == "CANCELLED" {
		return runFailure("Job execution was cancelled.")
	}
	returnCode, err := operation.ExecutionReturnCode()
	if err != nil {
		return err
	}
	if returnCode != nil && *returnCode != 0 {
		return runFailure(fmt.Sprintf("Job program exited with code %d.", *returnCode))
	}
	if status == "ERROR" {
		return runFailure("Job execution failed.")
	}
	return nil
}

func runFailure(message string) *output.Error {
	return &output.Error{Code: "JOB_EXECUTE_FAILED", Message: message, ExitCode: 1}
}

func combineExecutionErrors(
	writer *output.Writer,
	readErr error,
	runErr error,
) error {
	if readErr == nil {
		return runErr
	}
	if runErr == nil {
		writer.ErrorWarning = "Job execution succeeded. The logs were not fully read."
	} else if failure := executionFailure(runErr); failure != nil {
		writer.ExecutionError = failure
	} else if !errors.Is(runErr, readErr) {
		return runErr
	}
	return readErr
}

func executionFailure(err error) *output.Error {
	var failure *output.Error
	if errors.As(err, &failure) && failure.Code == "JOB_EXECUTE_FAILED" {
		return failure
	}
	return nil
}

func (writer *logOutput) reportSuccess(ids executionIDs) error {
	if writer.stderrNeedsNewline {
		if _, err := fmt.Fprintln(writer.Err); err != nil {
			return err
		}
	}
	writer.Out = writer.Err
	return writer.Result(ids, fmt.Sprintf("JobInstance %q completed successfully.\n", ids.JobInstanceID))
}
