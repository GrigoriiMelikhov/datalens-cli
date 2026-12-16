package cli_test

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/jobinstance"
	"github.com/spf13/cobra"
)

func TestLakehouseExecuteRequiresCompletedOperationResult(t *testing.T) {
	for _, field := range []string{"", `,"response":null`, `,"response":{}`, `,"response":{"returnCode":0}`} {
		synctest.Test(t, func(t *testing.T) {
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rpc/executeLakehouseJob":
					return jobHTTPResponse(200, acceptedJobExecution), nil
				case jobLogsPath:
					return jobHTTPResponse(200, logBatch("0", true)), nil
				case "/rpc/getLakehouseOperation":
					return jobHTTPResponse(200, `{"id":"operation","done":true,"metadata":{}`+field+"}"), nil
				}
				t.Errorf("unexpected RPC %s", r.URL)
				return jobHTTPResponse(400, "{}"), nil
			}))
			got := execute(t.Context(), options, executeJobArgs("--format=json")...)
			if field == "" || strings.HasSuffix(field, "null") {
				assertLogsJSON(t, got.stdout, "[]")
				if got.code != 1 || document(t, got.stderr)["error"].(map[string]any)["code"] != "API_INVALID_RESPONSE" {
					t.Fatalf("field=%s got=%#v", field, got)
				}
			} else if got.code != 0 {
				t.Fatalf("field=%s got=%#v", field, got)
			}
		})
	}
}

func TestLakehouseExecuteOutputPathLost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires unlinking an open file")
	}
	for _, replace := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "job.json")
		options := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if replace {
				if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			return jobHTTPResponse(200, acceptedJobExecution), nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--async", "--output="+path, "--format=json")...)
		assertFailure(t, got, 1, "JOB_EXECUTE_OUTPUT_FAILED")
		failure := document(t, got.stderr)["error"].(map[string]any)
		if failure["jobInstanceId"] != "instance" || failure["operationId"] != "operation" {
			t.Fatalf("lost IDs: %s", got.stderr)
		}
		if replace {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "replacement" {
				t.Fatalf("replacement=%q, err=%v", data, err)
			}
		}
	}
}

func TestLakehouseResumeUsesResolvedProfileOnLogError(t *testing.T) {
	for _, args := range [][]string{executeJobArgs("--format=json"), jobInstanceArgs("attach", logInstanceFlag, "--format=json")} {
		synctest.Test(t, func(t *testing.T) {
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rpc/executeLakehouseJob":
					return jobHTTPResponse(200, acceptedJobExecution), nil
				case jobLogsPath:
					if checkLogRequest(t, r) == "" {
						return jobHTTPResponse(200, logBatch("42", false, logRecord("OUT", "ok"))), nil
					}
					return jobHTTPResponse(401, "{}"), nil
				default:
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
			}))
			base := options.LookupEnv("DATALENS_CONFIG_DIR")
			writeJobTestFile(t, base, "config.json", `{"version":2,"currentProfile":"default","profiles":{"default":{"installationType":"cloud","organizationId":"other"},"jobs":{"installationType":"cloud","organizationId":"org"}}}`)
			lookup := options.LookupEnv
			options.LookupEnv = func(name string) string {
				if name == "DATALENS_PROFILE" {
					return "jobs"
				}
				return lookup(name)
			}
			got := execute(t.Context(), options, args...)
			assertLogsJSON(t, got.stdout, "["+logRecord("OUT", "ok")+"]")
			if got.code != 3 || document(t, got.stderr)["error"].(map[string]any)["code"] != "AUTH_REJECTED" {
				t.Fatalf("got=%#v", got)
			}
			result := document(t, got.stderr)
			if result["resumeCommand"] != "datalens lakehouse jobs instances attach --profile=jobs --job-instance-id=instance --offset=43" || result["warning"] != nil {
				t.Fatalf("stderr=%s", got.stderr)
			}
		})
	}
}

func TestLakehouseExecuteBoundedSubmission(t *testing.T) {
	for _, permanent := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if permanent {
					return nil, x509.UnknownAuthorityError{}
				}
				return jobHTTPResponse(503, "{}"), nil
			}))
			got := execute(t.Context(), options, executeJobArgs("--async")...)
			if got.code != 1 {
				t.Fatalf("result=%#v", got)
			}
			notices := strings.Count(got.stderr, "Retrying")
			if permanent && (calls != 1 || notices != 0) || !permanent && (calls != 6 || notices == 0 || notices >= 5) {
				t.Fatalf("permanent=%t calls=%d result=%#v", permanent, calls, got)
			}
		})
	}
}

func TestLakehouseExecuteLimitsAuthenticationOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cmd := jobinstance.NewExecuteCommand(func(cmd *cobra.Command) (lakehouse.Session, error) {
			<-cmd.Context().Done()
			return lakehouse.Session{}, cmd.Context().Err()
		})
		cmd.SetContext(t.Context())
		if err := cmd.Flags().Set("job-id", "job"); err != nil {
			t.Fatal(err)
		}
		err := cmd.RunE(cmd, nil)
		if err != context.DeadlineExceeded || time.Since(start) != 30*time.Second || cmd.Context() != t.Context() {
			t.Fatalf("authentication took %s, error=%v, command context=%v", time.Since(start), err, cmd.Context())
		}
	})
}

func TestLakehouseTokenHelperStderrUsesAuthDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires /bin/sh")
	}
	helper := []string{"/bin/sh", "-c", "echo progress >&2; echo mock-token"}
	options := mockJobOptions(t, "", helper, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(200, logBatch("0", true)), nil
	}))
	var deadline time.Time
	options.Out = io.Discard
	options.Err = probeLogWriter{write: func(ctx context.Context, data []byte) (int, error) {
		deadline, _ = ctx.Deadline()
		return len(data), nil
	}}
	start := time.Now()
	code := cli.Execute(t.Context(), jobInstanceArgs("logs", logInstanceFlag), options)
	if code != 0 || deadline.Before(start) || deadline.After(time.Now().Add(30*time.Second)) {
		t.Fatalf("exit=%d helper stderr deadline=%v", code, deadline)
	}
}

func TestLakehouseExecuteRequestTimeoutPreservesRetryKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			<-r.Context().Done()
			return nil, r.Context().Err()
		}))
		got := execute(t.Context(), options, executeJobArgs("--async", "--format=json")...)
		assertFailure(t, got, 1, "API_REQUEST_TIMEOUT")
		failure := document(t, got.stderr)["error"].(map[string]any)
		if attempts != 6 || failure["idempotencyKey"] == nil || !strings.Contains(got.stderr, "executeLakehouseJob") {
			t.Fatalf("attempts=%d stderr=%s", attempts, got.stderr)
		}
	})
}

func TestLakehouseQuotaHasSeparateRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls <= 5 {
				return jobHTTPResponse(503, "{}"), nil
			}
			if calls == 6 {
				return rateLimited("45"), nil
			}
			return jobHTTPResponse(200, acceptedJobExecution), nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--async", "--format=json")...)
		elapsed := time.Since(start)
		if got.code != 0 || got.stderr != "" || calls != 7 || elapsed <= 70*time.Second || elapsed > 71*time.Second {
			t.Fatalf("elapsed=%s calls=%d result=%#v", elapsed, calls, got)
		}
	})
}

func TestLakehouseLogsBoundsQuotaRetriesWithInvalidHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls > 6 {
				t.Fatal("unbounded quota retries")
			}
			return rateLimited("invalid"), nil
		}))
		got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format=json")...)
		assertFailure(t, got, 1, "API_ERROR")
		if calls != 6 || time.Since(start) != 25*time.Second {
			t.Fatalf("elapsed=%s calls=%d result=%#v", time.Since(start), calls, got)
		}
	})
}

func TestLakehouseAttachSharesRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var reads, polls int
		checkWait := func() {
			if elapsed := time.Since(start); elapsed <= 45*time.Second || elapsed > 46*time.Second {
				t.Errorf("request after %s", elapsed)
			}
		}
		options := attachOptions(t, func(*http.Request) (*http.Response, error) {
			polls++
			if polls == 1 {
				return instanceState("EXECUTING"), nil
			}
			checkWait()
			return instanceState("SUCCESS"), nil
		}, func(*http.Request, string) (*http.Response, error) {
			reads++
			if reads == 1 {
				synctest.Wait()
				return rateLimited("45"), nil
			}
			checkWait()
			return jobHTTPResponse(200, logBatch("0", true)), nil
		})
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag)...)
		if got.code != 0 || reads != 2 || polls != 2 || strings.Count(got.stdout, "HTTP 429") != 1 || !strings.Contains(got.stdout, "45.") || got.stderr != "" {
			t.Fatalf("reads=%d polls=%d got=%#v", reads, polls, got)
		}
	})
}

func TestLakehouseExecuteOperationPausesBothPollers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reads, polls := 0, 0
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/rpc/executeLakehouseJob":
				return jobHTTPResponse(200, acceptedJobExecution), nil
			case "/rpc/getLakehouseOperation":
				polls++
				if polls == 1 {
					return rateLimited("60"), nil
				}
				if time.Since(start) < 63*time.Second {
					t.Error("early status request")
				}
				return jobHTTPResponse(200, `{"id":"operation","done":true,"response":{}}`), nil
			case jobLogsPath:
				reads++
				if reads == 1 {
					time.Sleep(time.Second)
					return jobHTTPResponse(200, logBatch("0", false)), nil
				}
				if time.Since(start) < 63*time.Second {
					t.Error("early log request")
				}
				return jobHTTPResponse(200, logBatch("0", true)), nil
			}
			t.Errorf("unexpected RPC %s", r.URL)
			return jobHTTPResponse(400, "{}"), nil
		}))
		got := execute(t.Context(), options, executeJobArgs("--format=json")...)
		if got.code != 0 || reads != 2 || polls != 2 || document(t, got.stderr)["operationId"] != "operation" {
			t.Fatalf("got=%#v", got)
		}
	})
}

func TestLakehouseLogsLateHTTPError(t *testing.T) {
	for _, test := range []struct {
		name, timeout, code string
		status, calls       int
	}{
		{"quota", "2m", "", 429, 2},
		{"forbidden", "2m", "API_ERROR", 403, 1},
		{"command timeout", "30s", "TIMEOUT", 429, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						time.Sleep(29500 * time.Millisecond)
						resp := jobHTTPResponse(test.status, "")
						resp.Header.Set("Retry-After", "60")
						resp.Body = io.NopCloser(stalledLogBody{r.Context()})
						return resp, nil
					}
					if time.Since(start) < 89500*time.Millisecond {
						t.Errorf("early retry at %s", time.Since(start))
					}
					return jobHTTPResponse(200, logBatch("0", true)), nil
				}))
				got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format=json", "--timeout="+test.timeout)...)
				if test.code != "" {
					assertFailure(t, got, 1, test.code)
				} else if got.code != 0 || got.stdout != "[]\n" {
					t.Fatalf("unexpected result: %#v", got)
				}
				if calls != test.calls {
					t.Fatalf("requests=%d, want %d", calls, test.calls)
				}
			})
		})
	}
}

func TestLakehouseLogsRetryFromSafeOffset(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			calls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				offset := checkLogRequest(t, r)
				calls++
				if calls == 1 {
					return jobHTTPResponse(200, logBatch("42", false, logRecord("OUT", "ok"))), nil
				}
				if offset != "43" {
					t.Fatalf("offset=%q", offset)
				}
				if calls == 2 {
					return rateLimited(start.Add(time.Minute).UTC().Format(http.TimeFormat)), nil
				}
				if time.Since(start) < time.Minute {
					t.Fatal("retried before Retry-After")
				}
				return jobHTTPResponse(403, "{}"), nil
			}))
			got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag, "--format="+format)...)
			if got.code != 1 || calls != 3 {
				t.Fatalf("result=%#v, calls=%d", got, calls)
			}
			if format == "text" {
				if got.stdout != "ok\n" || !strings.Contains(got.stderr, "--offset=43") || !strings.Contains(got.stderr, "HTTP 429") {
					t.Fatalf("result=%#v", got)
				}
			} else {
				assertLogsJSON(t, got.stdout, "["+logRecord("OUT", "ok")+"]")
				if document(t, got.stderr)["error"].(map[string]any)["nextOffset"] != "43" {
					t.Fatalf("stderr=%s", got.stderr)
				}
			}
		})
	}
}

func TestLakehouseQuotaWaitCanBeInterrupted(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return rateLimited("60"), nil
			}))
			args := jobInstanceArgs("logs", logInstanceFlag, "--format=json")
			if timeout {
				args = append(args, "--timeout=2s")
			} else {
				time.AfterFunc(2*time.Second, cancel)
			}
			got := execute(ctx, options, args...)
			if timeout {
				assertFailure(t, got, 1, "TIMEOUT")
			} else {
				assertFailure(t, got, 130, "INTERRUPTED")
			}
			if time.Since(start) != 2*time.Second || calls != 1 {
				t.Fatalf("elapsed=%s calls=%d", time.Since(start), calls)
			}
		})
	}
}

func TestLakehouseLogsLimitsFastPages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		options := logOptions(t, func(string) (int, string) {
			if calls == 0 && time.Since(start) != 0 {
				t.Fatal("initial log request delayed")
			}
			calls++
			return 200, logBatch(fmt.Sprint(calls), calls == 61, logRecord("OUT", "x"))
		})
		got := execute(t.Context(), options, jobInstanceArgs("logs", logInstanceFlag)...)
		if got.code != 0 || got.stdout != strings.Repeat("x\n", 61) || time.Since(start) < time.Minute {
			t.Fatalf("elapsed=%s result=%#v", time.Since(start), got)
		}
	})
}

func TestLakehouseAttachIdleIntervalResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		times := []int{0, 3, 9, 21, 33, 33, 36}
		calls := 0
		options := attachOptions(t, func(*http.Request) (*http.Response, error) {
			return instanceState("SUCCESS"), nil
		}, func(*http.Request, string) (*http.Response, error) {
			if elapsed := time.Since(start); elapsed != time.Duration(times[calls])*time.Second {
				t.Fatalf("call %d at %v", calls, elapsed)
			}
			calls++
			if calls == 5 {
				return jobHTTPResponse(200, logBatch("1", false, logRecord("OUT", "ok"))), nil
			}
			return jobHTTPResponse(200, logBatch("0", calls == len(times))), nil
		})
		got := execute(t.Context(), options, jobInstanceArgs("attach", logInstanceFlag)...)
		if got.code != 0 || calls != len(times) {
			t.Fatalf("result=%#v", got)
		}
	})
}

func TestLakehouseRunBoundsConsecutiveStatusFailures(t *testing.T) {
	for _, args := range [][]string{executeJobArgs("--format=json"), jobInstanceArgs("attach", logInstanceFlag, "--format=json")} {
		synctest.Test(t, func(t *testing.T) {
			polls := 0
			options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rpc/executeLakehouseJob":
					return jobHTTPResponse(200, acceptedJobExecution), nil
				case jobLogsPath:
					return jobHTTPResponse(200, logBatch("0", false)), nil
				}
				polls++
				if polls == 6 {
					if r.URL.Path == "/rpc/getLakehouseOperation" {
						return jobHTTPResponse(200, acceptedJobExecution), nil
					}
					return instanceState("EXECUTING"), nil
				}
				if polls > 12 {
					t.Error("unbounded retries")
					return jobHTTPResponse(403, "{}"), nil
				}
				return jobHTTPResponse(503, "{}"), nil
			}))
			got := execute(t.Context(), options, args...)
			assertFailure(t, got, 1, "API_ERROR")
			if polls != 12 || document(t, got.stderr)["resumeCommand"] == nil {
				t.Fatalf("polls=%d got=%#v", polls, got)
			}
		})
	}
}

type stalledLogBody struct{ ctx context.Context }

func (body stalledLogBody) Read([]byte) (int, error) {
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func rateLimited(after string) *http.Response {
	resp := jobHTTPResponse(429, "{}")
	resp.Header.Set("Retry-After", after)
	return resp
}
