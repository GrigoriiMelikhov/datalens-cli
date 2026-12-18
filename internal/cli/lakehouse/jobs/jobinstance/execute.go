package jobinstance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const shutdownSignals = "SIGHUP (1), SIGINT (2), SIGUSR1 (10), SIGUSR2 (12) or SIGTERM (15)"

var jobAliasPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var idempotencyKeyPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type executionOverrideFlags struct {
	computeSpecs []string
	arguments    []string
	inputFiles   []string
	outputFiles  []string
	env          []string
}

func NewExecuteCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var request api.ExecuteJobRequest
	var overrides executionOverrideFlags
	command := &cobra.Command{
		Use:   "execute --job-id JOB_ID",
		Short: "Start a run of an existing Lakehouse Job",
		Long: "Start a run using the saved Job configuration and any overrides. " +
			"Read logs, wait for the result and download available output files to the working directory. " +
			"Existing regular files are overwritten without prompting. " +
			"Use --async to return when the JobInstance ID is available without downloading files. " +
			"Ctrl+C stops the local wait without cancelling the run.",
		Example: "  datalens lakehouse jobs execute --job-id JOB_ID\n" +
			"  datalens lakehouse jobs execute --job-id JOB_ID --compute-spec=c2-m8,c4-m16 --arg epochs=5 --arg batch_size=64\n" +
			"  datalens lakehouse jobs execute --job-id JOB_ID --async --output=run.json",
		Args: lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runExecuteJob(cmd, request, overrides, openSession)
		},
	}
	bindLogDirectory(command)
	flags := command.Flags()
	flags.Bool("async", false, "Return the JobInstance and operation IDs without waiting for completion")
	flags.String("output", "", "Write the JobInstance ID and operation ID as JSON to a new file (requires --async)")
	flags.Duration("timeout", 0, "Time limit for the entire command (unlimited by default)")
	flags.StringVar(&request.JobID, "job-id", "", "Job ID (required)")
	flags.StringVar(&request.IdempotencyKey, "idempotency-key", "", "UUID to reuse when retrying the same launch (generated if omitted)")
	flags.StringArrayVar(&overrides.computeSpecs, "compute-spec", nil, "Replace saved compute specifications with an ordered comma-separated list")
	flags.StringArrayVar(&overrides.arguments, "arg", nil, "Override an existing argument as NAME=VALUE (repeatable, last value wins)")
	flags.StringArrayVar(&overrides.inputFiles, "input-file", nil, "Replace a Job input as ALIAS=PATH relative to the working directory (repeatable, last path wins)")
	flags.StringArrayVar(&overrides.outputFiles, "output-file", nil, "Replace a Job output path as ALIAS=PATH (repeatable, first path per alias wins)")
	flags.StringArrayVar(&overrides.env, "env", nil, "Set an environment variable as NAME=VALUE for this run (repeatable, last value wins)")
	flags.String("docker-image", "", "Set the Docker image for this run")
	flags.String("working-storage-gib", "", "Set the extended SSD working storage for this run (10 to 1024 GiB)")
	flags.String("graceful-shutdown-signal", "", "Set the graceful cancellation signal to "+shutdownSignals)
	flags.Duration("graceful-shutdown-timeout", 0, "Wait after the signal, e.g. 30s or 0s (requires --graceful-shutdown-signal)")
	return command
}

func runExecuteJob(
	cmd *cobra.Command,
	request api.ExecuteJobRequest,
	overrides executionOverrideFlags,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	inputs, err := prepareExecutionRequest(cmd, &request, overrides)
	if err != nil {
		return err
	}
	defer inputs.Close()
	file, err := prepareExecutionOutput(cmd)
	if err != nil {
		return err
	}
	if file != nil {
		defer file.discardIfUnwritten()
	}
	session, err := openRunSession(cmd, openSession)
	if err != nil {
		return err
	}
	return session.finishRun(session.startExecution(cmd, request, inputs, file))
}

func (session runSession) startExecution(
	cmd *cobra.Command,
	request api.ExecuteJobRequest,
	inputs *jobs.ExecutionInputs,
	file *executionOutput,
) error {
	if err := session.logs.reportDirectory(cmd.Context()); err != nil {
		return err
	}
	operation, err := executeJob(cmd, session, request, inputs)
	if err != nil {
		return err
	}
	instanceID := operation.JobInstanceID()
	session.Output.ErrorJobInstanceID = instanceID
	if !operation.ValidExecutionResponse() {
		return jobs.InvalidOperationResponse()
	}
	if isAsyncExecution(cmd) || instanceID == "" {
		return reportJobExecution(cmd.Context(), session, operation, file)
	}
	return followExecution(cmd, session, operation)
}

func prepareExecutionRequest(
	cmd *cobra.Command,
	request *api.ExecuteJobRequest,
	flags executionOverrideFlags,
) (*jobs.ExecutionInputs, error) {
	if err := jobs.ValidateID(request.JobID, "--job-id"); err != nil {
		return nil, err
	}
	if cmd.Flags().Changed("idempotency-key") && !idempotencyKeyPattern.MatchString(request.IdempotencyKey) {
		return nil, lakehouse.UsageError("Provide a UUID in 8-4-4-4-12 format for --idempotency-key.")
	}
	overrides, err := flags.parse(cmd)
	if err != nil {
		return nil, err
	}
	inputs, err := flags.prepareInputs(cmd.Context())
	if err != nil {
		return nil, err
	}
	overrides.InputFiles = inputs.Overrides
	if !overrides.IsEmpty() {
		request.Overrides = overrides
	}
	return inputs, nil
}

func (flags executionOverrideFlags) parse(cmd *cobra.Command) (*api.JobOverrides, error) {
	arguments, err := parseJobArguments(flags.arguments)
	if err != nil {
		return nil, err
	}
	outputs, err := parseFileOverrides("--output-file", flags.outputFiles)
	if err != nil {
		return nil, err
	}
	overrides := &api.JobOverrides{Arguments: arguments, OutputFiles: outputs}
	if err := flags.applyResourceOverrides(cmd, overrides); err != nil {
		return nil, err
	}
	if err := flags.applyEnvironmentOverrides(cmd, overrides); err != nil {
		return nil, err
	}
	if err := applyGracefulShutdown(cmd, overrides); err != nil {
		return nil, err
	}
	return overrides, nil
}

func (flags executionOverrideFlags) prepareInputs(ctx context.Context) (*jobs.ExecutionInputs, error) {
	descriptors, err := parseFileOverrides("--input-file", flags.inputFiles)
	if err != nil {
		return nil, err
	}
	// Resolve aliases before opening files so superseded paths need not exist.
	inputs := lastByKey(descriptors, func(file api.FileDescriptor) string { return file.Alias })
	return jobs.PrepareExecutionInputs(ctx, inputs)
}

// Keep the first position of each key and replace its value on subsequent occurrences.
func lastByKey[T any](items []T, key func(T) string) []T {
	positions := make(map[string]int, len(items))
	var result []T
	for _, item := range items {
		name := key(item)
		if index, exists := positions[name]; exists {
			result[index] = item
			continue
		}
		positions[name] = len(result)
		result = append(result, item)
	}
	return result
}

func parseFileOverrides(flag string, values []string) ([]api.FileDescriptor, error) {
	var files []api.FileDescriptor
	for _, pair := range values {
		alias, path, ok := strings.Cut(pair, "=")
		if !ok || !jobAliasPattern.MatchString(alias) || strings.TrimSpace(path) == "" {
			return nil, lakehouse.UsageError("Use " + flag + " ALIAS=PATH with a valid file alias and a nonempty path.")
		}
		files = append(files, api.FileDescriptor{Alias: alias, Path: path})
	}
	return files, nil
}

func (flags executionOverrideFlags) applyResourceOverrides(cmd *cobra.Command, overrides *api.JobOverrides) error {
	specifications, err := parseComputeSpecifications(flags.computeSpecs)
	if err != nil {
		return err
	}
	storage, err := parseWorkingStorage(cmd)
	if err != nil {
		return err
	}
	overrides.ComputeSpecifications = specifications
	overrides.ExtendedWorkingStorage = storage
	return nil
}

func (flags executionOverrideFlags) applyEnvironmentOverrides(cmd *cobra.Command, overrides *api.JobOverrides) error {
	image, err := parseDockerImage(cmd)
	if err != nil {
		return err
	}
	variables, err := parseEnvironmentVariables(flags.env)
	if err != nil {
		return err
	}
	overrides.DockerImageSpec = image
	overrides.EnvironmentVariables = variables
	return nil
}

func parseDockerImage(cmd *cobra.Command) (*api.DockerImageSpec, error) {
	if !cmd.Flags().Changed("docker-image") {
		return nil, nil
	}
	image, _ := cmd.Flags().GetString("docker-image")
	if strings.TrimSpace(image) == "" {
		return nil, lakehouse.UsageError("Provide a nonempty image reference with --docker-image.")
	}
	return &api.DockerImageSpec{ImageURL: image}, nil
}

func parseEnvironmentVariables(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	variables := make(map[string]string, len(values))
	for _, pair := range values {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(name) == "" {
			return nil, lakehouse.UsageError("Use --env NAME=VALUE with a nonempty variable name.")
		}
		variables[name] = value
	}
	return variables, nil
}

func applyGracefulShutdown(cmd *cobra.Command, overrides *api.JobOverrides) error {
	flags := cmd.Flags()
	if !flags.Changed("graceful-shutdown-signal") && !flags.Changed("graceful-shutdown-timeout") {
		return nil
	}
	signal, err := parseShutdownSignal(cmd)
	if err != nil {
		return err
	}
	timeout, err := parseShutdownTimeout(cmd)
	if err != nil {
		return err
	}
	overrides.GracefulShutdown = &api.GracefulShutdown{Signal: signal, Timeout: timeout}
	return nil
}

func parseShutdownSignal(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed("graceful-shutdown-signal") {
		return "", lakehouse.UsageError("--graceful-shutdown-timeout requires --graceful-shutdown-signal.")
	}
	raw, _ := cmd.Flags().GetString("graceful-shutdown-signal")
	switch raw {
	case "SIGHUP", "1":
		return "1", nil
	case "SIGINT", "2":
		return "2", nil
	case "SIGUSR1", "10":
		return "10", nil
	case "SIGUSR2", "12":
		return "12", nil
	case "SIGTERM", "15":
		return "15", nil
	default:
		return "", lakehouse.UsageError("Use --graceful-shutdown-signal with " + shutdownSignals + ".")
	}
}

func parseShutdownTimeout(cmd *cobra.Command) (*api.Duration, error) {
	if !cmd.Flags().Changed("graceful-shutdown-timeout") {
		return nil, nil
	}
	timeout, _ := cmd.Flags().GetDuration("graceful-shutdown-timeout")
	if timeout < 0 {
		return nil, lakehouse.UsageError("--graceful-shutdown-timeout must be nonnegative.")
	}
	return &api.Duration{
		Seconds: int64(timeout / time.Second),
		Nanos:   int32(timeout % time.Second),
	}, nil
}

func parseWorkingStorage(cmd *cobra.Command) (*api.ExtendedWorkingStorage, error) {
	if !cmd.Flags().Changed("working-storage-gib") {
		return nil, nil
	}
	raw, _ := cmd.Flags().GetString("working-storage-gib")
	size, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || size < 10 || size > 1024 {
		return nil, lakehouse.UsageError("Provide an integer from 10 to 1024 with --working-storage-gib.")
	}
	return &api.ExtendedWorkingStorage{Type: "SSD", SizeGB: size}, nil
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
	for _, pair := range values {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || !jobAliasPattern.MatchString(name) || strings.TrimSpace(value) == "" {
			return nil, lakehouse.UsageError("Use --arg NAME=VALUE with a valid argument name and a nonempty value.")
		}
		arguments = append(arguments, api.JobArgument{Name: name, Value: value})
	}
	return lastByKey(arguments, func(arg api.JobArgument) string { return arg.Name }), nil
}

type executionOutput struct {
	file    *os.File
	created os.FileInfo
	saved   bool
}

func prepareExecutionOutput(cmd *cobra.Command) (*executionOutput, error) {
	if !cmd.Flags().Changed("output") {
		return nil, nil
	}
	if !isAsyncExecution(cmd) {
		return nil, lakehouse.UsageError("--output requires --async.")
	}
	path, _ := cmd.Flags().GetString("output")
	if strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) {
		return nil, lakehouse.UsageError("Provide a file path with --output.")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, lakehouse.UsageError(fmt.Sprintf("Cannot create %q. Use a new file in a writable directory.", path))
	}
	created, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &executionOutput{file: file, created: created}, nil
}

func isAsyncExecution(cmd *cobra.Command) bool {
	async, _ := cmd.Flags().GetBool("async")
	return async
}

func (out *executionOutput) discardIfUnwritten() {
	if out.saved {
		return
	}
	path := out.file.Name()
	_ = out.file.Close()
	if out.ownsPath() {
		_ = os.Remove(path)
	}
}

func (out *executionOutput) ownsPath() bool {
	current, err := os.Lstat(out.file.Name())
	return err == nil && os.SameFile(out.created, current)
}

type executionIDs struct {
	JobInstanceID string `json:"jobInstanceId"`
	OperationID   string `json:"operationId"`
}

func executeJob(
	cmd *cobra.Command,
	session runSession,
	request api.ExecuteJobRequest,
	inputs *jobs.ExecutionInputs,
) (api.JobOperation, error) {
	ctx := cmd.Context()
	if request.IdempotencyKey == "" {
		request.IdempotencyKey = jobs.NewIdempotencyKey()
	}
	operation, err := inputs.Submit(ctx, session.Client.Transport, func() (api.JobOperation, error) {
		return session.submitExecution(ctx, request)
	})
	if err != nil {
		return api.JobOperation{}, err
	}
	return waitForInstanceID(cmd, session, operation, request.IdempotencyKey)
}

func (session runSession) submitExecution(ctx context.Context, request api.ExecuteJobRequest) (api.JobOperation, error) {
	return session.polling.RetrySubmission(ctx, func() (api.JobOperation, error) {
		operation, err := session.Client.ExecuteJob(ctx, request)
		if err != nil && (errors.Is(err, context.Cause(ctx)) || submissionOutcomeUnknown(err)) {
			session.Output.ErrorIdempotencyKey = request.IdempotencyKey
		}
		return operation, err
	})
}

func waitForInstanceID(
	cmd *cobra.Command,
	session runSession,
	operation api.JobOperation,
	key string,
) (api.JobOperation, error) {
	id := operation.ID
	if strings.TrimSpace(id) == "" {
		session.Output.ErrorIdempotencyKey = key
		return api.JobOperation{}, jobs.InvalidOperationResponse()
	}
	session.Output.ErrorIdempotencyKey = ""
	session.Output.ErrorOperationID = id
	if shouldWaitForJobInstanceID(operation) {
		message := fmt.Sprintf("Waiting for JobInstance ID (operation %q).", id)
		if err := session.logs.notice(cmd.Context(), message); err != nil {
			return api.JobOperation{}, err
		}
		return session.polling.PollOperation(cmd.Context(), session.Client, id, shouldWaitForJobInstanceID)
	}
	return operation, nil
}

func submissionOutcomeUnknown(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var failure *output.Error
	if !errors.As(err, &failure) || failure.HTTPStatus == http.StatusBadRequest {
		return false
	}
	switch failure.Code {
	case "API_REQUEST_TIMEOUT", "API_UNAVAILABLE", "API_READ_FAILED", "API_INVALID_RESPONSE", "API_RESPONSE_TOO_LARGE":
		return true
	}
	return failure.HTTPStatus == http.StatusRequestTimeout ||
		(failure.HTTPStatus >= http.StatusInternalServerError && failure.HTTPStatus < 600)
}

func shouldWaitForJobInstanceID(operation api.JobOperation) bool {
	return executionPending(operation) && operation.JobInstanceID() == ""
}

func executionPending(operation api.JobOperation) bool {
	return !operation.Done && operation.Error == nil && operation.ValidExecutionResponse()
}

func reportJobExecution(
	ctx context.Context,
	session runSession,
	operation api.JobOperation,
	file *executionOutput,
) error {
	instanceID := operation.JobInstanceID()
	if operation.Error != nil {
		return executionOperationFailure(session.Client, operation)
	}
	if instanceID == "" {
		return jobs.InvalidOperationResponse()
	}
	ids := executionIDs{JobInstanceID: instanceID, OperationID: operation.ID}
	if file != nil {
		if err := file.save(ids); err != nil {
			return err
		}
		return session.logs.writeRunDiagnostics()
	}
	writer := session.logs.Writer
	writer.Out = runStdout{ctx: ctx, out: writer.Out}
	return writer.Result(ids, fmt.Sprintf("Started JobInstance %s (operation ID: %s).\n", instanceID, operation.ID))
}

func (out *executionOutput) save(ids executionIDs) error {
	err := json.NewEncoder(out.file).Encode(ids)
	if err == nil {
		err = out.file.Close()
	}
	if err != nil || !out.ownsPath() {
		return &output.Error{
			Code: "JOB_EXECUTE_OUTPUT_FAILED", ExitCode: 1,
			Message: fmt.Sprintf("JobInstance started, but could not save the IDs to %q.", out.file.Name()),
		}
	}
	out.saved = true
	return nil
}
