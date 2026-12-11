package cli_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

func TestLakehouseDownloadJobInstanceSelectsFiles(t *testing.T) {
	first := jobDownloadDescriptor("/first/report.csv", "FIRST", "NONE", []byte("first"))
	second := jobDownloadDescriptor("../second/report.csv", "SECOND", "NONE", []byte("second"))
	log := jobDownloadDescriptor("stdout.log", "", "NONE", []byte("log"))
	diagnostics := jobDownloadDescriptor("diagnostics.zip", "", "ZIP", []byte("zip"))
	manifest := instanceManifest([]string{first, second}, []string{log}, []string{diagnostics})

	for _, test := range []struct {
		name  string
		flags []string
		extra []string
		paths []any
	}{
		{name: "default"},
		{name: "logs", flags: []string{"--with-logs"}, extra: []string{log}, paths: []any{"stdout.log"}},
		{name: "diagnostics", flags: []string{"--with-diagnostics"}, extra: []string{diagnostics}, paths: []any{"diagnostics.zip"}},
		{name: "both", flags: []string{"--with-logs", "--with-diagnostics"}, extra: []string{log, diagnostics}, paths: []any{"stdout.log", "diagnostics.zip"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			expected := append([]string{first, second}, test.extra...)
			paths := append([]any{"first/report.csv", "second/report.csv"}, test.paths...)
			contents := []string{"first", "second", "log", "zip"}
			storagePaths := map[string]string{first: "/file-0", second: "/file-1", log: "/file-2", diagnostics: "/file-3"}
			links := make([]string, 0, len(expected))
			for i := len(expected) - 1; i >= 0; i-- {
				file := expected[i]
				links = append(links, instanceFileLink(file, storagePaths[file]))
			}
			options := mockJobInstanceDownloads(t, manifest, expected, instanceFilesReply(links...), func(r *http.Request) (*http.Response, error) {
				index := 0
				if _, err := fmt.Sscanf(r.URL.Path, "/file-%d", &index); err != nil || index < 0 || index >= len(contents) {
					t.Errorf("unexpected Object Storage path %q", r.URL.Path)
					return nil, errors.New("unexpected download")
				}
				return jobHTTPResponse(http.StatusOK, contents[index]), nil
			})
			args := append(instanceDownloadArgs(dir), test.flags...)
			if test.name != "both" {
				args = append(args, "--format=json")
			}
			result := execute(t.Context(), options, args...)
			if result.code != 0 || result.stderr != "" {
				t.Fatalf("download = %#v", result)
			}
			if test.name == "both" {
				if !strings.HasPrefix(result.stdout, `Downloaded 4 file(s) from JobInstance "instance-1"`) {
					t.Fatalf("unexpected text result %q", result.stdout)
				}
			} else {
				summary := document(t, result.stdout)
				if summary["jobInstanceId"] != "instance-1" || summary["outputDir"] != dir || !reflect.DeepEqual(summary["files"], paths) {
					t.Fatalf("unexpected result %v", summary)
				}
			}
			for i, name := range []string{"first/report.csv", "second/report.csv", "stdout.log", "diagnostics.zip"} {
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
				selected := i < 2 || (i == 2 && (test.name == "logs" || test.name == "both")) ||
					(i == 3 && (test.name == "diagnostics" || test.name == "both"))
				if selected && (err != nil || string(data) != contents[i]) || !selected && !os.IsNotExist(err) {
					t.Errorf("%s contents = %q, err = %v, selected = %t", name, data, err, selected)
				}
			}
		})
	}
}

func TestLakehouseDownloadJobInstanceWarnsWhenRenamingArchive(t *testing.T) {
	dir := t.TempDir()
	archive := makeJobZip(t, "report/data.csv", "archived report")
	other := makeJobZip(t, "data.csv", "another report")
	archiveFile := jobDownloadDescriptor("report", "REPORT", "ZIP", archive)
	otherFile := jobDownloadDescriptor("report.zip", "OTHER", "NONE", other)
	files := []string{archiveFile, otherFile}
	reply := instanceFilesReply(instanceFileLink(archiveFile, "/archive"), instanceFileLink(otherFile, "/file"))
	options := mockJobInstanceDownloads(t, instanceManifest(files, nil, nil), files, reply, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/archive":
			return jobHTTPResponse(http.StatusOK, string(archive)), nil
		case "/file":
			return jobHTTPResponse(http.StatusOK, string(other)), nil
		default:
			t.Errorf("unexpected Object Storage path %q", r.URL.Path)
			return nil, errors.New("unexpected download")
		}
	})
	result := execute(t.Context(), options, append(instanceDownloadArgs(dir), "--format=json")...)
	if result.code != 0 || !reflect.DeepEqual(document(t, result.stdout)["files"], []any{"report-2.zip", "report.zip"}) {
		t.Fatalf("download = %#v", result)
	}
	for name, want := range map[string][]byte{"report-2.zip": archive, "report.zip": other} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != string(want) {
			t.Fatalf("%s contents = %q, err = %v", name, data, err)
		}
	}
	const warning = `Warning: Saved archive as "report-2.zip" because "report.zip" conflicts with another destination.`
	if result.stderr != warning+"\n" {
		t.Fatalf("unexpected warning %q", result.stderr)
	}
}

func TestLakehouseDownloadJobInstanceSkipsLinkRequestForNoOutputs(t *testing.T) {
	log := jobDownloadDescriptor("stdout.log", "", "NONE", []byte("log"))
	options := mockJobInstanceDownloads(t, instanceManifest(nil, []string{log}, nil), nil, nil, nil)
	result := execute(t.Context(), options, append(instanceDownloadArgs(t.TempDir()), "--format=json")...)
	if result.code != 0 || result.stderr != "" || !reflect.DeepEqual(document(t, result.stdout)["files"], []any{}) {
		t.Fatalf("download = %#v", result)
	}
}

func TestLakehouseDownloadJobInstanceReportsUnavailableFiles(t *testing.T) {
	report := jobDownloadDescriptor("stdout.log", "RESULT", "NONE", []byte("output"))
	log := jobDownloadDescriptor("stdout.log", "", "NONE", []byte("log"))
	missing := jobDownloadDescriptor("missing.csv", "MISSING", "NONE", []byte("missing"))
	manifest := instanceManifest([]string{report, missing}, []string{log}, nil)

	t.Run("a saved path appears only in files", func(t *testing.T) {
		reply := instanceFilesReply(instanceFileLink(report, "/file"), instanceFileLink(missing, ""), instanceFileLink(log, ""))
		options := mockJobInstanceDownloads(t, manifest, []string{report, missing, log}, reply, func(*http.Request) (*http.Response, error) {
			return jobHTTPResponse(http.StatusOK, "output"), nil
		})
		result := execute(t.Context(), options, append(instanceDownloadArgs(t.TempDir()), "--with-logs", "--format=json")...)
		if result.code != 0 || result.stderr != "Warning: Could not download JobInstance files \"missing.csv\".\n" {
			t.Fatalf("download = %#v", result)
		}
		summary := document(t, result.stdout)
		if !reflect.DeepEqual(summary["files"], []any{"stdout.log"}) || !reflect.DeepEqual(summary["unavailableFiles"], []any{"missing.csv"}) {
			t.Fatalf("unexpected result %v", summary)
		}
	})
	t.Run("different names are reported separately", func(t *testing.T) {
		outputFile := strings.Replace(report, "stdout.log", "STDOUT.LOG", 1)
		manifest := instanceManifest([]string{outputFile}, []string{log}, nil)
		reply := instanceFilesReply(instanceFileLink(outputFile, "/file"), instanceFileLink(log, ""))
		options := mockJobInstanceDownloads(t, manifest, []string{outputFile, log}, reply, func(*http.Request) (*http.Response, error) {
			return jobHTTPResponse(http.StatusOK, "output"), nil
		})
		result := execute(t.Context(), options, append(instanceDownloadArgs(t.TempDir()), "--with-logs", "--format=json")...)
		if result.code != 0 || result.stderr != "Warning: Could not download JobInstance files \"stdout.log\".\n" {
			t.Fatalf("download = %#v", result)
		}
		summary := document(t, result.stdout)
		if !reflect.DeepEqual(summary["files"], []any{"STDOUT.LOG"}) || !reflect.DeepEqual(summary["unavailableFiles"], []any{"stdout.log"}) {
			t.Fatalf("unexpected result %v", summary)
		}
	})
	t.Run("all unavailable", func(t *testing.T) {
		options := mockJobInstanceDownloads(t, manifest, []string{report, missing}, instanceFilesReply(), nil)
		result := execute(t.Context(), options, append(instanceDownloadArgs(t.TempDir()), "--format=json")...)
		assertFailure(t, result, 1, "JOB_INSTANCE_FILES_UNAVAILABLE")
		if strings.Count(result.stderr, "Could not download JobInstance files") != 1 {
			t.Fatalf("unexpected error %q", result.stderr)
		}
	})
}

func TestLakehouseDownloadJobInstanceRPCFailures(t *testing.T) {
	t.Run("instance unavailable", func(t *testing.T) {
		const helpMessage = "Permission denied. See https://example.com/jobs/help."
		options := mockJobRead(t, "getLakehouseJobInstance", map[string]any{"jobInstanceId": "instance-1"}, http.StatusForbidden,
			fmt.Sprintf(`{"code":"PERMISSION_DENIED","message":%q}`, helpMessage))
		result := execute(t.Context(), options, append(instanceDownloadArgs(t.TempDir()), "--format=json")...)
		assertFailure(t, result, 1, "API_ERROR")
		if failure := document(t, result.stderr)["error"].(map[string]any); failure["apiCode"] != "PERMISSION_DENIED" || failure["apiMessage"] != helpMessage {
			t.Errorf("unexpected API failure %v", failure)
		}
	})
	t.Run("signed query in a link error", func(t *testing.T) {
		manifest := instanceManifest([]string{jobInputFile}, nil, nil)
		reply := jobHTTPResponse(http.StatusBadGateway, `{"code":"INTERNAL","message":"Cannot sign /file?X-Amz-Signature=signed-secret","requestId":"bff-request"}`)
		options := mockJobInstanceDownloads(t, manifest, []string{jobInputFile}, reply, nil)
		result := execute(t.Context(), options, append(instanceDownloadArgs(t.TempDir()), "--format=json")...)
		assertFailure(t, result, 1, "API_ERROR")
		failure := document(t, result.stderr)["error"].(map[string]any)
		if failure["requestId"] != "bff-request" || strings.Contains(result.stderr, "signed-secret") {
			t.Fatalf("unexpected error %q", result.stderr)
		}
	})
	t.Run("object removed", func(t *testing.T) {
		dir := t.TempDir()
		manifest := instanceManifest([]string{jobInputFile}, nil, nil)
		options := mockJobInstanceDownloads(t, manifest, []string{jobInputFile},
			instanceFilesReply(instanceFileLink(jobInputFile, "/file")), func(*http.Request) (*http.Response, error) {
				return jobHTTPResponse(http.StatusNotFound, jobDownloadURL), nil
			})
		result := execute(t.Context(), options, append(instanceDownloadArgs(dir), "--format=json")...)
		assertFailure(t, result, 1, "JOB_INSTANCE_DOWNLOAD_FAILED")
		if !strings.Contains(result.stderr, "HTTP 404") || strings.Contains(result.stderr, "signed-secret") {
			t.Fatalf("unexpected error %q", result.stderr)
		}
		assertNoDownloadedFile(t, dir)
	})
}

func TestLakehouseDownloadJobInstanceKeepsCompletedFileAfterAnotherTransferFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		first := jobDownloadDescriptor("first.csv", "", "NONE", []byte("first"))
		second := jobDownloadDescriptor("second.csv", "", "NONE", []byte("second"))
		missing := jobDownloadDescriptor("missing.csv", "", "NONE", []byte("missing"))
		files := []string{first, second, missing}
		reply := instanceFilesReply(instanceFileLink(first, "/first"), instanceFileLink(second, "/second"), instanceFileLink(missing, ""))
		closed := make(chan struct{})
		options := mockJobInstanceDownloads(t, instanceManifest(files, nil, nil), files, reply, func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/first":
				response := jobHTTPResponse(http.StatusOK, "first")
				response.Body = closeNotifyReader{Reader: response.Body, closed: closed}
				return response, nil
			case "/second":
				select {
				case <-closed:
					return jobHTTPResponse(http.StatusBadGateway, ""), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			default:
				t.Errorf("unexpected Object Storage path %q", r.URL.Path)
				return nil, errors.New("unexpected download")
			}
		})
		result := execute(t.Context(), options, append(instanceDownloadArgs(dir), "--format=json", "--timeout=1s")...)
		assertFailure(t, result, 1, "JOB_INSTANCE_DOWNLOAD_FAILED")
		if strings.Count(result.stderr, "Could not download JobInstance files") != 1 {
			t.Fatalf("unexpected error %q", result.stderr)
		}
		data, err := os.ReadFile(filepath.Join(dir, "first.csv"))
		if err != nil || string(data) != "first" {
			t.Fatalf("completed file contents = %q, err = %v", data, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "second.csv")); !os.IsNotExist(err) {
			t.Fatalf("failed download left a file on disk: %v", err)
		}
	})
}

func TestLakehouseDownloadJobInstanceValidatesBeforeOpeningProfile(t *testing.T) {
	for _, args := range [][]string{{"--output-dir", t.TempDir()}, {"--job-instance-id", "instance-1"}} {
		result := execute(t.Context(), mockJobOptions(t, "", nil, roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("unexpected request before validating required flags")
			return nil, errors.New("unexpected request")
		})), append([]string{"lakehouse", "jobs", "instances", "download-files", "--format=json"}, args...)...)
		assertFailure(t, result, 2, "INVALID_USAGE")
	}
}

type closeNotifyReader struct {
	io.Reader
	closed chan struct{}
}

func (reader closeNotifyReader) Close() error {
	close(reader.closed)
	return nil
}

func instanceDownloadArgs(dir string) []string {
	return []string{"lakehouse", "jobs", "instances", "download-files", "--job-instance-id=instance-1", "--output-dir=" + dir}
}

func instanceManifest(outputs, logs, diagnostics []string) string {
	return fmt.Sprintf(`{"id":"instance-1","jobId":"job-1","outputFiles":[%s],"logFiles":[%s],"diagnosticFiles":[%s]}`,
		strings.Join(outputs, ","), strings.Join(logs, ","), strings.Join(diagnostics, ","))
}

func instanceFileLink(file, urlPath string) string {
	link := ""
	if urlPath != "" {
		link = strings.Replace(jobDownloadURL, "/file?", urlPath+"?", 1)
	}
	return fmt.Sprintf(`{"file":%s,"downloadUrl":%q}`, file, link)
}

func instanceFilesReply(links ...string) *http.Response {
	return jobHTTPResponse(http.StatusOK, `{"downloadFiles":[`+strings.Join(links, ",")+`]}`)
}

func mockJobInstanceDownloads(
	t *testing.T,
	manifest string,
	files []string,
	reply *http.Response,
	storage func(*http.Request) (*http.Response, error),
) cli.Options {
	t.Helper()
	var descriptors []any
	if err := json.Unmarshal([]byte("["+strings.Join(files, ",")+"]"), &descriptors); err != nil {
		t.Fatal(err)
	}
	var getCalls, downloadCalls int
	t.Cleanup(func() {
		wantDownloads := 0
		if len(files) != 0 {
			wantDownloads = 1
		}
		if getCalls != 1 || downloadCalls != wantDownloads {
			t.Errorf("Get called %d times, Download %d times. Want 1 and %d.", getCalls, downloadCalls, wantDownloads)
		}
	})
	return mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/getLakehouseJobInstance":
			getCalls++
			assertJobAPIHeaders(t, r)
			assertJSONRequest(t, r, map[string]any{"jobInstanceId": "instance-1"})
			return jobHTTPResponse(http.StatusOK, manifest), nil
		case "/rpc/downloadLakehouseJobInstanceFiles":
			downloadCalls++
			assertJobAPIHeaders(t, r)
			assertJSONRequest(t, r, map[string]any{"jobInstanceId": "instance-1", "files": descriptors})
			if reply != nil {
				return reply, nil
			}
		default:
			assertJobDownloadRequest(t, r)
			if storage != nil {
				return storage(r)
			}
		}
		t.Errorf("unexpected request to %s", r.URL.Path)
		return nil, errors.New("unexpected request")
	}))
}
