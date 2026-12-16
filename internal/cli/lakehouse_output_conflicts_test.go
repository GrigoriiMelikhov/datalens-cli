package cli_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

func TestLakehouseAutomaticDownloadProtectsRunLogs(t *testing.T) {
	t.Chdir(t.TempDir())
	dir, err := filepath.Abs("logs")
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"log.txt", "stdout.txt", "stderr.txt", "system.log", "docker_stats.tsv", "gpu_stats.tsv"}
	links := []string{reportLink("other/log.txt", "artifact")}
	for _, name := range names {
		links = append(links, reportLink("logs/"+name, "artifact"))
	}
	body := `{"outputFiles":[` + strings.Join(links, ",") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/other/log.txt" {
			t.Errorf("unexpected storage request for %s", r.URL.Path)
		}
		return jobHTTPResponse(200, "artifact"), nil
	})
	got := execute(t.Context(), opts, executeJobArgs("--log-dir="+dir)...)
	if got.code != 0 || strings.Count(got.stdout, "active log file") != len(names) {
		t.Fatalf("result=%#v", got)
	}
	assertSavedResult(t, "other/log.txt", "artifact")
	for _, name := range names {
		assertRunLogContainsOnce(t, `Skipped "logs/`+name+`"`)
	}
}

func TestLakehouseAutomaticDownloadProtectsRedirectedOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	body := `{"outputFiles":[` + reportLink("logs.json", "bad") + "," + reportLink("summary.json", "bad") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected download: %s", r.URL.Path)
		return jobHTTPResponse(200, "bad"), nil
	})
	// The executable wraps the files in a writer embedding *os.File.
	opts.Out = struct{ *os.File }{redirectOutput(t, "logs.json")}
	opts.Err = redirectOutput(t, "summary.json")
	if code := cli.Execute(t.Context(), executeJobArgs("--format=json"), opts); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	logs, err := os.ReadFile("logs.json")
	if err != nil {
		t.Fatal(err)
	}
	assertLogsJSON(t, string(logs), "[]")
	summary, err := os.ReadFile("summary.json")
	if err != nil {
		t.Fatal(err)
	}
	downloads := document(t, string(summary))["downloads"].(map[string]any)
	if len(downloads["warnings"].([]any)) != 2 {
		t.Fatalf("summary=%s, err=%v", summary, err)
	}
}

func redirectOutput(t *testing.T, name string) *os.File {
	t.Helper()
	file, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func TestLakehouseFailedDownloadDoesNotBlockArchive(t *testing.T) {
	t.Chdir(t.TempDir())
	archive := makeJobZip(t, "report/data", "complete")
	file := jobDownloadDescriptor("nested/report", "", "ZIP", archive)
	first := jobDownloadDescriptor("../nested/report/data", "DATA", "NONE", []byte("x"))
	body := `{"outputFiles":[` + instanceFileLink(first, "/denied") + "," + instanceFileLink(file, "/archive") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/denied" {
			return jobHTTPResponse(403, ""), nil
		}
		return jobHTTPResponse(200, string(archive)), nil
	})
	got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
	if got.code != 0 || !strings.Contains(got.stderr, "Skipped") {
		t.Fatalf("result=%#v", got)
	}
	assertSavedResult(t, "nested/report/data", "complete")
}

func TestLakehouseArchiveChecksFullPathsBeforePublication(t *testing.T) {
	t.Chdir(t.TempDir())
	archive := makeJobZip(t, "report/data", "archive")
	file := jobDownloadDescriptor("saved/report", "", "ZIP", archive)
	body := `{"outputFiles":[` + reportLink("saved/REPORT/data", "x") + "," + instanceFileLink(file, "/archive") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/archive" {
			return jobHTTPResponse(200, string(archive)), nil
		}
		return jobHTTPResponse(200, "x"), nil
	})
	got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
	if got.code != 0 || !strings.Contains(got.stderr, `Skipped \"saved/report\"`) {
		t.Fatalf("missing conflict warning: %#v", got)
	}
	assertSavedResult(t, "saved/REPORT/data", "x")
	if entries, err := os.ReadDir("saved"); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected archive published: %v, %v", entries, err)
	}
}

func TestLakehouseAutomaticDownloadKeepsFirstSuccessfulOutput(t *testing.T) {
	first := jobDownloadDescriptor("/results/report", "FIRST", "NONE", []byte("ab"))
	second := jobDownloadDescriptor("results/report", "SECOND", "NONE", []byte("xyz"))
	body := `{"outputFiles":[` + instanceFileLink(second, "/second") + "," + instanceFileLink(first, "/first") + `]}`
	t.Run("smaller file wins", func(t *testing.T) {
		t.Chdir(t.TempDir())
		got := downloadConflictingOutputs(t, body, "ab")
		if !strings.Contains(got.stderr, "already saved") {
			t.Fatalf("missing conflict warning: %#v", got)
		}
		assertSavedResult(t, "results/report", "ab")
	})
	t.Run("failed verification does not reserve path", func(t *testing.T) {
		t.Chdir(t.TempDir())
		downloadConflictingOutputs(t, body, "xx")
		assertSavedResult(t, "results/report", "xyz")
	})
}

func TestLakehouseAutomaticDownloadProtectsExtractedFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	archive := makeJobZip(t, "report/data.csv", "extracted")
	file := jobDownloadDescriptor("results/report", "", "ZIP", archive)
	other := reportLink("results/report/data.csv", strings.Repeat("x", len(archive)+1))
	body := `{"outputFiles":[` + instanceFileLink(file, "/first") + "," + other + `]}`
	got := downloadConflictingOutputs(t, body, string(archive))
	if !strings.Contains(got.stderr, "already saved") {
		t.Fatalf("missing conflict warning: %#v", got)
	}
	assertSavedResult(t, "results/report/data.csv", "extracted")
}

func TestLakehouseExecuteSavesResumeHint(t *testing.T) {
	t.Chdir(t.TempDir())
	body := `{"returnCode":42,"outputFiles":[` + reportLink("logs/log.txt", "artifact") + `]}`
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected storage request for %s", r.URL.Path)
		return jobHTTPResponse(200, "artifact"), nil
	})
	base := opts.Transport
	opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == jobLogsPath {
			return jobHTTPResponse(200, logBatch("0", false)), nil
		}
		return base.RoundTrip(r)
	})
	got := execute(t.Context(), opts, executeJobArgs("--log-dir=logs", "--format=json")...)
	if got.code != 1 || !strings.Contains(got.stderr, "code 42") {
		t.Fatalf("result=%#v", got)
	}
	assertRunLogContainsOnce(t, "active log file")
	assertResumeHint(t, got, "--offset=0 --log-dir=logs")
}

func TestLakehouseAttachSavesResumeHint(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Chdir(t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				opts := attachOptions(t, func(*http.Request) (*http.Response, error) {
					return instanceState("ERROR"), nil
				}, func(*http.Request, string) (*http.Response, error) {
					return jobHTTPResponse(200, logBatch("0", false)), nil
				})
				args := jobInstanceArgs("attach", logInstanceFlag, "--log-dir=logs", "--offset=43", "--format="+format)
				got := execute(t.Context(), opts, args...)
				assertResumeHint(t, got, "--offset=43 --log-dir=logs")
			})
		})
	}
}

func downloadConflictingOutputs(
	t *testing.T,
	body string,
	first string,
) execution {
	t.Helper()
	opts := automaticExecuteOptions(t, false, body, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/first" {
			return jobHTTPResponse(200, first), nil
		}
		return jobHTTPResponse(200, "xyz"), nil
	})
	got := execute(t.Context(), opts, executeJobArgs("--format=json")...)
	result := document(t, got.stderr)["downloads"].(map[string]any)
	if got.code != 0 || len(result["files"].([]any)) != 1 || len(result["warnings"].([]any)) != 1 {
		t.Fatalf("result=%#v", got)
	}
	return got
}

func assertResumeHint(
	t *testing.T,
	got execution,
	hint string,
) {
	t.Helper()
	if got.code == 0 || !strings.Contains(got.stderr, hint) {
		t.Fatalf("result=%#v", got)
	}
	assertRunLogContainsOnce(t, "Logs may be incomplete.")
	assertRunLogContainsOnce(t, "datalens lakehouse jobs instances attach")
	assertRunLogContainsOnce(t, hint)
}
