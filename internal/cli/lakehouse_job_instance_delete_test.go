package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const instanceDeleteMetadata = `{"@type":"type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.DeleteJobInstanceMetadata","jobInstanceId":"instance-1"}`
const pendingInstanceDeletion = `{"id":"delete-instance-op","done":false,"metadata":` + instanceDeleteMetadata + `}`
const completedInstanceDeletion = `{"id":"delete-instance-op","done":true,"metadata":` + instanceDeleteMetadata +
	`,"response":{"@type":"type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.DeleteJobInstanceResponse"}}`

func TestLakehouseDeleteJobInstanceCompletesImmediately(t *testing.T) {
	for _, test := range []struct {
		format string
		want   string
	}{
		{format: "text", want: "Deleted JobInstance \"instance-1\".\n"},
		{format: "json", want: "{\"jobInstanceId\":\"instance-1\",\"operationId\":\"delete-instance-op\"}\n"},
	} {
		t.Run(test.format, func(t *testing.T) {
			requests := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				assertDeleteInstanceRequest(t, r)
				return jobHTTPResponse(http.StatusOK, completedInstanceDeletion), nil
			}))
			result := execute(t.Context(), options, deleteInstanceArgs("--confirm=yes", "--format="+test.format)...)
			if result.code != 0 || result.stdout != test.want || result.stderr != "" || requests != 1 {
				t.Fatalf("result = %#v, requests = %d", result, requests)
			}
		})
	}
}

func TestLakehouseDeleteJobInstanceWaitsForCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deletes, polls := 0, 0
		lastRequest := time.Now()
		var stdout, stderr bytes.Buffer
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/deleteLakehouseJobInstance":
				deletes++
				assertDeleteInstanceRequest(t, r)
				return jobHTTPResponse(http.StatusOK, pendingInstanceDeletion), nil
			case "/rpc/getLakehouseOperation":
				polls++
				assertJobAPIHeaders(t, r)
				assertJSONRequest(t, r, map[string]any{"operationId": "delete-instance-op"})
				if stdout.Len() != 0 || !strings.Contains(stderr.String(), "Waiting for JobInstance deletion") {
					t.Fatalf("stdout = %q, stderr = %q before completion", &stdout, &stderr)
				}
				wantDelay := []time.Duration{1, 2, 4, 8, 1}
				if polls > len(wantDelay) || time.Since(lastRequest) != wantDelay[polls-1]*time.Second {
					t.Fatalf("unexpected poll %d after %v", polls, time.Since(lastRequest))
				}
				lastRequest = time.Now()
				switch polls {
				case 1:
					body := deletionBodyReader(func(p []byte) (int, error) {
						return copy(p, completedInstanceDeletion), io.ErrUnexpectedEOF
					})
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
				case 2:
					return jobHTTPResponse(http.StatusRequestTimeout, `{}`), nil
				case 3:
					return jobHTTPResponse(http.StatusServiceUnavailable, `{}`), nil
				case 4:
					return jobHTTPResponse(http.StatusOK, pendingInstanceDeletion), nil
				default:
					return jobHTTPResponse(http.StatusOK, `{"id":"delete-instance-op","ID":"unrelated",`+
						`"done":true,"DONE":false,"metadata":{"note":"\ud83d","extra":1,"extra":2},"response":{"id":17},"extra":[1]}`), nil
				}
			default:
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}
		}))
		options.Out, options.Err = &stdout, &stderr
		code := cli.Execute(t.Context(), deleteInstanceArgs("--confirm=yes"), options)
		if code != 0 || deletes != 1 || polls != 5 || stdout.String() != "Deleted JobInstance \"instance-1\".\n" ||
			stderr.String() != "Waiting for JobInstance deletion (operation \"delete-instance-op\").\n" {
			t.Fatalf("exit %d, deletes %d, polls %d, stdout %q, stderr %q", code, deletes, polls, &stdout, &stderr)
		}
	})
}

func TestLakehouseDeleteJobInstanceSubmissionFailuresAreNotRetried(t *testing.T) {
	for _, test := range []struct {
		name      string
		transport error
		status    int
		gateway   string
		message   string
		code      string
		exitCode  int
	}{
		{name: "lost response after acceptance", transport: io.ErrUnexpectedEOF, code: "API_UNAVAILABLE", exitCode: 1},
		{name: "unavailable", status: 503, code: "API_ERROR", exitCode: 1},
		{name: "request timeout", status: 408, code: "API_ERROR", exitCode: 1},
		{name: "unknown instance", status: 403, gateway: "PERMISSION_DENIED", message: "Permission denied.", code: "API_ERROR", exitCode: 1},
		{name: "inaccessible instance", status: 403, gateway: "PERMISSION_DENIED", message: "Permission denied.", code: "API_ERROR", exitCode: 1},
		{name: "already deleted instance", status: 403, gateway: "PERMISSION_DENIED", message: "Permission denied.", code: "API_ERROR", exitCode: 1},
		{name: "unfinished instance", status: 400, gateway: "FAILED_PRECONDITION", message: "job instance has not finished", code: "API_ERROR", exitCode: 1},
		{name: "rejected token", status: 401, code: "AUTH_REJECTED", exitCode: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					assertDeleteInstanceRequest(t, r)
					if test.transport != nil {
						return nil, test.transport
					}
					resp := jobHTTPResponse(test.status, "{}")
					if test.gateway != "" {
						resp = jobHTTPResponse(test.status, `{"code":"`+test.gateway+`","message":"`+test.message+`","requestId":"bff-request","details":{"details":[]}}`)
					}
					return resp, nil
				}))
				result := execute(t.Context(), options, deleteInstanceArgs("--confirm=yes", "--format=json")...)
				assertFailure(t, result, test.exitCode, test.code)
				failure := document(t, result.stderr)["error"].(map[string]any)
				if requests != 1 || failure["operationId"] != nil {
					t.Fatalf("requests %d, error %v", requests, failure)
				}
				if test.gateway != "" && (failure["httpStatus"] != float64(test.status) || failure["apiCode"] != test.gateway ||
					failure["apiMessage"] != test.message || failure["requestId"] != "bff-request") {
					t.Errorf("error = %v", failure)
				}
			})
		})
	}
}

func TestLakehouseDeleteJobInstanceKeepsOperationIDOnFailure(t *testing.T) {
	for _, test := range []struct {
		name         string
		submission   string
		pollBody     string
		pollStatus   int
		cancel       bool
		code         string
		exitCode     int
		wantOpCode   float64
		wantAPICode  string
		wantAPIError string
	}{
		{name: "malformed submission", submission: `{"done":"true","id":"delete-instance-op"}`, code: "API_INVALID_RESPONSE", exitCode: 1},
		{name: "missing done leaves operation pending", pollBody: `{"id":"delete-instance-op","DONE":true}`, code: "TIMEOUT", exitCode: 1},
		{name: "duplicate done before ID", submission: `{"done":false,"done":true,"id":"delete-instance-op"}`,
			code: "API_INVALID_RESPONSE", exitCode: 1},
		{name: "duplicate error", submission: `{"id":"delete-instance-op","done":true,"error":{},"error":null}`,
			code: "API_INVALID_RESPONSE", exitCode: 1},
		{name: "duplicate error with alternate case", submission: `{"id":"delete-instance-op","done":true,"error":null,"Error":{}}`,
			code: "API_INVALID_RESPONSE", exitCode: 1},
		{name: "immediate operation failure", submission: `{"id":"delete-instance-op","done":true,"error":{"code":9,"message":"job instance has not finished"}}`,
			code: "JOB_INSTANCE_DELETE_FAILED", exitCode: 1, wantOpCode: 9, wantAPIError: "job instance has not finished"},
		{name: "polled operation failure", pollBody: `{"id":"delete-instance-op","done":true,"error":{"code":13,"message":"token: my-iam-token","details":[]}}`,
			code: "JOB_INSTANCE_DELETE_FAILED", exitCode: 1, wantOpCode: 13},
		{name: "duplicate keys in unused error details",
			submission: `{"id":"delete-instance-op","done":true,"error":{"code":9,"message":"Denied","details":[{"x":0,"x":1}]}}`,
			code:       "JOB_INSTANCE_DELETE_FAILED", exitCode: 1, wantOpCode: 9, wantAPIError: "Denied"},
		{name: "decimal operation code",
			pollBody: `{"id":"delete-instance-op","done":true,"error":{"code":9.0,"message":"Denied"}}`,
			code:     "JOB_INSTANCE_DELETE_FAILED", exitCode: 1, wantOpCode: 9, wantAPIError: "Denied"},
		{name: "operation code with exponent",
			submission: `{"id":"delete-instance-op","done":true,"error":{"code":9e0,"message":"Denied"}}`,
			code:       "JOB_INSTANCE_DELETE_FAILED", exitCode: 1, wantOpCode: 9, wantAPIError: "Denied"},
		{name: "operation code with shifted decimal point",
			pollBody: `{"id":"delete-instance-op","done":true,"error":{"code":900.0e-2,"message":"Denied"}}`,
			code:     "JOB_INSTANCE_DELETE_FAILED", exitCode: 1, wantOpCode: 9, wantAPIError: "Denied"},
		{name: "fractional operation code",
			submission: `{"id":"delete-instance-op","done":true,"error":{"code":9.00000000000000001,"message":"Denied"}}`,
			code:       "API_INVALID_RESPONSE", exitCode: 1},
		{name: "operation code with out-of-range exponent",
			submission: `{"id":"delete-instance-op","done":true,"error":{"code":9e999999999,"message":"Denied"}}`,
			code:       "API_INVALID_RESPONSE", exitCode: 1},
		{name: "duplicate operation code",
			submission: `{"id":"delete-instance-op","done":true,"error":{"code":9,"code":13,"message":"Denied"}}`,
			code:       "API_INVALID_RESPONSE", exitCode: 1},
		{name: "duplicate operation message",
			submission: `{"id":"delete-instance-op","done":true,"error":{"code":9,"message":"Denied","message":"Internal"}}`,
			code:       "API_INVALID_RESPONSE", exitCode: 1},
		{name: "wrong operation", pollBody: `{"id":"another-operation","done":true}`, code: "API_INVALID_RESPONSE", exitCode: 1},
		{name: "null done leaves operation pending", pollBody: `{"id":"delete-instance-op","done":null}`, code: "TIMEOUT", exitCode: 1},
		{name: "poll forbidden", pollStatus: 403, pollBody: `{"code":"PERMISSION_DENIED","message":"Permission denied."}`,
			code: "API_ERROR", exitCode: 1, wantAPICode: "PERMISSION_DENIED", wantAPIError: "Permission denied."},
		{name: "timeout during retry", pollStatus: 503, pollBody: `{}`, code: "TIMEOUT", exitCode: 1},
		{name: "cancelled while polling", cancel: true, code: "INTERRUPTED", exitCode: 130},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				deletes, polls := 0, 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/rpc/deleteLakehouseJobInstance":
						deletes++
						if test.submission != "" {
							return jobHTTPResponse(http.StatusOK, test.submission), nil
						}
						return jobHTTPResponse(http.StatusOK, pendingInstanceDeletion), nil
					case "/rpc/getLakehouseOperation":
						polls++
						if test.cancel {
							cancel()
							return nil, context.Canceled
						}
						if test.pollStatus != 0 {
							return jobHTTPResponse(test.pollStatus, test.pollBody), nil
						}
						return jobHTTPResponse(http.StatusOK, test.pollBody), nil
					default:
						t.Fatalf("unexpected request %s", r.URL)
						return nil, nil
					}
				}))
				result := execute(ctx, options, deleteInstanceArgs("--confirm=yes", "--format=json", "--timeout=1500ms")...)
				assertFailure(t, result, test.exitCode, test.code)
				failure := document(t, result.stderr)["error"].(map[string]any)
				wantPolls := 1
				if test.submission != "" {
					wantPolls = 0
				}
				if deletes != 1 || polls != wantPolls || failure["operationId"] != "delete-instance-op" {
					t.Errorf("deletes %d, polls %d, error %v", deletes, polls, failure)
				}
				if code, _ := failure["operationErrorCode"].(float64); code != test.wantOpCode {
					t.Errorf("operation error code = %v, want %v", code, test.wantOpCode)
				}
				code, _ := failure["apiCode"].(string)
				message, _ := failure["apiMessage"].(string)
				if code != test.wantAPICode || message != test.wantAPIError {
					t.Errorf("API error = %v", failure)
				}
			})
		})
	}
}

func TestLakehouseDeleteJobInstanceKeepsIDFromInterruptedResponse(t *testing.T) {
	for _, test := range []struct {
		name, body, code string
		readErr          error
		cancel           bool
		wantID           any
		exitCode         int
	}{
		{name: "full JSON with broken framing", body: pendingInstanceDeletion, readErr: io.ErrUnexpectedEOF,
			code: "API_READ_FAILED", wantID: "delete-instance-op", exitCode: 1},
		{name: "full JSON at cancellation", body: completedInstanceDeletion, readErr: io.EOF, cancel: true,
			code: "INTERRUPTED", wantID: "delete-instance-op", exitCode: 130},
		{name: "incomplete JSON", body: `{"id":"delete-instance-op","done":`, readErr: io.ErrUnexpectedEOF,
			code: "API_READ_FAILED", exitCode: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			requests := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				assertDeleteInstanceRequest(t, r)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(deletionBodyReader(func(p []byte) (int, error) {
					if test.cancel {
						cancel()
					}
					return copy(p, test.body), test.readErr
				}))}, nil
			}))
			result := execute(ctx, options, deleteInstanceArgs("--confirm=yes", "--format=json")...)
			assertFailure(t, result, test.exitCode, test.code)
			failure := document(t, result.stderr)["error"].(map[string]any)
			if requests != 1 || failure["operationId"] != test.wantID {
				t.Errorf("requests = %d, error = %v", requests, failure)
			}
		})
	}
}

func TestLakehouseDeleteJobInstanceRejectsUnusableOperationID(t *testing.T) {
	for _, test := range []struct {
		name, body string
	}{
		{name: "missing", body: `{"done":true}`},
		{name: "duplicate", body: `{"id":"different-op","done":true,"id":"delete-instance-op"}`},
		{name: "malformed Unicode", body: `{"id":"\ud83d","done":true}`},
		{name: "reflected credential", body: `{"id":"my-iam-token","done":true,"error":{"code":9,"message":"my-iam-token"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				assertDeleteInstanceRequest(t, r)
				return jobHTTPResponse(http.StatusOK, test.body), nil
			}))
			result := execute(t.Context(), options, deleteInstanceArgs("--confirm=yes", "--format=json")...)
			assertFailure(t, result, 1, "API_INVALID_RESPONSE")
			failure := document(t, result.stderr)["error"].(map[string]any)
			if requests != 1 || failure["operationId"] != nil || strings.Contains(result.stderr, "my-iam-token") {
				t.Fatalf("requests = %d, error = %s", requests, result.stderr)
			}
		})
	}
}

func TestLakehouseDeleteJobInstanceTrimsOperationIDInDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const operationID = " delete-instance-op "
		polls := 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/rpc/getLakehouseOperation" {
				polls++
				assertJSONRequest(t, r, map[string]any{"operationId": operationID})
				return jobHTTPResponse(http.StatusForbidden, `{"code":"PERMISSION_DENIED"}`), nil
			}
			assertDeleteInstanceRequest(t, r)
			return jobHTTPResponse(http.StatusOK, `{"id":"`+operationID+`","done":false}`), nil
		}))
		result := execute(t.Context(), options, deleteInstanceArgs("--confirm=yes", "--format=json")...)
		assertFailure(t, result, 1, "API_ERROR")
		failure := document(t, result.stderr)["error"].(map[string]any)
		if polls != 1 || failure["operationId"] != "delete-instance-op" {
			t.Fatalf("polls = %d, error = %v", polls, failure)
		}
	})
}

func TestLakehouseDeleteJobInstanceKeepsOperationIDOnOutputFailure(t *testing.T) {
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		assertDeleteInstanceRequest(t, r)
		return jobHTTPResponse(http.StatusOK, completedInstanceDeletion), nil
	}))
	var stderr bytes.Buffer
	options.Out, options.Err = brokenWriter{}, &stderr
	code := cli.Execute(t.Context(), deleteInstanceArgs("--confirm=yes", "--format=json"), options)
	failure := document(t, stderr.String())["error"].(map[string]any)
	if code != 1 || failure["code"] != "COMMAND_FAILED" || failure["operationId"] != "delete-instance-op" {
		t.Fatalf("exit %d, error %v", code, failure)
	}
}

func TestLakehouseDeleteJobInstanceValidatesBeforeOpeningProfile(t *testing.T) {
	for _, test := range []struct {
		name     string
		args     []string
		terminal bool
		code     string
	}{
		{name: "missing ID", args: []string{"--confirm=yes"}, code: "INVALID_USAGE"},
		{name: "blank ID", args: []string{"--job-instance-id=\ufeff \t", "--confirm=yes"}, code: "INVALID_USAGE"},
		{name: "extra positional argument", args: []string{"--job-instance-id=instance-1", "extra", "--confirm=yes"}, code: "INVALID_USAGE"},
		{name: "long ID", args: []string{"--job-instance-id=" + strings.Repeat("ж", 51), "--confirm=yes"}, code: "INVALID_USAGE"},
		{name: "invalid confirmation", args: []string{"--job-instance-id=instance-1", "--confirm=YES"}, code: "INVALID_USAGE"},
		{name: "empty confirmation", args: []string{"--job-instance-id=instance-1", "--confirm="}, code: "INVALID_USAGE"},
		{name: "invalid timeout", args: []string{"--job-instance-id=instance-1", "--confirm=yes", "--timeout=0s"}, code: "INVALID_USAGE"},
		{name: "JSON without confirmation", args: []string{"--job-instance-id=instance-1"}, terminal: true, code: "CONFIRMATION_REQUIRED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := testOptions(nil)
			options.UserConfigDir = func() (string, error) {
				t.Fatal("attempted to open a profile")
				return "", errors.New("profile opened")
			}
			options.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			})
			options.IsTerminal = func(io.Reader) bool { return test.terminal }
			args := jobInstanceArgs(append([]string{"delete", "--format=json"}, test.args...)...)
			assertFailure(t, execute(t.Context(), options, args...), 2, test.code)
		})
	}
}

func TestLakehouseDeleteJobInstanceRequiresTextConfirmationInNonInteractiveMode(t *testing.T) {
	for _, test := range []struct {
		name     string
		terminal bool
		flags    []string
	}{
		{name: "without terminal"},
		{name: "explicit noninteractive", terminal: true, flags: []string{"--non-interactive"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := testOptions(nil)
			options.IsTerminal = func(io.Reader) bool { return test.terminal }
			options.In = strings.NewReader("yes\n")
			options.UserConfigDir = func() (string, error) {
				t.Fatal("attempted to open a profile")
				return "", nil
			}
			result := execute(t.Context(), options, deleteInstanceArgs(test.flags...)...)
			if result.code != 2 || result.stdout != "" || !strings.Contains(result.stderr, "pass --confirm=yes") ||
				strings.Contains(result.stderr, "[y/N]") {
				t.Fatalf("result = %#v", result)
			}
		})
	}
}

func TestLakehouseDeleteJobInstanceConfirmationDeclined(t *testing.T) {
	for _, answer := range []string{"no\n", ""} {
		t.Run(answer, func(t *testing.T) {
			options := testOptions(nil)
			options.IsTerminal = func(io.Reader) bool { return true }
			options.In = strings.NewReader(answer)
			options.UserConfigDir = func() (string, error) {
				t.Fatal("attempted to open a profile")
				return "", errors.New("profile opened")
			}
			result := execute(t.Context(), options, deleteInstanceArgs()...)
			if result.code != 1 || result.stdout != "" || !strings.Contains(result.stderr, "Delete JobInstance \"instance-1\"? [y/N]") ||
				!strings.Contains(result.stderr, "JobInstance deletion cancelled") {
				t.Fatalf("result = %#v", result)
			}
		})
	}
}

func TestLakehouseDeleteJobInstanceTimeoutStartsAfterConfirmation(t *testing.T) {
	for _, test := range []struct {
		name    string
		timeout time.Duration
		flags   []string
	}{
		{name: "default timeout", timeout: 10 * time.Minute},
		{name: "explicit timeout", timeout: 2 * time.Second, flags: []string{"--timeout=2s"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					assertDeleteInstanceRequest(t, r)
					if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) != test.timeout {
						t.Errorf("remaining timeout = %v, want %v", time.Until(deadline), test.timeout)
					}
					return jobHTTPResponse(http.StatusOK, completedInstanceDeletion), nil
				}))
				options.IsTerminal = func(io.Reader) bool { return true }
				options.In = readConfirmation(func(p []byte) (int, error) {
					time.Sleep(11 * time.Minute)
					return copy(p, "yes\n"), io.EOF
				})
				result := execute(t.Context(), options, deleteInstanceArgs(test.flags...)...)
				if result.code != 0 || requests != 1 || result.stdout != "Deleted JobInstance \"instance-1\".\n" ||
					!strings.Contains(result.stderr, "Warning!") || !strings.Contains(result.stderr, "Delete JobInstance \"instance-1\"? [y/N]") {
					t.Fatalf("result = %#v, requests = %d", result, requests)
				}
			})
		})
	}
}

func TestLakehouseDeleteJobInstanceHelp(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "jobs", args: []string{"lakehouse", "jobs", "--help"}, want: []string{"delete", "execute", "instances"}},
		{name: "instances", args: jobInstanceArgs("--help"), want: []string{"get", "list", "delete"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := execute(t.Context(), testOptions(nil), test.args...)
			if result.code != 0 || result.stderr != "" {
				t.Fatalf("help result = %#v", result)
			}
			for _, name := range test.want {
				if strings.Count(result.stdout, "\n  "+name+" ") != 1 {
					t.Errorf("expected exactly one %q in help:\n%s", name, result.stdout)
				}
			}
		})
	}
}

type deletionBodyReader func([]byte) (int, error)

func (read deletionBodyReader) Read(p []byte) (int, error) { return read(p) }

func deleteInstanceArgs(flags ...string) []string {
	return jobInstanceArgs(append([]string{"delete", "--job-instance-id=instance-1"}, flags...)...)
}

func assertDeleteInstanceRequest(t *testing.T, r *http.Request) {
	t.Helper()
	assertJobAPIHeaders(t, r)
	if r.URL.Path != "/rpc/deleteLakehouseJobInstance" || r.URL.RawQuery != "" ||
		r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" ||
		r.Header.Get("Idempotency-Key") != "" {
		t.Errorf("unexpected Delete request: %s (%v)", r.URL, r.Header)
	}
	assertJSONRequest(t, r, map[string]any{"jobInstanceId": "instance-1"})
}
