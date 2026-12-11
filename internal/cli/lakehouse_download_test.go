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

	"github.com/datalens-tech/datalens-cli/internal/api"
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
	if output["jobId"] != "job-1" || output["outputDir"] != dir || output["configFile"] != "job_config.yaml" ||
		len(files) != 2 || files[0] != "data/input.csv" || files[1] != "modules/pkg/__init__.py" {
		t.Fatalf("unexpected output %v", output)
	}
	for name, content := range map[string]string{"data/input.csv": jobInputContents, "modules/pkg/__init__.py": "NUMBER = 42\n", "job_config.yaml": minimalJobYAML} {
		local, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || string(local) != content {
			t.Errorf("%s contents = %q, err = %v", name, local, err)
		}
	}
}

func TestLakehouseDownloadJobRestoresModulesAtTheirDeclaredPaths(t *testing.T) {
	const code = "NUMBER = 42\n"
	for _, test := range []struct {
		name, modulePath, inputPath, entry, restored string
	}{
		{"root module", ".", "data/input.csv", "greeting.py", "greeting.py"},
		{"module next to a ZIP input", "modules/pkg", "modules/pkg.zip", "pkg/greeting.py", "modules/pkg/greeting.py"},
		{"single-file module", "modules/greeting.py", "data/input.csv", "greeting.py", "modules/greeting.py"},
		{"absolute input path with alias", "modules/pkg", "/first/report.csv", "pkg/greeting.py", "modules/pkg/greeting.py"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			archive := makeJobZip(t, test.entry, code)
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
			inputPath := strings.TrimPrefix(test.inputPath, "/")
			if !reflect.DeepEqual(summary["files"], []any{test.restored, inputPath}) {
				t.Fatalf("unexpected download summary: %v", summary)
			}
			for path, expected := range map[string]string{test.restored: code, inputPath: jobInputContents} {
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
				if err != nil || string(data) != expected {
					t.Errorf("file %q contents = %q, err = %v", path, data, err)
				}
			}
		})
	}
}

func TestLakehouseDownloadJobCanBeCreatedAgain(t *testing.T) {
	const yaml = "cmd: python src/pkg/start.py\ncloud-instance-types: [c1.4]\ninputs: [data/input.csv]\nenv:\n  python:\n    local-paths: [src/pkg]\n"
	const moduleSource = "print('hello')\n"
	const declarations = `{"inputFiles":[{"path":"data/input.csv","aliases":[]}],"localModules":[{"path":"src/pkg","aliases":[]}]}`
	sourcePath := createJobYAML(t, yaml)
	writeJobTestFile(t, filepath.Dir(sourcePath), "data/input.csv", jobInputContents)
	writeJobTestFile(t, filepath.Dir(sourcePath), "src/pkg/start.py", moduleSource)

	var originalFiles *api.JobFilesMetadata
	var archive []byte
	recreating := false
	editedYAML := strings.Replace(yaml, "cmd: python", "cmd: python -u", 1)
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/parseLakehouseJobConfig":
			expectedYAML := yaml
			if recreating {
				expectedYAML = editedYAML
			}
			assertJSONRequest(t, r, map[string]any{"yamlConfig": expectedYAML})
			return jobHTTPResponse(http.StatusOK, declarations), nil
		case "/rpc/createLakehouseJob":
			var request api.CreateJobRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			if request.FilesMetadata == nil || len(request.FilesMetadata.LocalModules) != 1 {
				t.Fatalf("unexpected file metadata: %#v", request.FilesMetadata)
			}
			if recreating {
				if request.YAMLConfig != editedYAML || !reflect.DeepEqual(request.FilesMetadata, originalFiles) {
					t.Fatalf("recreated Job has YAML %q and files %#v, want %q and %#v",
						request.YAMLConfig, request.FilesMetadata, editedYAML, originalFiles)
				}
			} else if originalFiles == nil {
				originalFiles = request.FilesMetadata
				uploads := gatewayUploadRequirements([]any{map[string]any{
					"sha256":          originalFiles.LocalModules[0].SHA256,
					"presignedUrl":    "https://storage.example/put",
					"requiredHeaders": map[string]string{},
				}})
				data, err := json.Marshal(uploads)
				if err != nil {
					t.Fatal(err)
				}
				return jobHTTPResponse(http.StatusBadRequest, string(data)), nil
			}
			return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":true,"response":{"id":"created-job"}}`), nil
		case "/put":
			var err error
			archive, err = io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodPut {
				t.Fatalf("unexpected module upload: %s %v", r.Method, err)
			}
			return jobHTTPResponse(http.StatusNoContent, ""), nil
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}
	}))
	assertCreatedJob(t, execute(t.Context(), options, jobArgs(sourcePath, "--format=json")...))

	module := jobDownloadDescriptor("src/pkg", "", "ZIP", archive)
	descriptors := []string{jobInputFile, module}
	download := mockJobFileDownloadWithConfig(t, yaml, descriptors, descriptors, nil, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/module" {
			return jobHTTPResponse(http.StatusOK, string(archive)), nil
		}
		return jobHTTPResponse(http.StatusOK, jobInputContents), nil
	})
	dir := t.TempDir()
	result := execute(t.Context(), download, downloadJobArgs(dir)...)
	if result.code != 0 || result.stderr != "" {
		t.Fatalf("download = %#v", result)
	}
	config, ok := document(t, result.stdout)["configFile"].(string)
	if !ok || config != "job_config.yaml" {
		t.Fatalf("unexpected config name %q", config)
	}
	configPath := filepath.Join(dir, config)
	if data, err := os.ReadFile(configPath); err != nil || string(data) != yaml {
		t.Fatalf("downloaded YAML = %q, err = %v", data, err)
	}
	writeJobTestFile(t, dir, config, editedYAML)
	recreating = true
	assertCreatedJob(t, execute(t.Context(), options, jobArgs(configPath, "--format=json")...))
}

func TestLakehouseDownloadJobRestoresSharedInputAndModuleFile(t *testing.T) {
	for _, test := range []struct {
		name, moduleContents string
	}{
		{"same contents", jobInputContents},
		{"different contents", "different"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			archive := makeJobZip(t, "data/input.csv", test.moduleContents)
			module := jobDownloadDescriptor("data", "", "ZIP", archive)
			options := mockJobFileDownloads(t, []string{jobInputFile, module}, nil, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/module" {
					return jobHTTPResponse(http.StatusOK, string(archive)), nil
				}
				return jobHTTPResponse(http.StatusOK, jobInputContents), nil
			})
			result := execute(t.Context(), options, downloadJobArgs(dir)...)
			if test.moduleContents == jobInputContents {
				if result.code != 0 || !reflect.DeepEqual(document(t, result.stdout)["files"], []any{"data/input.csv"}) {
					t.Fatalf("download = %#v", result)
				}
			} else {
				assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
				if !strings.Contains(result.stderr, "multiple Job files conflict") {
					t.Fatalf("unexpected error %q", result.stderr)
				}
			}
		})
	}
}

func TestLakehouseDownloadJobKeepsInputNamedJobConfigYAML(t *testing.T) {
	dir := t.TempDir()
	descriptor := jobDownloadDescriptor("job_config.yaml", "INPUT_CONFIG", "NONE", []byte("input config"))
	options := mockJobFileDownloads(t, []string{descriptor}, nil, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, "input config"), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 || document(t, result.stdout)["configFile"] != "job_config-2.yaml" {
		t.Fatalf("download = %#v", result)
	}
	for name, want := range map[string]string{"job_config.yaml": "input config", "job_config-2.yaml": minimalJobYAML} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != want {
			t.Fatalf("%s = %q, err = %v", name, data, err)
		}
	}
}

func TestLakehouseDownloadJobReusesMatchingYAMLFromRootModule(t *testing.T) {
	const yaml = "cmd: date\ncloud-instance-types: [c1.4]\nenv:\n  python:\n    local-paths: [.]\n"
	dir := t.TempDir()
	archive := makeJobZip(t, "job_config.yaml", yaml)
	module := jobDownloadDescriptor(".", "", "ZIP", archive)
	files := []string{module}
	options := mockJobFileDownloadWithConfig(t, yaml, files, files, nil, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, string(archive)), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 || document(t, result.stdout)["configFile"] != "job_config.yaml" {
		t.Fatalf("download = %#v", result)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "job_config.yaml" {
		t.Fatalf("restored root module contains %v, err = %v", entries, err)
	}
}

func TestLakehouseDownloadJobRejectsZIPEntryOutsideDestination(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "restored")
	archive := makeJobZip(t, "../outside.txt", "unexpected")
	module := jobDownloadDescriptor(".", "", "ZIP", archive)
	options := mockJobFileDownloads(t, []string{module}, nil, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, string(archive)), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	assertFailure(t, result, 1, "JOB_DOWNLOAD_FAILED")
	if _, err := os.Stat(filepath.Join(parent, "outside.txt")); !os.IsNotExist(err) {
		t.Fatalf("ZIP wrote outside the destination: %v", err)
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
	for _, manifest := range []string{jobDownloadManifest(`[]`), fmt.Sprintf(`{"id":"job-1","yamlConfig":%q}`, minimalJobYAML)} {
		options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusOK, manifest)
		dir := t.TempDir()
		result := execute(t.Context(), options, downloadJobArgs(dir)...)
		if result.code != 0 || result.stderr != "" || !strings.Contains(result.stdout, `"files":[]`) {
			t.Fatalf("empty download = %#v", result)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "job_config.yaml")); err != nil || string(data) != minimalJobYAML {
			t.Fatalf("saved configuration = %q, err = %v", data, err)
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

func TestLakehouseDownloadJobCanBeCreatedAgainWithWindowsPath(t *testing.T) {
	const inputPath = `data\input.csv`
	const yaml = "cmd: cat data/input.csv\ncloud-instance-types: [c1.4]\ninputs: ['" + inputPath + "']\n"
	dir := t.TempDir()
	descriptor := jobDownloadDescriptor(inputPath, "", "NONE", []byte(jobInputContents))
	files := []string{descriptor}
	download := mockJobFileDownloadWithConfig(t, yaml, files, files, nil, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, jobInputContents), nil
	})
	result := execute(t.Context(), download, downloadJobArgs(dir)...)
	if result.code != 0 {
		t.Fatalf("download = %#v", result)
	}
	summary := document(t, result.stdout)
	if !reflect.DeepEqual(summary["files"], []any{"data/input.csv"}) || summary["configFile"] != "job_config.yaml" {
		t.Fatalf("unexpected download summary: %v", summary)
	}
	create := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rpc/parseLakehouseJobConfig":
			assertJSONRequest(t, r, map[string]any{"yamlConfig": yaml})
			declarations := fmt.Sprintf(`{"inputFiles":[{"path":%q,"aliases":[]}],"localModules":[]}`, inputPath)
			return jobHTTPResponse(http.StatusOK, declarations), nil
		case "/rpc/createLakehouseJob":
			assertJobMutationJSONRequest(t, r, map[string]any{
				"yamlConfig": yaml, "collectionId": "collection", "cloudEnvironmentId": "cloud-env", "name": "Example Job",
				"filesMetadata": map[string]any{"inputFiles": []any{map[string]any{
					"path": inputPath, "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(jobInputContents))),
					"sizeBytes": fmt.Sprint(len(jobInputContents)),
				}}},
			})
			return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":true,"response":{"id":"created-job"}}`), nil
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}
	}))
	assertCreatedJob(t, execute(t.Context(), create, jobArgs(filepath.Join(dir, "job_config.yaml"), "--format=json")...))
}

func TestLakehouseDownloadJobSavesFileDeclaredAsInputAndLocalPath(t *testing.T) {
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
	if data, err := os.ReadFile(filepath.Join(dir, "pkg.zip")); err != nil || !bytes.Equal(data, archive) {
		t.Errorf("saved ZIP contents = %q, err = %v", data, err)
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
	const helpMessage = "Job creation is not complete. See https://example.com/jobs/help."
	for _, test := range []struct {
		name, apiMessage string
		wantMessage      any
	}{
		{"DownloadJobFiles keeps a documentation link", helpMessage, helpMessage},
		{"DownloadJobFiles redacts a signed link", "Cannot sign /file?X-Amz-Signature=signed-secret", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"code":"FAILED_PRECONDITION","message":%q,"requestId":"bff-request"}`, test.apiMessage)
			reply := jobHTTPResponse(http.StatusBadRequest, body)
			options := mockJobFileDownloads(t, []string{jobInputFile}, reply, nil)
			result := execute(t.Context(), options, downloadJobArgs(t.TempDir())...)
			assertFailure(t, result, 1, "API_ERROR")
			failure := document(t, result.stderr)["error"].(map[string]any)
			if failure["apiCode"] != "FAILED_PRECONDITION" || failure["requestId"] != "bff-request" ||
				failure["httpStatus"] != float64(http.StatusBadRequest) || failure["apiMessage"] != test.wantMessage {
				t.Errorf("unexpected API failure %v", failure)
			}
		})
	}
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
			if !reflect.DeepEqual(summary["files"], []any{"modules/pkg/__init__.py"}) ||
				!reflect.DeepEqual(summary["unavailableFiles"], []any{"data/input.csv"}) {
				t.Fatalf("unexpected download summary: %v", summary)
			}
			localFile, err := os.ReadFile(filepath.Join(dir, "modules", "pkg", "__init__.py"))
			if err != nil || string(localFile) != "NUMBER = 42\n" {
				t.Fatalf("available file contents = %q, err = %v", localFile, err)
			}
			assertNoDownloadedFile(t, dir)
		})
	}
}

func TestLakehouseDownloadJobRestoresModuleWhenReadyArchiveIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	archive := makeJobZip(t, "pkg/greeting.py", "NUMBER = 42\n")
	module := jobDownloadDescriptor("modules/pkg", "", "ZIP", archive)
	unavailable := jobDownloadDescriptor("modules/pkg.zip", "", "ZIP", []byte("existing ZIP"))
	reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[{"file":`+module+`,"downloadUrl":"`+jobDownloadURL+`"}]}`)
	options := mockJobFileDownloads(t, []string{module, unavailable}, reply, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, string(archive)), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 {
		t.Fatalf("download = %#v", result)
	}
	summary := document(t, result.stdout)
	if !reflect.DeepEqual(summary["files"], []any{"modules/pkg/greeting.py"}) ||
		!reflect.DeepEqual(summary["unavailableFiles"], []any{"modules/pkg.zip"}) {
		t.Fatalf("unexpected summary: %v", summary)
	}
}

func TestLakehouseDownloadJobReportsMissingModuleWhenInputHasSameArchiveName(t *testing.T) {
	dir := t.TempDir()
	module := jobDownloadDescriptor("modules/pkg", "", "ZIP", []byte("archive"))
	input := jobDownloadDescriptor("modules/pkg.zip", "DATA", "NONE", []byte(jobInputContents))
	reply := jobHTTPResponse(http.StatusOK, `{"downloadFiles":[{"file":`+input+`,"downloadUrl":"`+jobDownloadURL+`"}]}`)
	options := mockJobFileDownloads(t, []string{input, module}, reply, func(*http.Request) (*http.Response, error) {
		return jobHTTPResponse(http.StatusOK, jobInputContents), nil
	})
	result := execute(t.Context(), options, downloadJobArgs(dir)...)
	if result.code != 0 || result.stderr != "Warning: Could not download Job files \"modules/pkg\".\n" {
		t.Fatalf("download = %#v", result)
	}
	summary := document(t, result.stdout)
	if !reflect.DeepEqual(summary["files"], []any{"modules/pkg.zip"}) ||
		!reflect.DeepEqual(summary["unavailableFiles"], []any{"modules/pkg"}) {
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
		if _, err := os.Stat(filepath.Join(dir, "modules", "pkg")); !os.IsNotExist(err) {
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
	return mockJobFileDownloadWithConfig(t, minimalJobYAML, files, requestFiles, downloadReply, get)
}

func mockJobFileDownloadWithConfig(
	t *testing.T,
	yaml string,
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
			return jobHTTPResponse(http.StatusOK, jobDownloadManifestWithConfig(yaml, manifestFiles)), nil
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
	return jobDownloadManifestWithConfig(minimalJobYAML, files)
}

func jobDownloadManifestWithConfig(yaml, files string) string {
	return `{"id":"job-1","name":"Example","description":"","collectionId":"collection","cloudEnvironmentId":"cloud-env",` +
		fmt.Sprintf(`"yamlConfig":%q,"createdById":"user","createdAt":{"seconds":"1796119200","nanos":0},"files":%s}`, yaml, files)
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
