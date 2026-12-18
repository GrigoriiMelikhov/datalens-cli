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
			if calls != test.wantCalls || strings.Contains(got.stderr+got.stdout, "secret") || strings.Contains(got.stderr, "idempotencyKey") {
				t.Fatalf("calls=%d result=%#v", calls, got)
			}
			assertNoInputSnapshots(t)
		})
	}
}

func TestLakehouseExecuteRestoresSavedFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	writeJobTestFile(t, ".", "wrong", "wrong")
	writeJobTestFile(t, ".", "settings.json", "saved")
	writeJobTestFile(t, ".", "module/code.py", "do not repack")
	writeJobTestFile(t, ".", "module.zip", "archive")
	writeJobTestFile(t, ".", "new.csv", "new")
	for _, withOverride := range []bool{false, true} {
		t.Run("withOverride="+strconv.FormatBool(withOverride), func(t *testing.T) {
			flags := []string{"--async", "--format=json"}
			want := map[string]any{"jobId": "saved-job"}
			settings := executionUpload("saved")
			settings["usages"] = []any{
				executionInput("old", "wrong", "saved"),
				executionInput("missing", "absent", "saved"),
				executionInput("config", "settings.json", "saved"),
			}
			module := executionUpload("archive")
			usage := executionInput("", "module", "archive")
			usage["compressionType"] = "ZIP"
			module["usages"] = []any{usage}
			files := []map[string]any{settings, module}
			expected := []string{"saved", "archive"}
			if withOverride {
				flags = append(flags, "--input-file=csv=new.csv")
				want["overrides"] = map[string]any{"inputFiles": []any{executionInput("csv", "new.csv", "new")}}
				files = append(files, executionUpload("new"))
				expected = append(expected, "new")
			}
			assertRestoredExecution(t, flags, want, files, expected)
		})
	}
}

func TestLakehouseExecuteRejectsUnverifiedSavedFiles(t *testing.T) {
	dir := t.TempDir()
	writeJobTestFile(t, dir, "outside", "saved")
	writeJobTestFile(t, dir, "work/data", "saved")
	writeJobTestFile(t, dir, "work/wrong", "other")
	t.Chdir(filepath.Join(dir, "work"))
	paths := []string{"../outside", filepath.Join(dir, "outside"), "wrong", "."}
	if err := os.Symlink("../outside", "link"); err == nil {
		paths = append(paths, "link")
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			assertUnavailableInput(t, savedUpload(path, "saved"))
		})
	}
	for _, field := range []string{"sha256", "sizeBytes"} {
		t.Run(field, func(t *testing.T) {
			file := savedUpload("data", "saved")
			file["usages"].([]any)[0].(map[string]any)[field] = "1"
			assertUnavailableInput(t, file)
		})
	}
}

func TestLakehouseExecuteRetriesPartialUploadFromSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeJobTestFile(t, ".", "data", "original")
		puts := 0
		put := func(r *http.Request) (*http.Response, error) {
			puts++
			if puts == 1 {
				if _, err := io.ReadFull(r.Body, make([]byte, 3)); err != nil {
					t.Fatal(err)
				}
				writeJobTestFile(t, ".", "data", "modified")
				return nil, io.ErrUnexpectedEOF
			}
			assertExecutionUpload(t, r, "original")
			if puts == 2 {
				return jobHTTPResponse(http.StatusServiceUnavailable, ""), nil
			}
			return jobHTTPResponse(http.StatusOK, ""), nil
		}
		checkUploadAttempts(t, put, "")
		if puts != 3 {
			t.Fatalf("got %d PUTs", puts)
		}
	})
}

func TestLakehouseExecuteUploadIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeJobTestFile(t, ".", "data", "original")
		puts := 0
		put := func(r *http.Request) (*http.Response, error) {
			puts++
			if puts > 6 {
				t.Fatal("retry budget exceeded")
			}
			assertExecutionUpload(t, r, "original")
			start := time.Now()
			<-r.Context().Done()
			if elapsed := time.Since(start); elapsed != 30*time.Second {
				t.Fatalf("unexpected idle timeout %v", elapsed)
			}
			return nil, r.Context().Err()
		}
		checkUploadAttempts(t, put, "JOB_UPLOAD_FAILED")
		if puts != 6 {
			t.Fatalf("got %d PUTs", puts)
		}
	})
}

func TestLakehouseExecuteUploadProgressExtendsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeJobTestFile(t, ".", "data", "original")
		put := func(r *http.Request) (*http.Response, error) {
			time.Sleep(20 * time.Second)
			assertExecutionUpload(t, r, "original")
			time.Sleep(20 * time.Second)
			if err := r.Context().Err(); err != nil {
				t.Fatal(err)
			}
			return jobHTTPResponse(http.StatusOK, ""), nil
		}
		checkUploadAttempts(t, put, "")
	})
}

func savedUpload(path, data string) map[string]any {
	file := executionUpload(data)
	file["usages"] = []any{executionInput("saved", path, data)}
	return file
}

func assertRestoredExecution(
	t *testing.T,
	flags []string,
	want map[string]any,
	files []map[string]any,
	expected []string,
) {
	t.Helper()
	const key = "123e4567-e89b-42d3-a456-426614174000"
	flags = append(flags, "--idempotency-key="+key)
	want["idempotencyKey"] = key
	submissions := 0
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/put" && len(expected) > 0 {
			assertExecutionUpload(t, r, expected[0])
			expected = expected[1:]
			return jobHTTPResponse(http.StatusNoContent, ""), nil
		}
		if r.URL.Path != "/rpc/executeLakehouseJob" {
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		assertJSONRequest(t, r, want)
		submissions++
		if submissions == 1 {
			return missingExecutionFiles(t, files...), nil
		}
		if len(expected) != 0 {
			t.Fatal("replayed before completing all uploads")
		}
		return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
	}))
	got := execute(t.Context(), options, executeJobArgs(flags...)...)
	if got.code != 0 || submissions != 2 {
		t.Fatalf("submissions=%d result=%#v", submissions, got)
	}
	assertNoInputSnapshots(t)
}

func assertUnavailableInput(t *testing.T, file map[string]any) {
	t.Helper()
	calls := 0
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 || r.URL.Path != "/rpc/executeLakehouseJob" {
			t.Fatal("unexpected upload or launch retry")
		}
		return missingExecutionFiles(t, file), nil
	}))
	got := execute(t.Context(), options, executeJobArgs("--async", "--format=json")...)
	assertFailure(t, got, 1, "JOB_INPUT_UNAVAILABLE")
	assertNoInputSnapshots(t)
}

func checkUploadAttempts(
	t *testing.T,
	put roundTripFunc,
	wantError string,
) {
	t.Helper()
	submissions := 0
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/put" {
			return put(r)
		}
		submissions++
		if submissions == 1 {
			return missingExecutionFiles(t, executionUpload("original")), nil
		}
		return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
	}))
	got := execute(t.Context(), options, executeJobArgs("--async", "--format=json", "--input-file=data=data")...)
	if wantError != "" {
		assertFailure(t, got, 1, wantError)
		if submissions != 1 || strings.Contains(got.stderr, "secret") {
			t.Fatalf("submissions=%d result=%#v", submissions, got)
		}
	} else if submissions != 2 || got.code != 0 {
		t.Fatalf("submissions=%d result=%#v", submissions, got)
	}
	assertNoInputSnapshots(t)
}

func executionInput(
	alias string,
	path string,
	data string,
) map[string]any {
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

func assertExecutionUpload(
	t *testing.T,
	r *http.Request,
	data string,
) {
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
