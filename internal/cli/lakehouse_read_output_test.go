package cli_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

func TestLakehouseReadOutput(t *testing.T) {
	for _, test := range readOutputCases() {
		t.Run(test.action, func(t *testing.T) {
			for _, mode := range []string{"create", "overwrite"} {
				t.Run(mode, func(t *testing.T) {
					path := outputTestPath(t, mode)
					opts := mockJobRead(t, test.action, test.payload, http.StatusOK, test.body)
					args := append(test.args, "--format=json", "--output="+path)
					got := execute(t.Context(), opts, args...)
					assertPrivateResult(t, path)
					data, err := os.ReadFile(path)
					if err != nil || string(data) != test.body+"\n" || got.code != 0 || got.stdout != "" || got.stderr != "" {
						t.Fatalf("result=%#v file=%q err=%v", got, data, err)
					}
				})
			}
		})
	}
}

func assertPrivateResult(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected private output %q, got %v, %v", path, info, err)
	}
}

func TestLakehouseReadOutputDestinationChanged(t *testing.T) {
	for _, change := range []string{"symlink", "missing parent"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "result.json")
			opts := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, 200, jobReadResponse)
			transport := opts.Transport
			opts.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				response, err := transport.RoundTrip(r)
				if change == "symlink" {
					if err := os.Symlink("target", path); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}
				} else if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
				return response, err
			})
			got := execute(t.Context(), opts, "lakehouse", "jobs", "get", "--job-id=job-1", "--output="+path, "--format=json")
			assertFailure(t, got, 1, "JOB_OUTPUT_FAILED")
			if change == "symlink" {
				if target, err := os.Readlink(path); err != nil || target != "target" {
					t.Fatalf("symlink replaced: %q, %v", target, err)
				}
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
					t.Fatalf("temporary output remains: %v, %v", entries, err)
				}
			}
		})
	}
}

func TestLakehouseTableUpdateNotice(t *testing.T) {
	for _, flag := range []string{"", "--format=table", "--format=json", "--non-interactive"} {
		t.Run(flag, func(t *testing.T) {
			opts := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, 200, jobReadResponse)
			opts.IsTerminal = func(io.Reader) bool { return true }
			opts.OutputsAreTerminals = true
			calls := 0
			opts.NotifyUpdate = func(string, io.Writer) { calls++ }
			args := []string{"lakehouse", "jobs", "get", "--job-id=job-1"}
			if flag != "" {
				args = append(args, flag)
			}
			got := execute(t.Context(), opts, args...)
			want := 0
			if flag == "" || flag == "--format=table" {
				want = 1
			}
			if got.code != 0 || calls != want {
				t.Fatalf("result=%#v notifications=%d, want %d", got, calls, want)
			}
		})
	}
}

func TestLakehouseReadOutputOnAPIFailure(t *testing.T) {
	for _, mode := range []string{"create", "overwrite"} {
		t.Run(mode, func(t *testing.T) {
			path := outputTestPath(t, mode)
			opts := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusForbidden, `{}`)
			got := execute(t.Context(), opts, "lakehouse", "jobs", "get", "--job-id=job-1", "--output="+path, "--format=json")
			assertFailure(t, got, 1, "API_ERROR")
			data, err := os.ReadFile(path)
			if mode == "create" && !os.IsNotExist(err) {
				t.Fatalf("unexpected output file: %v", err)
			}
			if mode == "overwrite" && (err != nil || string(data) != "previous result") {
				t.Fatalf("previous result changed: %q, %v", data, err)
			}
		})
	}
}

func TestLakehouseReadDefaultsToTable(t *testing.T) {
	for _, test := range readOutputCases() {
		t.Run(test.action, func(t *testing.T) {
			opts := mockJobRead(t, test.action, test.payload, http.StatusOK, test.body)
			got := execute(t.Context(), opts, test.args...)
			want := "ID NAME DESCRIPTION CREATED AT CREATED BY job-1 Example Example job 2026-12-01T10:00:00Z user"
			if strings.Contains(test.action, "Instance") {
				want = "ID JOB ID STATUS CREATED AT STARTED AT FINISHED AT CREATED BY instance-1 job-1 EXECUTING 2026-12-01T10:00:00Z 2026-12-01T10:00:01Z - user"
			}
			if test.action == "listLakehouseJobs" {
				want += " nextPageToken: next"
			}
			if got.code != 0 || got.stderr != "" || strings.Join(strings.Fields(got.stdout), " ") != want {
				t.Fatalf("table=%#v, want %q", got, want)
			}
		})
	}
}

func TestLakehouseReadFormatHelp(t *testing.T) {
	for _, test := range readOutputCases() {
		got := execute(t.Context(), cli.Options{}, append(test.args, "--help")...)
		if got.code != 0 || !strings.Contains(got.stdout, `(default "table")`) {
			t.Fatalf("%s help: %#v", test.action, got)
		}
	}
}

func TestLakehouseTableKeepsTokenOnEmptyPage(t *testing.T) {
	path := outputTestPath(t, "overwrite")
	opts := mockJobRead(t, "listLakehouseJobInstances", map[string]any{"jobId": "job-1", "pageSize": "10"}, http.StatusOK, `{"jobInstances":[],"nextPageToken":"next+/=="}`)
	got := execute(t.Context(), opts, jobInstanceArgs("list", "--job-id=job-1", "--output="+path)...)
	data, err := os.ReadFile(path)
	if err != nil || got.code != 0 || got.stdout != "" || got.stderr != "" || !strings.HasSuffix(string(data), "\nnextPageToken: next+/==\n") {
		t.Fatalf("got=%#v, file=%q error=%v", got, data, err)
	}
}

func TestLakehouseTableEscapesControlCharacters(t *testing.T) {
	opts := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusOK, `{"id":"job-1","name":"a\tb\nc\u001b"}`)
	got := execute(t.Context(), opts, "--format=table", "lakehouse", "jobs", "get", "--job-id=job-1")
	if got.code != 0 || !strings.Contains(got.stdout, `a\tb\nc\x1b`) {
		t.Fatalf("unsafe cell: %#v", got)
	}
}

func TestTableFormatRejectedForOtherCommands(t *testing.T) {
	if got := execute(t.Context(), cli.Options{}, "version", "--format=table"); got.code != 2 {
		t.Fatalf("unexpected table support: %#v", got)
	}
}

func TestLakehouseTablePreservesPreviousFileOnInvalidRow(t *testing.T) {
	path := outputTestPath(t, "overwrite")
	opts := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusOK, `{"id":"job-1","name":42}`)
	got := execute(t.Context(), opts, "lakehouse", "jobs", "get", "--job-id=job-1", "--format=table", "--output="+path)
	data, err := os.ReadFile(path)
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "Cannot display") || err != nil || string(data) != "previous result" {
		t.Fatalf("got=%#v, file=%q error=%v", got, data, err)
	}
}

func TestLakehouseTableAlignsRows(t *testing.T) {
	body := `{"jobs":[{"id":"job-1","name":"Расчёт","createdAt":"2026-12-01T13:00:00+03:00"},{"id":"job-22","name":"Daily \"sales\""}],"nextPageToken":""}`
	opts := mockJobRead(t, "listLakehouseJobs", map[string]any{"collectionId": "collection", "pageSize": "10"}, http.StatusOK, body)
	got := execute(t.Context(), opts, "lakehouse", "jobs", "list", "--collection-id=collection", "--format=table")
	want := `ID      NAME           DESCRIPTION  CREATED AT            CREATED BY
job-1   Расчёт         -            2026-12-01T10:00:00Z  -
job-22  Daily "sales"  -            -                     -
`
	if got.code != 0 || got.stderr != "" || got.stdout != want {
		t.Fatalf("got=%#v, want %q", got, want)
	}
}

func outputTestPath(t *testing.T, mode string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "result.json")
	if mode == "overwrite" {
		if err := os.WriteFile(path, []byte("previous result"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

type readOutputCase struct {
	action  string
	payload map[string]any
	body    string
	args    []string
}

func readOutputCases() []readOutputCase {
	return []readOutputCase{
		{"getLakehouseJob", map[string]any{"jobId": "job-1"}, jobReadResponse,
			[]string{"lakehouse", "jobs", "get", "--job-id=job-1"}},
		{"listLakehouseJobs", map[string]any{"collectionId": "collection", "pageSize": "10"},
			`{"jobs":[` + jobReadResponse + `],"nextPageToken":"next"}`,
			[]string{"lakehouse", "jobs", "list", "--collection-id=collection"}},
		{"getLakehouseJobInstance", map[string]any{"jobInstanceId": "instance-1"}, jobInstanceResponse,
			jobInstanceArgs("get", "--job-instance-id=instance-1")},
		{"listLakehouseJobInstances", map[string]any{"jobId": "job-1", "pageSize": "10"}, jobInstancePage,
			jobInstanceArgs("list", "--job-id=job-1")},
	}
}
