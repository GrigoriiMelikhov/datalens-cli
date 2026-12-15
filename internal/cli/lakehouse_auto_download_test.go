package cli_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

func TestLakehouseExecuteAutomaticDownloads(t *testing.T) {
	for _, test := range []struct {
		name     string
		poll     bool
		code     int
		wantExit int
	}{
		{"immediate", false, 0, 0},
		{"polled", true, 0, 0},
		{"program failed", false, 42, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			file := jobDownloadDescriptor("results/report.csv", "REPORT", "NONE", []byte("report"))
			reply := fmt.Sprintf(`{"returnCode":%d,"outputFiles":[%s]}`, test.code, instanceFileLink(file, "/report"))
			opts := automaticExecuteOptions(t, test.poll, reply, func(r *http.Request) (*http.Response, error) {
				assertJobDownloadRequest(t, r)
				return jobHTTPResponse(200, "report"), nil
			})
			got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
			if got.code != test.wantExit || strings.Contains(got.stderr, "signed-secret") {
				t.Fatalf("result=%#v", got)
			}
			assertLogsJSON(t, got.stdout, "[]")
			info := document(t, got.stderr)
			if test.code == 0 && (info["downloads"] == nil || info["jobInstanceId"] != "instance") ||
				test.code != 0 && !strings.Contains(got.stderr, "code 42") {
				t.Fatalf("missing outcome: %v", info)
			}
			assertSavedResult(t, "results/report.csv", "report")
		})
	}
}

func TestLakehouseExecuteBestEffortDownloads(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("existing", []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	var links []string
	for _, name := range []string{"existing", "failed", "ok", "bad-digest", ".git/config", "../unsafe"} {
		file := jobDownloadDescriptor(name, "", "NONE", []byte(name))
		links = append(links, instanceFileLink(file, "/"+name))
	}
	large := strings.Replace(jobDownloadDescriptor("large", "", "NONE", []byte("x")), `"sizeBytes":"1"`, `"sizeBytes":"1073741824"`, 1)
	links = append([]string{instanceFileLink(large, "/large")}, links...)
	body := `{"outputFileErrors":[{"type":"NOT_FOUND"}],"outputFiles":[` + strings.Join(links, ",") + `]}`
	var paths []string
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		assertJobDownloadRequest(t, r)
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/failed" {
			return jobHTTPResponse(403, "signed-secret"), nil
		}
		return jobHTTPResponse(200, "ok"), nil
	})
	got := execute(t.Context(), opts, executeJobArgs()...)
	if got.code != 0 || strings.Join(paths, ",") != "/ok,/failed,/bad-digest" || got.stderr != "" ||
		!strings.Contains(got.stdout, "Downloaded 1 output file(s)") ||
		!strings.Contains(got.stdout, "1 GiB") || !strings.Contains(got.stdout, "could not save 1") || strings.Contains(got.stdout, "signed-secret") {
		t.Fatalf("result=%#v paths=%v", got, paths)
	}
	assertSavedResult(t, "existing", "original")
	assertSavedResult(t, "ok", "ok")
	if _, err := os.Stat("bad-digest"); !os.IsNotExist(err) {
		t.Fatal("partial output retained")
	}
}

func TestLakehouseAutomaticDownloadRejectsSymlink(t *testing.T) {
	t.Chdir(t.TempDir())
	outside := t.TempDir()
	if err := os.Symlink(outside, "linked"); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	file := jobDownloadDescriptor("linked/data.csv", "", "NONE", []byte("data"))
	body := `{"outputFiles":[` + instanceFileLink(file, "/data") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(*http.Request) (*http.Response, error) {
		t.Fatal("unsafe destination requested")
		return nil, nil
	})
	got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
	if got.code != 0 || !strings.Contains(got.stderr, "unsafe") || strings.Contains(got.stderr, "signed-secret") {
		t.Fatalf("got=%#v", got)
	}
	if _, err := os.Stat(filepath.Join(outside, "data.csv")); !os.IsNotExist(err) {
		t.Fatal("file created outside the working directory")
	}
}

func TestLakehouseExecuteSkipsAutomaticDownloads(t *testing.T) {
	for _, mode := range []string{"async", "operation error"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			file := jobDownloadDescriptor("unused", "", "NONE", []byte("x"))
			finish := `"done":true,"response":{"outputFiles":[` + instanceFileLink(file, "/unused") + `]}`
			var args []string
			want := 1
			if mode == "async" {
				args = []string{"--async"}
				want = 0
			} else {
				finish += `,"error":{"code":13}`
			}
			opts := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rpc/executeLakehouseJob":
					return jobHTTPResponse(200, strings.Replace(acceptedJobExecution, `"done":false`, finish, 1)), nil
				case jobLogsPath:
					return jobHTTPResponse(200, logBatch("0", true)), nil
				}
				t.Errorf("unexpected request %s", r.URL.Path)
				return jobHTTPResponse(400, "{}"), nil
			}))
			if got := execute(t.Context(), opts, executeJobArgs(args...)...); got.code != want {
				t.Fatalf("result=%#v", got)
			}
		})
	}
}

func TestLakehouseExecuteExtractsOutputDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	archive := makeJobZip(t, "report/data.csv", "result")
	file := jobDownloadDescriptor("results/report", "", "ZIP", archive)
	body := `{"outputFiles":[{"file":{"sizeBytes":"bad"}},` + instanceFileLink(file, "/report") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		assertJobDownloadRequest(t, r)
		return jobHTTPResponse(200, string(archive)), nil
	})
	got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
	if got.code != 0 || !strings.Contains(got.stderr, "results/report/data.csv") || !strings.Contains(got.stderr, "warnings") {
		t.Fatalf("result=%#v", got)
	}
	assertSavedResult(t, "results/report/data.csv", "result")
}

func TestLakehouseExecuteSkipsUnsafeArchive(t *testing.T) {
	for _, path := range []string{"other/file", "report/../escape", "report/.env"} {
		t.Run(path, func(t *testing.T) {
			t.Chdir(t.TempDir())
			archive := makeJobZip(t, path, "unsafe")
			file := jobDownloadDescriptor("report", "", "ZIP", archive)
			body := `{"outputFiles":[` + instanceFileLink(file, "/report") + `]}`
			opts := automaticExecuteOptions(t, false, body, func(*http.Request) (*http.Response, error) {
				return jobHTTPResponse(200, string(archive)), nil
			})
			got := execute(t.Context(), opts, executeJobArgs()...)
			entries, err := os.ReadDir(".")
			if got.code != 0 || !strings.Contains(got.stdout, "Warning:") || err != nil || len(entries) != 0 {
				t.Fatalf("result=%#v entries=%v err=%v", got, entries, err)
			}
		})
	}
}

func TestLakehouseExecuteInterruptsAutomaticDownload(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	file := jobDownloadDescriptor("report", "", "NONE", []byte("result"))
	body := `{"outputFiles":[` + instanceFileLink(file, "/report") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		cancel()
		return nil, r.Context().Err()
	})
	got := execute(ctx, opts, executeJobArgs()...)
	if got.code != 130 || strings.Contains(got.stdout, "completed successfully") {
		t.Fatalf("result=%#v", got)
	}
	if _, err := os.Stat("report"); !os.IsNotExist(err) {
		t.Fatal("interrupted output retained")
	}
}

func TestLakehouseAttachAutomaticDownloads(t *testing.T) {
	for _, status := range []string{"SUCCESS", "ERROR", "CANCELLED"} {
		t.Run(status, func(t *testing.T) {
			t.Chdir(t.TempDir())
			file := jobDownloadDescriptor("results/report.csv", "REPORT", "NONE", []byte("report"))
			manifest := strings.NewReplacer(
				`"EXECUTING"`, fmt.Sprintf("%q", status),
				`"outputFiles":[]`, `"outputFiles":[`+file+`]`,
			).Replace(jobInstanceResponse)
			reply := instanceFilesReply(instanceFileLink(file, "/report"))
			opts := mockJobInstanceDownloads(t, manifest, []string{file}, reply, func(r *http.Request) (*http.Response, error) {
				return jobHTTPResponse(200, "report"), nil
			})
			entry := logRecord("OUT", "tail")
			opts = withAttachLogs(t, opts, entry)
			got := execute(t.Context(), opts, jobInstanceArgs("attach", "--job-instance-id=instance-1", "--offset=43", "--format=json")...)
			assertLogsJSON(t, got.stdout, "["+entry+"]")
			assertSavedResult(t, "results/report.csv", "report")
			info := document(t, got.stderr)
			if strings.Contains(got.stderr, "signed-secret") {
				t.Fatal("download URL leaked")
			}
			if status == "SUCCESS" {
				if got.code != 0 || info["status"] != status || info["downloads"] == nil {
					t.Fatalf("missing download summary: %#v", got)
				}
			} else if got.code != 1 || info["error"].(map[string]any)["status"] != status {
				t.Fatalf("lost failure: %#v", got)
			}
		})
	}
}

func TestLakehouseAttachDownloadWarnings(t *testing.T) {
	t.Chdir(t.TempDir())
	file := jobDownloadDescriptor("report", "", "NONE", []byte("report"))
	manifest := strings.NewReplacer(
		`"EXECUTING"`, `"SUCCESS"`,
		`"outputFiles":[]`, `"outputFiles":[`+file+`]`,
		`"outputFileErrors":[]`, `"outputFileErrors":[{"type":"NOT_FOUND"}]`,
	).Replace(jobInstanceResponse)
	opts := mockJobInstanceDownloads(t, manifest, []string{file}, jobHTTPResponse(403, "signed-secret"), nil)
	opts = withAttachLogs(t, opts, logRecord("OUT", "tail"))
	got := execute(t.Context(), opts, jobInstanceArgs("attach", "--job-instance-id=instance-1", "--offset=43")...)
	if got.code != 0 || got.stderr != "" || strings.Contains(got.stdout, "signed-secret") ||
		!strings.Contains(got.stdout, "could not save 1") || !strings.Contains(got.stdout, "links could not be read") ||
		!strings.Contains(got.stdout, "finished with status SUCCESS") {
		t.Fatalf("result=%#v", got)
	}
}

func TestLakehouseAttachSkipsMalformedOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	file := jobDownloadDescriptor("report", "", "NONE", []byte("report"))
	manifest := strings.NewReplacer(
		`"EXECUTING"`, `"SUCCESS"`,
		`"outputFiles":[]`, `"outputFiles":[{},`+file+`]`,
	).Replace(jobInstanceResponse)
	reply := instanceFilesReply(instanceFileLink(file, "/report"))
	opts := mockJobInstanceDownloads(t, manifest, []string{file}, reply, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(200, "report"), nil
	})
	opts = withAttachLogs(t, opts, logRecord("OUT", "tail"))
	got := execute(t.Context(), opts, jobInstanceArgs("attach", "--job-instance-id=instance-1", "--offset=43")...)
	if got.code != 0 || !strings.Contains(got.stdout, "links could not be read") || !strings.Contains(got.stdout, "Downloaded 1") {
		t.Fatalf("result=%#v", got)
	}
	assertSavedResult(t, "report", "report")
}

func TestLakehouseAttachSkipsDownloadsOnLogError(t *testing.T) {
	t.Chdir(t.TempDir())
	file := jobDownloadDescriptor("unused", "", "NONE", []byte("report"))
	manifest := strings.NewReplacer(
		"instance-1", "instance", `"EXECUTING"`, `"SUCCESS"`, `"outputFiles":[]`, `"outputFiles":[`+file+`]`,
	).Replace(jobInstanceResponse)
	opts := attachOptions(t, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(200, manifest), nil
	}, func(*http.Request, string) (*http.Response, error) {
		return jobHTTPResponse(403, "{}"), nil
	})
	got := execute(t.Context(), opts, jobInstanceArgs("attach", logInstanceFlag)...)
	if got.code == 0 || !strings.Contains(got.stderr, "Resume with:") {
		t.Fatalf("result=%#v", got)
	}
}

func withAttachLogs(
	t *testing.T,
	opts cli.Options,
	entry string,
) cli.Options {
	t.Helper()
	transport := opts.Transport
	opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != jobLogsPath {
			return transport.RoundTrip(r)
		}
		assertJSONRequest(t, r, map[string]any{"jobInstanceId": "instance-1", "offset": "43"})
		return jobHTTPResponse(200, logBatch("43", true, entry)), nil
	})
	return opts
}

func automaticExecuteOptions(
	t *testing.T,
	poll bool,
	response string,
	storage roundTripFunc,
) cli.Options {
	t.Helper()
	final := strings.Replace(acceptedJobExecution, `"done":false`, `"done":true,"response":`+response, 1)
	return mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/executeLakehouseJob":
			if poll {
				return jobHTTPResponse(200, acceptedJobExecution), nil
			}
			return jobHTTPResponse(200, final), nil
		case "/rpc/getLakehouseOperation":
			return jobHTTPResponse(200, final), nil
		case jobLogsPath:
			return jobHTTPResponse(200, logBatch("0", true)), nil
		default:
			return storage(r)
		}
	}))
}

func assertSavedResult(
	t *testing.T,
	name string,
	want string,
) {
	t.Helper()
	data, err := os.ReadFile(filepath.FromSlash(name))
	if err != nil || string(data) != want {
		t.Fatalf("%s=%q, %v", name, data, err)
	}
}
