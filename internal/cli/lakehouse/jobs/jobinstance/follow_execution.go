package jobinstance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func followExecution(
	cmd *cobra.Command,
	session runSession,
	operation api.JobOperation,
) error {
	instanceID := operation.JobInstanceID()
	reader := logReader{
		client: session.Client, instanceID: instanceID,
		profile: session.ProfileName, polling: session.polling,
	}
	defer reader.setResumeCommand(cmd, session.Output)
	if session.Output.Format == "text" {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Started JobInstance %q (operation ID: %q).\n", instanceID, operation.ID); err != nil {
			return err
		}
	}
	writer, err := reader.followRun(cmd, session, func(ctx context.Context) error {
		return waitForExecutionResult(ctx, session, operation)
	})
	if err != nil {
		return err
	}
	ids := executionIDs{JobInstanceID: instanceID, OperationID: operation.ID}
	return writer.reportSuccess(ids, fmt.Sprintf("JobInstance %q completed successfully.\n", instanceID))
}

func (reader *logReader) setResumeCommand(cmd *cobra.Command, out *output.Writer) {
	if reader.needsResumeCommand || context.Cause(cmd.Context()) != nil {
		profile := reader.profile
		if profile == "" {
			profile, _ = cmd.Flags().GetString("profile")
		}
		out.ResumeCommand = reader.generateAttachUserCommand(profile)
	}
}

// Build a copyable command using the first offset that has not been fully printed.
func (reader *logReader) generateAttachUserCommand(profile string) string {
	if strings.ContainsFunc(reader.instanceID, unicode.IsControl) || strings.ContainsFunc(profile, unicode.IsControl) {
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

func (reader *logReader) followRun(
	cmd *cobra.Command,
	session runSession,
	waitForResult func(context.Context) error,
) (*logOutput, error) {
	reader.follow = true
	writer := session.logs
	err := watchExecution(cmd.Context(), reader, writer, waitForResult)
	return writer, reader.reportLogFailure(session.Output, writer, err)
}

func (reader *logReader) reportLogFailure(
	out *output.Writer,
	writer *logOutput,
	err error,
) error {
	out.ErrorWarning = writer.ErrorWarning
	out.ExecutionError = writer.ExecutionError
	reader.needsResumeCommand = !reader.finished && err != nil
	if reader.needsResumeCommand && (executionFailure(err) != nil || writer.ExecutionError != nil) {
		out.ErrorWarning = "Logs may be incomplete. Resume reading to check for late records."
	}
	if errors.Is(err, io.ErrClosedPipe) {
		reader.needsResumeCommand = true
		if out.ExecutionError == nil {
			return &output.Error{Code: "OUTPUT_CLOSED", Message: "The output pipe closed before all logs were written.", ExitCode: 1}
		}
	}
	return err
}

func watchExecution(
	parent context.Context,
	reader *logReader,
	writer *logOutput,
	waitForResult func(context.Context) error,
) error {
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)

	executionDone := reader.startStatusCheck(ctx, stop, waitForResult)
	readErr := reader.read(ctx, writer)
	if writer.Format == "json" {
		// The array belongs to the log stream. Close it before waiting for the run status.
		readErr = writer.finish(ctx, readErr)
	}
	if readErr != nil {
		stop(readErr)
	}
	runErr := <-executionDone
	result := combineExecutionErrors(&writer.Writer, readErr, runErr)
	if writer.Format == "json" {
		return result
	}
	return writer.finish(parent, result)
}

func (reader *logReader) startStatusCheck(
	ctx context.Context,
	stop context.CancelCauseFunc,
	waitForResult func(context.Context) error,
) <-chan error {
	executionDone := make(chan error, 1)
	go func() {
		err := waitForResult(ctx)
		if executionFailure(err) != nil {
			// A failed run may have no final marker. Keep reading until an empty batch.
			reader.runFailed.Store(true)
		} else if err != nil {
			stop(err)
		}
		executionDone <- err
	}()
	return executionDone
}

func waitForExecutionResult(
	ctx context.Context,
	session runSession,
	operation api.JobOperation,
) error {
	if operation.Error == nil && !operation.Done {
		completed, err := session.polling.PollOperation(ctx, session.Client, operation.ID, func(current api.JobOperation) bool {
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
		return jobs.OperationFailure(session.Client, operation.Error, "JOB_EXECUTE_FAILED", "Job execution failed.")
	}
	return checkExecutionResult(operation)
}

func checkExecutionResult(operation api.JobOperation) error {
	if operation.Done && !operation.HasResponse() {
		return jobs.InvalidOperationResponse()
	}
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

func (writer *logOutput) reportSuccess(result any, message string) error {
	if writer.stderrNeedsNewline {
		if _, err := fmt.Fprintln(writer.Err); err != nil {
			return err
		}
	}
	writer.Out = writer.Err
	return writer.Result(result, message)
}
