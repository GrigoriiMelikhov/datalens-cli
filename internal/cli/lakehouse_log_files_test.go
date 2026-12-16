package cli_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

func TestLakehouseLiveLogFiles(t *testing.T) {
	for _, cmd := range []string{"execute", "attach", "logs"} {
		t.Run(cmd, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "logs")
			opts := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/rpc/executeLakehouseJob":
					return jobHTTPResponse(200, strings.Replace(acceptedJobExecution, `"done":false`, `"done":true,"response":{"returnCode":0}`, 1)), nil
				case "/rpc/getLakehouseJobInstance":
					return instanceState("SUCCESS"), nil
				case jobLogsPath:
					return jobHTTPResponse(200, liveLogBatch()), nil
				}
				t.Errorf("unexpected request %s", r.URL)
				return jobHTTPResponse(400, "{}"), nil
			}))
			args := jobInstanceArgs(cmd, logInstanceFlag)
			if cmd == "execute" {
				args = executeJobArgs()
			}
			got := execute(t.Context(), opts, append(args, "--log-dir="+dir)...)
			if got.code != 0 {
				t.Fatalf("output=%#v", got)
			}
			assertLogStreams(t, cmd, dir, got)
			assertLiveLogs(t, dir)
		})
	}
}

func TestLakehouseLogFilesAndJSON(t *testing.T) {
	dir := t.TempDir()
	body := liveLogBatch()
	opts := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(200, body), nil
	}))
	got := execute(t.Context(), opts, jobInstanceArgs("logs", logInstanceFlag, "--log-dir="+dir, "--format=json")...)
	if got.code != 0 || got.stderr != "" {
		t.Fatalf("output=%#v", got)
	}
	assertLogsJSON(t, got.stdout, strings.Split(strings.TrimPrefix(body, `{"logs":`), `,"offset":`)[0])
	assertLiveLogs(t, dir)
}

func TestLakehouseLogFilesProtectExistingData(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing.txt")
	if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "log.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	opts := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("started a run with invalid log options")
		return nil, nil
	}))
	for _, flags := range [][]string{{"--log-dir=" + dir}, {"--log-dir="}, {"--async", "--log-dir=" + dir}} {
		got := execute(t.Context(), opts, executeJobArgs(flags...)...)
		if got.code != 2 {
			t.Errorf("flags=%v got=%#v", flags, got)
		}
	}
	entries, err := os.ReadDir(dir)
	if data, readErr := os.ReadFile(path); readErr != nil || string(data) != "existing" || err != nil || len(entries) != 2 {
		t.Fatalf("dir=%v data=%q, %v %v", entries, data, err, readErr)
	}
}

func TestLakehouseLogDirectoryResolvesSymlinkBeforeParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix path resolution")
	}
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("sub/child", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub/child", "link"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	opts := logOptions(t, func(string) (int, string) { return 200, liveLogBatch() })
	got := execute(t.Context(), opts, jobInstanceArgs("logs", logInstanceFlag, "--log-dir=link/..")...)
	if _, err := os.Stat("stdout.txt"); got.code != 0 || !os.IsNotExist(err) {
		t.Fatalf("result=%#v unexpected stdout.txt: %v", got, err)
	}
	assertLiveLogs(t, "sub")
}

func TestLakehouseTemporaryLogDirectoryFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TMPDIR is Unix-specific")
	}
	opts := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("submitted a job without logs")
		return nil, nil
	}))
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
	assertFailure(t, got, 1, "JOB_LOG_WRITE_FAILED")
}

func TestLakehouseInvalidLogDestinationBeforeSubmission(t *testing.T) {
	for _, target := range []string{"directory", "stdout", "stderr"} {
		t.Run(target, func(t *testing.T) {
			t.Chdir(t.TempDir())
			opts := mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("submitted a job with invalid logs")
				return nil, nil
			}))
			if err := os.Mkdir("logs", 0700); err != nil {
				t.Fatal(err)
			}
			opts.Err = io.Discard
			args := executeJobArgs("--format=json", "--log-dir=logs")
			switch target {
			case "directory":
				if err := os.Mkdir("logs/stdout.txt", 0700); err != nil {
					t.Fatal(err)
				}
			case "stdout":
				opts.Out = redirectOutput(t, "logs/stdout.txt")
			case "stderr":
				opts.Err = redirectOutput(t, "logs/log.txt")
			}
			if code := cli.Execute(t.Context(), args, opts); code != 2 {
				t.Fatalf("exit=%d", code)
			}
			if entries, err := os.ReadDir("logs"); err != nil || len(entries) != 1 {
				t.Fatalf("unexpected log files: %v, %v", entries, err)
			}
		})
	}
}

func TestLakehouseLogFileIsUpdatedBeforeCompletion(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := attachOptions(t, func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}, func(r *http.Request, offset string) (*http.Response, error) {
		if offset == "" {
			return jobHTTPResponse(200, logBatch("42", false, logRecord("OUT", "ready"))), nil
		}
		data, err := os.ReadFile(filepath.Join(dir, "stdout.txt"))
		if err != nil || string(data) != "ready\n" {
			t.Errorf("before completion: %q, %v", data, err)
		}
		cancel()
		return nil, ctx.Err()
	})
	got := execute(ctx, opts, jobInstanceArgs("attach", logInstanceFlag, "--log-dir="+dir)...)
	if got.code != 130 || !strings.Contains(got.stderr, "--offset=43 --log-dir=") || !strings.Contains(got.stderr, dir) {
		t.Fatalf("interrupted attach: %#v", got)
	}
}

func TestLakehouseAttachAppendsToExistingLogs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout.txt")
	if err := os.WriteFile(path, []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := attachOptions(t, func(*http.Request) (*http.Response, error) {
		return instanceState("SUCCESS"), nil
	}, func(_ *http.Request, offset string) (*http.Response, error) {
		if offset != "43" {
			t.Errorf("offset=%q", offset)
		}
		return jobHTTPResponse(200, logBatch("43", true, logRecord("OUT", "second"))), nil
	})
	got := execute(t.Context(), opts, jobInstanceArgs("attach", logInstanceFlag, "--log-dir="+dir, "--offset=43")...)
	data, err := os.ReadFile(path)
	if got.code != 0 || !strings.Contains(got.stdout, attachStart+"second\n") || err != nil || string(data) != "first\nsecond\n" {
		t.Fatalf("got=%#v, stdout.txt=%q, err=%v", got, data, err)
	}
}

func TestLakehouseNoLogDirectoryForAsyncOrSnapshot(t *testing.T) {
	opts := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == jobLogsPath {
			return jobHTTPResponse(200, logBatch("0", true, logRecord("OUT", "line"))), nil
		}
		return jobHTTPResponse(200, acceptedJobExecution), nil
	}))
	for _, args := range [][]string{executeJobArgs("--async"), jobInstanceArgs("logs", logInstanceFlag)} {
		got := execute(t.Context(), opts, args...)
		dirs, err := filepath.Glob(filepath.Join(os.TempDir(), "datalens-job-*"))
		if got.code != 0 || len(dirs) != 0 || err != nil {
			t.Fatalf("args=%v result=%#v dirs=%v err=%v", args, got, dirs, err)
		}
	}
}

func TestLakehouseExecuteLogsFailureOnce(t *testing.T) {
	for _, step := range []string{"submit", "wait for ID", "read logs"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				opts := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/rpc/executeLakehouseJob" && step != "submit" {
						if step == "wait for ID" {
							return jobHTTPResponse(200, `{"id":"operation","done":false}`), nil
						}
						return jobHTTPResponse(200, acceptedJobExecution), nil
					}
					return jobHTTPResponse(403, "{}"), nil
				}))
				got := execute(t.Context(), opts, executeJobArgs("--log-dir="+dir)...)
				log, err := os.ReadFile(filepath.Join(dir, "log.txt"))
				if err != nil || got.code != 1 || strings.Count(got.stderr, "HTTP 403") != 1 || strings.Count(string(log), "HTTP 403") != 1 {
					t.Fatalf("result=%#v log=%q err=%v", got, log, err)
				}
			})
		})
	}
}

func assertLogStreams(
	t *testing.T,
	command string,
	dir string,
	got execution,
) {
	t.Helper()
	header := "Log directory: " + dir + "\n"
	const program = "one\ntwo\n"
	const errors = "warning\nother\n"
	if command == "logs" {
		if got.stdout != program || got.stderr != header+errors {
			t.Fatalf("logs output=%#v", got)
		}
		return
	}
	start, finish := executeStart, "JobInstance \"instance\" completed successfully.\n"
	if command == "attach" {
		start, finish = attachStart, "JobInstance \"instance\" finished with status SUCCESS.\n"
	}
	if got.stdout != header+start+program+finish || got.stderr != errors {
		t.Fatalf("%s output=%#v", command, got)
	}
	combined, err := os.ReadFile(filepath.Join(dir, "log.txt"))
	for _, message := range []string{header, start, finish} {
		if err != nil || strings.Count(string(combined), message) != 1 {
			t.Fatalf("expected one copy of %q in log.txt, got %q, err=%v", message, combined, err)
		}
	}
}

func logOutputWithoutDirectory(t *testing.T, stdout string) string {
	t.Helper()
	header, tail, ok := strings.Cut(stdout, "\n")
	dir, found := strings.CutPrefix(header, "Log directory: ")
	if !ok || !found || !filepath.IsAbs(dir) {
		t.Fatalf("missing temporary log directory: %q", stdout)
	}
	if _, err := os.Stat(filepath.Join(dir, "log.txt")); err != nil {
		t.Fatal(err)
	}
	return tail
}

func liveLogBatch() string {
	file := func(path, content string) string {
		return strings.Replace(logRecord("ERR", content), `"source":"standardStream","standardStream":"ERR"`,
			`"source":"filePath","filePath":"`+path+`"`, 1)
	}
	return logBatch("6", true, logRecord("OUT", "one"), logRecord("ERR", "warning\n"),
		file(".system.log", "boot\nready\n"), file(".docker_stats.tsv", "usage\t1\n"), file(".gpu_stats.tsv", "usage\t2"),
		logRecord("OUT", "two\n"), file("../untrusted.log", "other"))
}

func assertLiveLogs(t *testing.T, dir string) {
	t.Helper()
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for name, want := range map[string]string{
		"stdout.txt": "one\ntwo\n", "stderr.txt": "warning\n", "docker_stats.tsv": "usage\t1\n", "gpu_stats.tsv": "usage\t2\n",
		"system.log": "2023-11-14T22:13:20.000000004Z - boot\n2023-11-14T22:13:20.000000004Z - ready\n",
	} {
		if got := read(name); got != want {
			t.Errorf("%s=%q, want %q", name, got, want)
		}
	}
	combined := read("log.txt")
	for _, tag := range []string{"[OUT]", "[ERR]", "[SYS]", "[CLI]"} {
		if !strings.Contains(combined, tag) || strings.Contains(combined, "usage") {
			t.Fatalf("invalid combined log %q", combined)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "..", "untrusted.log")); !os.IsNotExist(err) {
		t.Fatal("remote filename used as a path")
	}
}
