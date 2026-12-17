package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
)

func TestLakehouseExecuteOverrides(t *testing.T) {
	specs := []any{"c2-m8", "c4-m16"}
	arguments := []any{
		map[string]any{"name": "epochs", "value": "5"},
		map[string]any{"name": "filter", "value": "type=a,b"},
	}
	tests := []struct {
		name      string
		flags     []string
		overrides map[string]any
	}{
		{name: "saved configuration"},
		{
			name:      "compute specs only",
			flags:     []string{"--compute-spec=c2-m8,c4-m16"},
			overrides: map[string]any{"computeSpecifications": specs},
		},
		{
			name:      "repeated compute spec flags",
			flags:     []string{"--compute-spec=c2-m8", "--compute-spec=c4-m16"},
			overrides: map[string]any{"computeSpecifications": specs},
		},
		{
			name:      "arguments only",
			flags:     []string{"--arg", "epochs=5", "--arg", "filter=type=a,b"},
			overrides: map[string]any{"arguments": arguments},
		},
		{
			name:      "last argument value wins",
			flags:     []string{"--arg", "epochs=3", "--arg", "filter=type=a,b", "--arg", "epochs=5"},
			overrides: map[string]any{"arguments": arguments},
		},
		{
			name:  "output files only",
			flags: []string{"--output-file", "result=reports/run 1=a,b.csv", "--output-file=_log2=./logs/run.log"},
			overrides: map[string]any{
				"outputFiles": []any{
					map[string]any{"alias": "result", "path": "reports/run 1=a,b.csv"},
					map[string]any{"alias": "_log2", "path": "./logs/run.log"},
				},
			},
		},
		{
			name:  "preserve output file order with repeated alias and arguments",
			flags: []string{"--output-file=result=first.csv", "--output-file=result=second.csv", "--arg=epochs=5"},
			overrides: map[string]any{
				"outputFiles": []any{
					map[string]any{"alias": "result", "path": "first.csv"},
					map[string]any{"alias": "result", "path": "second.csv"},
				},
				"arguments": arguments[:1],
			},
		},
		{
			name:  "environment variables only",
			flags: []string{"--env", "MODE=train", "--env=FILTER=type=a,b", "--env", "MODE=test"},
			overrides: map[string]any{
				"environmentVariables": map[string]any{"MODE": "test", "FILTER": "type=a,b"},
			},
		},
		{
			name:  "empty and padded environment values with docker image",
			flags: []string{"--env=EMPTY=", "--env", "LABEL= a b ", "--env=LINES=a\r\nb", "--docker-image=python:3.13"},
			overrides: map[string]any{
				"environmentVariables": map[string]any{"EMPTY": "", "LABEL": " a b ", "LINES": "a\r\nb"},
				"dockerImageSpec":      map[string]any{"imageUrl": "python:3.13"},
			},
		},
		{
			name:  "docker image only",
			flags: []string{"--docker-image", "registry.example.com/team/train:v2"},
			overrides: map[string]any{
				"dockerImageSpec": map[string]any{"imageUrl": "registry.example.com/team/train:v2"},
			},
		},
		{
			name:  "docker image with compute specs and arguments",
			flags: []string{"--docker-image=python:3.13", "--compute-spec=c2-m8,c4-m16", "--arg=epochs=5", "--arg=filter=type=a,b"},
			overrides: map[string]any{
				"dockerImageSpec":       map[string]any{"imageUrl": "python:3.13"},
				"computeSpecifications": specs,
				"arguments":             arguments,
			},
		},
		{
			name:  "minimum working storage",
			flags: []string{"--working-storage-gib", "10"},
			overrides: map[string]any{
				"extendedWorkingStorage": map[string]any{"type": "SSD", "sizeGb": "10"},
			},
		},
		{
			name:  "maximum working storage with docker image",
			flags: []string{"--working-storage-gib=1024", "--docker-image=python:3.13"},
			overrides: map[string]any{
				"extendedWorkingStorage": map[string]any{"type": "SSD", "sizeGb": "1024"},
				"dockerImageSpec":        map[string]any{"imageUrl": "python:3.13"},
			},
		},
		{
			name:  "graceful shutdown without timeout",
			flags: []string{"--graceful-shutdown-signal", "SIGINT"},
			overrides: map[string]any{
				"gracefulShutdownParameters": map[string]any{"signal": "2"},
			},
		},
		{
			name:  "graceful shutdown with explicit zero timeout",
			flags: []string{"--graceful-shutdown-signal=15", "--graceful-shutdown-timeout=0s"},
			overrides: map[string]any{
				"gracefulShutdownParameters": map[string]any{
					"signal": "15", "timeout": map[string]any{"seconds": "0"},
				},
			},
		},
		{
			name:  "graceful shutdown with fractional timeout and arguments",
			flags: []string{"--graceful-shutdown-signal=SIGUSR1", "--graceful-shutdown-timeout=1.25s", "--arg=epochs=5"},
			overrides: map[string]any{
				"gracefulShutdownParameters": map[string]any{
					"signal": "10", "timeout": map[string]any{"seconds": "1", "nanos": float64(250000000)},
				},
				"arguments": arguments[:1],
			},
		},
		{
			name:      "both",
			flags:     []string{"--compute-spec=c2-m8, c4-m16", "--arg=epochs=5", "--arg", "filter=type=a,b"},
			overrides: map[string]any{"computeSpecifications": specs, "arguments": arguments},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			want := map[string]any{"jobId": "saved-job"}
			if test.overrides != nil {
				want["overrides"] = test.overrides
			}
			calls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				assertJobAPIHeaders(t, r)
				if r.URL.Path != "/rpc/executeLakehouseJob" {
					t.Fatalf("unexpected request %s", r.URL)
				}
				assertJobMutationJSONRequest(t, r, want)
				return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
			}))

			flags := append([]string{"--async", "--format=json"}, test.flags...)
			result := execute(t.Context(), options, executeJobArgs(flags...)...)
			const wantResult = "{\"jobInstanceId\":\"instance\",\"operationId\":\"operation\"}\n"
			if result.code != 0 || result.stdout != wantResult || result.stderr != "" || calls != 1 {
				t.Fatalf("unexpected execution result after %d calls: %#v", calls, result)
			}
		})
	}
}

func TestLakehouseExecuteRetriesHTTP2ResetBeforeHeaders(t *testing.T) {
	keys := make(chan string, 2)
	options := mockHTTP2JobOptions(t, func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		select {
		case keys <- assertJobIdempotencyKey(t, r, payload):
		default:
			t.Error("unexpected extra Execute request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(keys) == 1 {
			panic(http.ErrAbortHandler)
		}
		io.WriteString(w, acceptedJobExecution)
	})
	got := execute(t.Context(), options, executeJobArgs("--async", "--format=json")...)
	if got.code != 0 || len(keys) != 2 {
		t.Fatalf("requests=%d result=%#v", len(keys), got)
	}
	if first, retry := <-keys, <-keys; first != retry {
		t.Fatal("Execute changed the idempotency key after a stream reset")
	}
	if ids := document(t, got.stdout); ids["jobInstanceId"] != "instance" || ids["operationId"] != "operation" {
		t.Fatalf("unexpected IDs: %v", ids)
	}
}

func TestLakehouseExecuteRetriesSubmissionWithSameKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var firstRequest []byte
		var attempts int
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			assertJobAPIHeaders(t, r)
			if r.URL.Path != "/rpc/executeLakehouseJob" {
				t.Fatalf("unexpected request %s", r.URL)
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatal(err)
			}
			assertJobIdempotencyKey(t, r, payload)
			attempts++
			if attempts == 1 {
				firstRequest = data
			} else if !bytes.Equal(data, firstRequest) {
				t.Fatalf("Execute changed the request on attempt %d", attempts)
			}
			switch attempts {
			case 1:
				return jobHTTPResponse(http.StatusServiceUnavailable, `{}`), nil
			case 2:
				return nil, io.ErrUnexpectedEOF
			case 3:
				<-r.Context().Done()
				return nil, r.Context().Err()
			case 4:
				// Exercise Winsock WSAECONNRESET on all platforms.
				return nil, os.NewSyscallError("WSARecv", syscall.Errno(10054))
			case 5:
				return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
			default:
				t.Fatalf("unexpected Execute attempt %d", attempts)
				return nil, nil
			}
		}))

		result := execute(t.Context(), options, executeJobArgs("--async", "--format=json", "--arg", "epochs=5")...)
		const want = "{\"jobInstanceId\":\"instance\",\"operationId\":\"operation\"}\n"
		if result.code != 0 || result.stdout != want || result.stderr != "" || attempts != 5 {
			t.Fatalf("unexpected execution result after %d attempts: %#v", attempts, result)
		}
	})
}

func TestLakehouseExecuteReusesKeyAfterSubmissionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var key string
		var attempts int
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/rpc/executeLakehouseJob" {
				t.Fatalf("unexpected request %s", r.URL)
			}
			attempts++
			if attempts == 1 {
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				key = assertJobIdempotencyKey(t, r, payload)
				return nil, io.ErrUnexpectedEOF
			}
			assertJSONRequest(t, r, map[string]any{"jobId": "saved-job", "idempotencyKey": key})
			if attempts == 2 {
				return jobHTTPResponse(http.StatusServiceUnavailable, `{}`), nil
			}
			return jobHTTPResponse(http.StatusOK, acceptedJobExecution), nil
		}))

		result := execute(t.Context(), options, executeJobArgs("--format=json", "--timeout=2s")...)
		assertFailure(t, result, 1, "TIMEOUT")
		failure := document(t, result.stderr)["error"].(map[string]any)
		if attempts != 2 || failure["idempotencyKey"] != key || failure["operationId"] != nil {
			t.Fatalf("unexpected timeout after %d attempts: %v", attempts, failure)
		}
		message, _ := failure["message"].(string)
		if !strings.Contains(message, "Could not confirm whether the request was accepted.") ||
			!strings.Contains(message, "--idempotency-key") {
			t.Fatalf("expected a retry hint in the timeout: %v", failure)
		}

		reportedKey := failure["idempotencyKey"].(string)
		result = execute(t.Context(), options, executeJobArgs("--async", "--idempotency-key="+reportedKey)...)
		if attempts != 3 || result.code != 0 || !strings.Contains(result.stdout, "Started JobInstance instance") || result.stderr != "" {
			t.Fatalf("unexpected execution result after retry: %#v (attempts: %d)", result, attempts)
		}
	})
}

func TestLakehouseExecuteSubmissionRecoveryOutput(t *testing.T) {
	const retryKey = "123E4567-E89B-42D3-A456-426614174000"
	tests := []struct {
		name      string
		responses []int
		wantKey   bool
		wantError string
	}{
		{
			name: "definite validation rejection", responses: []int{http.StatusBadRequest},
			wantError: "Invalid job configuration.",
		},
		{
			name: "lost response followed by validation rejection", responses: []int{0, http.StatusBadRequest},
			wantKey: true, wantError: "Invalid job configuration.",
		},
		{
			name: "deadline after rate limiting", responses: []int{http.StatusTooManyRequests, http.StatusTooManyRequests},
			wantError: "command timed out",
		},
		{
			name: "deadline after service unavailable", responses: []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable},
			wantKey: true, wantError: "command timed out",
		},
		{
			name: "response without an operation ID", responses: []int{http.StatusOK},
			wantKey: true, wantError: "Invalid Lakehouse Job operation response.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/rpc/executeLakehouseJob" || attempts >= len(test.responses) {
						t.Fatalf("unexpected request %s on attempt %d", r.URL, attempts+1)
					}
					assertJSONRequest(t, r, map[string]any{"jobId": "saved-job", "idempotencyKey": retryKey})
					status := test.responses[attempts]
					attempts++
					switch status {
					case 0:
						return nil, io.ErrUnexpectedEOF
					case http.StatusBadRequest:
						return jobHTTPResponse(status, `{"message":"Invalid job configuration."}`), nil
					default:
						return jobHTTPResponse(status, `{}`), nil
					}
				}))

				result := execute(t.Context(), options, executeJobArgs("--idempotency-key="+retryKey, "--timeout=2s")...)
				notices := logOutputWithoutDirectory(t, result.stdout)
				if result.code != 1 || strings.Contains(notices, "Error:") || strings.Contains(notices, "Started JobInstance") ||
					attempts != len(test.responses) || !strings.HasPrefix(result.stderr, "Error: ") ||
					!strings.Contains(result.stderr, test.wantError) {
					t.Fatalf("unexpected execution error after %d attempts: %#v", attempts, result)
				}
				showsKey := strings.Contains(result.stderr, " (idempotency key: \""+retryKey+"\")")
				showsHint := strings.Contains(result.stderr, "Could not confirm whether the request was accepted.") &&
					strings.Contains(result.stderr, "--idempotency-key")
				if showsKey != test.wantKey || showsHint != test.wantKey {
					t.Errorf("execution error has key %t and retry hint %t, want both %t: %q",
						showsKey, showsHint, test.wantKey, result.stderr)
				}
			})
		})
	}
}

func TestLakehouseExecutePollTimeoutReportsOperationID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(http.StatusOK, pendingJobExecution), nil
			case "/rpc/getLakehouseOperation":
				assertJSONRequest(t, r, map[string]any{"operationId": "operation"})
				return nil, io.ErrUnexpectedEOF
			default:
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}
		}))

		result := execute(t.Context(), options, executeJobArgs("--format=json", "--timeout=2s")...)
		assertFailure(t, result, 1, "TIMEOUT")
		failure := document(t, result.stderr)["error"].(map[string]any)
		if failure["operationId"] != "operation" || failure["idempotencyKey"] != nil ||
			strings.Contains(result.stderr, "--idempotency-key") {
			t.Fatalf("unexpected poll timeout: %v", failure)
		}
	})
}

func TestLakehouseExecutePollsUntilInstanceID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls int
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			assertJobAPIHeaders(t, r)
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(http.StatusOK, pendingJobExecution), nil
			case "/rpc/getLakehouseOperation":
				polls++
				assertJSONRequest(t, r, map[string]any{"operationId": "operation"})
				switch polls {
				case 1:
					return jobHTTPResponse(http.StatusOK, pendingJobExecution), nil
				case 2:
					response := strings.Replace(pendingJobExecution, `"done":false`, `"done":null`, 1)
					return jobHTTPResponse(http.StatusOK, response), nil
				}
				response := strings.Replace(acceptedJobExecution, `"id":"instance"`, `"id":"  instance  "`, 1)
				return jobHTTPResponse(http.StatusOK, response), nil
			default:
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}
		}))

		result := execute(t.Context(), options, executeJobArgs("--async")...)
		const want = "Started JobInstance instance (operation ID: operation).\n"
		if result.code != 0 || result.stdout != want || polls != 3 {
			t.Fatalf("unexpected execution result after %d polls: %#v", polls, result)
		}
	})
}

func TestLakehouseExecuteHTTPFailure(t *testing.T) {
	tests := []struct {
		name, body, code, message string
		flags                     []string
	}{
		{
			name:    "invalid override",
			body:    `{"code":"GATEWAY_REQUEST_ERROR","message":"Unknown compute specification.","details":{"grpcCode":3}}`,
			code:    "GATEWAY_REQUEST_ERROR",
			message: "Unknown compute specification.",
			flags:   []string{"--compute-spec=unknown"},
		},
		{
			name: "missing input files",
			body: `{"code":"GATEWAY_REQUEST_ERROR","message":"Some execution files are missing.","details":{"grpcCode":9,"details":[{` +
				`"@type":"type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.MissingFilesForExecution"}]}}`,
			code:    "GATEWAY_REQUEST_ERROR",
			message: "Some execution files are missing.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/rpc/executeLakehouseJob" {
					t.Fatalf("unexpected request %s", r.URL)
				}
				return jobHTTPResponse(http.StatusBadRequest, test.body), nil
			}))

			flags := append([]string{"--format=json"}, test.flags...)
			result := execute(t.Context(), options, executeJobArgs(flags...)...)
			assertFailure(t, result, 1, "API_ERROR")
			failure := document(t, result.stderr)["error"].(map[string]any)
			if failure["apiCode"] != test.code || failure["apiMessage"] != test.message {
				t.Fatalf("unexpected error details: %v", failure)
			}
		})
	}
}

func TestLakehouseExecuteOperationFailure(t *testing.T) {
	const rejected = `{"id":"operation","done":false,"metadata":{},"error":{"code":9,"message":"Execution rejected.","details":[]}}`
	const failedAfterAcceptance = `{"id":"operation","done":true,"metadata":{
		"@type":"type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.ExecuteJobMetadata",
		"metadata":{"id":"  instance  ","jobId":"saved-job","status":"FAILED"}},
		"error":{"code":13,"message":"Execution failed.","details":[]}}`

	tests := []struct {
		name, response, format, apiMessage, instanceID string
		operationCode                                  int
		poll                                           bool
	}{
		{
			name: "rejected before an instance was created", response: rejected, format: "json",
			apiMessage: "Execution rejected.", operationCode: 9, poll: true,
		},
		{
			name: "initial response includes a failed instance", response: failedAfterAcceptance, format: "json",
			apiMessage: "Execution failed.", instanceID: "instance", operationCode: 13,
		},
		{
			name: "poll response includes a failed instance", response: failedAfterAcceptance, format: "text",
			apiMessage: "Execution failed.", instanceID: "instance", operationCode: 13, poll: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failurePath := "/rpc/executeLakehouseJob"
				if test.poll {
					failurePath = "/rpc/getLakehouseOperation"
				}
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if test.poll && r.URL.Path == "/rpc/executeLakehouseJob" {
						return jobHTTPResponse(http.StatusOK, pendingJobExecution), nil
					}
					if r.URL.Path != failurePath {
						t.Fatalf("unexpected request %s", r.URL)
					}
					return jobHTTPResponse(http.StatusOK, test.response), nil
				}))

				result := execute(t.Context(), options, executeJobArgs("--async", "--format="+test.format)...)
				if result.code != 1 || result.stdout != "" {
					t.Fatalf("unexpected execution result: %#v", result)
				}
				if test.format == "text" {
					const want = "Error: Job execution failed. Execution failed. (operation error code: 13) (JobInstance ID: \"instance\") (operation ID: \"operation\")\n"
					if !strings.HasSuffix(result.stderr, want) {
						t.Fatalf("unexpected execution error: %q", result.stderr)
					}
					return
				}

				assertFailure(t, result, 1, "JOB_EXECUTE_FAILED")
				failure := document(t, result.stderr)["error"].(map[string]any)
				if failure["operationId"] != "operation" || failure["apiMessage"] != test.apiMessage ||
					failure["operationErrorCode"] != float64(test.operationCode) || failure["idempotencyKey"] != nil {
					t.Fatalf("unexpected error details: %v", failure)
				}
				if instanceID, exists := failure["jobInstanceId"]; test.instanceID == "" && exists ||
					test.instanceID != "" && instanceID != test.instanceID {
					t.Errorf("jobInstanceId = %v (present: %t), want %q", instanceID, exists, test.instanceID)
				}
			})
		})
	}
}

func TestLakehouseExecuteRequiresInstanceIDInMetadata(t *testing.T) {
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/rpc/executeLakehouseJob" {
			t.Fatalf("unexpected request %s", r.URL)
		}
		return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":true,"metadata":[],"response":{"returnCode":0}}`), nil
	}))

	result := execute(t.Context(), options, executeJobArgs("--format=json")...)
	assertFailure(t, result, 1, "API_INVALID_RESPONSE")
	failure := document(t, result.stderr)["error"].(map[string]any)
	if failure["operationId"] != "operation" {
		t.Fatalf("unexpected error details: %v", failure)
	}
}

func TestLakehouseExecuteRejectsInvalidFlags(t *testing.T) {
	for _, flag := range []string{
		"--follow", "--offset=1", "--output=run.json", "--timeout=0", "--timeout=-1s",
		"--job-id=", "--job-id=" + strings.Repeat("x", 51), "--compute-spec=", "--compute-spec=c2-m8,,c4-m16",
		"--arg=epochs=", "--arg=epochs=  ", "--arg=epochs", "--arg=5=x",
		"--output-file=", "--output-file=result", "--output-file==report.csv", "--output-file=9bad=report.csv",
		"--output-file=a-b=report.csv", "--output-file=result=", "--output-file=result=   ",
		"--env=", "--env=MODE", "--env==value", "--env=   =value",
		"--docker-image=", "--docker-image=   ",
		"--working-storage-gib=", "--working-storage-gib=9", "--working-storage-gib=1025",
		"--working-storage-gib=-10", "--working-storage-gib=10.5", "--working-storage-gib=100GiB",
		"--graceful-shutdown-signal=", "--graceful-shutdown-signal=9", "--graceful-shutdown-signal=SIGKILL",
		"--graceful-shutdown-timeout=30s", "--graceful-shutdown-timeout=0s",
		"--idempotency-key=", "--idempotency-key=retry-key",
		"--idempotency-key=123e4567e89b42d3a456426614174000",
		"--idempotency-key=123e4567-e89b-42d3-a456-42661417400z",
		"--idempotency-key=123e4567-e89b-42d3-a456-426614174000\n",
	} {
		t.Run(flag, func(t *testing.T) {
			assertInvalidExecuteFlags(t, flag)
		})
	}
	for _, timeout := range []string{"-1s", "invalid", ""} {
		t.Run("graceful shutdown timeout "+timeout, func(t *testing.T) {
			assertInvalidExecuteFlags(t, "--graceful-shutdown-signal=SIGTERM", "--graceful-shutdown-timeout="+timeout)
		})
	}
}

func assertInvalidExecuteFlags(t *testing.T, flags ...string) {
	t.Helper()
	options := testOptions(nil)
	options.UserConfigDir = func() (string, error) {
		t.Fatal("attempted to open a profile")
		return "", nil
	}
	options.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request %s", r.URL)
		return nil, nil
	})
	args := append([]string{"--format=json"}, flags...)
	result := execute(t.Context(), options, executeJobArgs(args...)...)
	assertFailure(t, result, 2, "INVALID_USAGE")
}

const pendingJobExecution = `{"id":"operation","done":false,"metadata":{
  "@type":"type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.ExecuteJobMetadata",
  "metadata":{"jobId":"saved-job"}}}`
const acceptedJobExecution = `{"id":"operation","done":false,"metadata":{
  "@type":"type.googleapis.com/yandex.cloud.priv.lakehouse.platform.v1.jobs.ExecuteJobMetadata",
  "metadata":{"id":"instance","jobId":"saved-job","createdAt":{"seconds":"1796810400","nanos":0},"status":"EXECUTING"}}}`

func executeJobArgs(flags ...string) []string {
	return append([]string{"lakehouse", "jobs", "execute", "--job-id=saved-job"}, flags...)
}
