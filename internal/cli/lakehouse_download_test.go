package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const (
	jobDownloadURL   = "https://storage.example/file?X-Amz-Signature=signed-secret"
	jobInputContents = "some,csv"
	jobModuleFile    = `{"fileDescriptor":{"path":"modules/pkg","alias":""},"sha256":"` +
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" + `","sizeBytes":"137","compressionType":"ZIP"}`
)

var jobInputFile = jobDownloadDescriptor("data/input.csv", "DATA", "NONE", []byte(jobInputContents))

func TestLakehouseDownloadJobFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "files")
	archive := makeJobZip(t, "pkg/__init__.py", "NUMBER = 42\n")
	moduleFile := jobDownloadDescriptor("modules/pkg", "", "ZIP", archive)
	var storageRequests atomic.Int32
	moduleURL := strings.Replace(jobDownloadURL, "/file?", "/module?", 1)
	reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[{"file":`+moduleFile+`,"downloadUrl":"`+moduleURL+
		`"},{"file":`+jobInputFile+`,"downloadUrl":"`+jobDownloadURL+`"}]}`)
	options := mockJobFileDownloads(t, []string{jobInputFile, moduleFile}, reply, func(r *http.Request) (*http.Response, error) {
		assertJobDownloadRequest(t, r)
		storageRequests.Add(1)
		switch r.URL.Path {
		case "/file":
			return jobHTTPResponse(http.StatusOK, jobInputContents), nil
		case "/module":
			return jobHTTPResponse(http.StatusOK, string(archive)), nil
		default:
			return nil, fmt.Errorf("unexpected Object Storage path %q", r.URL.Path)
		}
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 || result.stderr != "" || storageRequests.Load() != 2 {
		t.Fatalf("download = %#v, Object Storage GETs = %d", result, storageRequests.Load())
	}
	output := document(t, result.stdout)
	files, _ := output["files"].([]any)
	if output["jobId"] != "job-1" || output["outputDir"] != dir ||
		len(files) != 2 || files[0] != "data/input.csv" || files[1] != "modules/pkg.zip" {
		t.Fatalf("unexpected output %v", output)
	}
	for name, content := range map[string]string{"data/input.csv": jobInputContents, "modules/pkg.zip": string(archive)} {
		local, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || string(local) != content {
			t.Errorf("%s contents = %q, err = %v", name, local, err)
		}
	}
}

func TestLakehouseDownloadJobChoosesSafeArchiveNames(t *testing.T) {
	archive := makeJobZip(t, "greeting.py", "NUMBER = 42\n")
	for _, test := range []struct {
		name, modulePath, inputPath, archivePath string
	}{
		{"root module", ".", "data/input.csv", "job-module.zip"},
		{"archive name matches a file", "modules/pkg", "modules/pkg.zip", "modules/pkg-2.zip"},
		{"archive name matches a file ignoring case", "modules/pkg", "modules/PKG.zip", "modules/pkg-2.zip"},
		{"archive name matches a directory", "modules/pkg", "modules/pkg.zip/input.csv", "modules/pkg-2.zip"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			module := jobDownloadDescriptor(test.modulePath, "", "ZIP", archive)
			input := jobDownloadDescriptor(test.inputPath, "DATA", "NONE", []byte(jobInputContents))
			options := mockJobFileDownloads(t, []string{module, input}, nil, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/file":
					return jobHTTPResponse(http.StatusOK, string(archive)), nil
				case "/module":
					return jobHTTPResponse(http.StatusOK, jobInputContents), nil
				default:
					t.Errorf("unexpected Object Storage path %q", r.URL.Path)
					return nil, errors.New("unexpected download")
				}
			})
			result := execute(t.Context(), options, downloadJobArgs(dir)...)
			if result.code != 0 || result.stderr != "" {
				t.Fatalf("download = %#v", result)
			}
			summary := document(t, result.stdout)
			if !reflect.DeepEqual(summary["files"], []any{test.archivePath, test.inputPath}) {
				t.Fatalf("unexpected download summary: %v", summary)
			}
			for path, expected := range map[string]string{test.archivePath: string(archive), test.inputPath: jobInputContents} {
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
				if err != nil || string(data) != expected {
					t.Errorf("file %q contents = %q, err = %v", path, data, err)
				}
			}
		})
	}
}

func TestLakehouseDownloadJobRejectsUnexpectedContents(t *testing.T) {
	for _, test := range []struct {
		name, contents, detail string
	}{
		{"truncated", "some", "file size"},
		{"extra bytes", jobInputContents + "extra", "file size"},
		{"wrong bytes at the expected size", "else,csv", "file SHA-256"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			options := mockJobFileDownloads(t, []string{jobInputFile}, nil, func(*http.Request) (*http.Response, error) {
				return jobHTTPResponse(http.StatusOK, test.contents), nil
			})
			result := execute(t.Context(), options, downloadJobArgs(dir)...)
			assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
			if !strings.Contains(result.stderr, test.detail) {
				t.Fatalf("unexpected download failure: %s", result.stderr)
			}
			assertNoDownloadedFile(t, dir)
		})
	}
}

func TestLakehouseDownloadJobWithNoFiles(t *testing.T) {
	for _, manifest := range []string{jobDownloadManifest(`[]`), `{"id":"job-1"}`} {
		options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusOK, manifest)
		result := execute(t.Context(), options, downloadJobArgs(t.TempDir())...)
		if result.code != 0 || result.stderr != "" || !strings.Contains(result.stdout, `"files":[]`) {
			t.Fatalf("empty download = %#v", result)
		}
	}
}

func TestLakehouseDownloadJobToleratesOmittedAndUnknownCompression(t *testing.T) {
	dir := t.TempDir()
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(jobInputContents)))
	legacyFile := strings.Replace(jobInputFile, `,"compressionType":"NONE"`, "", 1)
	expectedFile := strings.Replace(jobInputFile, `"NONE"`, `"FILE_COMPRESSION_TYPE_UNSPECIFIED"`, 1)
	futureFile := jobDownloadDescriptor("future.bin", "", "GZIP", []byte("future"))
	echo := strings.NewReplacer(`"data/input.csv"`, `"./data/input.csv"`, `,"alias":"DATA"`, "", hash, strings.ToUpper(hash)).Replace(legacyFile)
	reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[{"file":`+echo+`,"downloadUrl":"`+jobDownloadURL+`"}]}`)
	options := mockJobFileDownloadResponses(t, []string{legacyFile, futureFile}, []string{expectedFile}, reply, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, jobInputContents), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 {
		t.Fatalf("download = %#v", result)
	}
	summary := document(t, result.stdout)
	if !reflect.DeepEqual(summary["files"], []any{"data/input.csv"}) ||
		!reflect.DeepEqual(summary["unavailableFiles"], []any{"future.bin"}) {
		t.Fatalf("unexpected summary: %v", summary)
	}
}

func TestLakehouseDownloadJobSupportsWindowsPaths(t *testing.T) {
	dir := t.TempDir()
	descriptor := jobDownloadDescriptor(`data\input.csv`, "DATA", "NONE", []byte(jobInputContents))
	options := mockJobFileDownloads(t, []string{descriptor}, nil, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, jobInputContents), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 || !reflect.DeepEqual(document(t, result.stdout)["files"], []any{"data/input.csv"}) {
		t.Fatalf("download = %#v", result)
	}
}

func TestLakehouseDownloadJobDeduplicatesInputAndZIPModule(t *testing.T) {
	dir := t.TempDir()
	archive := makeJobZip(t, "greeting.py", "NUMBER = 42\n")
	input := jobDownloadDescriptor("pkg.zip", "DATA", "NONE", archive)
	module := jobDownloadDescriptor("pkg.zip", "", "ZIP", archive)
	var downloads atomic.Int32
	options := mockJobFileDownloads(t, []string{input, module}, nil, func(*http.Request) (*http.Response, error) {
		downloads.Add(1)
		return jobHTTPResponse(http.StatusOK, string(archive)), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 || downloads.Load() != 1 || !reflect.DeepEqual(document(t, result.stdout)["files"], []any{"pkg.zip"}) {
		t.Fatalf("download = %#v, transfers = %d", result, downloads.Load())
	}
}

func TestLakehouseDownloadJobRejectsCaseFoldedCollisionsBeforeTransfers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "output")
	first := jobDownloadDescriptor("Data.csv", "FIRST", "NONE", []byte(jobInputContents))
	second := jobDownloadDescriptor("data.csv", "SECOND", "NONE", []byte(jobInputContents))
	options := mockJobFileDownloads(t, []string{first, second}, nil, nil)
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
	if !strings.Contains(result.stderr, "multiple Job paths use the same destination") {
		t.Fatalf("unexpected error %q", result.stderr)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("opened output directory for conflicting paths: %v", err)
	}
}

func TestLakehouseDownloadValidatesBeforeOpeningProfile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--output-dir=files"},
		{"job-1", "--output-dir=files"},
		{"--job-id=job-1", "extra", "--output-dir=files"},
		{"--job-id= ", "--output-dir=files"},
		{"--job-id=" + strings.Repeat("x", 51), "--output-dir=files"},
		{"--job-id=job-1"},
		{"--job-id=job-1", "--output-dir= "},
		{"--job-id=job-1", "--output-dir=" + file},
		{"--job-id=job-1", "--output-dir=files", "--timeout=0s"},
	} {
		options := testOptions(nil)
		options.UserConfigDir = func() (string, error) {
			t.Fatal("attempted to open a profile")
			return "", nil
		}
		result := execute(t.Context(), options, append([]string{"lakehouse", "jobs", "download-files", "--format=json"}, args...)...)
		assertFailure(t, result, 2, "INVALID_USAGE")
	}
}

func TestLakehouseDownloadJobRPCFailures(t *testing.T) {
	t.Run("Get", func(t *testing.T) {
		options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusForbidden,
			`{"code":"PERMISSION_DENIED","message":"Permission denied"}`)
		result := execute(t.Context(), options, downloadJobArgs(t.TempDir())...)
		assertFailure(t, result, 1, "API_ERROR")
		if failure := document(t, result.stderr)["error"].(map[string]any); failure["apiCode"] != "PERMISSION_DENIED" {
			t.Errorf("unexpected API failure %v", failure)
		}
	})
	t.Run("DownloadJobFiles", func(t *testing.T) {
		reply := jobHTTPResponse(http.StatusBadRequest, `{"code":"FAILED_PRECONDITION","message":"job creation is not complete"}`)
		options := mockJobFileDownloads(t, []string{jobInputFile}, reply, nil)
		result := execute(t.Context(), options, downloadJobArgs(t.TempDir())...)
		assertFailure(t, result, 1, "API_ERROR")
		if failure := document(t, result.stderr)["error"].(map[string]any); failure["apiCode"] != "FAILED_PRECONDITION" ||
			failure["httpStatus"] != float64(http.StatusBadRequest) {
			t.Errorf("unexpected API failure %v", failure)
		}
	})
}

func TestLakehouseDownloadJobStorageFailures(t *testing.T) {
	for _, test := range []struct {
		name, detail string
		reply        func(*http.Request) (*http.Response, error)
	}{
		{"HTTP failure", "HTTP 403", func(*http.Request) (*http.Response, error) {
			return jobHTTPResponse(http.StatusForbidden, jobDownloadURL), nil
		}},
		{"redirect", "HTTP 302", func(*http.Request) (*http.Response, error) {
			response := jobHTTPResponse(http.StatusFound, "")
			response.Header.Set("Location", "https://storage.example/unexpected")
			return response, nil
		}},
		{"network failure", "cannot reach Object Storage", func(*http.Request) (*http.Response, error) {
			return nil, errors.New(jobDownloadURL)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			options := mockJobFileDownloads(t, []string{jobInputFile}, nil, func(r *http.Request) (*http.Response, error) {
				assertJobDownloadRequest(t, r)
				if r.URL.Path != "/file" {
					t.Errorf("unexpected Object Storage path %q", r.URL.Path)
					return nil, errors.New("unexpected download")
				}
				return test.reply(r)
			})
			result := execute(t.Context(), options, downloadJobArgs(dir)...)
			assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
			if !strings.Contains(result.stderr, test.detail) || strings.Contains(result.stderr, "signed-secret") {
				t.Fatalf("unexpected error %q", result.stderr)
			}
			assertNoDownloadedFile(t, dir)
		})
	}
}

func TestLakehouseDownloadJobRejectsUnsafePath(t *testing.T) {
	for _, name := range []string{"../outside.csv", "data/../inside.csv", "/absolute.csv", "C:/file.csv", `..\outside.csv`, `C:\file.csv`, `\\server\file.csv`} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "output")
			encoded, err := json.Marshal(name)
			if err != nil {
				t.Fatal(err)
			}
			descriptor := strings.Replace(jobModuleFile, `"modules/pkg"`, string(encoded), 1)
			options := mockJobFileDownloads(t, []string{jobInputFile, descriptor}, nil, nil)
			result := execute(t.Context(), options, downloadJobArgs(dir)...)
			assertFailure(t, result, 1, "API_INVALID_RESPONSE")
			if !strings.Contains(result.stderr, "unsafe Job file path") {
				t.Fatalf("unexpected error %q", result.stderr)
			}
			entries, err := os.ReadDir(parent)
			if err != nil || len(entries) != 0 {
				t.Fatalf("download wrote before validating paths: %v, %v", entries, err)
			}
		})
	}
}

func TestLakehouseDownloadJobCannotWriteThroughAnOutsideSymlink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "data")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	options := mockJobFileDownloads(t, []string{jobInputFile}, nil, nil)
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("outside directory contains %v, err = %v", entries, err)
	}
}

func TestLakehouseDownloadJobKeepsExistingFiles(t *testing.T) {
	dir := t.TempDir()
	writeJobTestFile(t, dir, "data/input.csv", "existing")
	options := mockJobFileDownloads(t, []string{jobInputFile}, nil, func(r *http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, "new data"), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
	contents, err := os.ReadFile(filepath.Join(dir, "data", "input.csv"))
	if err != nil || string(contents) != "existing" {
		t.Fatalf("existing file = %q, err = %v", contents, err)
	}
}

func TestLakehouseDownloadJobReportsUnavailableFilesAndSavesTheRest(t *testing.T) {
	archive := makeJobZip(t, "pkg/__init__.py", "NUMBER = 42\n")
	moduleFile := jobDownloadDescriptor("modules/pkg", "", "ZIP", archive)
	moduleURL := strings.Replace(jobDownloadURL, "/file?", "/module?", 1)
	moduleLink := `{"file":` + moduleFile + `,"downloadUrl":"` + moduleURL + `"}`

	for _, test := range []struct {
		name, otherLinks string
	}{
		{"empty URL", `{"file":` + jobInputFile + `,"downloadUrl":""},`},
		{"omitted entry", ""},
		{"null file", `{"file":null,"downloadUrl":"` + jobDownloadURL + `"},`},
		{"unmatched entries",
			`{"file":` + strings.Replace(jobInputFile, "data/input.csv", "other.csv", 1) + `,"downloadUrl":"` + jobDownloadURL + `"},` +
				`{"file":` + strings.Replace(jobInputFile, `"sizeBytes":"8"`, `"sizeBytes":"9"`, 1) + `,"downloadUrl":"` + jobDownloadURL + `"},`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "output")
			reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[`+test.otherLinks+moduleLink+`]}`)
			options := mockJobFileDownloads(t, []string{jobInputFile, moduleFile}, reply, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/module" {
					t.Errorf("unexpected Object Storage request for %s", r.URL.Path)
					return jobHTTPResponse(http.StatusForbidden, ""), nil
				}
				return jobHTTPResponse(http.StatusOK, string(archive)), nil
			})
			result := execute(t.Context(), options, downloadJobArgs(dir)...)
			if result.code != 0 || result.stderr != "Warning: Could not download Job files \"data/input.csv\".\n" {
				t.Fatalf("download = %#v", result)
			}
			summary := document(t, result.stdout)
			if !reflect.DeepEqual(summary["files"], []any{"modules/pkg.zip"}) ||
				!reflect.DeepEqual(summary["unavailableFiles"], []any{"data/input.csv"}) {
				t.Fatalf("unexpected download summary: %v", summary)
			}
			localFile, err := os.ReadFile(filepath.Join(dir, "modules", "pkg.zip"))
			if err != nil || string(localFile) != string(archive) {
				t.Fatalf("available file contents = %q, err = %v", localFile, err)
			}
			assertNoDownloadedFile(t, dir)
		})
	}
}

func TestLakehouseDownloadJobReservesUnavailableFilePaths(t *testing.T) {
	dir := t.TempDir()
	archive := makeJobZip(t, "greeting.py", "NUMBER = 42\n")
	module := jobDownloadDescriptor("modules/pkg", "", "ZIP", archive)
	input := jobDownloadDescriptor("modules/pkg.zip", "DATA", "NONE", []byte(jobInputContents))
	reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[{"file":`+module+`,"downloadUrl":"`+jobDownloadURL+`"}]}`)
	options := mockJobFileDownloads(t, []string{module, input}, reply, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, string(archive)), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 {
		t.Fatalf("download = %#v", result)
	}
	summary := document(t, result.stdout)
	if !reflect.DeepEqual(summary["files"], []any{"modules/pkg-2.zip"}) ||
		!reflect.DeepEqual(summary["unavailableFiles"], []any{"modules/pkg.zip"}) {
		t.Fatalf("unexpected summary: %v", summary)
	}
}

func TestLakehouseDownloadJobFailsWithOneWarningWhenAllFilesAreUnavailable(t *testing.T) {
	dir := t.TempDir()
	const warning = `Could not download Job files "data/input.csv", "modules/pkg".`
	for _, body := range []string{`{"downloadFiles":[]}`, `{}`} {
		options := mockJobFileDownloads(t, []string{jobInputFile, jobModuleFile}, jobHTTPResponse(http.StatusOK, body), nil)
		result := execute(t.Context(), options, downloadJobArgs(dir)...)
		assertFailure(t, result, 1, "JOB_FILES_UNAVAILABLE")
		failure := document(t, result.stderr)
		unavailableFiles := failure["error"].(map[string]any)["unavailableFiles"]
		if failure["warning"] != warning || !reflect.DeepEqual(unavailableFiles, []any{"data/input.csv", "modules/pkg"}) {
			t.Fatalf("unexpected error: %v", failure)
		}
	}
	options := mockJobFileDownloads(t, []string{jobInputFile, jobModuleFile}, jobHTTPResponse(http.StatusOK, `{}`), nil)
	args := downloadJobArgs(dir)
	args[len(args)-1] = "--format=text"
	result := execute(t.Context(), options, args...)
	if result.code != 1 || result.stdout != "" ||
		result.stderr != "Warning: "+warning+"\nError: No Job files were available for download.\n" {
		t.Fatalf("download = %#v", result)
	}
	assertNoDownloadedFile(t, dir)
}

func TestLakehouseDownloadJobWarnsOnlyOnceWhenWritingResultFails(t *testing.T) {
	dir := t.TempDir()
	reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[{"file":`+jobInputFile+`,"downloadUrl":"`+jobDownloadURL+`"}]}`)
	options := mockJobFileDownloads(t, []string{jobInputFile, jobModuleFile}, reply, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, jobInputContents), nil
	})
	var stderr bytes.Buffer
	options.Out, options.Err = brokenWriter{}, &stderr
	args := downloadJobArgs(dir)
	args[len(args)-1] = "--format=text"
	if code := cli.Execute(t.Context(), args, options); code == 0 ||
		strings.Count(stderr.String(), `Warning: Could not download Job files "modules/pkg".`) != 1 {
		t.Fatalf("download exit = %d, stderr = %q", code, &stderr)
	}
}

func TestLakehouseDownloadJobReportsUnavailableFilesWhenAnotherTransferFails(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[{"file":`+jobInputFile+`,"downloadUrl":"`+jobDownloadURL+`"}]}`)
			options := mockJobFileDownloads(t, []string{jobInputFile, jobModuleFile}, reply, func(*http.Request) (*http.Response, error) {
				return jobHTTPResponse(http.StatusForbidden, ""), nil
			})
			args := downloadJobArgs(dir)
			args[len(args)-1] = "--format=" + format
			result := execute(t.Context(), options, args...)
			const warning = `Could not download Job files "modules/pkg".`
			if result.code != 1 || result.stdout != "" {
				t.Fatalf("download = %#v", result)
			}
			if format == "json" {
				summary := document(t, result.stderr)
				failure, _ := summary["error"].(map[string]any)
				if summary["warning"] != warning || failure["code"] != "JOB_DOWNLOAD_FAILED" {
					t.Fatalf("unexpected JSON error: %v", summary)
				}
			} else if !strings.Contains(result.stderr, "Warning: "+warning+"\n") {
				t.Fatalf("missing warning in %q", result.stderr)
			}
		})
	}
}

func TestLakehouseDownloadJobStopsInterruptedTransfers(t *testing.T) {
	for _, test := range []struct {
		name, code string
		exitCode   int
		interrupt  bool
	}{
		{"timeout", "TIMEOUT", 1, false},
		{"cancellation", "INTERRUPTED", 130, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				dir := t.TempDir()
				options := mockJobFileDownloads(t, []string{jobInputFile}, nil, func(r *http.Request) (*http.Response, error) {
					reader, writer := io.Pipe()
					go func() {
						_, _ = io.WriteString(writer, "partial")
						if test.interrupt {
							cancel()
						}
						<-r.Context().Done()
						_ = writer.CloseWithError(context.Cause(r.Context()))
					}()
					return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
				})
				result := execute(ctx, options, append(downloadJobArgs(dir), "--timeout=25ms")...)
				assertFailure(t, result, test.exitCode, test.code)
				assertNoDownloadedFile(t, dir)
			})
		})
	}
}

func TestLakehouseDownloadJobRunsThreeTransfersAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		paths := []string{"data/a.csv", "data/b.csv", "data/c.csv", "data/d.csv"}
		descriptors := make([]string, 0, len(paths))
		for _, path := range paths {
			descriptors = append(descriptors, strings.Replace(jobInputFile, "data/input.csv", path, 1))
		}
		var started atomic.Int32
		release := make(chan struct{})
		options := mockJobFileDownloads(t, descriptors, nil, func(r *http.Request) (*http.Response, error) {
			started.Add(1)
			<-release
			return jobHTTPResponse(http.StatusOK, jobInputContents), nil
		})
		result := make(chan execution, 1)
		go func() {
			result <- execute(t.Context(), options, downloadJobArgs(dir)...)
		}()

		synctest.Wait()
		concurrent := started.Load()
		close(release)
		finished := <-result
		if concurrent != 3 || started.Load() != 4 {
			t.Fatalf("started %d transfers concurrently and %d total, want 3 and 4", concurrent, started.Load())
		}
		if finished.code != 0 || finished.stderr != "" {
			t.Fatalf("download = %#v", finished)
		}
		savedPaths, _ := document(t, finished.stdout)["files"].([]any)
		if len(savedPaths) != len(paths) {
			t.Fatalf("saved paths = %v, want %v", savedPaths, paths)
		}
		for i, path := range paths {
			if savedPaths[i] != path {
				t.Fatalf("saved paths = %v, want %v", savedPaths, paths)
			}
		}
	})
}

func TestLakehouseDownloadJobCancelsOtherTransfersOnFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		partialFileStarted := make(chan struct{})
		options := mockJobFileDownloads(t, []string{jobInputFile, jobModuleFile}, nil, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/file" {
				select {
				case <-partialFileStarted:
					return jobHTTPResponse(http.StatusForbidden, ""), nil
				case <-r.Context().Done():
					return nil, context.Cause(r.Context())
				}
			}
			reader, writer := io.Pipe()
			go func() {
				if _, err := io.WriteString(writer, "partial"); err == nil {
					close(partialFileStarted)
				}
				<-r.Context().Done()
				_ = writer.CloseWithError(context.Cause(r.Context()))
			}()
			return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
		})
		result := execute(t.Context(), options, downloadJobArgs(dir)...)
		assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
		if !strings.Contains(result.stderr, "HTTP 403") {
			t.Fatalf("unexpected error %q", result.stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, "modules", "pkg.zip")); !os.IsNotExist(err) {
			t.Fatalf("canceled transfer left a file on disk: %v", err)
		}
	})
}

func mockJobFileDownloads(
	t *testing.T,
	files []string,
	downloadReply *http.Response,
	get func(*http.Request) (*http.Response, error),
) cli.Options {
	t.Helper()
	return mockJobFileDownloadResponses(t, files, files, downloadReply, get)
}

func mockJobFileDownloadResponses(
	t *testing.T,
	files []string,
	requestFiles []string,
	downloadReply *http.Response,
	get func(*http.Request) (*http.Response, error),
) cli.Options {
	t.Helper()
	var descriptors []any
	request := "[" + strings.Join(requestFiles, ",") + "]"
	if err := json.Unmarshal([]byte(request), &descriptors); err != nil {
		t.Fatal(err)
	}
	// Get can return additional fields, but the download request schema lists every allowed field.
	encoded := "[" + strings.Join(files, ",") + "]"
	manifestFiles := strings.ReplaceAll(encoded, `"fileDescriptor":{`, `"fileDescriptor":{"serverAnnotation":"example",`)
	if downloadReply == nil {
		links := make([]string, 0, len(files))
		for i, file := range files {
			link := jobDownloadURL
			if i > 0 {
				link = strings.Replace(link, "/file?", "/module?", 1)
			}
			links = append(links, `{"file":`+file+`,"downloadUrl":"`+link+`"}`)
		}
		downloadReply = jobHTTPResponse(http.StatusOK, `{"downloadFiles":[`+strings.Join(links, ",")+`]}`)
	}
	calls := []string{}
	t.Cleanup(func() {
		if len(calls) != 2 || calls[0] != "/rpc/getLakehouseJob" || calls[1] != "/rpc/downloadLakehouseJobFiles" {
			t.Errorf("BFF calls = %v, want Get then DownloadJobFiles", calls)
		}
	})
	return mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/getLakehouseJob":
			calls = append(calls, r.URL.Path)
			assertJobAPIHeaders(t, r)
			assertJSONRequest(t, r, map[string]any{"jobId": "job-1"})
			return jobHTTPResponse(http.StatusOK, jobDownloadManifest(manifestFiles)), nil
		case "/rpc/downloadLakehouseJobFiles":
			calls = append(calls, r.URL.Path)
			assertJobAPIHeaders(t, r)
			assertJSONRequest(t, r, map[string]any{"jobId": "job-1", "files": descriptors})
			return downloadReply, nil
		default:
			if get == nil {
				t.Errorf("unexpected request for %q", r.URL.Path)
				return nil, errors.New("unexpected request")
			}
			return get(r)
		}
	}))
}

func jobDownloadDescriptor(
	filePath string,
	alias string,
	compressionType string,
	contents []byte,
) string {
	return fmt.Sprintf(`{"fileDescriptor":{"path":%q,"alias":%q},"sha256":"%x","sizeBytes":"%d","compressionType":%q}`,
		filePath, alias, sha256.Sum256(contents), len(contents), compressionType)
}

func jobDownloadManifest(files string) string {
	return `{"id":"job-1","name":"Example","description":"","collectionId":"collection","cloudEnvironmentId":"cloud-env",` +
		`"yamlConfig":"cmd: date","createdById":"user","createdAt":{"seconds":"1796119200","nanos":0},"files":` + files + `}`
}

func assertJobDownloadRequest(t *testing.T, r *http.Request) {
	t.Helper()
	if r.Method != http.MethodGet || r.URL.Host != "storage.example" ||
		r.URL.RawQuery != "X-Amz-Signature=signed-secret" ||
		r.Header.Get("Authorization") != "" || r.Header.Get("x-dl-org-id") != "" || r.Header.Get("x-dl-api-version") != "" {
		t.Errorf("unexpected download request: %s %s, headers %v", r.Method, r.URL, r.Header)
	}
}

func downloadJobArgs(dir string) []string {
	return []string{"lakehouse", "jobs", "download-files", "--job-id", "job-1", "--output-dir", dir, "--format=json"}
}

func assertNoDownloadedFile(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "data", "input.csv")); !os.IsNotExist(err) {
		t.Fatalf("download left a file on disk: %v", err)
	}
}
