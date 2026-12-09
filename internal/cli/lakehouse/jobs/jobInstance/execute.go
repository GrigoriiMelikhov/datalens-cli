package jobinstance

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

var jobArgumentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func NewExecuteCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var jobID string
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
			return runExecuteJob(cmd, jobID, specs, args, openSession)
		},
	}
	flags := command.Flags()
	flags.StringVar(&jobID, "job-id", "", "Job ID (required)")
	flags.StringArrayVar(&specs, "compute-spec", nil, "Replace saved compute specifications with an ordered comma-separated list")
	flags.StringArrayVar(&args, "arg", nil, "Override an existing argument as NAME=VALUE (repeatable, last value wins)")
	return command
}

func runExecuteJob(
	cmd *cobra.Command,
	jobID string,
	specs []string,
	args []string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	request, err := jobExecutionRequest(jobID, specs, args)
	if err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	return executeJob(cmd, session, request)
}

func jobExecutionRequest(
	jobID string,
	specs []string,
	args []string,
) (api.ExecuteJobRequest, error) {
	if err := jobs.ValidateID(jobID, "--job-id"); err != nil {
		return api.ExecuteJobRequest{}, err
	}
	specifications, err := parseComputeSpecifications(specs)
	if err != nil {
		return api.ExecuteJobRequest{}, err
	}
	arguments, err := parseJobArguments(args)
	if err != nil {
		return api.ExecuteJobRequest{}, err
	}
	request := api.ExecuteJobRequest{JobID: jobID}
	if len(specifications) != 0 || len(arguments) != 0 {
		request.Overrides = &api.JobOverrides{
			ComputeSpecifications: specifications,
			Arguments:             arguments,
		}
	}
	return request, nil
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
	request.IdempotencyKey = jobs.NewIdempotencyKey()
	operation, err := jobs.RetrySubmission(ctx, func() (api.JobOperation, error) {
		return session.Client.ExecuteJob(ctx, request)
	})
	if err != nil {
		return err
	}
	id := operation.ID
	if strings.TrimSpace(id) == "" {
		return jobs.InvalidOperationResponse()
	}
	if shouldWaitForJobInstanceID(operation) {
		if session.Output.Format == "text" {
			cmd.PrintErrf("Waiting for JobInstance ID (operation %q).\n", id)
		}
		operation, err = jobs.PollOperation(ctx, session.Client, id, shouldWaitForJobInstanceID)
		if err != nil {
			session.Output.ErrorOperationID = id
			return err
		}
	}
	return reportJobExecution(session, operation)
}

func shouldWaitForJobInstanceID(operation api.JobOperation) bool {
	return !operation.Done && operation.Error == nil && strings.TrimSpace(operation.JobInstanceID()) == ""
}

func reportJobExecution(session lakehouse.Session, operation api.JobOperation) error {
	instanceID := operation.JobInstanceID()
	if operation.Error != nil {
		return &output.Error{
			Code:          "JOB_EXECUTE_FAILED",
			Message:       "Job execution failed.",
			APIMessage:    operation.Error.DisplayMessage(*session.Client.ExplicitToken),
			OperationID:   operation.ID,
			JobInstanceID: strings.TrimSpace(instanceID),
			ExitCode:      1,
		}
	}
	if strings.TrimSpace(instanceID) == "" {
		session.Output.ErrorOperationID = operation.ID
		return jobs.InvalidOperationResponse()
	}
	result := executedJob{JobInstanceID: instanceID, OperationID: operation.ID}
	return session.Output.Result(result, fmt.Sprintf("Started JobInstance %s (operation ID: %s).\n", instanceID, operation.ID))
}
