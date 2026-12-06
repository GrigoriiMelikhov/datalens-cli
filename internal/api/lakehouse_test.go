package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func TestLakehouseUploadRequirementsAreLimitedToCreateJob(t *testing.T) {
	const key = "test-creation-key"
	const uploadDetails = `"details":{"fileUploads":[{"sha256":"file-hash","presignedUrl":"https://storage.example/file"}]}`
	const uploadCode = `"code":"FILE_UPLOADS_REQUIRED"`
	profile := config.Profile{Installation: "cloud", OrganizationID: "org"}
	for _, test := range []struct {
		name        string
		body        string
		create      bool
		uploads     bool
		wantAPICode string
	}{
		{
			name:    "create reads upload requirements beyond the diagnostic limit",
			body:    "{" + uploadCode + "," + uploadDetails + ",\"padding\":\"" + strings.Repeat("x", 64<<10) + "\"}",
			create:  true,
			uploads: true,
		},
		{
			name:        "ordinary RPC returns diagnostics",
			body:        "{" + uploadCode + "," + uploadDetails + "}",
			wantAPICode: "FILE_UPLOADS_REQUIRED",
		},
		{
			name:        "other create preconditions return diagnostics",
			body:        `{"code":"CLOUD_ENV_NOT_READY","message":"Cloud environment is not ready"}`,
			create:      true,
			wantAPICode: "CLOUD_ENV_NOT_READY",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := exchangeTransport(func(request *http.Request) (*http.Response, error) {
				_, present := request.Header["Idempotency-Key"]
				if got := request.Header.Get("Idempotency-Key"); test.create != present || (present && got != key) {
					t.Errorf("unexpected idempotency key %q", got)
				}
				return &http.Response{
					StatusCode: http.StatusPreconditionFailed,
					Header:     http.Header{"X-Request-Id": {"request-id"}},
					Body:       io.NopCloser(strings.NewReader(test.body)),
				}, nil
			})
			token := new("test-token")
			var err error
			if test.create {
				client := LakehouseClient{Profile: profile, Transport: transport, ExplicitToken: token}
				_, err = client.CreateJob(t.Context(), CreateJobRequest{}, key)
			} else {
				_, err = Call(t.Context(), transport, profile, "createLakehouseJob", json.RawMessage("{}"), token, nil, nil)
			}
			if test.uploads {
				var pending *UploadsRequired
				if !errors.As(err, &pending) || len(pending.FileUploads) != 1 || pending.FileUploads[0].SHA256 != "file-hash" {
					t.Fatalf("expected file upload instructions, got %v", err)
				}
				return
			}
			var failure *output.Error
			if !errors.As(err, &failure) || failure.Code != "API_ERROR" || failure.HTTPStatus != http.StatusPreconditionFailed ||
				failure.APICode != test.wantAPICode || failure.RequestID != "request-id" {
				t.Fatalf("expected ordinary HTTP diagnostics, got %#v", err)
			}
		})
	}
}

func TestLakehouseCreateStalledPreconditionKeepsHTTPError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Request-Id", "request-id")
		writer.WriteHeader(http.StatusPreconditionFailed)
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := LakehouseClient{
		Profile:       config.Profile{Installation: "cloud", OrganizationID: "org", APIEndpoint: server.URL},
		Transport:     server.Client().Transport,
		ExplicitToken: new("test-token"),
	}
	_, err := client.CreateJob(ctx, CreateJobRequest{}, "test-creation-key")
	var failure *output.Error
	if !errors.As(err, &failure) || failure.Code != "API_ERROR" ||
		failure.HTTPStatus != http.StatusPreconditionFailed || failure.RequestID != "request-id" {
		t.Fatalf("expected HTTP 412 with request ID before the command timeout, got %v", err)
	}
}
