package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const jobReadResponse = `{"id":"job-1","name":"Example","description":"Example job","collectionId":"collection","cloudEnvironmentId":"cloud-env","yamlConfig":"cmd: date\n","createdById":"user","createdAt":"2026-12-01T10:00:00Z","files":[{"path":"data.csv","aliases":["input"]}]}`

func TestLakehouseGetJob(t *testing.T) {
	options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusOK, jobReadResponse)
	result := execute(t.Context(), options, "lakehouse", "jobs", "get", "--job-id=job-1", "--format=json")
	if result.code != 0 || result.stdout != jobReadResponse+"\n" || result.stderr != "" {
		t.Fatalf("get result = %#v", result)
	}
}

func TestLakehouseGetUnknownJob(t *testing.T) {
	options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "unknown"}, http.StatusForbidden,
		`{"code":"PERMISSION_DENIED","message":"Permission denied","requestId":"request-1"}`)
	result := execute(t.Context(), options, "lakehouse", "jobs", "get", "--job-id=unknown", "--format=json")
	assertFailure(t, result, 1, "API_ERROR")
	failure := document(t, result.stderr)["error"].(map[string]any)
	if failure["httpStatus"] != float64(http.StatusForbidden) || failure["apiCode"] != "PERMISSION_DENIED" ||
		failure["apiMessage"] != "Permission denied" || failure["requestId"] != "request-1" {
		t.Fatalf("unexpected API error details: %#v", failure)
	}
}

func TestLakehouseListJobs(t *testing.T) {
	for _, tc := range []struct {
		name, response, output string
	}{
		{"with jobs", `{"jobs":[` + jobReadResponse + `]}`, `{"jobs":[` + jobReadResponse + `]}`},
		{"empty array", `{"jobs":[]}`, `{"jobs":[]}`},
		{"omitted jobs", `{}`, `{"jobs":[]}`},
		{"null jobs", `{"jobs":null}`, `{"jobs":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := mockJobRead(t, "listLakehouseJobs", map[string]any{"collectionId": "collection", "pageSize": float64(10)}, http.StatusOK, tc.response)
			result := execute(t.Context(), options, "lakehouse", "jobs", "list", "--collection-id=collection", "--format=json")
			if result.code != 0 || result.stdout != tc.output+"\n" || result.stderr != "" {
				t.Fatalf("list result = %#v, want %s", result, tc.output)
			}
		})
	}
}

func TestLakehouseListJobsPagination(t *testing.T) {
	const token = "next+/=="
	args := []string{"lakehouse", "jobs", "list", "--collection-id=collection", "--page-size=20"}
	options := mockJobRead(t, "listLakehouseJobs",
		map[string]any{"collectionId": "collection", "pageSize": float64(20)},
		http.StatusOK, `{"nextPageToken":"`+token+`"}`)
	first := execute(t.Context(), options, args...)
	if first.code != 0 || first.stdout != "{\n  \"jobs\": [],\n  \"nextPageToken\": \""+token+"\"\n}\n" || first.stderr != "" {
		t.Fatalf("first page = %#v", first)
	}

	next := document(t, first.stdout)["nextPageToken"].(string)
	options = mockJobRead(t, "listLakehouseJobs",
		map[string]any{"collectionId": "collection", "pageSize": float64(20), "pageToken": next},
		http.StatusOK, `{"jobs":[`+jobReadResponse+`],"nextPageToken":""}`)
	last := execute(t.Context(), options, append(args, "--page-token="+next, "--format=json")...)
	if last.code != 0 || last.stdout != `{"jobs":[`+jobReadResponse+"]}\n" || last.stderr != "" {
		t.Fatalf("last page = %#v", last)
	}
}

func TestLakehouseReadValidatesArgumentsBeforeAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing Job ID", []string{"get"}},
		{"blank Job ID", []string{"get", "--job-id= "}},
		{"long Job ID", []string{"get", "--job-id=" + strings.Repeat("x", 51)}},
		{"missing collection ID", []string{"list"}},
		{"negative page size", []string{"list", "--collection-id=collection", "--page-size=-1"}},
		{"zero page size", []string{"list", "--collection-id=collection", "--page-size=0"}},
		{"large page size", []string{"list", "--collection-id=collection", "--page-size=101"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := testOptions(map[string]string{"DATALENS_CONFIG_DIR": t.TempDir()})
			options.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected request %s", request.URL)
				return nil, nil
			})
			args := append([]string{"--format=json", "lakehouse", "jobs"}, tc.args...)
			assertFailure(t, execute(t.Context(), options, args...), 2, "INVALID_USAGE")
		})
	}
}

func mockJobRead(t *testing.T, action string, payload map[string]any, status int, body string) cli.Options {
	t.Helper()
	calls := 0
	t.Cleanup(func() {
		if calls != 1 {
			t.Errorf("%s calls = %d, want 1", action, calls)
		}
	})
	return mockJobOptions(t, "", nil, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.Path != "/rpc/"+action {
			t.Errorf("unexpected request path %s, want /rpc/%s", request.URL.Path, action)
		}
		assertJobAPIHeaders(t, request)
		assertJSONRequest(t, request, payload)
		return jobHTTPResponse(status, body), nil
	}))
}
