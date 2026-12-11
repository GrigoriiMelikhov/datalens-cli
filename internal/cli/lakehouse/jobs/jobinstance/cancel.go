package jobinstance

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func cancelCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var instanceID string
	var graceful bool
	cancel := &cobra.Command{
		Use:   "cancel --job-instance-id=JOB_INSTANCE_ID",
		Short: "Request cancellation of a Lakehouse JobInstance",
		Long: "Request cancellation of a Lakehouse JobInstance. The command returns after the API accepts the request. " +
			"Check the original Execute operation for the result or use instances get to see the run status.",
		Example: "  datalens lakehouse jobs instances cancel --job-instance-id=JOB_INSTANCE_ID\n" +
			"  datalens lakehouse jobs instances cancel --job-instance-id=JOB_INSTANCE_ID --graceful",
		Args: lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCancel(cmd, instanceID, graceful, openSession)
		},
	}
	cancel.Flags().StringVar(&instanceID, "job-instance-id", "", "JobInstance ID returned by Execute (required)")
	cancel.Flags().BoolVar(&graceful, "graceful", false, "Use graceful shutdown if configured for this run")
	return cancel
}

func runCancel(
	cmd *cobra.Command,
	instanceID string,
	graceful bool,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := jobs.ValidateID(instanceID, "--job-instance-id"); err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err := session.Client.CancelJobInstance(ctx, instanceID, graceful); err != nil {
		if cancellationAcceptanceUnknown(ctx, err) {
			session.Output.ErrorWarning = fmt.Sprintf(
				"The API may have accepted the cancellation request for JobInstance %q. Check the JobInstance status with instances get "+
					"or inspect the original Execute operation before retrying.",
				instanceID,
			)
		}
		return err
	}
	accepted := fmt.Sprintf("Cancellation request accepted for JobInstance %q.", instanceID)
	session.Output.ErrorWarning = accepted
	return session.Output.Result(struct {
		JobInstanceID string `json:"jobInstanceId"`
		Accepted      bool   `json:"accepted"`
	}{instanceID, true}, accepted+"\n")
}

func cancellationAcceptanceUnknown(ctx context.Context, err error) bool {
	if errors.Is(err, context.Cause(ctx)) {
		return true
	}
	var failure *output.Error
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Code {
	case "API_UNAVAILABLE", "API_READ_FAILED", "API_INVALID_RESPONSE", "API_RESPONSE_TOO_LARGE":
		return true
	}
	return failure.HTTPStatus == http.StatusRequestTimeout || failure.HTTPStatus >= http.StatusInternalServerError
}
