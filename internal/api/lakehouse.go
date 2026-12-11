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
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

type LakehouseClient struct {
	Profile       config.Profile
	ExplicitToken *string
	LookupEnv     func(string) string
	HelperStderr  io.Writer
	Transport     http.RoundTripper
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
	return "Lakehouse requires file uploads before creating the Job."
}

type ExecuteJobRequest struct {
	IdempotencyKey string        `json:"idempotencyKey,omitempty"`
	JobID          string        `json:"jobId"`
	Overrides      *JobOverrides `json:"overrides,omitempty"`
}

type JobOverrides struct {
	ComputeSpecifications []string      `json:"computeSpecifications,omitempty"`
	Arguments             []JobArgument `json:"arguments,omitempty"`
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
	var payload struct {
		Metadata struct {
			ID string `json:"id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(operation.Metadata, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Metadata.ID)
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
	raw, err := client.callCreateJob(ctx, request)
	if err != nil {
		return JobOperation{}, err
	}
	return decodeJobOperation(raw, "createLakehouseJob")
}

func (client LakehouseClient) callCreateJob(
	ctx context.Context,
	request CreateJobRequest,
) (json.RawMessage, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	rpcRequest, token, err := newRPCRequest(
		requestCtx, client.Transport, client.Profile, "createLakehouseJob", payload,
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
		return nil, readCreateJobBadRequest(ctx, response, cancelRequest, token)
	}
	return readRPCResponse(ctx, response, cancelRequest, token)
}

func readCreateJobBadRequest(
	ctx context.Context,
	response *http.Response,
	cancelRequest context.CancelFunc,
	token string,
) error {
	const maxUploadRequirementsSize = 16 << 20
	failure := rpcHTTPError(response.StatusCode)
	setHTTPErrorMetadata(response, token, failure)
	if response.ContentLength > maxUploadRequirementsSize {
		return failure
	}
	data, err := readUploadRequirementsBody(response.Body, maxUploadRequirementsSize, cancelRequest)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil || len(data) > maxUploadRequirementsSize {
		return failure
	}
	if uploadError := decodeUploadRequirements(data); uploadError != nil {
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

const fileUploadsRequiredTypeURL = "type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.FileUploadsRequired"

func decodeUploadRequirements(data []byte) error {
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
		if json.Unmarshal(raw, &detail) != nil || detail.TypeURL != fileUploadsRequiredTypeURL {
			continue
		}
		var requirements UploadsRequired
		if err := json.Unmarshal(raw, &requirements); err != nil || len(requirements.FileUploads) == 0 {
			return invalidLakehouseResponse("file upload instructions")
		}
		return &requirements
	}
	return nil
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

func (client LakehouseClient) GetJobInstance(ctx context.Context, id string) (json.RawMessage, error) {
	const action = "getLakehouseJobInstance"
	request := struct {
		JobInstanceID string `json:"jobInstanceId"`
	}{JobInstanceID: id}
	var result json.RawMessage
	if err := client.request(ctx, action, request, &result); err != nil {
		return nil, err
	}
	identity, ok := readJobInstanceIdentity(result)
	if !ok || identity.ID != id {
		return nil, invalidLakehouseResponse(action)
	}
	return result, nil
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

type JobFile struct {
	FileDescriptor struct {
		Path  string `json:"path"`
		Alias string `json:"alias"`
	} `json:"fileDescriptor"`
	SHA256          string `json:"sha256"`
	SizeBytes       int64  `json:"sizeBytes,string"`
	CompressionType string `json:"compressionType"`
}

func (file JobFile) hasInvalidDownloadDescriptor() bool {
	return strings.TrimSpace(file.FileDescriptor.Path) == "" || strings.TrimSpace(file.SHA256) == "" || file.SizeBytes < 0
}

func (file JobFile) supportsDownloadCompression() bool {
	switch file.CompressionType {
	case "FILE_COMPRESSION_TYPE_UNSPECIFIED", "NONE", "ZIP":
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
	File        JobFile
	DownloadURL string
}

// GetJobFileDownloadLinks returns one entry per saved file, with an empty URL for unavailable files.
func (client LakehouseClient) GetJobFileDownloadLinks(ctx context.Context, jobID string) ([]JobFileDownloadLink, error) {
	const getAction = "getLakehouseJob"
	raw, err := client.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	var job struct {
		ID    string    `json:"id"`
		Files []JobFile `json:"files"`
	}
	if err := decodeLakehouseResponse(raw, getAction, &job); err != nil {
		return nil, err
	}
	if job.ID != jobID {
		return nil, invalidLakehouseResponse(getAction)
	}

	supportedFiles := make([]JobFile, 0, len(job.Files))
	for index, file := range job.Files {
		if file.hasInvalidDownloadDescriptor() {
			return nil, invalidLakehouseResponse(getAction)
		}
		if file.CompressionType == "" {
			file.CompressionType = "FILE_COMPRESSION_TYPE_UNSPECIFIED"
			job.Files[index] = file
		}
		if file.supportsDownloadCompression() {
			supportedFiles = append(supportedFiles, file)
		}
	}
	urlsByFile, err := client.requestJobFileDownloadURLs(ctx, jobID, supportedFiles)
	if err != nil {
		return nil, err
	}
	links := make([]JobFileDownloadLink, 0, len(job.Files))
	for _, file := range job.Files {
		link := JobFileDownloadLink{File: file}
		if file.supportsDownloadCompression() {
			link.DownloadURL = urlsByFile[file.downloadKey()]
		}
		links = append(links, link)
	}
	return links, nil
}

func (client LakehouseClient) requestJobFileDownloadURLs(
	ctx context.Context,
	jobID string,
	files []JobFile,
) (map[jobFileDownloadKey]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	request := struct {
		JobID string    `json:"jobId"`
		Files []JobFile `json:"files"`
	}{JobID: jobID, Files: files}
	var result struct {
		DownloadFiles []struct {
			File        *JobFile `json:"file"`
			DownloadURL string   `json:"downloadUrl"`
		} `json:"downloadFiles"`
	}
	if err := client.request(ctx, "downloadLakehouseJobFiles", request, &result); err != nil {
		return nil, err
	}
	urlsByFile := make(map[jobFileDownloadKey]string, len(files))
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

func (client LakehouseClient) DeleteJob(ctx context.Context, jobID string) (JobOperation, error) {
	request := struct {
		JobID string `json:"jobId"`
	}{JobID: jobID}
	return client.requestOperation(ctx, "deleteLakehouseJob", request)
}

const deleteJobInstanceAction = "deleteLakehouseJobInstance"

func (client LakehouseClient) DeleteJobInstance(ctx context.Context, id string) (JobOperation, error) {
	request := struct {
		JobInstanceID string `json:"jobInstanceId"`
	}{JobInstanceID: id}
	payload, err := json.Marshal(request)
	if err != nil {
		return JobOperation{}, err
	}
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	rpcRequest, token, err := newRPCRequest(
		requestCtx, client.Transport, client.Profile, deleteJobInstanceAction, payload,
		client.ExplicitToken, client.LookupEnv, client.HelperStderr,
	)
	if err != nil {
		return JobOperation{}, err
	}
	response, err := sendRPCRequest(client.Transport, rpcRequest)
	if err != nil {
		return JobOperation{}, err
	}
	defer response.Body.Close()
	return readJobInstanceDeletionResponse(ctx, response, cancelRequest, token)
}

func readJobInstanceDeletionResponse(
	ctx context.Context,
	response *http.Response,
	cancelRequest context.CancelFunc,
	token string,
) (JobOperation, error) {
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_, err := readRPCResponse(ctx, response, cancelRequest, token)
		return JobOperation{}, err
	}

	raw, requestErr := readJobInstanceDeletionBody(ctx, response.Body)
	if raw == nil {
		return JobOperation{}, requestErr
	}
	operation, decodeErr := decodeJobOperation(raw, deleteJobInstanceAction)
	if token != "" && strings.Contains(operation.ID, token) {
		operation = JobOperation{}
		decodeErr = invalidLakehouseResponse(deleteJobInstanceAction)
	}
	if requestErr != nil {
		return operation, requestErr
	}
	return operation, decodeErr
}

// The response can contain a complete operation even if the body read failed.
func readJobInstanceDeletionBody(ctx context.Context, body io.Reader) (json.RawMessage, error) {
	const maxResponseSize = 64 << 20
	data, readErr := io.ReadAll(io.LimitReader(body, maxResponseSize+1))
	requestErr := context.Cause(ctx)
	if requestErr == nil && readErr != nil {
		requestErr = &output.Error{
			Code: "API_READ_FAILED", Message: "Cannot read the DataLens API response.", ExitCode: 1,
		}
	}
	if len(data) > maxResponseSize {
		if requestErr != nil {
			return nil, requestErr
		}
		return nil, &output.Error{
			Code: "API_RESPONSE_TOO_LARGE", Message: "The DataLens API response exceeds 64 MiB.", ExitCode: 1,
		}
	}
	if len(data) == 0 && requestErr == nil {
		return json.RawMessage("null"), nil
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		if requestErr != nil {
			return nil, requestErr
		}
		return nil, &output.Error{
			Code: "API_INVALID_RESPONSE", Message: "The DataLens API response must be valid UTF-8 JSON.", ExitCode: 1,
		}
	}
	return data, requestErr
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
		ID   operationField `json:"id"`
		Done operationField `json:"done"`
		// Retain the old decoder's case-insensitive error field to avoid reporting success on a failure.
		Error    operationField  `json:"error,case:ignore"`
		Metadata json.RawMessage `json:"metadata"`
		Response json.RawMessage `json:"response"`
	}
	err := jsonv2.Unmarshal(raw, &payload, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true), json.MatchCaseSensitiveDelimiter(true))
	if err != nil {
		return JobOperation{}, err
	}
	if payload == nil {
		return JobOperation{}, errors.New("expected an operation object")
	}
	operation := JobOperation{Metadata: payload.Metadata, Response: payload.Response}
	if payload.ID.repeated || (payload.ID.value != nil && jsonv2.Unmarshal(payload.ID.value, &operation.ID) != nil) {
		return JobOperation{}, errors.New("expected an unambiguous operation ID")
	}
	// Older responses omit done or encode it as null. Both mean pending.
	if payload.Done.repeated || (payload.Done.value != nil && jsonv2.Unmarshal(payload.Done.value, &operation.Done) != nil) {
		return operation, errors.New("expected an unambiguous boolean operation done field")
	}
	if payload.Error.repeated {
		return operation, errors.New("expected at most one operation error field")
	}
	if payload.Error.value != nil {
		failure, err := decodeOperationFailure(payload.Error.value)
		operation.Error = failure
		return operation, err
	}
	return operation, nil
}

func decodeOperationFailure(raw jsontext.Value) (*OperationError, error) {
	var payload *struct {
		Code    operationField `json:"code"`
		Message operationField `json:"message"`
	}
	err := jsonv2.Unmarshal(
		raw, &payload, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true),
		jsonv2.MatchCaseInsensitiveNames(true), json.MatchCaseSensitiveDelimiter(true),
	)
	if err != nil || payload == nil {
		return nil, err
	}
	if payload.Code.repeated || payload.Message.repeated {
		return nil, errors.New("expected unambiguous operation error fields")
	}

	failure := &OperationError{}
	if payload.Message.value != nil {
		if err := jsonv2.Unmarshal(payload.Message.value, &failure.Message, jsontext.AllowInvalidUTF8(true)); err != nil {
			return nil, err
		}
	}
	code, err := decodeOperationErrorCode(payload.Code.value)
	failure.Code = code
	return failure, err
}

func decodeOperationErrorCode(raw jsontext.Value) (*int, error) {
	switch raw.Kind() {
	case jsontext.KindInvalid, jsontext.KindNull:
		return nil, nil
	case jsontext.KindNumber:
		code, err := parseOperationErrorCode(string(raw))
		return &code, err
	default:
		return nil, errors.New("expected a numeric operation error code")
	}
}

// The API declares a JSON number and gRPC uses whole-number codes. Convert the
// decimal representation exactly without rounding a fractional code.
func parseOperationErrorCode(number string) (int, error) {
	unsigned, negative := strings.CutPrefix(number, "-")
	mantissa, exponent := unsigned, "0"
	if i := strings.IndexAny(unsigned, "eE"); i >= 0 {
		mantissa, exponent = unsigned[:i], unsigned[i+1:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	significant := strings.TrimRight(digits, "0")
	if significant == "" {
		return 0, nil
	}

	power, err := strconv.Atoi(exponent)
	decimalPlaces := len(fraction) - (len(digits) - len(significant))
	const maxIntDigits = 19
	// Bound the number of zeros before constructing the integer.
	if err != nil || power < decimalPlaces || power > decimalPlaces+maxIntDigits-len(significant) {
		return 0, errors.New("operation error code must fit in an integer")
	}
	integer := significant + strings.Repeat("0", power-decimalPlaces)
	if negative {
		integer = "-" + integer
	}
	return strconv.Atoi(integer)
}

// Remember duplicates only for the fields that determine the operation status.
type operationField struct {
	value    jsontext.Value
	repeated bool
}

func (field *operationField) UnmarshalJSONFrom(decoder *jsontext.Decoder) error {
	value, err := decoder.ReadValue()
	if err != nil {
		return err
	}
	field.repeated = field.value != nil
	field.value = value.Clone()
	return nil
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

func (client LakehouseClient) call(ctx context.Context, action string, request any) (json.RawMessage, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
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
