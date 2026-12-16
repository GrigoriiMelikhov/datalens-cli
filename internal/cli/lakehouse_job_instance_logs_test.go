package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const jobLogsPath = "/rpc/readLakehouseJobInstanceLogs"
const logInstanceFlag = "--job-instance-id=instance"

func TestLakehouseLogsAddsMissingLineBreaksOnlyInText(t *testing.T) {
	metrics := strings.Replace(logRecord("ERR", "cpu\t12%\n"),
		`"source":"standardStream","standardStream":"ERR"`, `"source":"filePath","filePath":".docker_stats.tsv"`, 1)
	records := []string{
		logRecord("OUT", "first"), logRecord("OUT", "second"),
		logRecord("OUT", "third\r\n"), logRecord("ERR", "warning"),
		metrics, logRecord("ERR", "last\n\n"),
	}
	options := logOptions(t, func(string) (int, string) {
		return 200, logBatch("5", true, records...)
	})
	got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag)...)
	if got.code != 0 || got.stdout != "first\nsecond\nthird\r\n" || got.stderr != "warning\ncpu\t12%\nlast\n\n" {
		t.Fatalf("unexpected text output: %#v", got)
	}
	got = execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format=json")...)
	if got.code != 0 || got.stderr != "" {
		t.Fatalf("unexpected JSON output: %#v", got)
	}
	assertLogsJSON(t, got.stdout, "["+strings.Join(records, ",")+"]")
}

func TestLakehouseLogsReadsHTTPBatchesAndPreservesContent(t *testing.T) {
	message := "  начало <%>&\n\n"
	tail := strings.Repeat("x", 70<<10) + "\x00\xff\x1b[31m "
	stdoutLog := logRecord("OUT", message)
	stderrLog := logRecord("ERR", "  stderr\n")
	systemLog := strings.Replace(logRecord("ERR", "system"), `"source":"standardStream","standardStream":"ERR"`, `"source":"filePath","filePath":".system.log"`, 1)
	pages := []string{
		logBatch("2", false, stdoutLog, stderrLog, stdoutLog),
		logBatch("10", true, systemLog, logRecord("OUT", ""), logRecord("OUT", tail)),
	}
	requests := make(chan string, len(pages))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset := checkLogRequest(t, r)
		select {
		case requests <- offset:
		default:
			t.Error("unexpected extra call to the log RPC")
			http.Error(w, "unexpected call", http.StatusBadRequest)
			return
		}
		switch offset {
		case "":
			io.WriteString(w, pages[0])
		case "3":
			io.WriteString(w, pages[1])
		default:
			http.Error(w, "unexpected offset", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	options := mockJobOptions(t, server.URL, nil, server.Client().Transport)
	result := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag)...)
	if result.code != 0 || result.stdout != message+message+"\n"+tail+"\n" || result.stderr != "  stderr\nsystem\n" || len(requests) != 2 {
		t.Fatalf("exit=%d, stdout length=%d, stderr=%q, requests=%d", result.code, len(result.stdout), result.stderr, len(requests))
	}
	if first, second := <-requests, <-requests; first != "" || second != "3" {
		t.Fatalf("offsets = %q, %q", first, second)
	}
}

func TestLakehouseLogsRetriesHTTP2StreamReset(t *testing.T) {
	for _, stage := range []string{"before headers", "after headers"} {
		t.Run(stage, func(t *testing.T) {
			var calls atomic.Int32
			options := mockHTTP2JobOptions(t, func(w http.ResponseWriter, r *http.Request) {
				if offset := checkLogRequest(t, r); offset != "43" {
					t.Errorf("offset=%q, want 43", offset)
				}
				if calls.Add(1) == 1 {
					if stage == "after headers" {
						io.WriteString(w, "{")
						w.(http.Flusher).Flush()
					}
					panic(http.ErrAbortHandler)
				}
				io.WriteString(w, logBatch("43", true, logRecord("OUT", "ok")))
			})
			got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--offset=43")...)
			if calls.Load() != 2 || got.code != 0 || got.stdout != "ok\n" {
				t.Fatalf("requests=%d result=%#v", calls.Load(), got)
			}
		})
	}
}

func TestLakehouseLogsStopsAtFirstEmptyBatch(t *testing.T) {
	requests := 0
	options := logOptions(t, func(offset string) (int, string) {
		requests++
		if offset != "8" {
			t.Fatalf("offset = %q, want 8", offset)
		}
		return http.StatusOK, logBatch("0", false)
	})
	result := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--offset=0008", "--format=json")...)
	if result.code != 0 || result.stdout != "[]\n" || result.stderr != "" || requests != 1 {
		t.Fatalf("result = %#v, requests = %d", result, requests)
	}
}

func TestLakehouseLogsReportsLastOffsetOnlyForUnfinishedJournal(t *testing.T) {
	for _, test := range []struct {
		name       string
		finished   bool
		wantStderr string
	}{
		{"paused", false, "warning\nLast offset: 42. Continue with --offset=43.\n"},
		{"finished", true, "warning\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			options := logOptions(t, func(offset string) (int, string) {
				switch offset {
				case "40":
					return 200, logBatch("42", false, logRecord("ERR", "warning"), logRecord("OUT", "checkpoint"))
				case "43":
					if stdout.String() != "checkpoint\n" || stderr.String() != "warning\n" {
						t.Fatal("requested the next batch before printing the first")
					}
					return 200, logBatch("0", test.finished)
				default:
					t.Fatalf("unexpected offset %q", offset)
					return 0, ""
				}
			})
			options.Out, options.Err = &stdout, &stderr
			code := cli.Execute(t.Context(), jobInstanceArgs("logs", logInstanceFlag, "--offset=40"), options)
			if code != 0 || stdout.String() != "checkpoint\n" || stderr.String() != test.wantStderr {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestLakehouseLogsReportsZeroOffset(t *testing.T) {
	options := logOptions(t, func(offset string) (int, string) {
		if offset == "" {
			return 200, logBatch("0", false, logRecord("ERR", "first\n"))
		}
		return 200, logBatch("", false)
	})
	got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag)...)
	if got.code != 0 || got.stdout != "" || got.stderr != "first\nLast offset: 0. Continue with --offset=1.\n" {
		t.Fatalf("unexpected result %#v", got)
	}
}

func TestLakehouseLogsSeparatesStderrFromDiagnosticsAndErrors(t *testing.T) {
	for _, debug := range []bool{false, true} {
		options := logOptions(t, func(offset string) (int, string) {
			if offset == "" {
				return 200, logBatch("0", debug, logRecord("ERR", "tail"))
			}
			return 403, "{}"
		})
		args := jobInstanceArgs("logs", logInstanceFlag)
		want, code := "tail\nError: ", 1
		if debug {
			args = append(args, "--debug")
			want, code = "tail\nDiagnostics: ", 0
		}
		got := execute(t.Context(), options, args...)
		if got.code != code || got.stdout != "" || !strings.HasPrefix(got.stderr, want) {
			t.Fatalf("unexpected result %#v", got)
		}
	}
}

func TestLakehouseLogsReturnsFailureAfterPartialOutput(t *testing.T) {
	for _, test := range []struct {
		name, response, code string
		status               int
	}{
		{"backward offset", logBatch("7", true, logRecord("OUT", "duplicate")), "API_INVALID_RESPONSE", 200},
		{"HTTP failure", `{"code":"GATEWAY_REQUEST_ERROR","message":"Permission denied"}`, "API_ERROR", 403},
		{"bad JSON", `{"logs":`, "API_INVALID_RESPONSE", 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			first := logRecord("OUT", "<already printed> &")
			requests := 0
			options := logOptions(t, func(offset string) (int, string) {
				requests++
				switch offset {
				case "":
					return http.StatusOK, logBatch("7", false, first)
				case "8":
					return test.status, test.response
				default:
					t.Fatalf("unexpected offset %q", offset)
					return 0, ""
				}
			})
			result := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format=json")...)
			assertLogsJSON(t, result.stdout, "["+first+"]")
			failure := document(t, result.stderr)["error"].(map[string]any)
			if result.code != 1 || requests != 2 || failure["code"] != test.code {
				t.Fatalf("result = %#v, requests = %d", result, requests)
			}
		})
	}
}

func TestLakehouseLogsRejectsInvalidBatches(t *testing.T) {
	const noSource = `{"content":{"type":"Buffer","data":[0]},"createdAt":null,"level":"INFO"}`
	for _, response := range []string{
		`{}`,
		`{"logs":null,"offset":"0","finished":true}`,
		`{"offset":"0","finished":true}`,
		`{"logs":[],"finished":true}`,
		`{"LOGS":[],"offset":"0","finished":true}`,
		`{"logs":[],"offset":"0","finished":true,"finished":false}`,
		`{"logs":[],"offset":"0"}`,
		`{"logs":[],"offset":0,"finished":true}`,
		`{"logs":[],"offset":null,"finished":true}`,
		logBatch("", false, noSource),
		`{"logs":[],"offset":"0","finished":null}`,
		`{"logs":[],"offset":"0","finished":"true"}`,
		logBatch("9223372036854775807", false, noSource),
		logBatch("0", true, `null`),
		logBatch("0", true, strings.Replace(noSource, `"createdAt":null`, `"createdAt":{}`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"type":"Buffer"`, `"type":"string"`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"data":[0]`, `"data":null`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"data":[0]`, `"data":"AA=="`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"data":[0]`, `"data":[256]`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"data":[0]`, `"data":[null]`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"data":[0]`, `"data":[1.5]`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"createdAt":null`, `"createdAt":42`, 1)),
		logBatch("0", true, strings.Replace(noSource, `"level":"INFO"`, `"level":null`, 1)),
	} {
		t.Run(response, func(t *testing.T) {
			options := logOptions(t, func(string) (int, string) { return http.StatusOK, response })
			result := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format=json")...)
			assertFailure(t, result, 1, "API_INVALID_RESPONSE")
			if result.stdout != "" {
				t.Fatalf("unexpected stdout %q", result.stdout)
			}
		})
	}
}

func TestLakehouseLogsValidatesBeforeOpeningProfile(t *testing.T) {
	for _, flags := range [][]string{
		nil, {"--job-instance-id="}, {"--job-instance-id=\t\ufeff "},
		{"--job-instance-id=" + strings.Repeat("я", 51)},
		{"instance"}, {logInstanceFlag, "--offset=-1"}, {logInstanceFlag, "--offset=+1"},
		{logInstanceFlag, "--offset=9223372036854775808"}, {logInstanceFlag, "--offset=0x10"},
		{logInstanceFlag, "--offset= "}, {logInstanceFlag, "--offset="}, {logInstanceFlag, "--tail=10"},
		{logInstanceFlag, "--follow"}, {logInstanceFlag, "--timeout=0"}, {logInstanceFlag, "--timeout=-1s"},
	} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			options := testOptions(nil)
			options.UserConfigDir = func() (string, error) { t.Fatal("opened profile"); return "", nil }
			options.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("sent request")
				return nil, nil
			})
			args := append(jobInstanceArgs("logs", "--format=json"), flags...)
			assertFailure(t, execute(t.Context(), options, args...), 2, "INVALID_USAGE")
		})
	}
}

func TestLakehouseLogsHonorsDeadlineWhileWritingStdout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := logOptions(t, func(string) (int, string) {
			return 200, logBatch("0", true, logRecord("OUT", "content"))
		})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		var stderr bytes.Buffer
		options.Out = probeLogWriter{write: func(ctx context.Context, p []byte) (int, error) {
			<-ctx.Done()
			return 0, context.Cause(ctx)
		}}
		options.Err = &stderr
		start := time.Now()
		code := cli.Execute(ctx, jobInstanceArgs("logs", logInstanceFlag, "--timeout=1s", "--format=json"), options)
		if code != 1 || time.Since(start) != time.Second || !strings.Contains(stderr.String(), "TIMEOUT") {
			t.Fatalf("code=%d elapsed=%s stderr=%q", code, time.Since(start), stderr.String())
		}
	})
}

func TestLakehouseLogsJSONFinishesAfterInterruptBetweenPages(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entry := logRecord("OUT", "first")
	options := logOptions(t, func(offset string) (int, string) {
		if offset == "" {
			return 200, logBatch("0", false, entry)
		}
		cancel()
		return 200, logBatch("0", false)
	})
	var stdout, stderr bytes.Buffer
	options.Out = probeLogWriter{write: func(ctx context.Context, p []byte) (int, error) {
		if err := context.Cause(ctx); err != nil {
			return 0, err
		}
		return stdout.Write(p)
	}}
	options.Err = &stderr
	code := cli.Execute(ctx, jobInstanceArgs("logs", logInstanceFlag, "--format=json"), options)
	if code != 130 || !strings.Contains(stderr.String(), "INTERRUPTED") {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	assertLogsJSON(t, stdout.String(), "["+entry+"]")
}

func TestLakehouseLogsPreservesRPCErrorWhenJSONPipeCloses(t *testing.T) {
	options := logOptions(t, func(offset string) (int, string) {
		if offset == "" {
			return 200, logBatch("0", false, logRecord("OUT", "first"))
		}
		return 403, `{"code":"GATEWAY_REQUEST_ERROR","message":"Permission denied"}`
	})
	var stderr bytes.Buffer
	options.Out = probeLogWriter{write: func(_ context.Context, p []byte) (int, error) {
		if string(p) == "\n]\n" {
			return 0, syscall.EPIPE
		}
		return len(p), nil
	}}
	options.Err = &stderr
	code := cli.Execute(t.Context(), jobInstanceArgs("logs", logInstanceFlag, "--format=json"), options)
	if code != 1 || !strings.Contains(stderr.String(), "Permission denied") {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
}

type probeLogWriter struct {
	write func(context.Context, []byte) (int, error)
}

func (w probeLogWriter) WriteContext(ctx context.Context, p []byte) (int, error) {
	return w.write(ctx, p)
}
func (w probeLogWriter) Write(p []byte) (int, error) { return w.write(context.Background(), p) }

func TestLakehouseLogsKeepsUnrecognizedStreamBytes(t *testing.T) {
	entry := strings.Replace(logRecord("OUT", "unknown"), `"standardStream":"OUT"`, `"standardStream":"NEW"`, 1)
	options := logOptions(t, func(string) (int, string) {
		return 200, logBatch("0", true, entry)
	})
	got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag)...)
	if got.code != 0 || got.stdout != "" || got.stderr != "unknown\n" {
		t.Fatalf("unexpected result %#v", got)
	}
}

func TestLakehouseLogsJSONFinishesAfterInterruptBetweenRecords(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entry := logRecord("OUT", "first")
	options := logOptions(t, func(string) (int, string) {
		return 200, logBatch("1", true, entry, logRecord("OUT", "second"))
	})
	var stdout, stderr bytes.Buffer
	options.Out = probeLogWriter{write: func(ctx context.Context, p []byte) (int, error) {
		if err := context.Cause(ctx); err != nil {
			return 0, err
		}
		if stdout.Len() == 0 {
			cancel()
		}
		return stdout.Write(p)
	}}
	options.Err = &stderr
	code := cli.Execute(ctx, jobInstanceArgs("logs", logInstanceFlag, "--format=json"), options)
	if code != 130 || !strings.Contains(stderr.String(), "INTERRUPTED") {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	assertLogsJSON(t, stdout.String(), "["+entry+"]")
}

func TestLakehouseLogsJSONDiagnostics(t *testing.T) {
	for _, batch := range []string{logBatch("0", false), logBatch("0", true, logRecord("OUT", "done"))} {
		options := logOptions(t, func(string) (int, string) { return 200, batch })
		got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format=json", "--debug")...)
		if got.code != 0 || !json.Valid([]byte(got.stdout)) || document(t, got.stderr)["diagnostics"] == nil {
			t.Fatalf("unexpected result: %#v", got)
		}
	}
}

func TestLakehouseLogsTimeoutPreservesContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := logOptions(t, func(offset string) (int, string) {
			if offset == "" {
				return 200, logBatch("42", false, logRecord("OUT", "ok"))
			}
			return 200, logBatch("0", false)
		})
		var stderr bytes.Buffer
		options.Out = io.Discard
		options.Err = probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
			if bytes.Contains(data, []byte("lastOffset")) {
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return stderr.Write(data)
		}}
		args := jobInstanceArgs("logs", logInstanceFlag, "--timeout=1s", "--format=json")
		code := cli.Execute(t.Context(), args, options)
		failure := document(t, stderr.String())["error"].(map[string]any)
		if code != 1 || failure["code"] != "TIMEOUT" || failure["nextOffset"] != "43" {
			t.Fatalf("exit=%d stderr=%s", code, &stderr)
		}
	})
}

func TestLakehouseLogsInterruptAfterJSONSummary(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	options := logOptions(t, func(offset string) (int, string) {
		if offset == "" {
			return 200, logBatch("42", false, logRecord("OUT", "ok"))
		}
		return 200, logBatch("0", false)
	})
	var stderr bytes.Buffer
	options.Out = io.Discard
	options.Err = probeLogWriter{write: func(_ context.Context, data []byte) (int, error) {
		written, err := stderr.Write(data)
		cancel()
		return written, err
	}}
	code := cli.Execute(ctx, jobInstanceArgs("logs", logInstanceFlag, "--format=json"), options)
	if code != 130 || document(t, stderr.String())["nextOffset"] != "43" {
		t.Fatalf("exit=%d stderr=%s", code, &stderr)
	}
}

func TestLakehouseLogsPendingDiagnostics(t *testing.T) {
	for _, scenario := range []string{"complete", "blocked", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				options := logOptions(t, func(string) (int, string) { return 200, logBatch("0", true) })
				var stderr bytes.Buffer
				options.Out = io.Discard
				options.Err = pendingDiagnosticsWriter(&stderr, scenario)
				args := jobInstanceArgs("logs", logInstanceFlag, "--timeout=1s", "--format=json", "--debug")
				code := cli.Execute(t.Context(), args, options)
				if code != 1 || (scenario == "blocked") != (stderr.Len() == 0) {
					t.Fatalf("exit=%d stderr=%s", code, &stderr)
				}
				if scenario != "blocked" {
					result := document(t, stderr.String())
					if result["diagnostics"] == nil || (scenario == "empty") != (result["error"] != nil) {
						t.Fatalf("stderr=%s", &stderr)
					}
				}
			})
		})
	}
}

func TestLakehouseLogsDebugOutputHonorsCommandDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := logOptions(t, func(string) (int, string) { return 200, logBatch("0", true) })
		options.Out = io.Discard
		options.Err = probeLogWriter{write: func(ctx context.Context, _ []byte) (int, error) {
			<-ctx.Done()
			return 0, context.Cause(ctx)
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		code := cli.Execute(ctx, jobInstanceArgs("logs", logInstanceFlag, "--debug", "--format=json", "--timeout=1s"), options)
		if code != 1 || time.Since(start) != 1100*time.Millisecond {
			t.Fatalf("code=%d elapsed=%s", code, time.Since(start))
		}
	})
}

func TestLakehouseLogsFinalizesJSONAfterZeroByteInterruptedWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entry := logRecord("OUT", "first")
	options := logOptions(t, func(string) (int, string) {
		return 200, logBatch("1", true, entry, logRecord("OUT", "second"))
	})
	var stdout, stderr bytes.Buffer
	writes := 0
	options.Out = probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
		writes++
		if writes == 2 {
			cancel()
			return 0, context.Cause(ctx)
		}
		return stdout.Write(data)
	}}
	options.Err = &stderr
	code := cli.Execute(ctx, jobInstanceArgs("logs", logInstanceFlag, "--format=json"), options)
	if code != 130 || writes != 3 {
		t.Fatalf("code=%d writes=%d stderr=%q", code, writes, stderr.String())
	}
	assertLogsJSON(t, stdout.String(), "["+entry+"]")
}

func TestLakehouseLogsNoDefaultDeadlineAcrossBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry := logRecord("OUT", "same")
		offsets := []string{"", "1", "43"}
		calls := 0
		options := logOptions(t, func(offset string) (int, string) {
			if calls >= len(offsets) || offset != offsets[calls] {
				t.Fatalf("unexpected request %d at %q", calls, offset)
			}
			calls++
			time.Sleep(20 * time.Second)
			switch calls {
			case 1:
				return 200, logBatch("0", false, entry)
			case 2:
				return 200, logBatch("42", false, entry)
			default:
				return 200, logBatch("0", false)
			}
		})
		result := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--offset=0", "--format=json")...)
		if result.code != 0 || result.stderr != `{"lastOffset":"42","nextOffset":"43"}`+"\n" || calls != 3 {
			t.Fatalf("result = %#v, calls = %d", result, calls)
		}
		assertLogsJSON(t, result.stdout, "["+entry+","+entry+"]")
	})
}

func TestLakehouseLogsTimeoutAndCancellation(t *testing.T) {
	for _, test := range []struct {
		name, code string
		exit       int
		limit      time.Duration
	}{
		{"request timeout", "API_REQUEST_TIMEOUT", 1, 6*30*time.Second + 25*time.Second},
		{"command timeout", "TIMEOUT", 1, time.Second},
		{"interrupt", "INTERRUPTED", 130, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					checkLogRequest(t, r)
					if test.limit == 0 {
						cancel()
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				}))
				args := jobInstanceArgs("logs", logInstanceFlag, "--format=json")
				if test.limit == time.Second {
					args = append([]string{"--timeout=1s"}, args...)
				}
				start := time.Now()
				assertFailure(t, execute(ctx, options, args...), test.exit, test.code)
				if elapsed := time.Since(start); elapsed != test.limit {
					t.Fatalf("elapsed = %s, want %s", elapsed, test.limit)
				}
			})
		})
	}
}

func TestLakehouseLogsAPIAndNetworkFailures(t *testing.T) {
	for _, test := range []struct {
		status, exit int
		code         string
	}{
		{400, 1, "API_ERROR"}, {401, 3, "AUTH_REJECTED"}, {403, 1, "API_ERROR"},
		{503, 1, "API_ERROR"}, {0, 1, "API_UNAVAILABLE"},
	} {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					checkLogRequest(t, r)
					calls++
					if test.status == 0 {
						return nil, errors.New("connection dropped")
					}
					return jobHTTPResponse(test.status, `{"code":"GATEWAY_REQUEST_ERROR","message":"Rejected"}`), nil
				}))
				got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format=json")...)
				assertFailure(t, got, test.exit, test.code)
				wantCalls := 1
				if test.status == 503 || test.status == 0 {
					wantCalls = 6
				}
				if calls != wantCalls {
					t.Fatalf("requests = %d, want %d", calls, wantCalls)
				}
			})
		})
	}
}

func TestLakehouseLogsRetryNoticeIsBestEffort(t *testing.T) {
	for _, stream := range []string{"OUT", "ERR"} {
		t.Run(stream, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				opts := logOptions(t, func(string) (int, string) {
					calls++
					if calls == 1 {
						return 503, "{}"
					}
					return 200, logBatch("0", true, logRecord(stream, "record"))
				})
				var stdout bytes.Buffer
				opts.Out = &stdout
				opts.Err = probeLogWriter{write: func(context.Context, []byte) (int, error) {
					return 0, syscall.ENOSPC
				}}
				code := cli.Execute(t.Context(), jobInstanceArgs("logs", logInstanceFlag), opts)
				if calls != 2 || (stream == "OUT" && (code != 0 || stdout.String() != "record\n")) || (stream == "ERR" && code != 1) {
					t.Fatalf("stream=%s calls=%d exit=%d stdout=%q", stream, calls, code, stdout.String())
				}
			})
		})
	}
}

func TestLakehouseLogsStopsOnOutputFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		out  io.Writer
		exit int
	}{
		{"closed pipe", resultPipe{err: syscall.EPIPE}, 0},
		{"short write", shortWriter{}, 1},
		{"disk full", resultPipe{err: syscall.ENOSPC}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			options := logOptions(t, func(string) (int, string) {
				calls++
				return 200, logBatch("0", false, logRecord("OUT", "data"))
			})
			var stderr bytes.Buffer
			options.Out, options.Err = test.out, &stderr
			code := cli.Execute(t.Context(), jobInstanceArgs("logs", logInstanceFlag), options)
			if code != test.exit || calls != 1 || (stderr.Len() == 0) != (code == 0) {
				t.Fatalf("code=%d calls=%d stderr=%q", code, calls, stderr.String())
			}
		})
	}
}

func TestLakehouseLogsMaximumIDAndOffset(t *testing.T) {
	const offset = "9223372036854775807"
	id := strings.Repeat("я", 50)
	entry := `{"content":{"type":"Buffer","data":[65]},"createdAt":null,"level":"INFO"}`
	options := mockJobInstanceRead(t, "readLakehouseJobInstanceLogs",
		map[string]any{"jobInstanceId": id, "offset": offset}, 200, logBatch(offset, true, entry))
	got := execute(t.Context(), options, jobInstanceArgs("logs", "--job-instance-id="+id, "--offset="+offset)...)
	if got.code != 0 || got.stdout != "" || got.stderr != "A\n" {
		t.Fatalf("unexpected result %#v", got)
	}
}

func mockHTTP2JobOptions(t *testing.T, handler http.HandlerFunc) cli.Options {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2, got %s", r.Proto)
		}
		handler(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return mockJobOptions(t, server.URL, nil, server.Client().Transport)
}

func pendingDiagnosticsWriter(stderr *bytes.Buffer, scenario string) probeLogWriter {
	first := true
	return probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
		if !first {
			return stderr.Write(data)
		}
		first = false
		<-ctx.Done()
		if scenario == "empty" {
			data = nil
		}
		return 0, delayedChunk(stderr, bytes.Clone(data), scenario, ctx.Err())
	}}
}

func logOptions(t *testing.T, respond func(offset string) (int, string)) cli.Options {
	t.Helper()
	return mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := respond(checkLogRequest(t, r))
		return jobHTTPResponse(status, body), nil
	}))
}

func checkLogRequest(t *testing.T, r *http.Request) string {
	t.Helper()
	assertJobAPIHeaders(t, r)
	if r.URL.Path != jobLogsPath || r.URL.RawQuery != "" || r.Header.Get("Idempotency-Key") != "" ||
		r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
		t.Errorf("unexpected logs RPC method, URL or headers: %s %s", r.Method, r.URL)
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("cannot decode request: %v", err)
	}
	offset, present := body["offset"]
	decimal, stringOffset := offset.(string)
	delete(body, "offset")
	if body["jobInstanceId"] != "instance" || (present && (!stringOffset || decimal == "")) || len(body) != 1 {
		t.Errorf("unexpected request body %v", body)
	}
	return decimal
}

func logBatch(
	offset string,
	finished bool,
	records ...string,
) string {
	return fmt.Sprintf(`{"logs":[%s],"offset":%q,"finished":%t}`, strings.Join(records, ","), offset, finished)
}

func logRecord(stream string, content string) string {
	data := make([]int, len(content))
	for i := range data {
		data[i] = int(content[i])
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf(`{"content":{"type":"Buffer","data":%s},"createdAt":{"seconds":"1700000000","nanos":4},"level":"INFO","source":"standardStream","standardStream":%q}`, encoded, stream)
}

func assertLogsJSON(
	t *testing.T,
	stdout string,
	want string,
) {
	t.Helper()
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(stdout)); err != nil || compact.String() != want {
		t.Fatalf("stdout = %q, want %s, error = %v", stdout, want, err)
	}
}
