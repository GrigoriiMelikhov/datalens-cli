package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

// A typed precondition failure permits one upload round before replaying the same request.
func submitWithUploads(
	submit func() (api.JobOperation, error),
	upload func([]api.FileUpload) error,
	retryHint string,
) (api.JobOperation, error) {
	operation, err := submit()
	pending, ok := errors.AsType[*api.UploadsRequired](err)
	if !ok {
		return operation, err
	}
	if err := upload(pending.FileUploads); err != nil {
		return api.JobOperation{}, err
	}
	operation, err = submit()
	if _, ok := errors.AsType[*api.UploadsRequired](err); ok {
		return api.JobOperation{}, &output.Error{
			Code: "JOB_UPLOADS_STILL_REQUIRED", Message: "Lakehouse still requires files after upload. " + retryHint, ExitCode: 1,
		}
	}
	return operation, err
}

func (preparedFiles *preparedJobFiles) upload(
	ctx context.Context,
	transport http.RoundTripper,
	uploads []api.FileUpload,
) error {
	client := lakehouse.NewObjectStorageClient(transport)
	for _, upload := range uploads {
		file, ok := preparedFiles.byHash[strings.ToLower(upload.SHA256)]
		if !ok {
			return badUploadInstructions("Could not find a prepared file matching the SHA-256 requested by Lakehouse.")
		}
		if err := uploadJobFile(ctx, client, file, upload); err != nil {
			return err
		}
	}
	return nil
}

func uploadJobFile(
	ctx context.Context,
	client *http.Client,
	file preparedJobFile,
	upload api.FileUpload,
) error {
	target, ok := lakehouse.ParsePresignedURL(upload.PresignedURL)
	if !ok {
		return badUploadInstructions("Lakehouse returned an invalid HTTPS URL for a Job file.")
	}
	body, err := os.Open(file.filename)
	if err != nil {
		return &output.Error{Code: "JOB_FILE_INVALID", Message: fmt.Sprintf("Cannot open prepared Job file %q.", file.Path), ExitCode: 1}
	}
	defer body.Close()
	request, err := jobUploadRequest(ctx, target, file, body, upload.RequiredHeaders)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return uploadFailure(file.Path, "cannot reach Object Storage")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return uploadFailure(file.Path, fmt.Sprintf("Object Storage returned HTTP %d", response.StatusCode))
	}
	return nil
}

func jobUploadRequest(
	ctx context.Context,
	target *url.URL,
	file preparedJobFile,
	body io.Reader,
	headers map[string]string,
) (*http.Request, error) {
	if file.SizeBytes == 0 {
		body = http.NoBody
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), body)
	if err != nil {
		return nil, badUploadInstructions("Lakehouse returned an invalid Job file upload request.")
	}
	request.ContentLength = file.SizeBytes
	for name, value := range headers {
		switch strings.ToLower(name) {
		case "host":
			request.Host = value
		case "content-length":
			if value != strconv.FormatInt(file.SizeBytes, 10) {
				return nil, badUploadInstructions("Signed Content-Length differs from the prepared Job file size.")
			}
		default:
			request.Header.Set(name, value)
		}
	}
	return request, nil
}

func badUploadInstructions(message string) error {
	return &output.Error{Code: "API_INVALID_RESPONSE", Message: message, ExitCode: 1}
}

func uploadFailure(path, message string) error {
	return &output.Error{Code: "JOB_UPLOAD_FAILED", Message: fmt.Sprintf("Cannot upload Job file %q: %s.", path, message), ExitCode: 1}
}
