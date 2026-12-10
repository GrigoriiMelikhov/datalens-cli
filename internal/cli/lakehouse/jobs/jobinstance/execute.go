package jobinstance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

var jobArgumentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var idempotencyKeyPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func NewExecuteCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var request api.ExecuteJobRequest
	var specs, args []string
	command := &cobra.Command{
		Use:   "execute --job-id JOB_ID",
		Short: "Start a run of an existing Lakehouse Job",
		Long: "Start a run using the saved Job configuration and any overrides. " +
			"The command returns when the JobInstance ID is available.",
		Example: "  datalens lakehouse jobs execute --job-id JOB_ID\n" +
			"  datalens lakehouse jobs execute --job-id JOB_ID --compute-spec=c2-m8,c4-m16 --arg epochs=5 --arg batch_size=64",
		Args: lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runExecuteJob(cmd, request, specs, args, openSession)
		},
	}
	flags := command.Flags()
	flags.StringVar(&request.JobID, "job-id", "", "Job ID (required)")
	flags.StringVar(&request.IdempotencyKey, "idempotency-key", "", "UUID to reuse when retrying the same launch (generated if omitted)")
	flags.StringArrayVar(&specs, "compute-spec", nil, "Replace saved compute specifications with an ordered comma-separated list")
	flags.StringArrayVar(&args, "arg", nil, "Override an existing argument as NAME=VALUE (repeatable, last value wins)")
	return command
}

func runExecuteJob(
	cmd *cobra.Command,
	request api.ExecuteJobRequest,
	specs []string,
	args []string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := jobs.ValidateID(request.JobID, "--job-id"); err != nil {
		return err
	}
	if cmd.Flags().Changed("idempotency-key") && !idempotencyKeyPattern.MatchString(request.IdempotencyKey) {
		return lakehouse.UsageError("Provide a UUID in 8-4-4-4-12 format for --idempotency-key.")
	}
	overrides, err := jobExecutionOverrides(specs, args)
	if err != nil {
		return err
	}
	request.Overrides = overrides
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	return executeJob(cmd, session, request)
}

func jobExecutionOverrides(specs, args []string) (*api.JobOverrides, error) {
	specifications, err := parseComputeSpecifications(specs)
	if err != nil {
		return nil, err
	}
	arguments, err := parseJobArguments(args)
	if err != nil {
		return nil, err
	}
	if len(specifications) == 0 && len(arguments) == 0 {
		return nil, nil
	}
	return &api.JobOverrides{
		ComputeSpecifications: specifications,
		Arguments:             arguments,
	}, nil
}

func parseComputeSpecifications(values []string) ([]string, error) {
	var specifications []string
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			specification := strings.TrimSpace(item)
			if specification == "" {
				return nil, lakehouse.UsageError("Use --compute-spec with a comma-separated list of nonempty specifications.")
			}
			specifications = append(specifications, specification)
		}
	}
	return specifications, nil
}

func parseJobArguments(values []string) ([]api.JobArgument, error) {
	var arguments []api.JobArgument
	positions := make(map[string]int, len(values))
	for _, pair := range values {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || !jobArgumentName.MatchString(name) || strings.TrimSpace(value) == "" {
			return nil, lakehouse.UsageError("Use --arg NAME=VALUE with a valid argument name and a nonempty value.")
		}
		if position, exists := positions[name]; exists {
			arguments[position].Value = value
			continue
		}
		positions[name] = len(arguments)
		arguments = append(arguments, api.JobArgument{Name: name, Value: value})
	}
	return arguments, nil
}

type executedJob struct {
	JobInstanceID string `json:"jobInstanceId"`
	OperationID   string `json:"operationId"`
}

func executeJob(
	cmd *cobra.Command,
	session lakehouse.Session,
	request api.ExecuteJobRequest,
) error {
	ctx := cmd.Context()
	if request.IdempotencyKey == "" {
		request.IdempotencyKey = jobs.NewIdempotencyKey()
	}
	operation, err := jobs.RetrySubmission(ctx, func() (api.JobOperation, error) {
		if cause := context.Cause(ctx); cause != nil {
			return api.JobOperation{}, cause
		}
		operation, err := session.Client.ExecuteJob(ctx, request)
		if err != nil && (errors.Is(err, context.Cause(ctx)) || submissionOutcomeUnknown(err)) {
			session.Output.ErrorIdempotencyKey = request.IdempotencyKey
		}
		return operation, err
	})
	if err != nil {
		return err
	}
	id := operation.ID
	if strings.TrimSpace(id) == "" {
		session.Output.ErrorIdempotencyKey = request.IdempotencyKey
		return jobs.InvalidOperationResponse()
	}
	session.Output.ErrorIdempotencyKey = ""
	session.Output.ErrorOperationID = id
	if shouldWaitForJobInstanceID(operation) {
		if session.Output.Format == "text" {
			cmd.PrintErrf("Waiting for JobInstance ID (operation %q).\n", id)
		}
		operation, err = jobs.PollOperation(ctx, session.Client, id, shouldWaitForJobInstanceID)
		if err != nil {
			return err
		}
	}
	return reportJobExecution(session, operation)
}

func submissionOutcomeUnknown(err error) bool {
	var failure *output.Error
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Code {
	case "API_UNAVAILABLE", "API_READ_FAILED", "API_INVALID_RESPONSE", "API_RESPONSE_TOO_LARGE":
		return true
	}
	return failure.HTTPStatus == http.StatusRequestTimeout ||
		(failure.HTTPStatus >= http.StatusInternalServerError && failure.HTTPStatus < 600)
}

func shouldWaitForJobInstanceID(operation api.JobOperation) bool {
	return !operation.Done && operation.Error == nil && operation.JobInstanceID() == ""
}

func reportJobExecution(session lakehouse.Session, operation api.JobOperation) error {
	instanceID := operation.JobInstanceID()
	if operation.Error != nil {
		return &output.Error{
			Code:               "JOB_EXECUTE_FAILED",
			Message:            "Job execution failed.",
			APIMessage:         operation.Error.DisplayMessage(*session.Client.ExplicitToken),
			OperationID:        operation.ID,
			JobInstanceID:      instanceID,
			OperationErrorCode: operation.Error.Code,
			ExitCode:           1,
		}
	}
	if instanceID == "" {
		return jobs.InvalidOperationResponse()
	}
	result := executedJob{JobInstanceID: instanceID, OperationID: operation.ID}
	return session.Output.Result(result, fmt.Sprintf("Started JobInstance %s (operation ID: %s).\n", instanceID, operation.ID))
}
