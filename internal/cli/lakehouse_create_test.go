package cli_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const minimalJobYAML = "cmd: date\ncloud-instance-types: [c1.4]\n"

func TestLakehouseCreateResolvesConfigAndFilesThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix symlink resolution for paths containing ..")
	}
	base := t.TempDir()
	const yaml = "cmd: cat data.csv\ncloud-instance-types: [c1.4]\ninputs: [data.csv]\n"
	const input = "nested data"
	writeJobTestFile(t, base, "job.yaml", minimalJobYAML)
	writeJobTestFile(t, base, "data.csv", "root data")
	writeJobTestFile(t, base, "sub/job.yaml", yaml)
	writeJobTestFile(t, base, "sub/data.csv", input)
	if err := os.Mkdir(filepath.Join(base, "sub", "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub/child", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	const configPath = "link/../job.yaml"
	t.Chdir(base)
	options := mockJobOptions(t, "", nil, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/rpc/parseLakehouseJobConfig":
			assertJSONRequest(t, request, map[string]any{"yamlConfig": yaml})
			return jobHTTPResponse(http.StatusOK, `{"inputFiles":[{"path":"data.csv"}]}`), nil
		case "/rpc/createLakehouseJob":
			digest := sha256.Sum256([]byte(input))
			assertJSONRequest(t, request, map[string]any{
				"yamlConfig": yaml, "collectionId": "collection", "cloudEnvironmentId": "cloud-env", "name": "Example Job",
				"filesMetadata": map[string]any{"inputFiles": []any{map[string]any{
					"path": "data.csv", "sha256": hex.EncodeToString(digest[:]), "sizeBytes": strconv.Itoa(len(input)),
				}}},
			})
			return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":true,"response":{"id":"created-job"},"metadata":{}}`), nil
		default:
			t.Fatalf("unexpected request %s", request.URL)
			return nil, nil
		}
	}))
	assertCreatedJob(t, execute(t.Context(), options, jobArgs(configPath, "--format=json")...))
}

func TestLakehouseCreateWithoutFiles(t *testing.T) {
	const yaml = "cmd: echo hello\r\ncloud-instance-types: [c1.4]\r\n"
	var calls []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		assertJobAPIHeaders(t, r)
		switch r.URL.Path {
		case "/rpc/parseLakehouseJobConfig":
			assertJSONRequest(t, r, map[string]any{"yamlConfig": yaml})
			writeJobJSON(t, w, http.StatusOK, map[string]any{})
		case "/rpc/createLakehouseJob":
			assertJSONRequest(t, r, map[string]any{
				"yamlConfig": yaml, "collectionId": "collection", "cloudEnvironmentId": "cloud-env",
				"name": "Example Job", "description": "Example description",
			})
			if key := r.Header.Get("Idempotency-Key"); len(key) != 36 || key[14] != '4' {
				t.Errorf("expected a generated UUIDv4, got %q", key)
			}
			writeJobJSON(t, w, http.StatusOK, map[string]any{"id": "operation", "done": false, "metadata": map[string]any{}})
		case "/rpc/getLakehouseOperation":
			assertJSONRequest(t, r, map[string]any{"operationId": "operation"})
			writeJobJSON(t, w, http.StatusOK, finishedJob())
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	server := httptest.NewTLSServer(handler)
	defer server.Close()
	configPath := createJobYAML(t, yaml)
	result := execute(t.Context(), mockJobOptions(t, server.URL, nil, server.Client().Transport),
		jobArgs(configPath, "--format=json", "--description=Example description")...)
	server.Close()
	assertCreatedJob(t, result)
	if !reflect.DeepEqual(calls, []string{"/rpc/parseLakehouseJobConfig", "/rpc/createLakehouseJob", "/rpc/getLakehouseOperation"}) {
		t.Errorf("wrong call order: %v", calls)
	}
}

func TestLakehouseCreateUploadsPreparedBytesAndRetries(t *testing.T) {
	const yaml = `cmd: python -c "import pkg.a, ready"
cloud-instance-types: [c1.4]
inputs:
  - source.txt: left
  - source.txt: right
  - duplicate.txt
env:
  python:
    local-paths:
      - pkg
      - ready.zip
`
	configPath := createJobYAML(t, yaml)
	base := filepath.Dir(configPath)
	writeJobTestFile(t, base, "source.txt", "original")
	writeJobTestFile(t, base, "duplicate.txt", "original")
	writeJobTestFile(t, base, "pkg/z.py", "z = 1")
	writeJobTestFile(t, base, "pkg/a.py", "a = 1")
	readyZip := makeJobZip(t, "ready.py", "ready = 1")
	writeJobTestFile(t, base, "ready.zip", string(readyZip))
	uploads := make(map[string]string)
	var firstRequest []byte
	var firstKey string
	var moduleHash string
	var createCalls int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/put/") {
			assertJobAPIHeaders(t, r)
		}
		switch r.URL.Path {
		case "/rpc/parseLakehouseJobConfig":
			assertJSONRequest(t, r, map[string]any{"yamlConfig": yaml})
			writeJobJSON(t, w, 200, map[string]any{
				"inputFiles":   []any{map[string]any{"path": "source.txt", "aliases": []string{"left", "right"}}, map[string]any{"path": "duplicate.txt"}},
				"localModules": []any{map[string]any{"path": "pkg"}, map[string]any{"path": "ready.zip"}},
			})
		case "/rpc/createLakehouseJob":
			createCalls++
			got, _ := io.ReadAll(r.Body)
			key := r.Header.Get("Idempotency-Key")
			if createCalls == 2 {
				if key != firstKey {
					t.Error("creation key changed")
				}
				if !bytes.Equal(firstRequest, got) || len(uploads) != 2 {
					t.Errorf("expected the same request after two uploads, got %d uploads and %s", len(uploads), got)
				}
				writeJobJSON(t, w, 200, finishedJob())
				return
			}
			if key == "" {
				t.Error("CLI did not generate a creation key")
			}
			firstKey = key
			firstRequest = got
			fileUploads, hash := checkJobFileMetadata(t, got, yaml, readyZip, r.Host)
			moduleHash = hash
			writeJobTestFile(t, base, "source.txt", "changed after hashing")
			writeJobTestFile(t, base, "pkg/a.py", "changed after archiving")
			writeJobJSON(t, w, http.StatusPreconditionFailed, map[string]any{
				"code": "FILE_UPLOADS_REQUIRED", "details": map[string]any{"fileUploads": fileUploads},
			})
		case "/put/input", "/put/module":
			if r.Method != http.MethodPut || r.Header.Get("Authorization") != "" || r.Header.Get("x-amz-meta-test") != "signed" {
				t.Errorf("unexpected upload request %s %v", r.Method, r.Header)
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || int64(len(data)) != r.ContentLength {
				t.Errorf("invalid upload length %d, received %d bytes: %v", r.ContentLength, len(data), err)
			}
			uploads[r.URL.Path] = string(data)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	result := execute(t.Context(), mockJobOptions(t, server.URL, nil, server.Client().Transport),
		jobArgs(configPath, "--format=json")...)
	server.Close()
	assertCreatedJob(t, result)
	if uploads["/put/input"] != "original" {
		t.Errorf("uploaded bytes differ from the prepared input: %q", uploads["/put/input"])
	}
	module := []byte(uploads["/put/module"])
	digest := sha256.Sum256(module)
	if hex.EncodeToString(digest[:]) != moduleHash {
		t.Errorf("ZIP content differed from its submitted hash")
	}
	assertModuleZip(t, module)
}

func TestLakehouseCreateRequiresAnExplicitName(t *testing.T) {
	path := createJobYAML(t, "cmd: date\n")
	options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request %s", r.URL)
		return nil, nil
	}))
	args := jobArgs(path)
	withoutName := args[:len(args)-1]
	for _, args := range [][]string{withoutName, jobArgs(path, "--name=  ")} {
		result := execute(t.Context(), options, append(args, "--format=json")...)
		assertFailure(t, result, 2, "INVALID_USAGE")
		if !strings.Contains(result.stderr, "--name") {
			t.Errorf("missing --name in the usage error: %#v", result)
		}
	}
}

func TestLakehouseCreateTimeout(t *testing.T) {
	for _, test := range []struct {
		flag string
		want time.Duration
	}{
		{want: 10 * time.Minute},
		{flag: "--timeout=5s", want: 5 * time.Second},
	} {
		var started time.Time
		options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || deadline.Before(started.Add(test.want)) || deadline.After(time.Now().Add(test.want)) {
				t.Errorf("request deadline = %v, want %s after command start", deadline, test.want)
			}
			switch r.URL.Path {
			case "/rpc/parseLakehouseJobConfig":
				return jobHTTPResponse(200, "{}"), nil
			case "/rpc/createLakehouseJob":
				return jobHTTPResponse(200, `{"id":"operation","done":true,"response":{"id":"created-job"},"metadata":{}}`), nil
			}
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}))
		args := jobArgs(createJobYAML(t, minimalJobYAML), "--format=json")
		if test.flag != "" {
			args = append(args, test.flag)
		}
		started = time.Now()
		assertCreatedJob(t, execute(t.Context(), options, args...))
	}
}

func TestLakehouseCreateErrors(t *testing.T) {
	for _, test := range []struct {
		name        string
		status      int
		parseBody   string
		createBody  string
		wantCode    string
		wantMessage string
		exitCode    int
	}{
		{"parse error", 400, `{"code":"INVALID_ARGUMENT","message":"cmd is required"}`, "", "API_ERROR", "cmd is required", 1},
		{"authentication required", 401, `{}`, "", "AUTH_REJECTED", "", 3},
		{"permission denied", 403, `{"message":"permission denied"}`, "", "API_ERROR", "permission denied", 1},
		{"missing input", 200, `{"inputFiles":[{"path":"missing.txt"}]}`, "", "JOB_FILE_INVALID", "missing.txt", 2},
		{"outside YAML directory", 200, `{"inputFiles":[{"path":"../outside.txt"}]}`, "", "JOB_FILE_INVALID", "relative to the YAML directory", 2},
		{"operation error", 200, `{}`, `{"id":"op","done":true,"error":{"message":"Jobs storage failed"}}`, "JOB_CREATE_FAILED", "Jobs storage failed", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/rpc/parseLakehouseJobConfig":
					return jobHTTPResponse(test.status, test.parseBody), nil
				case r.URL.Path == "/rpc/createLakehouseJob" && test.createBody != "":
					return jobHTTPResponse(http.StatusOK, test.createBody), nil
				default:
					t.Fatalf("unexpected request %s", r.URL)
					return nil, nil
				}
			})
			result := execute(t.Context(), mockJobOptions(t, "", nil, transport),
				jobArgs(createJobYAML(t, "cmd: date\n"), "--format=json", "--non-interactive")...)
			assertFailure(t, result, test.exitCode, test.wantCode)
			if result.stdout != "" || !strings.Contains(result.stderr, test.wantMessage) {
				t.Fatalf("unexpected output: %#v", result)
			}
		})
	}
}

func TestLakehouseCreateFiltersOperationError(t *testing.T) {
	for _, test := range []struct {
		name       string
		apiMessage string
		wantDetail string
	}{
		{name: "whitespace", apiMessage: "  Jobs storage\nfailed.\t", wantDetail: "Jobs storage failed."},
		{name: "credential", apiMessage: "Backend error: my-iam-token"},
		{name: "control character", apiMessage: "Backend error\x1b"},
		{name: "long detail", apiMessage: strings.Repeat("я", 520), wantDetail: strings.Repeat("я", 512) + "…"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"id": "operation", "done": true, "error": map[string]any{"message": test.apiMessage},
			})
			if err != nil {
				t.Fatal(err)
			}
			options := mockJobOptions(t, "", nil, roundTripFunc(func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/rpc/parseLakehouseJobConfig":
					return jobHTTPResponse(http.StatusOK, `{}`), nil
				case "/rpc/createLakehouseJob":
					return jobHTTPResponse(http.StatusOK, string(body)), nil
				default:
					t.Fatalf("unexpected request %s", request.URL)
					return nil, nil
				}
			}))
			configPath := createJobYAML(t, minimalJobYAML)
			result := execute(t.Context(), options, jobArgs(configPath, "--format=json")...)
			assertFailure(t, result, 1, "JOB_CREATE_FAILED")
			failure := document(t, result.stderr)["error"].(map[string]any)
			detail, _ := failure["apiMessage"].(string)
			if detail != test.wantDetail || failure["operationId"] != "operation" {
				t.Fatalf("unexpected JSON error: %v", failure)
			}
			result = execute(t.Context(), options, jobArgs(configPath)...)
			wantText := "Error: Job creation failed."
			if test.wantDetail != "" {
				wantText += " " + test.wantDetail
			}
			wantText += " (operation ID: \"operation\")\n"
			if result.code != 1 || result.stdout != "" || result.stderr != wantText {
				t.Fatalf("unexpected text error: %#v", result)
			}
		})
	}
}

func TestLakehouseCreateRetriesTransientPollErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pending = `{"id":"operation","done":false,"metadata":{}}`
		var polls []time.Duration
		var createCalls int
		start := time.Now()
		options := mockJobOptions(t, "", nil, roundTripFunc(func(request *http.Request) (*http.Response, error) {
			switch request.URL.Path {
			case "/rpc/parseLakehouseJobConfig":
				return jobHTTPResponse(http.StatusOK, `{}`), nil
			case "/rpc/createLakehouseJob":
				createCalls++
				return jobHTTPResponse(http.StatusOK, pending), nil
			case "/rpc/getLakehouseOperation":
				assertJSONRequest(t, request, map[string]any{"operationId": "operation"})
				polls = append(polls, time.Since(start))
				switch len(polls) {
				case 1:
					return nil, errors.New("network unavailable")
				case 2:
					return jobHTTPResponse(http.StatusTooManyRequests, `{}`), nil
				case 3, 4, 5:
					return jobHTTPResponse(http.StatusServiceUnavailable, `{}`), nil
				case 6:
					return jobHTTPResponse(http.StatusOK, pending), nil
				case 7:
					return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":true,"response":{"id":"created-job"},"metadata":{}}`), nil
				}
			}
			t.Fatalf("unexpected request %s", request.URL)
			return nil, nil
		}))
		result := execute(t.Context(), options, jobArgs(createJobYAML(t, minimalJobYAML), "--format=json")...)
		assertCreatedJob(t, result)
		wantPolls := []time.Duration{time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second, 25 * time.Second, 35 * time.Second, 36 * time.Second}
		if createCalls != 1 || !reflect.DeepEqual(polls, wantPolls) {
			t.Errorf("Create called %d times, status polled at %v, want one Create and polls at %v", createCalls, polls, wantPolls)
		}
	})
}

func TestLakehouseCreateReportsOperationIDOnWaitFailure(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		interrupt bool
		wantCode  string
		exitCode  int
		wantPolls int
	}{
		{name: "permanent error", status: http.StatusForbidden, wantCode: "API_ERROR", exitCode: 1, wantPolls: 1},
		{name: "timeout during retries", status: http.StatusServiceUnavailable, wantCode: "TIMEOUT", exitCode: 1, wantPolls: 2},
		{name: "interrupted", interrupt: true, wantCode: "INTERRUPTED", exitCode: 130, wantPolls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				polls := 0
				options := mockJobOptions(t, "", nil, roundTripFunc(func(request *http.Request) (*http.Response, error) {
					switch request.URL.Path {
					case "/rpc/parseLakehouseJobConfig":
						return jobHTTPResponse(http.StatusOK, `{}`), nil
					case "/rpc/createLakehouseJob":
						return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":false,"metadata":{}}`), nil
					case "/rpc/getLakehouseOperation":
						polls++
						if test.interrupt {
							cancel()
							return nil, context.Canceled
						}
						return jobHTTPResponse(test.status, `{}`), nil
					default:
						t.Fatalf("unexpected request %s", request.URL)
						return nil, nil
					}
				}))
				result := execute(ctx, options, jobArgs(createJobYAML(t, minimalJobYAML), "--format=json", "--timeout=4s")...)
				assertFailure(t, result, test.exitCode, test.wantCode)
				failure := document(t, result.stderr)["error"].(map[string]any)
				if failure["operationId"] != "operation" || polls != test.wantPolls {
					t.Errorf("error = %v, polls = %d, want operationId and %d polls", failure, polls, test.wantPolls)
				}
			})
		})
	}
}

func TestLakehouseCreateReusesTokenFromProfileCommand(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATALENS_TEST_HELPER_MARKER", filepath.Join(t.TempDir(), "called"))
	tokenCommand := []string{executable, "-test.run=^TestProfileTokenHelper$"}
	var calls []string
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls = append(calls, request.URL.Path)
		if request.Header.Get("Authorization") != "Bearer from-helper" {
			t.Error("request used the wrong token source")
		}
		switch request.URL.Path {
		case "/rpc/parseLakehouseJobConfig":
			return jobHTTPResponse(http.StatusOK, `{}`), nil
		case "/rpc/createLakehouseJob":
			return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":false,"metadata":{}}`), nil
		case "/rpc/getLakehouseOperation":
			return jobHTTPResponse(http.StatusOK, `{"id":"operation","done":true,"response":{"id":"created-job"},"metadata":{}}`), nil
		default:
			t.Fatalf("unexpected request %s", request.URL)
			return nil, nil
		}
	})
	options := mockJobOptions(t, "", tokenCommand, transport)
	result := execute(t.Context(), options, jobArgs(createJobYAML(t, minimalJobYAML))...)
	if result.code != 0 || result.stdout != "Created Job created-job.\n" {
		t.Fatalf("unexpected creation result: %#v", result)
	}
	if count := strings.Count(result.stderr, "Sign in to continue.\n"); count != 1 {
		t.Errorf("token command ran %d times, want 1: %q", count, result.stderr)
	}
	wantCalls := []string{"/rpc/parseLakehouseJobConfig", "/rpc/createLakehouseJob", "/rpc/getLakehouseOperation"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Errorf("API calls = %v, want %v", calls, wantCalls)
	}
}

func TestLakehouseCreateDoesNotFallBackToYC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the yc executable")
	}
	dir := t.TempDir()
	yc := filepath.Join(dir, "yc")
	t.Setenv("PATH", dir)
	const script = `#!/bin/sh
if [ "$*" = "iam create-token --profile=cloud-work" ]; then
    exit 9
fi
printf '%s\n' "$*" > "$DATALENS_TEST_UNEXPECTED_YC"
exit 10
`
	if err := os.WriteFile(yc, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name         string
		tokenCommand []string
		wantError    string
	}{
		{
			name:      "missing token source",
			wantError: "Pass --auth-token, configure a profile token command, or set DATALENS_TOKEN or DATALENS_TOKEN_PATH.",
		},
		{
			name:         "failed profile token command",
			tokenCommand: []string{yc, "iam", "create-token", "--profile=cloud-work"},
			wantError:    "The profile token command failed (exit code 9).",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			unexpectedCall := filepath.Join(t.TempDir(), "unexpected-yc-call")
			t.Setenv("DATALENS_TEST_UNEXPECTED_YC", unexpectedCall)
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			})
			options := mockJobOptions(t, "", test.tokenCommand, transport)
			lookupEnv := options.LookupEnv
			options.LookupEnv = func(name string) string {
				if name == "DATALENS_TOKEN" {
					return ""
				}
				return lookupEnv(name)
			}
			options.IsTerminal = func(io.Reader) bool { return true }
			result := execute(t.Context(), options, jobArgs(createJobYAML(t, "cmd: date\n"))...)
			if _, err := os.Stat(unexpectedCall); !os.IsNotExist(err) {
				t.Fatalf("command tried to fall back to yc: %v", err)
			}
			if result.code != 3 || result.stdout != "" || !strings.Contains(result.stderr, test.wantError) {
				t.Fatalf("unexpected auth result: %#v", result)
			}
		})
	}
}

func createJobYAML(t *testing.T, yaml string) string {
	t.Helper()
	base := t.TempDir()
	writeJobTestFile(t, base, "work.yaml", yaml)
	return filepath.Join(base, "work.yaml")
}

func writeJobTestFile(t *testing.T, directory, name, contents string) {
	t.Helper()
	target := filepath.Join(directory, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Error(err)
		return
	}
	if err := os.WriteFile(target, []byte(contents), 0600); err != nil {
		t.Error(err)
	}
}

func jobArgs(configPath string, flags ...string) []string {
	return append([]string{
		"lakehouse", "jobs", "create", "--config", configPath, "--collection-id=collection",
		"--cloud-environment-id=cloud-env", "--name=Example Job",
	}, flags...)
}

func mockJobOptions(t *testing.T, endpoint string, tokenCommand []string, transport http.RoundTripper) cli.Options {
	t.Helper()
	base := filepath.Join(t.TempDir(), "config")
	profile := map[string]any{"installationType": "cloud", "organizationId": "org"}
	if endpoint != "" {
		profile["apiEndpoint"] = endpoint
	}
	if len(tokenCommand) != 0 {
		profile["tokenCommand"] = tokenCommand
	}
	data, err := json.Marshal(map[string]any{
		"version": 2, "profiles": map[string]any{"jobs": profile}, "currentProfile": "jobs",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeJobTestFile(t, base, "config.json", string(data))
	options := testOptions(map[string]string{"DATALENS_CONFIG_DIR": base, "DATALENS_TOKEN": "my-iam-token"})
	options.Transport = transport
	return options
}

func assertJobAPIHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer my-iam-token" ||
		r.Header.Get("x-dl-org-id") != "org" || r.Header.Get("x-dl-api-version") != "3" {
		t.Errorf("unexpected DataLens API headers: method %s, headers %v", r.Method, r.Header)
	}
}

func assertJSONRequest(t *testing.T, r *http.Request, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("request = %v, want %v: %v", got, want, err)
	}
}

func writeJobJSON(t *testing.T, w http.ResponseWriter, status int, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Error(err)
	}
}

func finishedJob() map[string]any {
	return map[string]any{
		"id": "operation", "done": true, "response": map[string]any{"id": "created-job"}, "metadata": map[string]any{},
	}
}

func assertCreatedJob(t *testing.T, result execution) {
	t.Helper()
	if result.code != 0 || result.stderr != "" || result.stdout != "{\"jobId\":\"created-job\",\"operationId\":\"operation\"}\n" {
		t.Fatalf("unexpected creation result: %#v", result)
	}
}

func makeJobZip(t *testing.T, name, contents string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	entry, err := writer.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(entry, contents); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func checkJobFileMetadata(t *testing.T, payload []byte, yaml string, readyZip []byte, host string) ([]any, string) {
	t.Helper()
	type metadata struct {
		Path      string
		SHA256    string
		SizeBytes int64 `json:"sizeBytes,string"`
	}
	var request struct {
		YAMLConfig    string `json:"yamlConfig"`
		FilesMetadata struct {
			InputFiles, LocalModules []metadata
		}
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		t.Error(err)
		return nil, ""
	}
	input, modules := request.FilesMetadata.InputFiles, request.FilesMetadata.LocalModules
	if request.YAMLConfig != yaml || len(input) != 2 || len(modules) != 2 {
		t.Errorf("unexpected Create request %s", payload)
		return nil, ""
	}
	if input[0].Path != "source.txt" || input[1].Path != "duplicate.txt" || input[0].SHA256 != input[1].SHA256 || input[0].SizeBytes != 8 {
		t.Errorf("unexpected input metadata: %+v", input)
	}
	zipHash := sha256.Sum256(readyZip)
	if modules[0].Path != "pkg" || modules[1].Path != "ready.zip" || modules[1].SHA256 != hex.EncodeToString(zipHash[:]) || modules[1].SizeBytes != int64(len(readyZip)) {
		t.Errorf("unexpected module metadata: %+v", modules)
	}
	instructions := func(file metadata, route string) map[string]any {
		return map[string]any{
			"sha256": file.SHA256, "presignedUrl": "https://" + host + route + "?signature=synthetic",
			"requiredHeaders": map[string]string{"Content-Length": strconv.FormatInt(file.SizeBytes, 10), "x-amz-meta-test": "signed"},
		}
	}
	return []any{instructions(input[0], "/put/input"), instructions(modules[0], "/put/module")}, modules[0].SHA256
}

func assertModuleZip(t *testing.T, data []byte) {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) != 2 {
		t.Fatalf("unexpected module ZIP: %v", err)
	}
	want := []string{"pkg/a.py", "pkg/z.py"}
	contents := []string{"a = 1", "z = 1"}
	for index, entry := range archive.File {
		if entry.Name != want[index] || entry.Modified.Year() != 1980 {
			t.Errorf("unexpected ZIP entry %s %s", entry.Name, entry.Modified)
		}
		reader, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		value, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || string(value) != contents[index] {
			t.Errorf("ZIP entry %s = %q, want %q: %v", entry.Name, value, contents[index], err)
		}
	}
}

func jobHTTPResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
