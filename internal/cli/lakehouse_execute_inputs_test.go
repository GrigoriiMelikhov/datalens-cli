package cli_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const missingExecutionFilesType = "type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.MissingFilesForExecution"

func TestLakehouseExecuteUploadsOnlyMissingInputsAndResubmits(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "inputs/data =1,2.zip"
	const data = "original raw zip bytes"
	writeJobTestFile(t, ".", path, data)
	writeJobTestFile(t, ".", "copy.zip", data)
	writeJobTestFile(t, ".", "ready.txt", "ready")
	var first []byte
	var calls []string
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/rpc/executeLakehouseJob":
			assertJobAPIHeaders(t, r)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if first != nil {
				if !bytes.Equal(first, body) {
					t.Fatal("request or idempotency key changed after uploading")
				}
				return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
			}
			first = body
			r.Body = io.NopCloser(bytes.NewReader(body))
			assertJobMutationJSONRequest(t, r, map[string]any{
				"jobId": "saved-job",
				"overrides": map[string]any{
					"inputFiles": []any{
						executionInput("data", path, data),
						executionInput("other", "copy.zip", data),
						executionInput("same", path, data),
						executionInput("cached", "ready.txt", "ready"),
					},
					"arguments": []any{map[string]any{"name": "epochs", "value": "5"}},
				},
			})
			writeJobTestFile(t, ".", path, "replaced after hashing")
			writeJobTestFile(t, ".", "copy.zip", "also replaced")
			return missingExecutionFiles(t, executionUpload(data)), nil
		case "/put":
			assertExecutionUpload(t, r, data)
			return jobHTTPResponse(http.StatusOK, ""), nil
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}
	}))
	result := execute(t.Context(), options, executeJobArgs(
		"--async", "--format=json", "--arg=epochs=5",
		"--input-file=data=overridden-missing.txt", "--input-file=other=copy.zip",
		"--input-file", "data="+path, "--input-file", "same="+path, "--input-file=cached=ready.txt",
	)...)
	if result.code != 0 || result.stderr != "" || document(t, result.stdout)["jobInstanceId"] != "instance" {
		t.Fatalf("unexpected result: %#v", result)
	}
	if strings.Join(calls, ",") != "/rpc/executeLakehouseJob,/put,/rpc/executeLakehouseJob" {
		t.Fatalf("unexpected request order: %v", calls)
	}
	assertNoInputSnapshots(t)
}

func TestLakehouseExecuteRetriesAroundUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Chdir(t.TempDir())
		const key = "123e4567-e89b-42d3-a456-426614174000"
		writeJobTestFile(t, ".", "data", "one")
		writeJobTestFile(t, ".", "config", "two")
		var attempts int
		var uploaded []string
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/put" {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				uploaded = append(uploaded, string(body))
				return jobHTTPResponse(http.StatusNoContent, ""), nil
			}
			if r.URL.Path != "/rpc/executeLakehouseJob" {
				t.Fatalf("unexpected request %s", r.URL)
			}
			assertJSONRequest(t, r, map[string]any{
				"jobId": "saved-job", "idempotencyKey": key,
				"overrides": map[string]any{"inputFiles": []any{
					executionInput("data", "data", "one"), executionInput("config", "config", "two"),
				}},
			})
			attempts++
			switch attempts {
			case 1:
				return jobHTTPResponse(http.StatusServiceUnavailable, "{}"), nil
			case 2:
				first := executionUpload("two")
				first["usages"] = []any{executionInput("config", strings.Repeat("x", 70<<10), "two")}
				return missingExecutionFiles(t, first, executionUpload("one"), executionUpload("two")), nil
			case 3:
				return nil, io.ErrUnexpectedEOF
			default:
				return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
			}
		}))
		got := execute(t.Context(), options, executeJobArgs(
			"--async", "--format=json", "--idempotency-key="+key, "--input-file=data=data", "--input-file=config=config",
		)...)
		if got.code != 0 || attempts != 4 || strings.Join(uploaded, ",") != "two,one" {
			t.Fatalf("attempts=%d uploads=%v result=%#v", attempts, uploaded, got)
		}
	})
}

func TestLakehouseExecuteReusesAvailableInput(t *testing.T) {
	t.Chdir(t.TempDir())
	writeJobTestFile(t, ".", "empty", "")
	calls := 0
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/rpc/executeLakehouseJob" {
			t.Fatalf("unexpected request %s", r.URL)
		}
		assertJobMutationJSONRequest(t, r, map[string]any{
			"jobId":     "saved-job",
			"overrides": map[string]any{"inputFiles": []any{executionInput("data", "empty", "")}},
		})
		return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
	}))
	result := execute(t.Context(), options, executeJobArgs("--async", "--input-file=data=empty")...)
	if result.code != 0 || calls != 1 {
		t.Fatalf("calls=%d result=%#v", calls, result)
	}
	assertNoInputSnapshots(t)
}

func TestLakehouseExecuteRejectsInvalidInputs(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, flag := range []string{"--input-file=", "--input-file=missing", "--input-file==x", "--input-file=9bad=x", "--input-file=data=  "} {
		t.Run(flag, func(t *testing.T) { assertInvalidExecuteFlags(t, flag) })
	}
	for _, path := range []string{"absent", ".", "../outside"} {
		t.Run(path, func(t *testing.T) {
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}))
			got := execute(t.Context(), options, executeJobArgs("--format=json", "--input-file=data="+path)...)
			assertFailure(t, got, 2, "JOB_FILE_INVALID")
			assertNoInputSnapshots(t)
		})
	}
}

func TestLakehouseExecuteKeepsBadRequestWhenUploadDetailsTimeOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeJobTestFile(t, ".", "data", "one")
		calls := 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls > 1 {
				t.Fatal("retried a rejected launch")
			}
			time.Sleep(29500 * time.Millisecond)
			body, writer := io.Pipe()
			go func() {
				<-r.Context().Done()
				_ = writer.CloseWithError(r.Context().Err())
			}()
			return &http.Response{StatusCode: http.StatusBadRequest, Body: body, ContentLength: -1}, nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--async", "--format=json", "--input-file=data=data")...)
		assertFailure(t, got, 1, "API_ERROR")
		if calls != 1 || strings.Contains(got.stderr, "idempotencyKey") {
			t.Fatalf("calls=%d result=%#v", calls, got)
		}
	})
}

func TestLakehouseExecuteUploadFailures(t *testing.T) {
	t.Chdir(t.TempDir())
	writeJobTestFile(t, ".", "data.txt", "data")
	unsafe := executionUpload("data")
	unsafe["presignedUrl"] = "http://storage.example/put?signature=secret"
	for _, test := range []struct {
		name, code string
		response   func() *http.Response
		putStatus  int
		wantCalls  int
	}{
		{"missing inherited file", "JOB_INPUT_UNAVAILABLE", func() *http.Response {
			return missingExecutionFiles(t, executionUpload("data"), executionUpload("unavailable"))
		}, 0, 1},
		{"no instructions", "API_INVALID_RESPONSE", func() *http.Response {
			return missingExecutionFiles(t)
		}, 0, 1},
		{"insecure URL", "API_INVALID_RESPONSE", func() *http.Response {
			return missingExecutionFiles(t, unsafe)
		}, 0, 1},
		{"create detail", "API_ERROR", func() *http.Response {
			body, _ := json.Marshal(gatewayUploadRequirements([]any{executionUpload("data")}))
			return jobHTTPResponse(http.StatusBadRequest, string(body))
		}, 0, 1},
		{"upload rejected", "JOB_UPLOAD_FAILED", func() *http.Response {
			return missingExecutionFiles(t, executionUpload("data"))
		}, http.StatusForbidden, 2},
		{"still missing", "JOB_UPLOADS_STILL_REQUIRED", func() *http.Response {
			return missingExecutionFiles(t, executionUpload("data"))
		}, http.StatusOK, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > test.wantCalls {
					t.Fatal("unexpected retry")
				}
				if r.URL.Path == "/put" && test.putStatus != 0 {
					return jobHTTPResponse(test.putStatus, "secret"), nil
				}
				if r.URL.Path != "/rpc/executeLakehouseJob" {
					t.Fatalf("unexpected request %s", r.URL)
				}
				return test.response(), nil
			}))
			got := execute(t.Context(), options, executeJobArgs("--async", "--format=json", "--input-file=data=data.txt")...)
			assertFailure(t, got, 1, test.code)
			if calls != test.wantCalls || strings.Contains(got.stderr+got.stdout, "secret") {
				t.Fatalf("calls=%d result=%#v", calls, got)
			}
			assertNoInputSnapshots(t)
		})
	}
}

func executionInput(alias, path, data string) map[string]any {
	return map[string]any{
		"fileDescriptor": map[string]any{"alias": alias, "path": path},
		"sha256":         inputDigest(data),
		"sizeBytes":      strconv.Itoa(len(data)),
	}
}

func inputDigest(data string) string {
	digest := sha256.Sum256([]byte(data))
	return hex.EncodeToString(digest[:])
}

func executionUpload(data string) map[string]any {
	return map[string]any{
		"sha256":          inputDigest(data),
		"presignedUrl":    "https://storage.example/put?signature=secret",
		"requiredHeaders": map[string]string{"X-Signed": "yes", "Content-Length": strconv.Itoa(len(data))},
		"usages":          []any{executionInput("data", "remote-only", data)},
	}
}

func missingExecutionFiles(t *testing.T, files ...map[string]any) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"code": "GATEWAY_REQUEST_ERROR",
		"details": map[string]any{
			"grpcCode": 9,
			"details":  []any{map[string]any{"@type": missingExecutionFilesType, "files": files}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return jobHTTPResponse(http.StatusBadRequest, string(body))
}

func assertExecutionUpload(t *testing.T, r *http.Request, data string) {
	t.Helper()
	if r.Method != http.MethodPut || r.URL.Host != "storage.example" || r.URL.RawQuery != "signature=secret" ||
		r.Header.Get("Authorization") != "" || r.Header.Get("x-dl-org-id") != "" || r.Header.Get("X-Signed") != "yes" {
		t.Fatalf("unexpected upload request %s %v", r.Method, r.Header)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || string(body) != data || r.ContentLength != int64(len(data)) {
		t.Fatalf("unexpected upload bytes %q: %v", body, err)
	}
}

func assertNoInputSnapshots(t *testing.T) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(os.TempDir(), "datalens-job-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("leftover snapshots %v: %v", files, err)
	}
}
