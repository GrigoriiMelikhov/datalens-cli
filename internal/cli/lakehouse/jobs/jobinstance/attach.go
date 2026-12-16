package jobinstance

import (
	"context"
	"errors"
	"fmt"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/downloadfiles"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func attachCommand(
	openSession func(*cobra.Command) (lakehouse.Session, error),
	out *output.Writer,
) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attach --job-instance-id=JOB_INSTANCE_ID",
		Short: "Follow logs and download results of an existing Lakehouse JobInstance",
		Long: "Read logs from the beginning or the specified offset. " +
			"When the run finishes, download available output files to the working directory. " +
			"Existing regular files are overwritten without prompting. Use instances logs to read logs without downloading files. " +
			"Ctrl+C stops local reading without cancelling the run and prints a command to resume.",
		Example: "  datalens lakehouse jobs instances attach --job-instance-id=JOB_INSTANCE_ID\n" +
			"  datalens lakehouse jobs instances attach --job-instance-id=JOB_INSTANCE_ID --offset=43",
	}
	bindLogFlags(cmd, func(cmd *cobra.Command, reader *logReader) error {
		out.ErrorJobInstanceID = reader.instanceID
		session, err := openRunSession(cmd, openSession)
		reader.profile = session.ProfileName
		if err != nil {
			reader.needsResumeCommand = errors.Is(err, context.DeadlineExceeded)
			reader.setResumeCommand(cmd, out)
			return err
		}
		reader.polling = session.polling
		reader.client = session.Client
		runErr := runAttach(cmd, session, reader)
		reader.setResumeCommand(cmd, out)
		return session.finishRun(runErr)
	})
	return cmd
}

func runAttach(
	cmd *cobra.Command,
	session runSession,
	reader *logReader,
) error {
	if err := session.logs.reportDirectory(cmd.Context()); err != nil {
		return reader.reportLogFailure(session.Output, session.logs, err)
	}
	if err := session.logs.notice(cmd.Context(), fmt.Sprintf("Following JobInstance %q.", reader.instanceID)); err != nil {
		return reader.reportLogFailure(session.Output, session.logs, err)
	}
	var outputs api.JobInstanceOutputs
	runErr := reader.followRun(cmd, session, func(ctx context.Context) error {
		return reader.waitForInstance(ctx, &outputs)
	})
	if !canDownload(runErr) {
		return runErr
	}
	return session.finishAttach(cmd.Context(), reader.instanceID, outputs, runErr)
}

func (session runSession) finishAttach(
	ctx context.Context,
	instanceID string,
	outputs api.JobInstanceOutputs,
	runErr error,
) error {
	links, linkErr := session.downloadLinks(ctx, outputs)
	downloads, err := session.saveResults(ctx, links, outputs.FailedFileCount, errors.Join(outputs.DecodeErr, linkErr))
	if failure := session.resultError(runErr, err); failure != nil {
		return failure
	}
	result := struct {
		JobInstanceID string                      `json:"jobInstanceId"`
		Status        string                      `json:"status"`
		Downloads     *downloadfiles.RunDownloads `json:"downloads,omitempty"`
	}{instanceID, "SUCCESS", downloads}
	return session.logs.reportSuccess(ctx, result, fmt.Sprintf("JobInstance %q finished with status SUCCESS.", instanceID))
}

func (session runSession) downloadLinks(ctx context.Context, outputs api.JobInstanceOutputs) ([]api.JobFileDownloadLink, error) {
	if !outputs.HasFiles() {
		return nil, nil
	}
	return jobs.RetryRead(ctx, session.polling, func() ([]api.JobFileDownloadLink, error) {
		return outputs.DownloadLinks(ctx, session.Client)
	})
}

func (reader *logReader) waitForInstance(ctx context.Context, outputs *api.JobInstanceOutputs) error {
	for {
		state, err := reader.instanceState(ctx)
		if err != nil {
			return err
		}
		if state.IsTerminal() {
			*outputs = state.Outputs
			if state.Status == "SUCCESS" {
				return nil
			}
			failure := runFailure(state.Status, fmt.Sprintf("JobInstance finished with status %s.", state.Status))
			failure.APIMessage = state.StatusDetails
			return failure
		}
		if err := jobs.WaitForNextRead(ctx, jobs.RunPollInterval); err != nil {
			return err
		}
	}
}

func (reader *logReader) instanceState(ctx context.Context) (api.JobInstanceState, error) {
	return jobs.RetryRead(ctx, reader.polling, func() (api.JobInstanceState, error) {
		return reader.client.GetJobInstanceState(ctx, reader.instanceID)
	})
}
