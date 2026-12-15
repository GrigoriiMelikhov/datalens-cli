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
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/downloadfiles"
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
	message := fmt.Sprintf("Started JobInstance %q (operation ID: %q).", instanceID, operation.ID)
	if err := session.logs.notice(cmd.Context(), message); err != nil {
		return reader.reportLogFailure(session.Output, session.logs, err)
	}
	runErr := reader.followOperation(cmd, session, &operation)
	if !canDownload(runErr) || operation.Error != nil {
		return runErr
	}
	return session.finishExecution(cmd.Context(), instanceID, operation, runErr)
}

func (session runSession) finishExecution(
	ctx context.Context,
	instanceID string,
	operation api.JobOperation,
	runErr error,
) error {
	links, failed, linkErr := operation.ExecutionFiles()
	downloads, err := session.saveResults(ctx, links, failed, linkErr)
	if err != nil {
		return err
	}
	if runErr != nil {
		return runErr
	}
	result := struct {
		executionIDs
		Downloads *downloadfiles.RunDownloads `json:"downloads,omitempty"`
	}{executionIDs{JobInstanceID: instanceID, OperationID: operation.ID}, downloads}
	return session.logs.reportSuccess(ctx, result, fmt.Sprintf("JobInstance %q completed successfully.", instanceID))
}

func (reader *logReader) setResumeCommand(cmd *cobra.Command, out *output.Writer) {
	if reader.needsResumeCommand || context.Cause(cmd.Context()) != nil {
		profile := reader.profile
		if profile == "" {
			profile, _ = cmd.Flags().GetString("profile")
		}
		dir, _ := cmd.Flags().GetString("log-dir")
		out.ResumeCommand = reader.generateAttachUserCommand(profile, dir)
	}
}

// Build a copyable command using the first offset that has not been fully printed.
func (reader *logReader) generateAttachUserCommand(profile, dir string) string {
	if strings.ContainsFunc(reader.instanceID, unicode.IsControl) || strings.ContainsFunc(profile, unicode.IsControl) {
		return ""
	}
	command := "datalens lakehouse jobs instances attach"
	if profile != "" {
		command += " --profile=" + shellArgument(profile)
	}
	command += fmt.Sprintf(" --job-instance-id=%s --offset=%d", shellArgument(reader.instanceID), reader.offset)
	if dir != "" && !strings.ContainsFunc(dir, unicode.IsControl) {
		command += " --log-dir=" + shellArgument(dir)
	}
	return command
}

var simpleArgument = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

func shellArgument(value string) string {
	if simpleArgument.MatchString(value) {
		return value
	}
	// In a POSIX shell, close the quoted string, escape each apostrophe and reopen it.
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func (reader *logReader) followOperation(
	cmd *cobra.Command,
	session runSession,
	operation *api.JobOperation,
) error {
	if executionPending(*operation) {
		_, err := reader.followRun(cmd, session, func(ctx context.Context) error {
			return waitForExecutionResult(ctx, session, operation)
		})
		return err
	}

	// A known failure needs only the available logs. A successful run can
	// still have late records, so keep following until the final marker.
	writer := session.logs
	runErr := executionResult(session.Client, *operation)
	if runErr != nil && executionFailure(runErr) == nil {
		return reader.reportLogFailure(session.Output, writer, runErr)
	}
	reader.follow = runErr == nil
	readErr := reader.readAndFinish(cmd.Context(), writer)
	err := combineExecutionErrors(&writer.Writer, readErr, runErr)
	return reader.reportLogFailure(session.Output, writer, err)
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
	if err != nil {
		// The root command prints the failure to stderr once.
		_ = writer.files.message(err.Error())
	}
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
	// Close the JSON array before waiting for the run status.
	readErr := reader.readAndFinish(ctx, writer)
	if readErr != nil {
		stop(readErr)
	}
	runErr := <-executionDone
	return combineExecutionErrors(&writer.Writer, readErr, runErr)
}

func (reader *logReader) readAndFinish(ctx context.Context, writer *logOutput) error {
	readErr := reader.read(ctx, writer)
	return writer.finish(ctx, readErr)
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
	operation *api.JobOperation,
) error {
	completed, err := session.polling.PollOperation(ctx, session.Client, operation.ID, executionPending)
	if err != nil {
		return err
	}
	if id := completed.JobInstanceID(); id != "" && id != operation.JobInstanceID() {
		return jobs.InvalidOperationResponse()
	}
	// followRun joins the poller before the caller reads the final response.
	*operation = completed
	return executionResult(session.Client, completed)
}

func executionResult(client api.LakehouseClient, operation api.JobOperation) error {
	if operation.Error != nil {
		return executionOperationFailure(client, operation)
	}
	return checkExecutionResult(operation)
}

func executionOperationFailure(client api.LakehouseClient, operation api.JobOperation) *output.Error {
	status := operation.ExecutionStatus()
	message := "Job execution failed."
	if status == "CANCELLED" {
		message = "Job execution was cancelled."
	}
	failure := jobs.OperationFailure(client, operation.Error, "JOB_EXECUTE_FAILED", message)
	return withFailureStatus(failure, status)
}

func checkExecutionResult(operation api.JobOperation) error {
	if !operation.ValidExecutionResponse() {
		return jobs.InvalidOperationResponse()
	}
	status := operation.ExecutionStatus()
	if status == "CANCELLED" {
		return runFailure(status, "Job execution was cancelled.")
	}
	returnCode, err := operation.ExecutionReturnCode()
	if err != nil {
		return err
	}
	if returnCode != nil && *returnCode != 0 {
		return runFailure(status, fmt.Sprintf("Job program exited with code %d.", *returnCode))
	}
	if status == "ERROR" {
		return runFailure(status, "Job execution failed.")
	}
	return nil
}

func runFailure(status, message string) *output.Error {
	failure := &output.Error{Code: "JOB_EXECUTE_FAILED", Message: message, ExitCode: 1}
	return withFailureStatus(failure, status)
}

func withFailureStatus(failure *output.Error, status string) *output.Error {
	if status == "CANCELLED" || status == "ERROR" {
		failure.JobInstanceStatus = status
	}
	return failure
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

func (writer *logOutput) reportSuccess(
	ctx context.Context,
	result any,
	message string,
) error {
	if err := writer.notice(ctx, message); err != nil {
		return err
	}
	if err := writer.closeFiles(); err != nil {
		return err
	}
	if writer.Format == "json" {
		summary := writer.Writer
		summary.Out = writer.Err
		return summary.Result(result, "")
	}
	return writer.WriteDiagnostics()
}
