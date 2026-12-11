package cli_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const deleteJobMetadata = `{"@type":"type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.DeleteJobMetadata","jobId":"job-1"}`
const pendingJobDeletion = `{"id":"delete-op","done":false,"metadata":` + deleteJobMetadata + `}`

func TestLakehouseDeleteWaitsForOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const done = `{"id":"delete-op","done":true,"metadata":` + deleteJobMetadata + `,"response":{}}`
		deletes, polls := 0, 0
		var lastRequest time.Time
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			assertJobAPIHeaders(t, r)
			switch r.URL.Path {
			case "/rpc/deleteLakehouseJob":
				deletes++
				lastRequest = time.Now()
				assertJSONRequest(t, r, map[string]any{"jobId": "job-1"})
				if r.Header.Get("Idempotency-Key") != "" {
					t.Error("unexpected Idempotency-Key HTTP header")
				}
				return jobHTTPResponse(http.StatusOK, pendingJobDeletion), nil
			case "/rpc/getLakehouseOperation":
				polls++
				assertJSONRequest(t, r, map[string]any{"operationId": "delete-op"})
				delay := time.Since(lastRequest)
				lastRequest = time.Now()
				switch polls {
				case 1:
					return jobHTTPResponse(http.StatusTooManyRequests, `{}`), nil
				case 2:
					if delay != 2*time.Second {
						t.Errorf("poll delay after HTTP 429 = %v, want 2s", delay)
					}
					return jobHTTPResponse(http.StatusServiceUnavailable, `{}`), nil
				case 3:
					if delay != 4*time.Second {
						t.Errorf("poll delay after HTTP 503 = %v, want 4s", delay)
					}
					return jobHTTPResponse(http.StatusRequestTimeout, "{}"), nil
				case 4:
					if delay != 8*time.Second {
						t.Errorf("poll delay after HTTP 408 = %v, want 8s", delay)
					}
					return jobHTTPResponse(http.StatusOK, pendingJobDeletion), nil
				case 5:
					return jobHTTPResponse(http.StatusOK, `{"id":"delete-op","done":null}`), nil
				}
				return jobHTTPResponse(http.StatusOK, done), nil
			default:
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}
		}))
		result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id", "job-1", "--confirm=yes", "--format=json")
		if result.code != 0 || result.stderr != "" || deletes != 1 || polls != 6 {
			t.Fatalf("unexpected deletion result: %#v (delete requests %d, polls %d)", result, deletes, polls)
		}
		parsed := document(t, result.stdout)
		if parsed["jobId"] != "job-1" || parsed["operationId"] != "delete-op" {
			t.Fatalf("unexpected deletion result: %v", parsed)
		}
	})
}

func TestLakehouseDeleteDoesNotRetrySubmission(t *testing.T) {
	for _, test := range []struct {
		name         string
		transportErr error
		status       int
		code         string
	}{
		{name: "lost response", transportErr: io.ErrUnexpectedEOF, code: "API_UNAVAILABLE"},
		{name: "service unavailable", status: http.StatusServiceUnavailable, code: "API_ERROR"},
		{name: "request timeout", status: http.StatusRequestTimeout, code: "API_ERROR"},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if requests != 1 || r.URL.Path != "/rpc/deleteLakehouseJob" {
					t.Fatalf("unexpected request %d to %s", requests, r.URL)
				}
				if test.transportErr != nil {
					return nil, test.transportErr
				}
				return jobHTTPResponse(test.status, "{}"), nil
			}))

			result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1", "--confirm=yes", "--format=json")
			assertFailure(t, result, 1, test.code)
		})
	}
}

func TestLakehouseDeleteFailures(t *testing.T) {
	for _, test := range []struct {
		name       string
		rejected   bool
		pollBody   string
		pollStatus int
		interrupt  bool
		code       string
		exitCode   int
		apiDetail  string
	}{
		{
			name: "Delete rejects absent Job", rejected: true, code: "API_ERROR", exitCode: 1,
			apiDetail: "Permission denied.",
		},
		{
			name: "operation fails", code: "JOB_DELETE_FAILED", exitCode: 1, apiDetail: "Internal error",
			pollBody: `{"id":"delete-op","done":true,"metadata":` + deleteJobMetadata + `,"error":{"code":13,"message":"Internal error","details":[]}}`,
		},
		{
			name: "case-insensitive operation error", code: "JOB_DELETE_FAILED", exitCode: 1, apiDetail: "Internal error",
			pollBody: `{"id":"delete-op","done":true,"Error":{"Code":13,"Message":"Internal error"}}`,
		},
		{
			name: "operation error echoes token", code: "JOB_DELETE_FAILED", exitCode: 1,
			pollBody: `{"id":"delete-op","done":true,"error":{"code":13,"message":"Backend error: my-iam-token"}}`,
		},
		{
			name: "operation error contains terminal escape", code: "JOB_DELETE_FAILED", exitCode: 1,
			pollBody: `{"id":"delete-op","done":true,"error":{"code":13,"message":"Backend error: \u001b[31m"}}`,
		},
		{
			name: "long operation error", code: "JOB_DELETE_FAILED", exitCode: 1,
			pollBody:  `{"id":"delete-op","done":true,"error":{"code":13,"message":"` + strings.Repeat("x", 520) + `"}}`,
			apiDetail: strings.Repeat("x", 512) + "\u2026",
		},
		{name: "timeout", code: "TIMEOUT", exitCode: 1},
		{name: "deadline during HTTP 408 backoff", pollStatus: http.StatusRequestTimeout, code: "TIMEOUT", exitCode: 1},
		{name: "interrupted", interrupt: true, code: "INTERRUPTED", exitCode: 130},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				deletes, polls := 0, 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/rpc/deleteLakehouseJob":
						deletes++
						if test.rejected {
							return jobHTTPResponse(http.StatusForbidden, `{"code":"PERMISSION_DENIED","message":"Permission denied.","requestId":"request-1"}`), nil
						}
						return jobHTTPResponse(http.StatusOK, pendingJobDeletion), nil
					case "/rpc/getLakehouseOperation":
						polls++
						if test.interrupt {
							cancel()
							return nil, context.Canceled
						}
						if test.pollStatus != 0 {
							return jobHTTPResponse(test.pollStatus, "{}"), nil
						}
						if test.pollBody != "" {
							return jobHTTPResponse(http.StatusOK, test.pollBody), nil
						}
						return jobHTTPResponse(http.StatusOK, pendingJobDeletion), nil
					default:
						t.Fatalf("unexpected request %s", r.URL)
						return nil, nil
					}
				}))
				result := execute(ctx, options, "lakehouse", "jobs", "delete", "--job-id=job-1", "--confirm=yes", "--format=json", "--timeout=1500ms")
				assertFailure(t, result, test.exitCode, test.code)
				failure := document(t, result.stderr)["error"].(map[string]any)
				wantPolls := 1
				var wantOperation any = "delete-op"
				if test.rejected {
					wantPolls, wantOperation = 0, nil
					if failure["httpStatus"] != float64(http.StatusForbidden) ||
						failure["apiCode"] != "PERMISSION_DENIED" || failure["requestId"] != "request-1" {
						t.Errorf("unexpected API error details: %v", failure)
					}
				}
				if deletes != 1 || polls != wantPolls || failure["operationId"] != wantOperation {
					t.Errorf("error = %v, delete requests = %d, polls = %d", failure, deletes, polls)
				}
				if test.code == "JOB_DELETE_FAILED" && failure["operationErrorCode"] != float64(13) {
					t.Errorf("operation error code = %v, want 13", failure["operationErrorCode"])
				}
				if detail, _ := failure["apiMessage"].(string); detail != test.apiDetail {
					t.Errorf("API detail = %q, want %q", detail, test.apiDetail)
				}
			})
		})
	}
}

func TestLakehouseDeleteValidatesBeforeOpeningProfile(t *testing.T) {
	for _, test := range []struct {
		name     string
		args     []string
		code     string
		terminal bool
		exitCode int
	}{
		{name: "missing ID", args: []string{"--confirm=yes"}, code: "INVALID_USAGE", exitCode: 2},
		{name: "blank ID", args: []string{"--job-id= \t", "--confirm=yes"}, code: "INVALID_USAGE", exitCode: 2},
		{name: "ID longer than 50 characters", args: []string{"--job-id=" + strings.Repeat("ж", 51), "--confirm=yes"}, code: "INVALID_USAGE", exitCode: 2},
		{name: "positional ID", args: []string{"job-1", "--confirm=yes"}, code: "INVALID_USAGE", exitCode: 2},
		{name: "invalid confirmation", args: []string{"--job-id=job-1", "--confirm=no"}, code: "INVALID_USAGE", exitCode: 2},
		{name: "noninteractive without confirmation", args: []string{"--job-id=job-1"}, code: "CONFIRMATION_REQUIRED", exitCode: 2},
		{name: "JSON without confirmation", args: []string{"--job-id=job-1"}, code: "CONFIRMATION_REQUIRED", terminal: true, exitCode: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := testOptions(nil)
			options.UserConfigDir = func() (string, error) {
				t.Fatal("attempted to open a profile")
				return "", nil
			}
			options.IsTerminal = func(io.Reader) bool { return test.terminal }
			args := append([]string{"lakehouse", "jobs", "delete", "--format=json"}, test.args...)
			assertFailure(t, execute(t.Context(), options, args...), test.exitCode, test.code)
		})
	}
}

func TestLakehouseDeleteRequiresConfirmationWithoutTerminal(t *testing.T) {
	options := testOptions(nil)
	options.UserConfigDir = func() (string, error) {
		t.Fatal("attempted to open a profile")
		return "", nil
	}
	options.In = strings.NewReader("yes\n")
	result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1")
	if result.code != 2 || result.stdout != "" || !strings.Contains(result.stderr, "pass --confirm=yes") ||
		strings.Contains(result.stderr, "[y/N]") || strings.Contains(result.stderr, "Warning!") {
		t.Fatalf("unexpected noninteractive result: %#v", result)
	}
}

func TestLakehouseDeleteInteractiveConfirmation(t *testing.T) {
	const prompt = "Warning! Deleting this Job will make all of its runs inaccessible.\n" +
		`Delete Job "job-1"? [y/N] `
	calls := 0
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/rpc/deleteLakehouseJob" {
			t.Fatalf("unexpected request %s", r.URL)
		}
		calls++
		return jobHTTPResponse(http.StatusOK, `{"id":"delete-op","done":true,"metadata":`+deleteJobMetadata+`}`), nil
	}))
	options.IsTerminal = func(io.Reader) bool { return true }
	options.In = strings.NewReader("no\n")
	if result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1"); result.code != 1 ||
		result.stdout != "" || !strings.HasPrefix(result.stderr, prompt) ||
		!strings.Contains(result.stderr, "Job deletion cancelled") || calls != 0 {
		t.Fatalf("unexpected declined deletion: %#v (requests %d)", result, calls)
	}
	options.In = strings.NewReader("yes\n")
	if result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1"); result.code != 0 ||
		result.stdout != "Deleted Job \"job-1\".\n" || result.stderr != prompt || calls != 1 {
		t.Fatalf("unexpected confirmed deletion: %#v (requests %d)", result, calls)
	}
	result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1", "--confirm=yes")
	if result.code != 0 || result.stderr != "" || calls != 2 {
		t.Fatalf("unexpected preconfirmed deletion: %#v (requests %d)", result, calls)
	}
}

func TestLakehouseDeleteTimeoutStartsAfterConfirmation(t *testing.T) {
	for _, test := range []struct {
		name    string
		flag    string
		timeout time.Duration
	}{
		{name: "default", timeout: 10 * time.Minute},
		{name: "explicit", flag: "--timeout=2s", timeout: 2 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					deadline, ok := r.Context().Deadline()
					if !ok || time.Until(deadline) != test.timeout {
						t.Errorf("remaining timeout = %v, want %v", time.Until(deadline), test.timeout)
					}
					return jobHTTPResponse(http.StatusOK, `{"id":"delete-op","done":true}`), nil
				}))
				options.IsTerminal = func(io.Reader) bool { return true }
				stop := make(chan struct{})
				defer close(stop)
				options.In = readConfirmation(func(p []byte) (int, error) {
					select {
					case <-stop:
						return 0, io.EOF
					case <-time.After(11 * time.Minute):
						return copy(p, "yes\n"), io.EOF
					}
				})
				args := []string{"lakehouse", "jobs", "delete", "--job-id=job-1"}
				if test.flag != "" {
					args = append(args, test.flag)
				}
				if result := execute(t.Context(), options, args...); result.code != 0 {
					t.Fatal(result)
				}
			})
		})
	}
}

func TestLakehouseDeleteTimeoutInterruptsBlockedProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/rpc/deleteLakehouseJob" {
				t.Fatalf("unexpected request %s", r.URL)
			}
			return jobHTTPResponse(http.StatusOK, pendingJobDeletion), nil
		}))
		var stderr blockedProgress
		options.IsTerminal = func(io.Reader) bool { return true }
		options.In = strings.NewReader("yes\n")
		options.Err = &stderr
		args := []string{"lakehouse", "jobs", "delete", "--job-id=job-1", "--timeout=2s"}
		start := time.Now()
		code := cli.Execute(t.Context(), args, options)
		if code != 1 || time.Since(start) != 2*time.Second || !strings.Contains(stderr.String(), "command timed out") ||
			!strings.Contains(stderr.String(), "delete-op") {
			t.Fatalf("exit %d after %v, stderr %q", code, time.Since(start), stderr.String())
		}
	})
}

type blockedProgress struct{ bytes.Buffer }

func (w *blockedProgress) WriteContext(ctx context.Context, data []byte) (int, error) {
	if bytes.HasPrefix(data, []byte("Waiting for Job deletion")) {
		return (resultPipe{delay: time.Minute}).WriteContext(ctx, data)
	}
	return w.Write(data)
}

func TestLakehouseDeleteKeepsOperationIDOnInvalidResponse(t *testing.T) {
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, `{"id":" delete-op ","done":"false"}`), nil
	}))
	result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1", "--confirm=yes", "--format=json")
	assertFailure(t, result, 1, "API_INVALID_RESPONSE")
	if failure := document(t, result.stderr)["error"].(map[string]any); failure["operationId"] != " delete-op " {
		t.Fatalf("missing operation ID in %v", failure)
	}
}

func TestLakehouseDeleteKeepsOperationIDOnOutputFailure(t *testing.T) {
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, `{"id":"delete-op","done":true}`), nil
	}))
	var stderr bytes.Buffer
	options.Out, options.Err = brokenWriter{}, &stderr
	args := []string{"lakehouse", "jobs", "delete", "--job-id=job-1", "--confirm=yes", "--format=json"}
	code := cli.Execute(t.Context(), args, options)
	failure := document(t, stderr.String())["error"].(map[string]any)
	if code != 1 || failure["code"] != "COMMAND_FAILED" || failure["operationId"] != "delete-op" {
		t.Fatalf("exit %d, error %v", code, failure)
	}
}
