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
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const cancelJobInstanceAction = "cancelLakehouseJobInstance"

func TestLakehouseCancelJobInstance(t *testing.T) {
	for _, test := range []struct {
		name, flag, format, want string
		graceful                 bool
	}{
		{"default", "", "text", "Cancellation request accepted for JobInstance \"instance-1\".\n", false},
		{"graceful", "--graceful", "json", "{\"jobInstanceId\":\"instance-1\",\"accepted\":true}\n", true},
		{"explicit force", "--graceful=false", "json", "{\"jobInstanceId\":\"instance-1\",\"accepted\":true}\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := map[string]any{"jobInstanceId": "instance-1"}
			if test.graceful {
				payload["graceful"] = true
			}
			options := mockJobInstanceRead(t, cancelJobInstanceAction, payload, http.StatusOK, "{}")
			args := jobInstanceArgs("cancel", "--job-instance-id=instance-1", "--format="+test.format)
			if test.flag != "" {
				args = append(args, test.flag)
			}
			result := execute(t.Context(), options, args...)
			if result.code != 0 || result.stdout != test.want || result.stderr != "" {
				t.Fatalf("result = %#v, want successful acknowledgement %q", result, test.want)
			}
		})
	}
}

func TestLakehouseCancelJobInstanceValidatesBeforeOpeningProfile(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
	}{
		{"missing ID", nil},
		{"blank ID", []string{"--job-instance-id= \t"}},
		{"BOM ID", []string{"--job-instance-id=\ufeff"}},
		{"long ID", []string{"--job-instance-id=" + strings.Repeat("x", 51)}},
		{"positional ID", []string{"instance-1"}},
		{"invalid graceful flag", []string{"--job-instance-id=instance-1", "--graceful=maybe"}},
		{"unsupported idempotency key", []string{"--job-instance-id=instance-1", "--idempotency-key=key"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := testOptions(nil)
			options.UserConfigDir = func() (string, error) {
				t.Fatal("opened profile before validating cancellation arguments")
				return "", nil
			}
			options.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			})
			args := append(jobInstanceArgs("cancel", "--format=json"), test.args...)
			assertFailure(t, execute(t.Context(), options, args...), 2, "INVALID_USAGE")
		})
	}
}

func TestLakehouseCancelJobInstanceAcceptsIDAtLengthLimit(t *testing.T) {
	id := strings.Repeat("я", 50)
	options := mockJobInstanceRead(t, cancelJobInstanceAction,
		map[string]any{"jobInstanceId": id}, http.StatusOK, "{}")
	result := execute(t.Context(), options, jobInstanceArgs("cancel", "--job-instance-id="+id)...)
	if result.code != 0 || result.stderr != "" || !strings.Contains(result.stdout, id) {
		t.Fatalf("result = %#v, want successful acknowledgement for %q", result, id)
	}
}

func TestLakehouseCancelJobInstancePreservesServerErrors(t *testing.T) {
	// The fixtures model the HTTP wrapper for permission and precondition errors.
	// The CLI sends only Cancel, so it never needs to know the current run status.
	for _, test := range []struct {
		name, id, flag, apiMessage string
		status                     int
		uncertain                  bool
	}{
		{"unknown instance", "unknown", "", "Permission denied", http.StatusForbidden, false},
		{"inaccessible instance", "inaccessible", "", "Permission denied", http.StatusForbidden, false},
		{"already successful", "succeeded", "", "Cannot cancel a job instance that has already finished.", http.StatusBadRequest, false},
		{"already failed", "failed", "", "Cannot cancel a job instance that has already finished.", http.StatusBadRequest, false},
		{"already cancelled", "cancelled", "", "Cannot cancel a job instance that has already finished.", http.StatusBadRequest, false},
		{"natural completion wins race", "finished-during-cancel", "--graceful", "Cannot cancel a job instance that has already finished.", http.StatusBadRequest, false},
		{"gateway error", "instance-1", "", "Service unavailable", http.StatusServiceUnavailable, true},
		{"request timeout response", "instance-1", "", "Request timeout", http.StatusRequestTimeout, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const code = "GATEWAY_REQUEST_ERROR"
			body := `{"code":"` + code + `","message":"` + test.apiMessage + `","requestId":"request-1"}`
			payload := map[string]any{"jobInstanceId": test.id}
			args := jobInstanceArgs("cancel", "--job-instance-id="+test.id, "--format=json")
			if test.flag != "" {
				payload["graceful"] = true
				args = append(args, test.flag)
			}
			options := mockJobInstanceRead(t, cancelJobInstanceAction, payload, test.status, body)
			result := execute(t.Context(), options, args...)
			assertJobReadAPIError(t, result, test.status, code, test.apiMessage)
			_, hasWarning := document(t, result.stderr)["warning"]
			if hasWarning != test.uncertain {
				t.Fatalf("warning presence = %t, want %t (%s)", hasWarning, test.uncertain, result.stderr)
			}
		})
	}
}

func TestLakehouseCancelJobInstanceAllowsExplicitRepeat(t *testing.T) {
	// The initial graceful request and its explicit repeat can both succeed while
	// the service is still cancelling. A later explicit request can force a stop.
	for _, graceful := range []bool{true, true, false} {
		args := jobInstanceArgs("cancel", "--job-instance-id=instance-1")
		payload := map[string]any{"jobInstanceId": "instance-1"}
		if graceful {
			args = append(args, "--graceful")
			payload["graceful"] = true
		}
		options := mockJobInstanceRead(t, cancelJobInstanceAction, payload, http.StatusOK, "{}")
		result := execute(t.Context(), options, args...)
		if result.code != 0 || result.stdout != "Cancellation request accepted for JobInstance \"instance-1\".\n" || result.stderr != "" {
			t.Fatalf("result = %#v, want successful acknowledgement", result)
		}
	}
}

func TestLakehouseCancelJobInstanceAcceptsAdditionalResponseFields(t *testing.T) {
	options := mockJobInstanceRead(t, cancelJobInstanceAction,
		map[string]any{"jobInstanceId": "instance-1"}, http.StatusOK, `{"requestId":"request-1"}`)
	result := execute(t.Context(), options, jobInstanceArgs("cancel", "--job-instance-id=instance-1", "--format=json")...)
	assertJobInstanceOutput(t, result, `{"jobInstanceId":"instance-1","accepted":true}`, "json")
}

func TestLakehouseCancelJobInstancePreservesAcknowledgementOnOutputFailure(t *testing.T) {
	for _, test := range []struct {
		name, code string
		exit       int
	}{
		{"broken stdout", "COMMAND_FAILED", 1},
		{"SIGINT after acknowledgement", "INTERRUPTED", 130},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			options := mockJobInstanceRead(t, cancelJobInstanceAction,
				map[string]any{"jobInstanceId": "instance-1"}, http.StatusOK, "{}")
			var stderr bytes.Buffer
			options.Err = &stderr
			options.Out = brokenWriter{}
			if test.code == "INTERRUPTED" {
				options.Out = interruptOnCancelOutput{cancel: cancel}
			}
			code := cli.Execute(ctx, jobInstanceArgs("cancel", "--job-instance-id=instance-1", "--format=json"), options)
			result := execution{code: code, stderr: stderr.String()}
			assertFailure(t, result, test.exit, test.code)
			if warning := document(t, result.stderr)["warning"]; warning != `Cancellation request accepted for JobInstance "instance-1".` {
				t.Fatalf("warning = %#v, want acknowledgement of acceptance", warning)
			}
		})
	}
}

func TestLakehouseCancelJobInstanceRejectsInvalidAcknowledgement(t *testing.T) {
	for _, body := range []string{
		"", "null", "[]", "{", `{"error":{"code":"DENIED"}}`, `{"code":"GATEWAY_REQUEST_ERROR","message":"Permission denied"}`,
	} {
		t.Run(body, func(t *testing.T) {
			options := mockJobInstanceRead(t, cancelJobInstanceAction,
				map[string]any{"jobInstanceId": "instance-1"}, http.StatusOK, body)
			result := execute(t.Context(), options, jobInstanceArgs("cancel", "--job-instance-id=instance-1", "--format=json")...)
			assertFailure(t, result, 1, "API_INVALID_RESPONSE")
		})
	}
}

func TestLakehouseCancelJobInstanceDoesNotRetryLostResponse(t *testing.T) {
	for _, test := range []struct {
		name, code string
		response   *http.Response
		err        error
	}{
		{"lost headers", "API_UNAVAILABLE", nil, errors.New("connection dropped")},
		{"truncated body", "API_READ_FAILED", &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(brokenCancellationBody{})}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				assertCancelRequest(t, r)
				return test.response, test.err
			}))
			result := execute(t.Context(), options, jobInstanceArgs("cancel", "--job-instance-id=instance-1", "--format=json")...)
			assertFailure(t, result, 1, test.code)
			assertCancellationUncertain(t, result, calls)
		})
	}
}

func TestLakehouseCancelJobInstancePreservesLocalTimeoutAndInterrupt(t *testing.T) {
	for _, test := range []struct {
		name, code string
		exit       int
		cause      error
	}{
		{"timeout", "TIMEOUT", 1, nil},
		{"canceled context", "INTERRUPTED", 130, context.Canceled},
		{"SIGINT cause", "INTERRUPTED", 130, &output.Error{Code: "INTERRUPTED", Message: "command interrupted", ExitCode: 130}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				calls := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					assertCancelRequest(t, r)
					if test.cause != nil {
						cancel(test.cause)
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				}))
				args := jobInstanceArgs("cancel", "--job-instance-id=instance-1", "--timeout="+time.Second.String(), "--format=json")
				result := execute(ctx, options, args...)
				assertFailure(t, result, test.exit, test.code)
				assertCancellationUncertain(t, result, calls)
			})
		})
	}
}

func assertCancelRequest(t *testing.T, r *http.Request) {
	t.Helper()
	if r.URL.Path != "/rpc/"+cancelJobInstanceAction || r.Header.Get("Idempotency-Key") != "" {
		t.Errorf("unexpected cancellation request: %s %s", r.Method, r.URL)
	}
	assertJobAPIHeaders(t, r)
	assertJSONRequest(t, r, map[string]any{"jobInstanceId": "instance-1"})
}

func assertCancellationUncertain(t *testing.T, result execution, calls int) {
	t.Helper()
	warning, _ := document(t, result.stderr)["warning"].(string)
	if calls != 1 || result.stdout != "" || (!strings.Contains(warning, "Check the JobInstance status") ||
		!strings.Contains(warning, `"instance-1"`) || !strings.Contains(warning, "original Execute operation")) {
		t.Fatalf("calls = %d, result = %#v, want one Cancel request and uncertain result", calls, result)
	}
}

type brokenCancellationBody struct{}

func (brokenCancellationBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

type interruptOnCancelOutput struct {
	cancel context.CancelCauseFunc
}

func (writer interruptOnCancelOutput) Write([]byte) (int, error) {
	cause := &output.Error{Code: "INTERRUPTED", Message: "command interrupted", ExitCode: 130}
	writer.cancel(cause)
	return 0, cause
}
