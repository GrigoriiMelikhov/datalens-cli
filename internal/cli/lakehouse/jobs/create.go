package jobs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const (
	maxJobYAMLSize     = 32 << 10
	jobRequestInterval = time.Second
	maxJobRetryDelay   = 10 * time.Second
)

func createJobCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var request api.CreateJobRequest
	var configPath string
	create := &cobra.Command{
		Use:     "create --config FILE --collection-id COLLECTION_ID --cloud-environment-id CLOUD_ENVIRONMENT_ID --name NAME",
		Short:   "Create a Lakehouse Job from YAML",
		Long:    "Create a Job and wait for its result. File paths in the YAML resolve from the YAML file's directory.",
		Example: "  datalens lakehouse jobs create --config job.yaml --collection-id COLLECTION_ID --cloud-environment-id CLOUD_ENVIRONMENT_ID --name \"Example Job\"",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCreateJob(cmd, request, configPath, openSession)
		},
	}
	flags := create.Flags()
	flags.StringVar(&configPath, "config", "", "Path to the Job YAML file (required)")
	flags.StringVar(&request.CollectionID, "collection-id", "", "Collection ID (required)")
	flags.StringVar(&request.CloudEnvironmentID, "cloud-environment-id", "", "Cloud environment ID (required)")
	flags.StringVar(&request.Name, "name", "", "Job name (required)")
	flags.StringVar(&request.Description, "description", "", "Optional Job description")
	flags.Duration("timeout", 10*time.Minute, "Time limit for authentication, uploads, and Job creation")
	return create
}

func runCreateJob(
	cmd *cobra.Command,
	request api.CreateJobRequest,
	configPath string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if strings.TrimSpace(configPath) == "" || request.RequiredFieldsAreEmpty() {
		return lakehouse.UsageError("Provide nonempty --config, --collection-id, --cloud-environment-id and --name. See 'datalens lakehouse jobs create --help'.")
	}
	yamlConfig, err := readJobYAML(configPath)
	if err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	request.YAMLConfig = yamlConfig
	rootPath, _ := filepath.Split(configPath)
	if rootPath == "" {
		rootPath = "."
	}
	return createJob(cmd, session, request, rootPath)
}

func readJobYAML(filename string) (string, error) {
	info, err := os.Stat(filename)
	if err != nil || !info.Mode().IsRegular() {
		return "", lakehouse.UsageError("Provide a readable regular YAML configuration file.")
	}
	file, err := os.Open(filename)
	if err != nil {
		return "", lakehouse.UsageError("Cannot open the YAML configuration file.")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxJobYAMLSize+1))
	if err != nil {
		return "", lakehouse.UsageError("Cannot read the YAML configuration file.")
	}
	if len(data) > maxJobYAMLSize || !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
		return "", lakehouse.UsageError("Provide a nonempty UTF-8 YAML configuration of at most 32 KiB.")
	}
	return string(data), nil
}

func createJob(
	cmd *cobra.Command,
	session lakehouse.Session,
	request api.CreateJobRequest,
	base string,
) error {
	ctx := cmd.Context()
	declarations, err := session.Client.ParseJobConfig(ctx, request.YAMLConfig)
	if err != nil {
		return err
	}
	files, err := prepareJobFiles(ctx, base, declarations)
	if err != nil {
		return err
	}
	defer files.close()
	if len(files.byHash) != 0 {
		request.FilesMetadata = &files.metadata
	}
	operation, err := submitJob(ctx, session.Client, request, files)
	if err != nil {
		return err
	}
	operationID := strings.TrimSpace(operation.ID)
	if operationID != "" && !operation.Done && session.Output.Format == "text" {
		cmd.PrintErrf("Waiting for Job creation (operation %q).\n", operationID)
	}
	result, err := waitForJob(ctx, session.Client, operation)
	if err != nil {
		session.Output.ErrorOperationID = operationID
		return err
	}
	return session.Output.Result(result, fmt.Sprintf("Created Job %s.\n", result.JobID))
}

func submitJob(
	ctx context.Context,
	client api.LakehouseClient,
	request api.CreateJobRequest,
	files *preparedJobFiles,
) (api.JobOperation, error) {
	request.IdempotencyKey = newJobCreationKey()
	operation, err := createJobWithRetry(ctx, client, request)
	var pending *api.UploadsRequired
	if !errors.As(err, &pending) {
		return operation, err
	}
	if err := files.upload(ctx, client.Transport, pending.FileUploads); err != nil {
		return api.JobOperation{}, err
	}
	operation, err = createJobWithRetry(ctx, client, request)
	if errors.As(err, &pending) {
		return api.JobOperation{}, &output.Error{
			Code: "JOB_UPLOADS_STILL_REQUIRED", Message: "Lakehouse still requires files after upload. Retry Job creation.", ExitCode: 1,
		}
	}
	return operation, err
}

func createJobWithRetry(
	ctx context.Context,
	client api.LakehouseClient,
	request api.CreateJobRequest,
) (api.JobOperation, error) {
	delay := jobRequestInterval
	for {
		operation, err := client.CreateJob(ctx, request)
		if err == nil || cannotRetryJobRequest(err) {
			return operation, err
		}
		if err := waitForJobRequest(ctx, delay); err != nil {
			return api.JobOperation{}, err
		}
		delay = min(delay*2, maxJobRetryDelay)
	}
}

func newJobCreationKey() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

type createdJob struct {
	JobID       string `json:"jobId"`
	OperationID string `json:"operationId"`
}

func waitForJob(ctx context.Context, client api.LakehouseClient, operation api.JobOperation) (createdJob, error) {
	id := operation.ID
	if strings.TrimSpace(id) == "" {
		return createdJob{}, badJobOperation()
	}
	if !operation.Done {
		var err error
		operation, err = pollJobOperation(ctx, client, id, func(operation api.JobOperation) bool {
			return !operation.Done
		})
		if err != nil {
			return createdJob{}, err
		}
	}
	if operation.Error != nil {
		return createdJob{}, &output.Error{
			Code:       "JOB_CREATE_FAILED",
			Message:    "Job creation failed.",
			APIMessage: operation.Error.DisplayMessage(*client.ExplicitToken),
			ExitCode:   1,
		}
	}
	if strings.TrimSpace(operation.Response.ID) == "" {
		return createdJob{}, badJobOperation()
	}
	return createdJob{JobID: operation.Response.ID, OperationID: id}, nil
}

func pollJobOperation(
	ctx context.Context,
	client api.LakehouseClient,
	operationID string,
	shouldContinue func(api.JobOperation) bool,
) (api.JobOperation, error) {
	delay := jobRequestInterval
	for {
		if err := waitForJobRequest(ctx, delay); err != nil {
			return api.JobOperation{}, err
		}
		operation, err := client.GetOperation(ctx, operationID)
		if err != nil {
			if cannotRetryJobRequest(err) {
				return api.JobOperation{}, err
			}
			delay = min(delay*2, maxJobRetryDelay)
			continue
		}
		if operation.ID != operationID {
			return api.JobOperation{}, badJobOperation()
		}
		if shouldContinue(operation) {
			delay = jobRequestInterval
			continue
		}
		return operation, nil
	}
}

func waitForJobRequest(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	return context.Cause(ctx)
}

func cannotRetryJobRequest(err error) bool {
	var failure *output.Error
	if !errors.As(err, &failure) {
		return true
	}
	return !(failure.Code == "API_UNAVAILABLE" || failure.Code == "API_READ_FAILED" ||
		failure.HTTPStatus == http.StatusTooManyRequests ||
		(failure.HTTPStatus >= http.StatusInternalServerError && failure.HTTPStatus < 600))
}

func badJobOperation() error {
	return &output.Error{Code: "API_INVALID_RESPONSE", Message: "Invalid Lakehouse Job operation response.", ExitCode: 1}
}
