package cli_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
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
					data, err := os.ReadFile(path)
					if err != nil || string(data) != test.body+"\n" || got.code != 0 || got.stdout != "" || got.stderr != "" {
						t.Fatalf("result=%#v file=%q err=%v", got, data, err)
					}
				})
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

func outputTestPath(t *testing.T, mode string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "result.json")
	if mode == "overwrite" {
		if err := os.WriteFile(path, []byte("previous result"), 0600); err != nil {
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
