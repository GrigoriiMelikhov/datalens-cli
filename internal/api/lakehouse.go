package api

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

type LakehouseClient struct {
	Profile        config.Profile
	ExplicitToken  *string
	LookupEnv      func(string) string
	HelperStderr   io.Writer
	Transport      http.RoundTripper
	RequestTimeout time.Duration
}

// WithResolvedToken returns a client that reuses the selected token for the current command.
func (client LakehouseClient) WithResolvedToken(ctx context.Context) (LakehouseClient, error) {
	profile, err := normalizeRPCProfile(client.Profile)
	if err != nil {
		return LakehouseClient{}, err
	}
	token, err := ResolveToken(ctx, client.Transport, client.ExplicitToken, profile, client.LookupEnv, client.HelperStderr)
	if err != nil {
		return LakehouseClient{}, err
	}
	client.Profile = profile
	client.ExplicitToken = &token
	return client, nil
}

type FileDeclaration struct {
	Path string `json:"path"`
}

type JobFileDeclarations struct {
	InputFiles   []FileDeclaration `json:"inputFiles"`
	LocalModules []FileDeclaration `json:"localModules"`
}

func (declarations JobFileDeclarations) IsEmpty() bool {
	return len(declarations.InputFiles) == 0 && len(declarations.LocalModules) == 0
}

type JobFileMetadata struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"sizeBytes,string"`
}

type JobFilesMetadata struct {
	InputFiles   []JobFileMetadata `json:"inputFiles,omitempty"`
	LocalModules []JobFileMetadata `json:"localModules,omitempty"`
}

type CreateJobRequest struct {
	IdempotencyKey     string            `json:"idempotencyKey,omitempty"`
	CollectionID       string            `json:"collectionId"`
	CloudEnvironmentID string            `json:"cloudEnvironmentId"`
	Name               string            `json:"name"`
	Description        string            `json:"description,omitempty"`
	YAMLConfig         string            `json:"yamlConfig"`
	FilesMetadata      *JobFilesMetadata `json:"filesMetadata,omitempty"`
}

// RequiredFieldsAreEmpty reports whether any required flag-backed request field is blank.
func (request CreateJobRequest) RequiredFieldsAreEmpty() bool {
	return strings.TrimSpace(request.CollectionID) == "" ||
		strings.TrimSpace(request.CloudEnvironmentID) == "" ||
		strings.TrimSpace(request.Name) == ""
}

type FileUpload struct {
	SHA256          string            `json:"sha256"`
	PresignedURL    string            `json:"presignedUrl"`
	RequiredHeaders map[string]string `json:"requiredHeaders"`
}

type UploadsRequired struct {
	FileUploads []FileUpload `json:"fileUploads"`
}

func (*UploadsRequired) Error() string {
	return "Lakehouse requires file uploads before accepting the request."
}

type ExecuteJobRequest struct {
	IdempotencyKey string        `json:"idempotencyKey,omitempty"`
	JobID          string        `json:"jobId"`
	Overrides      *JobOverrides `json:"overrides,omitempty"`
}

type JobOverrides struct {
	ComputeSpecifications  []string                `json:"computeSpecifications,omitempty"`
	Arguments              []JobArgument           `json:"arguments,omitempty"`
	InputFiles             []InputFileOverride     `json:"inputFiles,omitempty"`
	OutputFiles            []FileDescriptor        `json:"outputFiles,omitempty"`
	EnvironmentVariables   map[string]string       `json:"environmentVariables,omitempty"`
	DockerImageSpec        *DockerImageSpec        `json:"dockerImageSpec,omitempty"`
	ExtendedWorkingStorage *ExtendedWorkingStorage `json:"extendedWorkingStorage,omitempty"`
	GracefulShutdown       *GracefulShutdown       `json:"gracefulShutdownParameters,omitempty"`
}

func (overrides JobOverrides) IsEmpty() bool {
	return len(overrides.ComputeSpecifications) == 0 &&
		len(overrides.Arguments) == 0 &&
		len(overrides.InputFiles) == 0 &&
		len(overrides.OutputFiles) == 0 &&
		len(overrides.EnvironmentVariables) == 0 &&
		overrides.DockerImageSpec == nil &&
		overrides.ExtendedWorkingStorage == nil &&
		overrides.GracefulShutdown == nil
}

type InputFileOverride struct {
	FileDescriptor FileDescriptor `json:"fileDescriptor"`
	SHA256         string         `json:"sha256"`
	SizeBytes      int64          `json:"sizeBytes,string"`
}

type DockerImageSpec struct {
	ImageURL string `json:"imageUrl"`
}

type ExtendedWorkingStorage struct {
	Type   string `json:"type"`
	SizeGB uint64 `json:"sizeGb,string"`
}

type GracefulShutdown struct {
	Signal  string    `json:"signal"`
	Timeout *Duration `json:"timeout,omitempty"`
}

type Duration struct {
	Seconds int64 `json:"seconds,string"`
	Nanos   int32 `json:"nanos,omitempty"`
}

type JobArgument struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type JobOperation struct {
	ID       string          `json:"id"`
	Done     bool            `json:"done"`
	Error    *OperationError `json:"error"`
	Metadata json.RawMessage `json:"metadata"`
	Response json.RawMessage `json:"response"`
}

// CreatedJobID reads the Job ID from the Create operation response.
func (operation JobOperation) CreatedJobID() string {
	var payload struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(operation.Response, &payload); err != nil {
		return ""
	}
	return payload.ID
}

// JobInstanceID reads the instance ID from the CPL ExecuteJobMetadata payload.
func (operation JobOperation) JobInstanceID() string {
	var id string
	if json.Unmarshal(operation.executionMetadata().ID, &id) != nil {
		return ""
	}
	return strings.TrimSpace(id)
}

type executionMetadata struct {
	ID     json.RawMessage `json:"id"`
	Status json.RawMessage `json:"status"`
}

func (operation JobOperation) executionMetadata() executionMetadata {
	var payload struct {
		Metadata executionMetadata `json:"metadata"`
	}
	if json.Unmarshal(operation.Metadata, &payload) != nil {
		return executionMetadata{}
	}
	return payload.Metadata
}

func (operation JobOperation) ExecutionStatus() string {
	raw := operation.executionMetadata().Status
	if raw == nil {
		// The operation can complete without any status metadata.
		return "STATUS_UNSPECIFIED"
	}
	var status string
	if json.Unmarshal(raw, &status) != nil {
		return ""
	}
	return status
}

func (operation JobOperation) ValidExecutionResponse() bool {
	if operation.Error != nil {
		return true
	}
	if operation.Done && jsontext.Value(operation.Response).Kind() != '{' {
		return false
	}
	return knownJobInstanceStatus(operation.ExecutionStatus())
}

func knownJobInstanceStatus(status string) bool {
	switch status {
	case "STATUS_UNSPECIFIED", "CREATED", "PREPARING", "EXECUTING", "UPLOADING_OUTPUT",
		"CANCELLING", "SUCCESS", "ERROR", "CANCELLED":
		return true
	default:
		return false
	}
}

// ExecutionReturnCode is optional, for example when the program never started.
func (operation JobOperation) ExecutionReturnCode() (*int32, error) {
	var response struct {
		ReturnCode *int32 `json:"returnCode"`
	}
	if len(operation.Response) != 0 && json.Unmarshal(operation.Response, &response) != nil {
		return nil, invalidLakehouseResponse("getLakehouseOperation")
	}
	return response.ReturnCode, nil
}

type OperationError struct {
	Code    *int   `json:"code"`
	Message string `json:"message"`
}

func (failure OperationError) DisplayMessage(credential string) string {
	return safeErrorMessage(failure.Message, credential)
}

func (client LakehouseClient) ParseJobConfig(ctx context.Context, yamlConfig string) (JobFileDeclarations, error) {
	request := struct {
		YAMLConfig string `json:"yamlConfig"`
	}{YAMLConfig: yamlConfig}
	var result JobFileDeclarations
	err := client.request(ctx, "parseLakehouseJobConfig", request, &result)
	return result, err
}

func (client LakehouseClient) CreateJob(
	ctx context.Context,
	request CreateJobRequest,
) (JobOperation, error) {
	return client.requestOperation(ctx, "createLakehouseJob", request)
}

func (client LakehouseClient) callWithUploads(
	ctx context.Context,
	action string,
	payload json.RawMessage,
	detailType string,
) (json.RawMessage, error) {
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	rpcRequest, token, err := newRPCRequest(
		requestCtx, client.Transport, client.Profile, action, payload,
		client.ExplicitToken, client.LookupEnv, client.HelperStderr,
	)
	if err != nil {
		return nil, err
	}
	response, err := sendRPCRequest(client.Transport, rpcRequest)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusBadRequest {
		return nil, readJobBadRequest(ctx, response, cancelRequest, token, detailType)
	}
	return readRPCResponse(ctx, response, cancelRequest, token)
}

func readJobBadRequest(
	ctx context.Context,
	response *http.Response,
	cancelRequest context.CancelFunc,
	token string,
	detailType string,
) error {
	const maxUploadRequirementsSize = 16 << 20
	failure := rpcHTTPError(response.StatusCode)
	setHTTPErrorMetadata(response, token, failure)
	if response.ContentLength > maxUploadRequirementsSize {
		return failure
	}
	data, err := readUploadRequirementsBody(response.Body, maxUploadRequirementsSize, cancelRequest)
	if cause := httpErrorReadCause(ctx, failure); cause != nil {
		return cause
	}
	if err != nil || len(data) > maxUploadRequirementsSize {
		return failure
	}
	if uploadError := decodeUploadRequirements(data, detailType); uploadError != nil {
		if invalid, ok := uploadError.(*output.Error); ok {
			decodeHTTPErrorDetails(data, token, failure)
			invalid.HTTPStatus = failure.HTTPStatus
			invalid.RequestID = failure.RequestID
		}
		return uploadError
	}
	decodeHTTPErrorDetails(data, token, failure)
	return failure
}

const uploadRequirementsIdleTimeout = time.Second

func readUploadRequirementsBody(
	body io.Reader,
	limit int64,
	cancelRequest context.CancelFunc,
) ([]byte, error) {
	timer := time.AfterFunc(uploadRequirementsIdleTimeout, cancelRequest)
	defer timer.Stop()
	reader := uploadRequirementsReader{body: body, timer: timer}
	return io.ReadAll(io.LimitReader(reader, limit+1))
}

type uploadRequirementsReader struct {
	body  io.Reader
	timer *time.Timer
}

func (reader uploadRequirementsReader) Read(buffer []byte) (int, error) {
	count, err := reader.body.Read(buffer)
	// Extend the read deadline on progress only while the idle timer is still active.
	if count > 0 && reader.timer.Stop() {
		reader.timer.Reset(uploadRequirementsIdleTimeout)
	}
	return count, err
}

const (
	fileUploadsRequiredTypeURL      = "type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.FileUploadsRequired"
	missingFilesForExecutionTypeURL = "type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.MissingFilesForExecution"
)

func uploadDetailType(request any) string {
	switch req := request.(type) {
	case CreateJobRequest:
		return fileUploadsRequiredTypeURL
	case ExecuteJobRequest:
		if req.Overrides != nil && len(req.Overrides.InputFiles) > 0 {
			return missingFilesForExecutionTypeURL
		}
	}
	return ""
}

func decodeUploadRequirements(data []byte, detailType string) error {
	var body struct {
		ErrorDetails struct {
			TypedDetails []json.RawMessage `json:"details"`
		} `json:"details"`
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &body) != nil {
		return nil
	}
	for _, raw := range body.ErrorDetails.TypedDetails {
		var detail struct {
			TypeURL string `json:"@type"`
		}
		if json.Unmarshal(raw, &detail) != nil || detail.TypeURL != detailType {
			continue
		}
		return decodeFileUploads(raw, detailType)
	}
	return nil
}

func decodeFileUploads(raw json.RawMessage, detailType string) error {
	var requirements UploadsRequired
	if detailType == missingFilesForExecutionTypeURL {
		var missing struct {
			Files []FileUpload `json:"files"`
		}
		if err := json.Unmarshal(raw, &missing); err != nil {
			return invalidLakehouseResponse("execution file upload instructions")
		}
		requirements.FileUploads = missing.Files
	} else if err := json.Unmarshal(raw, &requirements); err != nil {
		return invalidLakehouseResponse("file upload instructions")
	}
	if len(requirements.FileUploads) == 0 {
		return invalidLakehouseResponse("file upload instructions")
	}
	return &requirements
}

type ListJobsRequest struct {
	CollectionID string `json:"collectionId"`
	PageSize     int    `json:"pageSize,omitempty,string"`
	PageToken    string `json:"pageToken,omitempty"`
}

type ListJobsResponse struct {
	Jobs          []json.RawMessage `json:"jobs"`
	NextPageToken string            `json:"nextPageToken"`
}

func (client LakehouseClient) GetJob(ctx context.Context, id string) (json.RawMessage, error) {
	request := struct {
		JobID string `json:"jobId"`
	}{JobID: id}
	var result json.RawMessage
	err := client.request(ctx, "getLakehouseJob", request, &result)
	return result, err
}

func (client LakehouseClient) ListJobs(ctx context.Context, request ListJobsRequest) (ListJobsResponse, error) {
	var result ListJobsResponse
	if err := client.request(ctx, "listLakehouseJobs", request, &result); err != nil {
		return ListJobsResponse{}, err
	}
	if result.Jobs == nil {
		result.Jobs = []json.RawMessage{}
	}
	return result, nil
}

type ListJobInstancesRequest struct {
	JobID     string `json:"jobId"`
	PageSize  int    `json:"pageSize,omitempty,string"`
	PageToken string `json:"pageToken,omitempty"`
}

type ListJobInstancesResponse struct {
	JobInstances  []json.RawMessage `json:"jobInstances"`
	NextPageToken string            `json:"nextPageToken"`
}

func (page *ListJobInstancesResponse) UnmarshalJSON(raw []byte) error {
	var payload struct {
		JobInstances  jobInstanceList            `json:"jobInstances"`
		NextPageToken *string                    `json:"nextPageToken"`
		OtherFields   map[string]json.RawMessage `json:",embed"`
	}
	if err := jsonv2.Unmarshal(raw, &payload); err != nil {
		return err
	}
	if payload.NextPageToken == nil {
		return errors.New("expected a string nextPageToken")
	}
	if payload.JobInstances == nil {
		// Accept a token-only page when an empty repeated field is omitted.
		if len(payload.OtherFields) != 0 {
			return errors.New("expected a jobInstances array alongside additional fields")
		}
		payload.JobInstances = []json.RawMessage{}
	}
	*page = ListJobInstancesResponse{JobInstances: payload.JobInstances, NextPageToken: *payload.NextPageToken}
	return nil
}

type jobInstanceList []json.RawMessage

func (instances *jobInstanceList) UnmarshalJSONFrom(decoder *jsontext.Decoder) error {
	if err := jsonv2.UnmarshalDecode(decoder, (*[]json.RawMessage)(instances)); err != nil {
		return err
	}
	if *instances == nil {
		return errors.New("expected a jobInstances array")
	}
	return nil
}

func (client LakehouseClient) CancelJobInstance(ctx context.Context, id string, graceful bool) error {
	const action = "cancelLakehouseJobInstance"
	request := struct {
		JobInstanceID string `json:"jobInstanceId"`
		Graceful      bool   `json:"graceful,omitempty"`
	}{JobInstanceID: id, Graceful: graceful}
	var result struct{}
	return client.request(ctx, action, request, &result)
}

const getJobInstanceAction = "getLakehouseJobInstance"

func (client LakehouseClient) GetJobInstance(ctx context.Context, id string) (json.RawMessage, error) {
	request := struct {
		JobInstanceID string `json:"jobInstanceId"`
	}{JobInstanceID: id}
	var result json.RawMessage
	if err := client.request(ctx, getJobInstanceAction, request, &result); err != nil {
		return nil, err
	}
	identity, ok := readJobInstanceIdentity(result)
	if !ok || identity.ID != id {
		return nil, invalidLakehouseResponse(getJobInstanceAction)
	}
	return result, nil
}

type JobInstanceState struct {
	Status        string             `json:"status"`
	StatusDetails string             `json:"statusDetails"`
	Outputs       JobInstanceOutputs `json:"-"`
}

func (state JobInstanceState) IsTerminal() bool {
	return state.Status == "SUCCESS" || state.Status == "ERROR" || state.Status == "CANCELLED"
}

// GetJobInstanceState captures output descriptors on the final status poll.
// A malformed output must not turn a known job outcome into a polling error.
func (client LakehouseClient) GetJobInstanceState(ctx context.Context, id string) (JobInstanceState, error) {
	raw, err := client.GetJobInstance(ctx, id)
	if err != nil {
		return JobInstanceState{}, err
	}
	var instance struct {
		State jsontext.Value `json:"state"`
	}
	if err := jsonv2.Unmarshal(raw, &instance); err != nil || instance.State == nil {
		return JobInstanceState{}, invalidLakehouseResponse(getJobInstanceAction)
	}
	if instance.State.Kind() == 'n' {
		return JobInstanceState{Status: "STATUS_UNSPECIFIED"}, nil
	}
	state, err := client.decodeJobInstanceState(instance.State)
	if err != nil {
		return JobInstanceState{}, err
	}
	if state.IsTerminal() {
		state.Outputs = decodeJobInstanceOutputs(id, raw)
	}
	return state, nil
}

func (client LakehouseClient) decodeJobInstanceState(raw jsontext.Value) (JobInstanceState, error) {
	var state JobInstanceState
	if err := jsonv2.Unmarshal(raw, &state); err != nil {
		return JobInstanceState{}, invalidLakehouseResponse(getJobInstanceAction)
	}
	if !knownJobInstanceStatus(state.Status) {
		return JobInstanceState{}, invalidLakehouseResponse(getJobInstanceAction)
	}
	if (state.Status == "ERROR" || state.Status == "CANCELLED") && client.ExplicitToken != nil {
		state.StatusDetails = safeErrorMessage(state.StatusDetails, *client.ExplicitToken)
	} else {
		state.StatusDetails = ""
	}
	return state, nil
}

func (client LakehouseClient) ListJobInstances(ctx context.Context, request ListJobInstancesRequest) (ListJobInstancesResponse, error) {
	const action = "listLakehouseJobInstances"
	var result ListJobInstancesResponse
	if err := client.request(ctx, action, request, &result); err != nil {
		return ListJobInstancesResponse{}, err
	}
	for _, instance := range result.JobInstances {
		identity, ok := readJobInstanceIdentity(instance)
		if !ok || identity.JobID != request.JobID {
			return ListJobInstancesResponse{}, invalidLakehouseResponse(action)
		}
	}
	return result, nil
}

type jobInstanceIdentity struct {
	ID    string `json:"id"`
	JobID string `json:"jobId"`
}

func readJobInstanceIdentity(raw json.RawMessage) (jobInstanceIdentity, bool) {
	var identity jobInstanceIdentity
	err := jsonv2.Unmarshal(raw, &identity)
	return identity, err == nil && !IsBlankLakehouseID(identity.ID) && !IsBlankLakehouseID(identity.JobID)
}

// IsBlankLakehouseID uses the ECMAScript whitespace set from the public API's ID patterns.
func IsBlankLakehouseID(id string) bool {
	return strings.TrimFunc(id, func(r rune) bool {
		// ECMAScript includes BOM and excludes NEL compared with unicode.IsSpace.
		return r == '\uFEFF' || (r != '\u0085' && unicode.IsSpace(r))
	}) == ""
}

func (client LakehouseClient) ExecuteJob(ctx context.Context, request ExecuteJobRequest) (JobOperation, error) {
	return client.requestOperation(ctx, "executeLakehouseJob", request)
}

type FileDescriptor struct {
	Path  string `json:"path"`
	Alias string `json:"alias"`
}

type JobFile struct {
	FileDescriptor  FileDescriptor `json:"fileDescriptor"`
	SHA256          string         `json:"sha256"`
	SizeBytes       int64          `json:"sizeBytes,string"`
	CompressionType string         `json:"compressionType"`
}

func (file JobFile) hasInvalidDownloadDescriptor() bool {
	return strings.TrimSpace(file.FileDescriptor.Path) == "" || strings.TrimSpace(file.SHA256) == "" || file.SizeBytes < 0
}

func (file JobFile) SupportsDownloadCompression() bool {
	switch file.CompressionType {
	case "", "FILE_COMPRESSION_TYPE_UNSPECIFIED", "NONE", "ZIP":
		return true
	default:
		return false
	}
}

type jobFileDownloadKey struct {
	path      string
	sha256    string
	sizeBytes int64
}

func (file JobFile) downloadKey() jobFileDownloadKey {
	return jobFileDownloadKey{
		path:      path.Clean(strings.ReplaceAll(file.FileDescriptor.Path, "\\", "/")),
		sha256:    strings.ToLower(file.SHA256),
		sizeBytes: file.SizeBytes,
	}
}

type JobFileDownloadLink struct {
	File        JobFile `json:"file"`
	DownloadURL string  `json:"downloadUrl"`
}

type jobOutputFiles struct {
	Files  []json.RawMessage `json:"outputFiles"`
	Errors []json.RawMessage `json:"outputFileErrors"`
}

// ExecutionFiles reads links supplied by the completed Execute operation.
// The return code is independent of whether the service saved any outputs.
func (operation JobOperation) ExecutionFiles() ([]JobFileDownloadLink, int, error) {
	var response jobOutputFiles
	if err := jsonv2.Unmarshal(operation.Response, &response); err != nil {
		return nil, 0, invalidLakehouseResponse("getLakehouseOperation")
	}
	// Decode links separately so a malformed file cannot hide the other results.
	links := make([]JobFileDownloadLink, 0, len(response.Files))
	var linkErr error
	for _, raw := range response.Files {
		var link JobFileDownloadLink
		if err := jsonv2.Unmarshal(raw, &link); err != nil {
			linkErr = invalidLakehouseResponse("getLakehouseOperation")
			continue
		}
		links = append(links, link)
	}
	return links, len(response.Errors), linkErr
}

type JobDownload struct {
	YAMLConfig string
	Files      []JobFileDownloadLink
}

// GetJobDownload returns the saved YAML and file links for a Job.
func (client LakehouseClient) GetJobDownload(ctx context.Context, jobID string) (JobDownload, error) {
	const getAction = "getLakehouseJob"
	raw, err := client.GetJob(ctx, jobID)
	if err != nil {
		return JobDownload{}, err
	}
	var job struct {
		ID         string    `json:"id"`
		YAMLConfig string    `json:"yamlConfig"`
		Files      []JobFile `json:"files"`
	}
	if err := decodeLakehouseResponse(raw, getAction, &job); err != nil {
		return JobDownload{}, err
	}
	if job.ID != jobID || strings.TrimSpace(job.YAMLConfig) == "" {
		return JobDownload{}, invalidLakehouseResponse(getAction)
	}

	request := fileDownloadRequest{JobID: jobID}
	links, err := client.getFileDownloadLinks(ctx, getAction, "downloadLakehouseJobFiles", request, job.Files)
	if err != nil {
		return JobDownload{}, err
	}
	return JobDownload{YAMLConfig: job.YAMLConfig, Files: links}, nil
}

type JobInstanceOutputs struct {
	instanceID      string
	files           []JobFile
	FailedFileCount int
	DecodeErr       error
}

func decodeJobInstanceOutputs(id string, raw json.RawMessage) JobInstanceOutputs {
	var response jobOutputFiles
	result := JobInstanceOutputs{instanceID: id}
	if err := jsonv2.Unmarshal(raw, &response); err != nil {
		result.DecodeErr = invalidLakehouseResponse(getJobInstanceAction)
		return result
	}
	result.FailedFileCount = len(response.Errors)
	for _, item := range response.Files {
		var file JobFile
		if err := jsonv2.Unmarshal(item, &file); err != nil || file.hasInvalidDownloadDescriptor() {
			result.DecodeErr = invalidLakehouseResponse(getJobInstanceAction)
			continue
		}
		result.files = append(result.files, file)
	}
	return result
}

func (outputs JobInstanceOutputs) HasFiles() bool {
	return len(outputs.files) != 0
}

// DownloadLinks requests fresh URLs only after the remaining logs have been read.
func (outputs JobInstanceOutputs) DownloadLinks(ctx context.Context, client LakehouseClient) ([]JobFileDownloadLink, error) {
	return client.jobInstanceDownloadLinks(ctx, outputs.instanceID, outputs.files)
}

// GetJobInstanceFileDownloadLinks returns links for saved outputs and any requested logs or diagnostics.
func (client LakehouseClient) GetJobInstanceFileDownloadLinks(
	ctx context.Context,
	id string,
	withLogs bool,
	withDiagnostics bool,
) ([]JobFileDownloadLink, error) {
	raw, err := client.GetJobInstance(ctx, id)
	if err != nil {
		return nil, err
	}
	var instance struct {
		OutputFiles     []JobFile `json:"outputFiles"`
		LogFiles        []JobFile `json:"logFiles"`
		DiagnosticFiles []JobFile `json:"diagnosticFiles"`
	}
	if err := decodeLakehouseResponse(raw, getJobInstanceAction, &instance); err != nil {
		return nil, err
	}
	files := instance.OutputFiles
	if withLogs {
		files = append(files, instance.LogFiles...)
	}
	if withDiagnostics {
		files = append(files, instance.DiagnosticFiles...)
	}
	return client.jobInstanceDownloadLinks(ctx, id, files)
}

func (client LakehouseClient) jobInstanceDownloadLinks(
	ctx context.Context,
	id string,
	files []JobFile,
) ([]JobFileDownloadLink, error) {
	request := fileDownloadRequest{JobInstanceID: id}
	return client.getFileDownloadLinks(ctx, getJobInstanceAction, "downloadLakehouseJobInstanceFiles", request, files)
}

type fileDownloadRequest struct {
	JobID         string    `json:"jobId,omitempty"`
	JobInstanceID string    `json:"jobInstanceId,omitempty"`
	Files         []JobFile `json:"files"`
}

func (client LakehouseClient) getFileDownloadLinks(
	ctx context.Context,
	getAction string,
	downloadAction string,
	request fileDownloadRequest,
	files []JobFile,
) ([]JobFileDownloadLink, error) {
	supportedFiles := make([]JobFile, 0, len(files))
	links := make([]JobFileDownloadLink, 0, len(files))
	for _, file := range files {
		if file.hasInvalidDownloadDescriptor() {
			return nil, invalidLakehouseResponse(getAction)
		}
		if file.CompressionType == "" {
			file.CompressionType = "FILE_COMPRESSION_TYPE_UNSPECIFIED"
		}
		links = append(links, JobFileDownloadLink{File: file})
		if file.SupportsDownloadCompression() {
			supportedFiles = append(supportedFiles, file)
		}
	}
	if len(supportedFiles) == 0 {
		return links, nil
	}

	request.Files = supportedFiles
	urlsByFile, err := client.requestFileDownloadURLs(ctx, downloadAction, request)
	if err != nil {
		return nil, err
	}
	for i, link := range links {
		if link.File.SupportsDownloadCompression() {
			links[i].DownloadURL = urlsByFile[link.File.downloadKey()]
		}
	}
	return links, nil
}

func (client LakehouseClient) requestFileDownloadURLs(
	ctx context.Context,
	action string,
	request fileDownloadRequest,
) (map[jobFileDownloadKey]string, error) {
	var result struct {
		DownloadFiles []struct {
			File        *JobFile `json:"file"`
			DownloadURL string   `json:"downloadUrl"`
		} `json:"downloadFiles"`
	}
	if err := client.request(ctx, action, request, &result); err != nil {
		return nil, redactDownloadError(err)
	}
	urlsByFile := make(map[jobFileDownloadKey]string, len(request.Files))
	for _, download := range result.DownloadFiles {
		if download.File == nil || strings.TrimSpace(download.DownloadURL) == "" {
			continue
		}
		key := download.File.downloadKey()
		if _, exists := urlsByFile[key]; !exists {
			urlsByFile[key] = download.DownloadURL
		}
	}
	return urlsByFile, nil
}

func redactDownloadError(err error) error {
	var failure *output.Error
	if !errors.As(err, &failure) {
		return err
	}
	message := strings.ToLower(failure.APIMessage)
	for _, parameter := range []string{
		"x-amz-signature=", "x-amz-credential=", "x-amz-security-token=", "awsaccesskeyid=", "?signature=", "&signature=",
	} {
		if strings.Contains(message, parameter) {
			failure.APIMessage = ""
			break
		}
	}
	return err
}

func (client LakehouseClient) DeleteJob(ctx context.Context, jobID string) (JobOperation, error) {
	request := struct {
		JobID string `json:"jobId"`
	}{JobID: jobID}
	return client.requestOperation(ctx, "deleteLakehouseJob", request)
}

func (client LakehouseClient) DeleteJobInstance(ctx context.Context, id string) (JobOperation, error) {
	request := struct {
		JobInstanceID string `json:"jobInstanceId"`
	}{JobInstanceID: id}
	return client.requestOperation(ctx, "deleteLakehouseJobInstance", request)
}

func (client LakehouseClient) GetOperation(ctx context.Context, id string) (JobOperation, error) {
	request := struct {
		OperationID string `json:"operationId"`
	}{OperationID: id}
	return client.requestOperation(ctx, "getLakehouseOperation", request)
}

func (client LakehouseClient) requestOperation(
	ctx context.Context,
	action string,
	request any,
) (JobOperation, error) {
	raw, err := client.call(ctx, action, request)
	if err != nil {
		return JobOperation{}, err
	}
	return decodeJobOperation(raw, action)
}

func decodeJobOperation(raw json.RawMessage, action string) (JobOperation, error) {
	operation, err := parseJobOperation(raw)
	if err != nil {
		return operation, invalidLakehouseResponse(action)
	}
	return operation, nil
}

func parseJobOperation(raw json.RawMessage) (JobOperation, error) {
	var payload *struct {
		ID       json.RawMessage `json:"id"`
		Done     json.RawMessage `json:"done"`
		Error    json.RawMessage `json:"error"`
		Metadata json.RawMessage `json:"metadata"`
		Response json.RawMessage `json:"response"`
	}
	// Match the old decoder's treatment of duplicate fields: the last value wins.
	err := jsonv2.Unmarshal(
		raw, &payload, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true),
		jsonv2.MatchCaseInsensitiveNames(true), json.MatchCaseSensitiveDelimiter(true),
	)
	if err != nil {
		return JobOperation{}, err
	}
	if payload == nil {
		return JobOperation{}, errors.New("expected an operation object")
	}
	operation := JobOperation{Metadata: payload.Metadata, Response: payload.Response}
	if payload.ID != nil {
		if err := jsonv2.Unmarshal(payload.ID, &operation.ID); err != nil {
			return JobOperation{}, err
		}
	}
	if strings.TrimSpace(operation.ID) == "" {
		operation.ID = ""
	}
	// An absent or null done field means pending.
	if payload.Done != nil {
		if err := jsonv2.Unmarshal(payload.Done, &operation.Done); err != nil {
			return operation, err
		}
	}
	if payload.Error != nil {
		err := json.Unmarshal(payload.Error, &operation.Error)
		return operation, err
	}
	return operation, nil
}

func (client LakehouseClient) request(
	ctx context.Context,
	action string,
	request,
	response any,
) error {
	raw, err := client.call(ctx, action, request)
	if err != nil {
		return err
	}
	return decodeLakehouseResponse(raw, action, response)
}

func (client LakehouseClient) call(
	ctx context.Context,
	action string,
	request any,
) (json.RawMessage, error) {
	if client.RequestTimeout > 0 {
		timeout := &output.Error{Code: "API_REQUEST_TIMEOUT", Message: action + " request timed out.", ExitCode: 1}
		requestCtx, cancel := context.WithTimeoutCause(ctx, client.RequestTimeout, timeout)
		defer cancel()
		ctx = requestCtx
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	if detailType := uploadDetailType(request); detailType != "" {
		return client.callWithUploads(ctx, action, payload, detailType)
	}
	return Call(ctx, client.Transport, client.Profile, action, payload, client.ExplicitToken, client.LookupEnv, client.HelperStderr)
}

func decodeLakehouseResponse(raw json.RawMessage, action string, response any) error {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) || json.Unmarshal(raw, response) != nil {
		return invalidLakehouseResponse(action)
	}
	return nil
}

func invalidLakehouseResponse(action string) error {
	return &output.Error{
		Code: "API_INVALID_RESPONSE", Message: "Invalid Lakehouse API response for " + action + ".", ExitCode: 1,
	}
}
