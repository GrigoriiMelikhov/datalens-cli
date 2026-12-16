package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const attachStart = "Following JobInstance \"instance\".\n"

func TestLakehouseAttachWaitsForLateLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry := logRecord("OUT", "same")
		pages := []string{logBatch("0", false), logBatch("43", false, entry), logBatch("0", false), logBatch("45", true, entry, logRecord("ERR", "tail"))}
		offsets := []string{"42", "42", "44", "44"}
		reads, polls := 0, 0
		options := attachOptions(t, func(r *http.Request) (*http.Response, error) {
			polls++
			if polls == 1 {
				return instanceState("EXECUTING"), nil
			}
			return instanceState("SUCCESS"), nil
		}, func(r *http.Request, offset string) (*http.Response, error) {
			if reads >= len(pages) || offset != offsets[reads] {
				t.Fatalf("read %d, offset=%q", reads, offset)
			}
			reads++
			return jobHTTPResponse(200, pages[reads-1]), nil
		})
		start := time.Now()
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--offset=042")...)
		const want = attachStart + "same\nsame\nJobInstance \"instance\" finished with status SUCCESS.\n"
		if got.code != 0 || got.stderr != "tail\n" || logOutputWithoutDirectory(t, got.stdout) != want || reads != 4 || polls != 2 || time.Since(start) != 6*time.Second {
			t.Fatalf("got=%#v reads=%d polls=%d elapsed=%v", got, reads, polls, time.Since(start))
		}
	})
}

func TestLakehouseAttachWaitsForStatusAfterLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		states := []string{"STATUS_UNSPECIFIED", "CREATED", "PREPARING", "EXECUTING", "CANCELLING", "UPLOADING_OUTPUT", "SUCCESS"}
		polls, reads := 0, 0
		options := attachOptions(t, func(r *http.Request) (*http.Response, error) {
			polls++
			switch polls {
			case 1:
				return jobHTTPResponse(200, `{"id":"instance","jobId":"job","state":null}`), nil
			case 2:
				<-r.Context().Done()
				return nil, r.Context().Err()
			case 3:
				return jobHTTPResponse(503, "{}"), nil
			}
			return instanceState(states[polls-4]), nil
		}, func(r *http.Request, offset string) (*http.Response, error) {
			reads++
			if offset != "" {
				t.Errorf("unexpected offset %q", offset)
			}
			return jobHTTPResponse(200, logBatch("0", true)), nil
		})
		start := time.Now()
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format=json")...)
		assertLogsJSON(t, got.stdout, "[]")
		if got.code != 0 || got.stderr != "{\"jobInstanceId\":\"instance\",\"status\":\"SUCCESS\"}\n" ||
			reads != 1 || polls != 10 || time.Since(start) != 54*time.Second {
			t.Fatalf("got=%#v reads=%d polls=%d elapsed=%v", got, reads, polls, time.Since(start))
		}
	})
}

func TestLakehouseAttachTerminalStatus(t *testing.T) {
	for _, status := range []string{"SUCCESS", "ERROR", "CANCELLED"} {
		t.Run(status, func(t *testing.T) {
			entry := logRecord("OUT", "  <тест>&%\n")
			options := attachOptions(t, func(*http.Request) (*http.Response, error) { return instanceState(status), nil },
				func(r *http.Request, offset string) (*http.Response, error) {
					return jobHTTPResponse(200, logBatch("0", true, entry)), nil
				})
			got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format=json")...)
			assertLogsJSON(t, got.stdout, "["+entry+"]")
			result := document(t, got.stderr)
			wantCode := 0
			if status != "SUCCESS" {
				wantCode = 1
				result = result["error"].(map[string]any)
				if result["code"] != "JOB_EXECUTE_FAILED" {
					t.Fatalf("error=%v", result)
				}
			}
			if got.code != wantCode || result["status"] != status || result["jobInstanceId"] != "instance" || result["operationId"] != nil {
				t.Fatalf("got=%#v", got)
			}
		})
	}
}

func TestLakehouseAttachFailureWithoutFinalMarker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polls, reads := 0, 0
		options := attachOptions(t, func(*http.Request) (*http.Response, error) {
			polls++
			if polls == 1 {
				return instanceState("PREPARING"), nil
			}
			return instanceState("ERROR"), nil
		}, func(r *http.Request, offset string) (*http.Response, error) {
			reads++
			if reads == 1 {
				return jobHTTPResponse(200, logBatch("10", false, logRecord("OUT", "before"))), nil
			}
			if offset != "11" {
				t.Errorf("offset=%q", offset)
			}
			return jobHTTPResponse(200, logBatch("0", false)), nil
		})
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--timeout=12s")...)
		if got.code != 1 || logOutputWithoutDirectory(t, got.stdout) != attachStart+"before\n" || !strings.Contains(got.stderr, "status ERROR") ||
			!strings.Contains(got.stderr, "Logs may be incomplete") || !strings.Contains(got.stderr, "--offset=11") ||
			strings.Contains(got.stderr, "timed out") || polls != 2 {
			t.Fatalf("got=%#v reads=%d polls=%d", got, reads, polls)
		}
	})
}

func TestLakehouseAttachAcceptsExecuteResumeCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/executeLakehouseJob", "/rpc/getLakehouseOperation":
			return jobHTTPResponse(200, acceptedJobExecution), nil
		case jobLogsPath:
			if checkLogRequest(t, r) == "" {
				return jobHTTPResponse(200, logBatch("42", false, logRecord("OUT", "first"))), nil
			}
			cancel()
			return nil, ctx.Err()
		}
		t.Errorf("unexpected call %s", r.URL)
		return jobHTTPResponse(400, "{}"), nil
	}))
	first := execute(ctx, options, executeJobArgs("--profile=jobs")...)
	_, hint, ok := strings.Cut(first.stderr, "Resume with:\n")
	if first.code != 130 || logOutputWithoutDirectory(t, first.stdout) != executeStart+"first\n" || !ok {
		t.Fatalf("execute=%#v", first)
	}
	options = attachOptions(t, func(*http.Request) (*http.Response, error) { return instanceState("SUCCESS"), nil },
		func(r *http.Request, offset string) (*http.Response, error) {
			if offset != "43" {
				t.Fatalf("offset=%q", offset)
			}
			return jobHTTPResponse(200, logBatch("44", true, logRecord("OUT", "second"))), nil
		})
	second := execute(t.Context(), options, strings.Fields(hint)[1:]...)
	if second.code != 0 || logOutputWithoutDirectory(t, second.stdout) != attachStart+"second\nJobInstance \"instance\" finished with status SUCCESS.\n" || second.stderr != "" {
		t.Fatalf("attach=%#v", second)
	}
}

func TestLakehouseAttachInterruptAndTimeout(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reads := 0
			options := attachOptions(t, func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}, func(r *http.Request, offset string) (*http.Response, error) {
				reads++
				if reads == 1 {
					return jobHTTPResponse(200, logBatch("9007199254740993", false, logRecord("OUT", "x"))), nil
				}
				if offset != "9007199254740994" {
					t.Fatalf("offset=%q", offset)
				}
				if !timeout {
					cancel()
				}
				return jobHTTPResponse(200, logBatch("0", false)), nil
			})
			got := execute(ctx, options, jobInstanceArgs("attach", logInstanceFlag, "--profile=jobs", "--format=json", "--timeout=500ms")...)
			assertLogsJSON(t, got.stdout, "["+logRecord("OUT", "x")+"]")
			data := document(t, got.stderr)
			want, code := "INTERRUPTED", 130
			if timeout {
				want, code = "TIMEOUT", 1
			}
			if got.code != code || reads != 2 || data["error"].(map[string]any)["code"] != want ||
				data["resumeCommand"] != "datalens lakehouse jobs instances attach --profile=jobs --job-instance-id=instance --offset=9007199254740994" {
				t.Fatalf("got=%#v reads=%d", got, reads)
			}
		})
	}
}

func TestLakehouseAttachRetriesLogsAndPreservesPartialOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry := logRecord("OUT", "ok")
		reads := 0
		options := attachOptions(t, func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}, func(r *http.Request, offset string) (*http.Response, error) {
			reads++
			if reads == 1 {
				return jobHTTPResponse(200, logBatch("1", false, entry)), nil
			}
			if offset != "2" {
				t.Errorf("offset=%q", offset)
			}
			if reads == 2 {
				return jobHTTPResponse(503, "{}"), nil
			}
			return jobHTTPResponse(403, `{"code":"GATEWAY_REQUEST_ERROR","message":"Access denied"}`), nil
		})
		start := time.Now()
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format=json")...)
		assertLogsJSON(t, got.stdout, "["+entry+"]")
		failure := document(t, got.stderr)["error"].(map[string]any)
		if got.code != 1 || reads != 3 || time.Since(start) != time.Second || failure["httpStatus"] != float64(403) || failure["jobInstanceId"] != "instance" {
			t.Fatalf("got=%#v reads=%d", got, reads)
		}
	})
}

func TestLakehouseAttachReadsWhileStatusRequestIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logsStarted, statusStarted := make(chan struct{}), make(chan struct{})
		options := attachOptions(t, func(r *http.Request) (*http.Response, error) {
			close(statusStarted)
			select {
			case <-logsStarted:
				return instanceState("CANCELLED"), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}, func(r *http.Request, offset string) (*http.Response, error) {
			close(logsStarted)
			select {
			case <-statusStarted:
				return jobHTTPResponse(200, logBatch("0", true)), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format=json", "--timeout=2s")...)
		assertLogsJSON(t, got.stdout, "[]")
		if got.code != 1 || document(t, got.stderr)["error"].(map[string]any)["status"] != "CANCELLED" {
			t.Fatalf("got=%#v", got)
		}
	})
}

func TestLakehouseAttachRejectsBadStatus(t *testing.T) {
	for _, body := range []string{
		`{"id":"another","jobId":"job","state":{"status":"SUCCESS"}}`,
		`{"id":"instance","jobId":"job"}`,
		`{"id":"instance","jobId":"job","state":{"status":null}}`,
		`{"id":"instance","jobId":"job","state":{"Status":"SUCCESS"}}`,
		`{"id":"instance","jobId":"job","state":{"status":"NEW_VALUE"}}`,
		`{"id":"instance","jobId":"job","state":{"status":"ERROR","status":"SUCCESS"}}`,
	} {
		options := attachOptions(t, func(*http.Request) (*http.Response, error) { return jobHTTPResponse(200, body), nil },
			func(r *http.Request, offset string) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			})
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format=json", "--timeout=2s")...)
		assertFailure(t, got, 1, "API_INVALID_RESPONSE")
	}
}

func TestLakehouseAttachValidatesBeforeOpeningProfile(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--job-instance-id= "}, {"--job-instance-id=" + strings.Repeat("x", 51)},
		{logInstanceFlag, "--offset=-1"}, {logInstanceFlag, "--offset=9223372036854775808"},
		{logInstanceFlag, "--timeout=0"}, {logInstanceFlag, "--follow"},
		{logInstanceFlag, "--async"}, {logInstanceFlag, "positional"},
	} {
		options := testOptions(nil)
		options.UserConfigDir = func() (string, error) { t.Fatal("opened profile"); return "", nil }
		got := execute(t.Context(), options, jobInstanceArgs(append([]string{"attach", "--format=json"}, args...)...)...)
		assertFailure(t, got, 2, "INVALID_USAGE")
	}
}

func TestLakehouseAttachResumeDuringAuthentication(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request %s", r.URL)
		return nil, nil
	}))
	lookup := options.LookupEnv
	options.LookupEnv = func(name string) string {
		if name == "DATALENS_TOKEN" {
			cancel()
			return ""
		}
		return lookup(name)
	}
	got := execute(ctx, options, jobInstanceArgs("attach", logInstanceFlag, "--profile=jobs", "--offset=43", "--format=json")...)
	assertFailure(t, got, 130, "INTERRUPTED")
	result := document(t, got.stderr)
	const hint = "datalens lakehouse jobs instances attach --profile=jobs --job-instance-id=instance --offset=43"
	if result["error"].(map[string]any)["jobInstanceId"] != "instance" || result["resumeCommand"] != hint {
		t.Fatalf("missing resume information: %s", got.stderr)
	}
}

func TestLakehouseAttachRechecksEmptyBatchStartedBeforeFailure(t *testing.T) {
	for _, status := range []string{"ERROR", "CANCELLED"} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				empty := make(chan struct{})
				reads := 0
				options := attachOptions(t, func(*http.Request) (*http.Response, error) {
					<-empty
					return instanceState(status), nil
				}, func(r *http.Request, offset string) (*http.Response, error) {
					reads++
					if offset != "43" {
						t.Fatalf("offset=%q", offset)
					}
					if reads == 1 {
						close(empty)
						synctest.Wait()
						return jobHTTPResponse(200, logBatch("0", false)), nil
					}
					return jobHTTPResponse(200, logBatch("43", true, logRecord("ERR", "last details"))), nil
				})
				got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--offset=43")...)
				if got.code != 1 || reads != 2 || !strings.HasPrefix(got.stderr, "last details\n") || !strings.Contains(got.stderr, status) {
					t.Fatalf("reads=%d got=%#v", reads, got)
				}
			})
		})
	}
}

func TestLakehouseAttachDrainsFailedRun(t *testing.T) {
	for _, status := range []string{"ERROR", "CANCELLED"} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, last := logRecord("OUT", "one"), logRecord("OUT", "two")
				reads := 0
				options := attachOptions(t, func(*http.Request) (*http.Response, error) { return instanceState(status), nil },
					func(r *http.Request, offset string) (*http.Response, error) {
						reads++
						if reads == 1 {
							synctest.Wait()
							return jobHTTPResponse(200, logBatch("1", false, first)), nil
						}
						if offset != "2" {
							t.Fatalf("offset=%q", offset)
						}
						switch reads {
						case 2:
							return jobHTTPResponse(503, "{}"), nil
						case 3:
							return jobHTTPResponse(408, "{}"), nil
						case 4:
							return jobHTTPResponse(429, "{}"), nil
						case 5:
							return jobHTTPResponse(200, logBatch("2", true, last)), nil
						}
						t.Fatalf("unexpected read %d", reads)
						return nil, nil
					})
				got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format=json")...)
				assertLogsJSON(t, got.stdout, "["+first+","+last+"]")
				data := document(t, got.stderr)
				if got.code != 1 || reads != 5 || data["error"].(map[string]any)["status"] != status || data["warning"] != nil || data["resumeCommand"] != nil {
					t.Fatalf("result=%#v reads=%d", got, reads)
				}
			})
		})
	}
}

func TestLakehouseAttachReportsBothFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := attachOptions(t, func(*http.Request) (*http.Response, error) {
			return instanceWithDetails("CANCELLED", "cancel requested"), nil
		},
			func(r *http.Request, offset string) (*http.Response, error) {
				synctest.Wait()
				return jobHTTPResponse(403, "{}"), nil
			})
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format=json", "--offset=23")...)
		assertFailure(t, got, 1, "API_ERROR")
		result := document(t, got.stderr)
		failure := result["error"].(map[string]any)
		run, _ := result["executionError"].(map[string]any)
		const hint = "datalens lakehouse jobs instances attach --profile=jobs --job-instance-id=instance --offset=23"
		if failure["httpStatus"] != float64(403) || run["status"] != "CANCELLED" ||
			run["apiMessage"] != "cancel requested" || result["resumeCommand"] != hint {
			t.Fatalf("failure=%v", result)
		}
	})
}

func TestLakehouseAttachAndExecuteCloseJSONBeforeWaitingForStatus(t *testing.T) {
	for _, command := range []string{"attach", "execute"} {
		for _, empty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/empty=%t", command, empty), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					entry := logRecord("OUT", "done")
					batch, want := logBatch("0", true, entry), "["+entry+"]"
					if empty {
						batch, want = logBatch("0", true), "[]"
					}
					options := followOutputOptions(t, batch, nil)
					got := execute(t.Context(), options, followArgs(command, "json")...)
					assertLogsJSON(t, got.stdout, want)
					if got.code != 1 || document(t, got.stderr)["error"].(map[string]any)["code"] != "TIMEOUT" {
						t.Fatalf("got=%#v", got)
					}
				})
			})
		}
	}
}

func TestLakehouseAttachReportsStatusDetails(t *testing.T) {
	for _, test := range []struct {
		status, details, want string
	}{
		{"ERROR", "worker\n failed", "worker failed"},
		{"CANCELLED", "stopped by user", "stopped by user"},
		{"ERROR", "token my-iam-token", ""},
		{"ERROR", "bad\x1b[31m", ""},
	} {
		for _, format := range []string{"text", "json"} {
			t.Run(test.status+"/"+format, func(t *testing.T) {
				options := attachOptions(t, func(*http.Request) (*http.Response, error) {
					return instanceWithDetails(test.status, test.details), nil
				}, func(*http.Request, string) (*http.Response, error) {
					return jobHTTPResponse(200, logBatch("0", true)), nil
				})
				got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag, "--format="+format)...)
				if got.code != 1 || strings.Contains(got.stderr, "my-iam-token") || strings.Contains(got.stderr, "bad") {
					t.Fatalf("unexpected failure: %#v", got)
				}
				if format == "text" {
					if !strings.Contains(got.stderr, test.status) || !strings.Contains(got.stderr, test.want) || logOutputWithoutDirectory(t, got.stdout) != attachStart {
						t.Fatalf("result=%#v", got)
					}
					return
				}
				assertLogsJSON(t, got.stdout, "[]")
				failure := document(t, got.stderr)["error"].(map[string]any)
				details, _ := failure["apiMessage"].(string)
				if failure["status"] != test.status || details != test.want {
					t.Fatalf("failure=%v", failure)
				}
			})
		}
	}
}

func TestLakehouseAttachResumeOnFirstNotice(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupt=%t", interrupt), func(t *testing.T) {
			t.Chdir(t.TempDir())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected request")
				return nil, nil
			}))
			var stderr bytes.Buffer
			opts.Err = &stderr
			opts.Out = probeLogWriter{write: func(context.Context, []byte) (int, error) {
				if interrupt {
					cancel()
					return 0, ctx.Err()
				}
				return 0, syscall.EPIPE
			}}
			args := jobInstanceArgs("attach", logInstanceFlag, "--log-dir=logs", "--offset=43")
			want := 1
			if interrupt {
				want = 130
			}
			const hint = "--offset=43 --log-dir=logs"
			if code := cli.Execute(ctx, args, opts); code != want || !strings.Contains(stderr.String(), hint) {
				t.Fatalf("exit=%d, stderr=%s", code, &stderr)
			}
			assertRunLogContainsOnce(t, hint)
		})
	}
}

func TestLakehouseFollowClosedOutputOnStart(t *testing.T) {
	for _, command := range []string{"execute", "attach"} {
		t.Run(command, func(t *testing.T) {
			options := followOutputOptions(t, logBatch("0", true), nil)
			var stderr bytes.Buffer
			options.Err = &stderr
			options.Out = probeLogWriter{write: func(_ context.Context, data []byte) (int, error) {
				if bytes.HasPrefix(data, []byte("Log directory: ")) {
					return len(data), nil
				}
				return 0, syscall.EPIPE
			}}
			code := cli.Execute(t.Context(), followArgs(command, "text"), options)
			if code != 1 || !strings.Contains(stderr.String(), "closed") || !strings.Contains(stderr.String(), "--offset=0") {
				t.Fatalf("exit=%d stderr=%s", code, &stderr)
			}
		})
	}
}

func TestLakehouseFollowClosedOutput(t *testing.T) {
	for _, command := range []string{"attach", "execute"} {
		for _, format := range []string{"text", "json"} {
			t.Run(command+"/"+format, func(t *testing.T) {
				batch := logBatch("1", true, logRecord("OUT", "one"), logRecord("OUT", "two"))
				options := followOutputOptions(t, batch, nil)
				var stdout, stderr bytes.Buffer
				options.Err = &stderr
				options.Out = probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
					if (format == "json" && stdout.Len() > 0) || string(data) == "two\n" {
						return 0, syscall.EPIPE
					}
					return stdout.Write(data)
				}}
				code := cli.Execute(t.Context(), followArgs(command, format), options)
				if code != 1 || !strings.Contains(stderr.String(), "closed") || !strings.Contains(stderr.String(), "--offset=0") {
					t.Fatalf("exit=%d stderr=%s", code, &stderr)
				}
			})
		}
	}
}

func TestLakehouseFollowInterruptedJSONClosing(t *testing.T) {
	for _, command := range []string{"attach", "execute"} {
		for _, scenario := range []string{"status error", "timeout", "partial", "pending", "blocked"} {
			t.Run(command+"/"+scenario, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					checkInterruptedClosing(t, command, scenario)
				})
			})
		}
	}
}

func TestLakehousePendingJSONRecord(t *testing.T) {
	for _, command := range []string{"logs", "attach", "execute"} {
		for _, scenario := range []string{"first", "second", "last chunk", "short", "failed", "unknown", "blocked"} {
			t.Run(command+"/"+scenario, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					checkPendingRecord(t, command, scenario)
				})
			})
		}
	}
}

func checkPendingRecord(
	t *testing.T,
	command string,
	scenario string,
) {
	t.Helper()
	first, second := logRecord("OUT", "first"), logRecord("OUT", "second")
	options := followOutputOptions(t, logBatch("1", true, first, second), nil)
	var stdout, stderr bytes.Buffer
	options.Err = &stderr
	options.Out = pendingRecordWriter(&stdout, scenario)
	args := followArgs(command, "json")
	if command == "logs" {
		args = jobInstanceArgs("logs", logInstanceFlag, "--format=json", "--timeout=4s")
	}
	start := time.Now()
	code := cli.Execute(t.Context(), args, options)
	if code != 1 || !strings.Contains(stderr.String(), "TIMEOUT") {
		t.Fatalf("exit=%d stderr=%s", code, &stderr)
	}
	wantElapsed := 4010 * time.Millisecond
	if scenario == "blocked" {
		wantElapsed = 4100 * time.Millisecond
	}
	if time.Since(start) != wantElapsed {
		t.Fatalf("elapsed=%v want=%v", time.Since(start), wantElapsed)
	}
	switch scenario {
	case "first":
		assertLogsJSON(t, stdout.String(), "["+first+"]")
	case "second", "last chunk":
		assertLogsJSON(t, stdout.String(), "["+first+","+second+"]")
	default:
		if strings.HasSuffix(stdout.String(), "]\n") {
			t.Fatalf("closed array without a confirmed record: %s", &stdout)
		}
	}
}

func pendingRecordWriter(stdout *bytes.Buffer, scenario string) probeLogWriter {
	interruptAt := 2
	if scenario == "first" {
		interruptAt = 1
	}
	writes := 0
	return probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
		writes++
		if writes != interruptAt {
			return stdout.Write(data)
		}
		prefix := 0
		if scenario == "last chunk" {
			prefix, _ = stdout.Write(data[:5])
		}
		<-ctx.Done()
		return prefix, delayedChunk(stdout, data[prefix:], scenario, context.Cause(ctx))
	}}
}

func delayedChunk(
	stdout *bytes.Buffer,
	data []byte,
	scenario string,
	cause error,
) *output.PendingWrite {
	done := make(chan struct{})
	pending := &output.PendingWrite{Cause: cause, Done: done}
	if scenario == "blocked" {
		return pending
	}
	if scenario == "short" {
		data = data[:1]
	}
	time.AfterFunc(10*time.Millisecond, func() {
		defer close(done)
		written, err := stdout.Write(data)
		if scenario == "failed" {
			err = syscall.EPIPE
		}
		if scenario != "unknown" {
			pending.Result = &output.WriteResult{BytesWritten: written, Err: err}
		}
	})
	return pending
}

func followOutputOptions(
	t *testing.T,
	batch string,
	denyStatus <-chan struct{},
) cli.Options {
	t.Helper()
	return mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/executeLakehouseJob":
			return jobHTTPResponse(200, acceptedJobExecution), nil
		case jobLogsPath:
			return jobHTTPResponse(200, batch), nil
		case "/rpc/getLakehouseJobInstance", "/rpc/getLakehouseOperation":
			select {
			case <-denyStatus:
				return jobHTTPResponse(403, "{}"), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		t.Errorf("unexpected request %s", r.URL)
		return jobHTTPResponse(400, "{}"), nil
	}))
}

func followArgs(command, format string) []string {
	flags := []string{"--format=" + format, "--timeout=4s"}
	if command == "execute" {
		return executeJobArgs(flags...)
	}
	return append(jobInstanceArgs("attach", logInstanceFlag), flags...)
}

func checkInterruptedClosing(
	t *testing.T,
	command string,
	scenario string,
) {
	t.Helper()
	entry := logRecord("OUT", "first")
	denyStatus := make(chan struct{})
	options := followOutputOptions(t, logBatch("0", true, entry), denyStatus)
	var stdout, stderr bytes.Buffer
	options.Err = &stderr
	options.Out = interruptedClosingWriter(&stdout, denyStatus, scenario)
	start := time.Now()
	code := cli.Execute(t.Context(), followArgs(command, "json"), options)
	failure := document(t, stderr.String())["error"].(map[string]any)
	if code != 1 || time.Since(start) > 4100*time.Millisecond {
		t.Fatalf("exit=%d elapsed=%v stderr=%s", code, time.Since(start), &stderr)
	}
	if scenario == "status error" {
		if failure["httpStatus"] != float64(403) {
			t.Fatalf("lost status error: %v", failure)
		}
	} else if failure["code"] != "TIMEOUT" {
		t.Fatalf("lost timeout: %v", failure)
	}
	if scenario == "blocked" {
		if time.Since(start) != 4100*time.Millisecond || strings.HasSuffix(stdout.String(), "]\n") {
			t.Fatalf("pending write duplicated or abandoned early: %s", &stdout)
		}
		return
	}
	assertLogsJSON(t, stdout.String(), "["+entry+"]")
}

func interruptedClosingWriter(
	stdout *bytes.Buffer,
	denyStatus chan struct{},
	scenario string,
) probeLogWriter {
	writes := 0
	return probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
		writes++
		if writes != 2 {
			return stdout.Write(data)
		}
		if scenario == "status error" {
			close(denyStatus)
		}
		<-ctx.Done()
		switch scenario {
		case "partial":
			stdout.Write(data[:2])
			return 2, context.Cause(ctx)
		case "pending", "blocked":
			done := make(chan struct{})
			if scenario == "pending" {
				time.AfterFunc(10*time.Millisecond, func() {
					stdout.Write(data)
					close(done)
				})
			}
			return 0, &output.PendingWrite{Cause: context.Cause(ctx), Done: done}
		}
		return 0, context.Cause(ctx)
	}}
}

func attachOptions(
	t *testing.T,
	get roundTripFunc,
	logs func(*http.Request, string) (*http.Response, error),
) cli.Options {
	t.Helper()
	return mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/getLakehouseJobInstance":
			assertJobAPIHeaders(t, r)
			assertJSONRequest(t, r, map[string]any{"jobInstanceId": "instance"})
			if r.URL.RawQuery != "" || r.Header.Get("Idempotency-Key") != "" ||
				r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
				t.Error("unexpected status RPC headers or query")
			}
			return get(r)
		case jobLogsPath:
			return logs(r, checkLogRequest(t, r))
		}
		t.Errorf("unexpected RPC %s", r.URL)
		return jobHTTPResponse(400, "{}"), nil
	}))
}

func instanceState(status string) *http.Response {
	return instanceWithDetails(status, "")
}

func instanceWithDetails(status, details string) *http.Response {
	rawDetails, _ := json.Marshal(details)
	body := strings.NewReplacer(
		"instance-1", "instance",
		"EXECUTING", status,
		`"statusDetails":""`, `"statusDetails":`+string(rawDetails),
	).Replace(jobInstanceResponse)
	return jobHTTPResponse(200, body)
}
