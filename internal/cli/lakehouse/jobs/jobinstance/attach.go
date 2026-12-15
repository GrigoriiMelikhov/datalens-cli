package jobinstance

import (
	"context"
	"errors"
	"fmt"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func attachCommand(
	openSession func(*cobra.Command) (lakehouse.Session, error),
	out *output.Writer,
) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attach --job-instance-id=JOB_INSTANCE_ID",
		Short: "Follow logs and report the status of an existing Lakehouse JobInstance",
		Long: "Read logs from the beginning or the specified offset and wait for the run's result. " +
			"Ctrl+C stops local reading without cancelling the run and prints a command to resume.",
		Example: "  datalens lakehouse jobs instances attach --job-instance-id=JOB_INSTANCE_ID\n" +
			"  datalens lakehouse jobs instances attach --job-instance-id=JOB_INSTANCE_ID --offset=43",
	}
	bindLogFlags(cmd, func(cmd *cobra.Command, reader *logReader) error {
		out.ErrorJobInstanceID = reader.instanceID
		defer reader.setResumeCommand(cmd, out)
		session, err := openRunSession(cmd, openSession)
		reader.profile = session.ProfileName
		if err != nil {
			reader.needsResumeCommand = errors.Is(err, context.DeadlineExceeded)
			return err
		}
		defer session.logs.closeFiles()
		reader.polling = session.polling
		reader.client = session.Client
		return runAttach(cmd, session, reader)
	})
	return cmd
}

func runAttach(
	cmd *cobra.Command,
	session runSession,
	reader *logReader,
) error {
	if err := session.logs.notice(cmd.Context(), fmt.Sprintf("Following JobInstance %q.", reader.instanceID)); err != nil {
		return reader.reportLogFailure(session.Output, session.logs, err)
	}
	writer, err := reader.followRun(cmd, session, reader.waitForInstance)
	if err != nil {
		return err
	}
	result := struct {
		JobInstanceID string `json:"jobInstanceId"`
		Status        string `json:"status"`
	}{reader.instanceID, "SUCCESS"}
	return writer.reportSuccess(cmd.Context(), result, fmt.Sprintf("JobInstance %q finished with status SUCCESS.", reader.instanceID))
}

func (reader *logReader) waitForInstance(ctx context.Context) error {
	for {
		state, err := reader.instanceState(ctx)
		if err != nil {
			return err
		}
		switch state.Status {
		case "SUCCESS":
			return nil
		case "ERROR", "CANCELLED":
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
