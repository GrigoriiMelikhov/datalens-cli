package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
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
				assertJobMutationJSONRequest(t, r, map[string]any{"jobId": "job-1"})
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
					return jobHTTPResponse(http.StatusOK, pendingJobDeletion), nil
				}
				return jobHTTPResponse(http.StatusOK, done), nil
			default:
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}
		}))
		result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id", "job-1", "--confirm=yes", "--format=json")
		if result.code != 0 || result.stderr != "" || deletes != 1 || polls != 4 {
			t.Fatalf("unexpected deletion result: %#v (delete requests %d, polls %d)", result, deletes, polls)
		}
		parsed := document(t, result.stdout)
		if parsed["jobId"] != "job-1" || parsed["operationId"] != "delete-op" {
			t.Fatalf("unexpected deletion result: %v", parsed)
		}
	})
}

func TestLakehouseDeleteRetriesSubmissionWithSameKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var firstKey string
		deletes, polls := 0, 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			assertJobAPIHeaders(t, r)
			switch r.URL.Path {
			case "/rpc/deleteLakehouseJob":
				deletes++
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				key := assertJobIdempotencyKey(t, r, payload)
				if payload["jobId"] != "job-1" || len(payload) != 2 {
					t.Fatalf("unexpected Delete payload: %v", payload)
				}
				if deletes == 1 {
					firstKey = key
					return nil, errors.New("connection dropped after accepting Delete")
				}
				if key != firstKey {
					t.Fatal("Delete changed the idempotency key on retry")
				}
				if deletes == 2 {
					return jobHTTPResponse(http.StatusServiceUnavailable, `{}`), nil
				}
				return jobHTTPResponse(http.StatusOK, pendingJobDeletion), nil
			case "/rpc/getLakehouseOperation":
				polls++
				assertJSONRequest(t, r, map[string]any{"operationId": "delete-op"})
				return jobHTTPResponse(http.StatusOK, `{"id":"delete-op","done":true,"response":{}}`), nil
			default:
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}
		}))

		result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1", "--confirm=yes", "--format=json")
		if result.code != 0 || result.stderr != "" || deletes != 3 || polls != 1 {
			t.Fatalf("unexpected result: %#v (delete requests %d, polls %d)", result, deletes, polls)
		}
		if id := document(t, result.stdout)["operationId"]; id != "delete-op" {
			t.Fatalf("unexpected deletion operation: %v", id)
		}
	})
}

func TestLakehouseDeleteFailures(t *testing.T) {
	for _, test := range []struct {
		name      string
		rejected  bool
		pollBody  string
		interrupt bool
		code      string
		exitCode  int
		apiDetail string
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
		strings.Contains(result.stderr, "[y/N]") {
		t.Fatalf("unexpected noninteractive result: %#v", result)
	}
}

func TestLakehouseDeleteInteractiveConfirmation(t *testing.T) {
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
		result.stdout != "" || !strings.Contains(result.stderr, "Job deletion cancelled") || calls != 0 {
		t.Fatalf("unexpected declined deletion: %#v (requests %d)", result, calls)
	}
	options.In = strings.NewReader("yes\n")
	if result := execute(t.Context(), options, "lakehouse", "jobs", "delete", "--job-id=job-1"); result.code != 0 ||
		result.stdout != "Deleted Job \"job-1\".\n" || !strings.Contains(result.stderr, "Delete Job \"job-1\"? [y/N]") || calls != 1 {
		t.Fatalf("unexpected confirmed deletion: %#v (requests %d)", result, calls)
	}
}
