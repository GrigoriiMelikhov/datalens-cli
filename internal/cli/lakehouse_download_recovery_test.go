package cli_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

func TestLakehouseAutomaticFileReplacement(t *testing.T) {
	for _, content := range []string{"result", "broken"} {
		t.Run(content, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeLocalReport(t, "old")
			body := executionReport(0)
			opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
				assertSavedResult(t, "report", "old")
				response := jobHTTPResponse(200, content)
				response.Body = io.NopCloser(&replaceOnRead{t: t, Reader: response.Body})
				return response, nil
			})
			got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
			if got.code != 0 || strings.Contains(got.stderr, "warnings") != (content == "broken") {
				t.Fatalf("got=%#v", got)
			}
			want := "result"
			if content == "broken" {
				want = "edited"
			}
			assertSavedResult(t, "report", want)
			if entries, err := os.ReadDir("."); err != nil || len(entries) != 1 {
				t.Fatalf("temporary files remain: %v, %v", entries, err)
			}
		})
	}
}

func TestLakehouseDownloadIdleTimeout(t *testing.T) {
	t.Chdir(t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		writeLocalReport(t, "old")
		body := `{"outputFiles":[` + reportLink("report", "ab") + "," + reportLink("next", "xyz") + `]}`
		opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
			response := jobHTTPResponse(200, "")
			chunks := &slowDownload{ctx: r.Context(), data: "xyz"}
			if r.URL.Path == "/report" {
				chunks.data = "a"
				chunks.stall = true
			}
			response.Body = io.NopCloser(chunks)
			return response, nil
		})
		start := time.Now()
		got := execute(t.Context(), opts, executeJobArgs()...)
		// 20s to the first byte, 30s idle, then three successful 20s reads.
		if got.code != 0 || time.Since(start) != 110*time.Second || !strings.Contains(got.stdout, "30s") {
			t.Fatalf("elapsed=%s got=%#v", time.Since(start), got)
		}
		assertSavedResult(t, "report", "old")
		assertSavedResult(t, "next", "xyz")
	})
}

func TestLakehouseDownloadPreservesJobFailure(t *testing.T) {
	for _, command := range []string{"execute", "attach"} {
		t.Run(command, func(t *testing.T) {
			t.Chdir(t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				opts, args, want := failedRunWithStalledDownload(t, command)
				got := execute(t.Context(), opts, append(args, "--format=json", "--log-dir=logs", "--timeout=5s")...)
				result := document(t, got.stderr)
				if got.code != 1 || result["error"].(map[string]any)["code"] != "TIMEOUT" {
					t.Fatalf("missing timeout: %#v", got)
				}
				detail, ok := result["executionError"].(map[string]any)
				if !ok || !strings.Contains(fmt.Sprint(detail["message"]), want) {
					t.Fatalf("missing execution error: %#v", got)
				}
				assertRunLogContainsOnce(t, want)
			})
		})
	}
}

func TestLakehouseLogsSubmissionKey(t *testing.T) {
	t.Chdir(t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		opts := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return jobHTTPResponse(503, "{}"), nil
		}))
		got := execute(t.Context(), opts, executeJobArgs("--format=json", "--log-dir=logs")...)
		assertFailure(t, got, 1, "API_ERROR")
		key := document(t, got.stderr)["error"].(map[string]any)["idempotencyKey"].(string)
		assertRunLogContainsOnce(t, key)
		assertRunLogContainsOnce(t, "--idempotency-key")
	})
}

func writeLocalReport(t *testing.T, data string) {
	t.Helper()
	if err := os.WriteFile("local-edit", []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("local-edit", "report"); err != nil {
		t.Fatal(err)
	}
}

func executionReport(code int) string {
	return fmt.Sprintf(`{"returnCode":%d,"outputFiles":[%s]}`, code, reportLink("report", "result"))
}

func reportLink(name, data string) string {
	return instanceFileLink(jobDownloadDescriptor(name, "", "NONE", []byte(data)), "/"+name)
}

type replaceOnRead struct {
	t *testing.T
	io.Reader
}

func (body *replaceOnRead) Read(buffer []byte) (int, error) {
	if body.t != nil {
		writeLocalReport(body.t, "edited")
		body.t = nil
	}
	return body.Reader.Read(buffer)
}

type slowDownload struct {
	ctx   context.Context
	data  string
	stall bool
}

func (body *slowDownload) Read(buffer []byte) (int, error) {
	if len(body.data) == 0 {
		if !body.stall {
			return 0, io.EOF
		}
		select {
		case <-body.ctx.Done():
			return 0, body.ctx.Err()
		case <-time.After(time.Hour):
			return 0, io.ErrUnexpectedEOF
		}
	}
	select {
	case <-body.ctx.Done():
		return 0, body.ctx.Err()
	case <-time.After(20 * time.Second):
		buffer[0] = body.data[0]
		body.data = body.data[1:]
		return 1, nil
	}
}

func failedRunWithStalledDownload(t *testing.T, command string) (cli.Options, []string, string) {
	t.Helper()
	storage := func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if command == "execute" {
		return automaticExecuteOptions(t, false, executionReport(42), storage), executeJobArgs(), "code 42"
	}
	file := jobDownloadDescriptor("report", "", "NONE", []byte("result"))
	manifest := strings.NewReplacer(`"EXECUTING"`, `"ERROR"`, `"outputFiles":[]`, `"outputFiles":[`+file+`]`).Replace(jobInstanceResponse)
	opts := mockJobInstanceDownloads(t, manifest, []string{file}, instanceFilesReply(instanceFileLink(file, "/report")), storage)
	args := jobInstanceArgs("attach", "--job-instance-id=instance-1", "--offset=43")
	return withAttachLogs(t, opts, logRecord("OUT", "tail")), args, "status ERROR"
}

func assertRunLogContainsOnce(t *testing.T, want string) {
	t.Helper()
	log, err := os.ReadFile("logs/log.txt")
	if err != nil || strings.Count(string(log), want) != 1 {
		t.Fatalf("expected one %q in %q, err=%v", want, log, err)
	}
}
