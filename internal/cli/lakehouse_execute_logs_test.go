package cli_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const executeStart = "Started JobInstance \"instance\" (operation ID: \"operation\").\n"

func TestLakehouseExecuteWaitsForFinalLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry := logRecord("OUT", "same")
		pages := []string{
			logBatch("0", false), logBatch("0", false, entry), logBatch("0", false),
			logBatch("7", true, entry, logRecord("ERR", "tail")),
		}
		offsets := []string{"", "", "1", "1"}
		reads, polls := 0, 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			assertJobAPIHeaders(t, r)
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				assertJobMutationJSONRequest(t, r, map[string]any{"jobId": "saved-job"})
				return jobHTTPResponse(200, pendingJobExecution), nil
			case "/rpc/getLakehouseOperation":
				assertJSONRequest(t, r, map[string]any{"operationId": "operation"})
				polls++
				if polls == 1 {
					return jobHTTPResponse(200, acceptedJobExecution), nil
				}
				return jobHTTPResponse(200, `{"id":"operation","done":true,"response":{"returnCode":0}}`), nil
			case jobLogsPath:
				offset := checkLogRequest(t, r)
				if reads >= len(pages) || offset != offsets[reads] {
					t.Fatalf("unexpected read %d with offset %q", reads, offset)
				}
				reads++
				return jobHTTPResponse(200, pages[reads-1]), nil
			}
			t.Errorf("unexpected request %s", r.URL)
			return jobHTTPResponse(400, "{}"), nil
		}))
		start := time.Now()
		got := execute(t.Context(), options, executeJobArgs()...)
		if got.code != 0 || got.stderr != "tail\n" || reads != 4 || polls != 2 || time.Since(start) != 9*time.Second {
			t.Fatalf("result=%#v, reads=%d polls=%d elapsed=%v", got, reads, polls, time.Since(start))
		}
		const want = "Waiting for JobInstance ID (operation \"operation\").\nStarted JobInstance \"instance\" (operation ID: \"operation\").\nsame\nsame\nJobInstance \"instance\" completed successfully.\n"
		if logOutputWithoutDirectory(t, got.stdout) != want {
			t.Fatalf("stdout=%q", got.stdout)
		}
	})
}

func TestLakehouseExecuteRetriesLogReadAndWaitsForOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry := logRecord("OUT", "one")
		reads, polls := 0, 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(200, acceptedJobExecution), nil
			case "/rpc/getLakehouseOperation":
				polls++
				if polls < 47 {
					return jobHTTPResponse(200, acceptedJobExecution), nil
				}
				return jobHTTPResponse(200, `{"id":"operation","done":true,"response":{"returnCode":0}}`), nil
			case jobLogsPath:
				offset := checkLogRequest(t, r)
				reads++
				if reads == 1 {
					return jobHTTPResponse(200, logBatch("41", false, entry)), nil
				}
				if offset != "42" {
					t.Fatalf("offset=%q", offset)
				}
				switch reads {
				case 2:
					return nil, io.ErrUnexpectedEOF
				case 3:
					return jobHTTPResponse(503, "{}"), nil
				case 4:
					return jobHTTPResponse(408, "{}"), nil
				case 5:
					<-r.Context().Done()
					return nil, r.Context().Err()
				case 6:
					return jobHTTPResponse(200, logBatch("42", true, entry)), nil
				}
			}
			t.Errorf("unexpected request %s", r.URL)
			return jobHTTPResponse(400, "{}"), nil
		}))
		start := time.Now()
		got := execute(t.Context(), options, executeJobArgs("--format=json")...)
		if got.code != 0 || polls != 47 || reads != 6 || time.Since(start) != 47*3*time.Second {
			t.Fatalf("result=%#v polls=%d reads=%d elapsed=%s", got, polls, reads, time.Since(start))
		}
		assertLogsJSON(t, got.stdout, "["+entry+","+entry+"]")
		if got.stderr != "{\"jobInstanceId\":\"instance\",\"operationId\":\"operation\"}\n" {
			t.Fatalf("stderr=%q", got.stderr)
		}
	})
}

func TestLakehouseExecuteResumeAfterInterruptOrTimeout(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				entry := logRecord("OUT", "first\n")
				calls := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/rpc/executeLakehouseJob":
						return jobHTTPResponse(200, acceptedJobExecution), nil
					case "/rpc/getLakehouseOperation":
						return jobHTTPResponse(200, acceptedJobExecution), nil
					case jobLogsPath:
						offset := checkLogRequest(t, r)
						calls++
						if calls == 1 {
							return jobHTTPResponse(200, logBatch("42", false, entry)), nil
						}
						if offset != "43" {
							t.Fatalf("offset=%q", offset)
						}
						if format == "text" {
							cancel()
						}
						return jobHTTPResponse(200, logBatch("0", false)), nil
					}
					t.Errorf("unexpected RPC %s", r.URL)
					return jobHTTPResponse(400, "{}"), nil
				}))
				result := execute(ctx, options, executeJobArgs("--profile=jobs", "--format="+format, "--timeout=1500ms")...)
				const hint = "datalens lakehouse jobs instances attach --profile=jobs --job-instance-id=instance --offset=43"
				if format == "text" {
					if result.code != 130 || calls != 2 || logOutputWithoutDirectory(t, result.stdout) != executeStart+"first\n" || !strings.Contains(result.stderr, "\n"+hint+"\n") {
						t.Fatalf("result=%#v calls=%d", result, calls)
					}
					return
				}
				assertLogsJSON(t, result.stdout, "["+entry+"]")
				data := document(t, result.stderr)
				failure := data["error"].(map[string]any)
				if result.code != 1 || calls != 2 || failure["code"] != "TIMEOUT" || failure["jobInstanceId"] != "instance" || failure["operationId"] != "operation" || data["resumeCommand"] != hint {
					t.Fatalf("result=%#v calls=%d", result, calls)
				}
			})
		})
	}
}

func TestLakehouseExecuteResumeReplaysPartiallyWrittenBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/executeLakehouseJob":
			return jobHTTPResponse(200, acceptedJobExecution), nil
		case jobLogsPath:
			return jobHTTPResponse(200, logBatch("2", false, logRecord("OUT", "one"), logRecord("OUT", "two"))), nil
		}
		t.Errorf("unexpected RPC %s", r.URL)
		return jobHTTPResponse(400, "{}"), nil
	}))
	var stdout, stderr bytes.Buffer
	options.Out = probeLogWriter{write: func(_ context.Context, data []byte) (int, error) {
		if string(data) == "one\n" {
			cancel()
		}
		return stdout.Write(data)
	}}
	options.Err = &stderr
	code := cli.Execute(ctx, executeJobArgs(), options)
	if code != 130 || logOutputWithoutDirectory(t, stdout.String()) != executeStart+"one\n" || !strings.Contains(stderr.String(), "attach --profile=jobs --job-instance-id=instance --offset=0\n") {
		t.Fatalf("exit=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestLakehouseExecuteAsyncOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run data.json")
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/rpc/executeLakehouseJob" {
			t.Fatalf("unexpected request %s", r.URL)
		}
		assertJobMutationJSONRequest(t, r, map[string]any{"jobId": "saved-job"})
		return jobHTTPResponse(200, acceptedJobExecution), nil
	}))
	got := execute(t.Context(), options, executeJobArgs("--async", "--output", path)...)
	data, err := os.ReadFile(path)
	if got.code != 0 || got.stdout != "" || got.stderr != "" || err != nil || string(data) != "{\"jobInstanceId\":\"instance\",\"operationId\":\"operation\"}\n" {
		t.Fatalf("result=%#v data=%q err=%v", got, data, err)
	}
}

func TestLakehouseExecuteAsyncTimeoutCoversOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := acceptedExecutionOptions(t)
		var stderr bytes.Buffer
		options.Out = resultPipe{delay: 10 * time.Second}
		options.Err = &stderr
		start := time.Now()
		code := cli.Execute(t.Context(), executeJobArgs("--async", "--timeout=1s", "--format=json"), options)
		if code != 1 || time.Since(start) != time.Second {
			t.Fatalf("elapsed=%v exit=%d", time.Since(start), code)
		}
		failure := document(t, stderr.String())["error"].(map[string]any)
		if failure["code"] != "TIMEOUT" || failure["jobInstanceId"] != "instance" || failure["operationId"] != "operation" {
			t.Fatalf("lost IDs on timeout: %s", &stderr)
		}
	})
}

func TestLakehouseExecuteAsyncTimeoutCoversDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ids.json")
		options := acceptedExecutionOptions(t)
		options.Err = resultPipe{delay: 10 * time.Second}
		args := executeJobArgs("--async", "--output="+path, "--debug", "--timeout=1s", "--format=json")
		start := time.Now()
		code := cli.Execute(t.Context(), args, options)
		if code != 1 || time.Since(start) != 1100*time.Millisecond {
			t.Fatalf("elapsed=%v exit=%d", time.Since(start), code)
		}
		assertExecutionIDsFile(t, path)
	})
}

func TestLakehouseExecuteAsyncFileJSONDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ids.json")
	options := acceptedExecutionOptions(t)
	got := execute(t.Context(), options, executeJobArgs("--async", "--output="+path, "--debug", "--format=json")...)
	if got.code != 0 || got.stdout != "" || document(t, got.stderr)["diagnostics"] == nil {
		t.Fatalf("unexpected diagnostics: %#v", got)
	}
	assertExecutionIDsFile(t, path)
}

func TestLakehouseExecuteRejectsOutputShorthand(t *testing.T) {
	options := testOptions(nil)
	options.UserConfigDir = func() (string, error) { t.Fatal("opened profile"); return "", nil }
	path := filepath.Join(t.TempDir(), "run.json")
	got := execute(t.Context(), options, executeJobArgs("--async", "--format=json", "-o", path)...)
	assertFailure(t, got, 2, "INVALID_USAGE")
}

func TestLakehouseExecuteOutputValidationBeforeProfile(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "old.json")
	if err := os.WriteFile(existing, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", " ", dir, existing, filepath.Join(dir, "missing", "file")} {
		options := testOptions(nil)
		options.UserConfigDir = func() (string, error) { t.Fatal("opened profile"); return "", nil }
		got := execute(t.Context(), options, executeJobArgs("--async", "--format=json", "--output="+path)...)
		assertFailure(t, got, 2, "INVALID_USAGE")
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "keep" {
		t.Fatalf("existing output changed: %q, %v", data, err)
	}
}

func TestLakehouseExecuteFailedSubmissionDiscardsOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ids.json")
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jobHTTPResponse(403, "{}"), nil
	}))
	got := execute(t.Context(), options, executeJobArgs("--async", "--output="+path, "--format=json")...)
	assertFailure(t, got, 1, "API_ERROR")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected output file: %v", err)
	}
}

func TestLakehouseExecuteRejectsInvalidExecutionResponse(t *testing.T) {
	for _, body := range []string{
		`{"id":"operation","done":true,"metadata":{"metadata":{"id":"instance"}},"response":[]}`,
		`{"id":"operation","done":true,"metadata":{"metadata":{"id":"instance","status":"NEW_VALUE"}},"response":{}}`,
		`{"id":"operation","done":false,"metadata":{"metadata":{"id":"instance","status":"NEW_VALUE"}}}`,
	} {
		for _, async := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if !async && r.URL.Path == "/rpc/executeLakehouseJob" {
						return jobHTTPResponse(200, acceptedJobExecution), nil
					}
					if r.URL.Path == jobLogsPath {
						return jobHTTPResponse(200, logBatch("0", true)), nil
					}
					return jobHTTPResponse(200, body), nil
				}))
				args := executeJobArgs("--format=json", "--timeout=10s")
				if async {
					args = append(args, "--async")
				}
				got := execute(t.Context(), options, args...)
				if got.code != 1 || document(t, got.stderr)["error"].(map[string]any)["code"] != "API_INVALID_RESPONSE" {
					t.Fatalf("async=%t body=%s got=%#v", async, body, got)
				}
			})
		}
	}
}

func TestLakehouseExecuteReportsNonzeroReturnCode(t *testing.T) {
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/executeLakehouseJob":
			assertJobMutationJSONRequest(t, r, map[string]any{"jobId": "saved-job"})
			body := strings.Replace(acceptedJobExecution, `"done":false`, `"done":true,"response":{"returnCode":42}`, 1)
			return jobHTTPResponse(200, body), nil
		case jobLogsPath:
			checkLogRequest(t, r)
			return jobHTTPResponse(200, logBatch("0", true, logRecord("OUT", "last\n"))), nil
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}
	}))
	got := execute(t.Context(), options, executeJobArgs()...)
	if got.code != 1 || logOutputWithoutDirectory(t, got.stdout) != executeStart+"last\n" || !strings.Contains(got.stderr, "program exited with code 42") {
		t.Fatalf("unexpected follow result %#v", got)
	}
}

func TestLakehouseExecuteKnownCancellationStopsAtFirstEmptyBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/rpc/executeLakehouseJob" {
				return jobHTTPResponse(200, `{"id":"operation","done":true,"metadata":{"metadata":{"id":"instance","status":"CANCELLED"}},"error":{"code":1}}`), nil
			}
			checkLogRequest(t, r)
			reads++
			if reads > 1 {
				return jobHTTPResponse(403, "{}"), nil
			}
			synctest.Wait()
			return jobHTTPResponse(200, logBatch("0", false)), nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--format=json")...)
		assertLogsJSON(t, got.stdout, "[]")
		failure := document(t, got.stderr)["error"].(map[string]any)
		if reads != 1 || got.code != 1 || failure["code"] != "JOB_EXECUTE_FAILED" || failure["status"] != "CANCELLED" {
			t.Fatalf("reads=%d result=%#v", reads, got)
		}
	})
}

func TestLakehouseExecuteRechecksEmptyBatchStartedBeforeFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(200, acceptedJobExecution), nil
			case "/rpc/getLakehouseOperation":
				return jobHTTPResponse(200, `{"id":"operation","done":true,"error":{"code":13,"message":"failed"}}`), nil
			case jobLogsPath:
				reads++
				if reads == 1 {
					// The operation fails at 3s while the empty response is in transit.
					time.Sleep(4 * time.Second)
					return jobHTTPResponse(200, logBatch("0", false)), nil
				}
				return jobHTTPResponse(200, logBatch("0", true, logRecord("OUT", "last details"))), nil
			}
			t.Errorf("unexpected RPC %s", r.URL)
			return jobHTTPResponse(400, "{}"), nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--timeout=6s")...)
		if got.code != 1 || logOutputWithoutDirectory(t, got.stdout) != executeStart+"last details\n" || reads != 2 || !strings.Contains(got.stderr, "Job execution failed") {
			t.Fatalf("reads=%d got=%#v", reads, got)
		}
	})
}

func TestLakehouseExecuteReportsFailedRunWithoutFinalLogMarker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polled := make(chan struct{})
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(200, acceptedJobExecution), nil
			case jobLogsPath:
				checkLogRequest(t, r)
				return jobHTTPResponse(200, logBatch("0", false)), nil
			case "/rpc/getLakehouseOperation":
				assertJSONRequest(t, r, map[string]any{"operationId": "operation"})
				close(polled)
				return jobHTTPResponse(200, `{"id":"operation","done":true,"error":{"code":13,"message":"could not create journal"}}`), nil
			}
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--timeout=12s", "--format=json")...)
		assertLogsJSON(t, got.stdout, "[]")
		if got.code != 1 {
			t.Fatalf("unexpected exit code %d", got.code)
		}
		failure := document(t, got.stderr)
		select {
		case <-polled:
		default:
			t.Fatal("no status request before the log deadline")
		}
		if failure["warning"] == nil || failure["resumeCommand"] != "datalens lakehouse jobs instances attach --profile=jobs --job-instance-id=instance --offset=0" {
			t.Fatalf("missing continuation: %#v", failure)
		}
		operationError, _ := failure["error"].(map[string]any)
		if operationError["apiMessage"] != "could not create journal" || operationError["operationErrorCode"] != float64(13) {
			t.Fatalf("lost execution error: %#v", failure)
		}
	})
}

func TestLakehouseExecutePreservesKnownFailureWhenLogOutputFails(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		code string
	}{
		{"closed pipe", syscall.EPIPE, "JOB_EXECUTE_FAILED"},
		{"disk full", syscall.ENOSPC, "COMMAND_FAILED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rpc/executeLakehouseJob":
					body := strings.Replace(acceptedJobExecution, `"done":false`, `"done":true,"error":{"code":13,"message":"worker lost"}`, 1)
					return jobHTTPResponse(200, body), nil
				case jobLogsPath:
					return jobHTTPResponse(200, logBatch("1", true, logRecord("OUT", "one"), logRecord("OUT", "two"))), nil
				}
				t.Errorf("unexpected request %s", r.URL)
				return jobHTTPResponse(400, "{}"), nil
			}))
			var stderr bytes.Buffer
			writes := 0
			options.Out = probeLogWriter{write: func(_ context.Context, b []byte) (int, error) {
				writes++
				if writes > 1 {
					return 0, test.err
				}
				return len(b), nil
			}}
			options.Err = &stderr
			code := cli.Execute(t.Context(), executeJobArgs("--format=json"), options)
			if code != 1 || !strings.Contains(stderr.String(), "worker lost") || !strings.Contains(stderr.String(), test.code) {
				t.Fatalf("exit=%d stderr=%q writes=%d", code, stderr.String(), writes)
			}
		})
	}
}

func TestLakehouseExecuteStopsOnPermanentStatusError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(200, acceptedJobExecution), nil
			case jobLogsPath:
				return jobHTTPResponse(200, logBatch("0", false)), nil
			case "/rpc/getLakehouseOperation":
				return jobHTTPResponse(403, `{"code":"DENIED","message":"Status denied"}`), nil
			}
			t.Errorf("unexpected request %s", r.URL)
			return jobHTTPResponse(400, "{}"), nil
		}))
		start := time.Now()
		got := execute(t.Context(), options, executeJobArgs("--timeout=2h", "--format=json")...)
		assertFailure(t, got, 1, "API_ERROR")
		if time.Since(start) != 3*time.Second || !strings.Contains(got.stderr, "Status denied") {
			t.Fatalf("elapsed=%s result=%#v", time.Since(start), got)
		}
	})
}

func TestLakehouseExecuteRetriesIndividualOutcomeTimeout(t *testing.T) {
	for _, initial := range []string{acceptedJobExecution, pendingJobExecution} {
		synctest.Test(t, func(t *testing.T) {
			polls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rpc/executeLakehouseJob":
					return jobHTTPResponse(200, initial), nil
				case jobLogsPath:
					return jobHTTPResponse(200, logBatch("0", true)), nil
				case "/rpc/getLakehouseOperation":
					polls++
					if polls == 1 {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return jobHTTPResponse(200, `{"id":"operation","done":true,"metadata":{"metadata":{"id":"instance"}},"response":{"returnCode":0}}`), nil
				}
				t.Errorf("unexpected request %s", r.URL)
				return jobHTTPResponse(400, "{}"), nil
			}))
			start := time.Now()
			got := execute(t.Context(), options, executeJobArgs("--timeout=2h", "--format=json")...)
			if got.code != 0 || polls != 2 || time.Since(start) != 35*time.Second {
				t.Fatalf("polls=%d elapsed=%s result=%#v", polls, time.Since(start), got)
			}
		})
	}
}

func TestLakehouseExecutePrefersCancellationState(t *testing.T) {
	for _, result := range []string{`"response":{"returnCode":143}`, `"error":{"code":1,"message":"Stopped by user."}`} {
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == jobLogsPath {
				return jobHTTPResponse(200, logBatch("0", true, logRecord("ERR", "last log"))), nil
			}
			return jobHTTPResponse(200, `{"id":"operation","done":true,"metadata":{"metadata":{"id":"instance","status":"CANCELLED"}},`+result+"}"), nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--format=json")...)
		failure := document(t, got.stderr)["error"].(map[string]any)
		if got.code != 1 || failure["message"] != "Job execution was cancelled." || failure["status"] != "CANCELLED" {
			t.Fatalf("result=%#v", got)
		}
		if strings.Contains(result, "error") && (failure["operationErrorCode"] != float64(1) || failure["apiMessage"] != "Stopped by user.") {
			t.Fatalf("lost cancellation details: %s", got.stderr)
		}
		assertLogsJSON(t, got.stdout, "["+logRecord("ERR", "last log")+"]")
	}
}

func TestLakehouseExecutePreservesStatusErrorWithClosedPipe(t *testing.T) {
	first := logRecord("OUT", "first")
	t.Run("second record", func(t *testing.T) {
		checkStatusErrorWithClosedPipe(t, logBatch("1", true, first, logRecord("OUT", "second")))
	})
	t.Run("end of array", func(t *testing.T) {
		checkStatusErrorWithClosedPipe(t, logBatch("0", true, first))
	})
}

func checkStatusErrorWithClosedPipe(t *testing.T, batch string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		secondWrite := make(chan struct{})
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(200, acceptedJobExecution), nil
			case jobLogsPath:
				return jobHTTPResponse(200, batch), nil
			case "/rpc/getLakehouseOperation":
				<-secondWrite
				return jobHTTPResponse(403, `{"code":"DENIED","message":"Status denied"}`), nil
			}
			t.Errorf("unexpected request %s", r.URL)
			return jobHTTPResponse(400, "{}"), nil
		}))
		var stdout, stderr bytes.Buffer
		options.Out = probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
			if stdout.Len() == 0 {
				return stdout.Write(data)
			}
			close(secondWrite)
			<-ctx.Done()
			return 0, syscall.EPIPE
		}}
		options.Err = &stderr
		code := cli.Execute(t.Context(), executeJobArgs("--format=json", "--timeout=4s"), options)
		failure, _ := document(t, stderr.String())["error"].(map[string]any)
		if code != 1 || failure["httpStatus"] != float64(403) {
			t.Fatalf("code=%d stderr=%q", code, stderr.String())
		}
	})
}

func acceptedExecutionOptions(t *testing.T) cli.Options {
	t.Helper()
	return mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(200, acceptedJobExecution), nil
	}))
}

func assertExecutionIDsFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "{\"jobInstanceId\":\"instance\",\"operationId\":\"operation\"}\n" {
		t.Fatalf("unexpected IDs: %s, error: %v", data, err)
	}
}
