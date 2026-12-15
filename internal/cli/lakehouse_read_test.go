package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const jobReadResponse = `{"id":"job-1","name":"Example","description":"Example job","collectionId":"collection","cloudEnvironmentId":"cloud-env","yamlConfig":"cmd: echo a && echo b > out\n","createdById":"user","createdAt":{"seconds":"1796119200","nanos":0},"files":[{"fileDescriptor":{"path":"data.csv","alias":"input"},` +
	`"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","sizeBytes":"42","compressionType":"NONE"}]}`

func TestLakehouseGetJob(t *testing.T) {
	options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "job-1"}, http.StatusOK, jobReadResponse)
	result := execute(t.Context(), options, "lakehouse", "jobs", "get", "--job-id=job-1", "--format=json")
	if result.code != 0 || result.stdout != jobReadResponse+"\n" || result.stderr != "" {
		t.Fatalf("get result = %#v", result)
	}
}

func TestLakehouseGetJobAcceptsIDWithNextLineCharacter(t *testing.T) {
	const id = "\u0085"
	const response = `{"id":"\u0085"}`
	options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": id}, http.StatusOK, response)
	result := execute(t.Context(), options, "lakehouse", "jobs", "get", "--job-id="+id, "--format=json")
	if result.code != 0 || result.stdout != response+"\n" || result.stderr != "" {
		t.Fatalf("get result = %#v", result)
	}
}

func TestLakehouseGetUnknownJob(t *testing.T) {
	options := mockJobRead(t, "getLakehouseJob", map[string]any{"jobId": "unknown"}, http.StatusForbidden,
		`{"code":"PERMISSION_DENIED","message":"Permission denied","requestId":"request-1"}`)
	result := execute(t.Context(), options, "lakehouse", "jobs", "get", "--job-id=unknown", "--format=json")
	assertJobReadAPIError(t, result, http.StatusForbidden, "PERMISSION_DENIED", "Permission denied")
}

func TestLakehouseListJobs(t *testing.T) {
	for _, tc := range []struct {
		name, response, output string
	}{
		{"with jobs", `{"jobs":[` + jobReadResponse + `],"nextPageToken":""}`, `{"jobs":[` + jobReadResponse + `],"nextPageToken":""}`},
		{"empty array", `{"jobs":[],"nextPageToken":""}`, `{"jobs":[],"nextPageToken":""}`},
		{"omitted jobs", `{}`, `{"jobs":[],"nextPageToken":""}`},
		{"null jobs", `{"jobs":null}`, `{"jobs":[],"nextPageToken":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := mockJobRead(t, "listLakehouseJobs", map[string]any{"collectionId": "collection", "pageSize": "10"}, http.StatusOK, tc.response)
			result := execute(t.Context(), options, "lakehouse", "jobs", "list", "--collection-id=collection", "--format=json")
			if result.code != 0 || result.stdout != tc.output+"\n" || result.stderr != "" {
				t.Fatalf("list result = %#v, want %s", result, tc.output)
			}
		})
	}
}

func TestLakehouseListJobsParsesPageSizeAsDecimal(t *testing.T) {
	const emptyPage = `{"jobs":[],"nextPageToken":""}`
	for _, tc := range []struct {
		input, pageSize string
	}{
		{"010", "10"},
		{"08", "8"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			options := mockJobRead(t, "listLakehouseJobs",
				map[string]any{"collectionId": "collection", "pageSize": tc.pageSize}, http.StatusOK, emptyPage)
			result := execute(t.Context(), options, "lakehouse", "jobs", "list",
				"--collection-id=collection", "--page-size="+tc.input, "--format=json")
			if result.code != 0 || result.stdout != emptyPage+"\n" || result.stderr != "" {
				t.Fatalf("list result = %#v", result)
			}
		})
	}
}

func TestLakehouseListJobsPagination(t *testing.T) {
	const token = "next+/=="
	args := []string{"lakehouse", "jobs", "list", "--collection-id=collection", "--page-size=20"}
	options := mockJobRead(t, "listLakehouseJobs",
		map[string]any{"collectionId": "collection", "pageSize": "20"},
		http.StatusOK, `{"jobs":[],"nextPageToken":"`+token+`"}`)
	first := execute(t.Context(), options, append(args, "--format=text")...)
	if first.code != 0 || first.stdout != "{\n  \"jobs\": [],\n  \"nextPageToken\": \""+token+"\"\n}\n" || first.stderr != "" {
		t.Fatalf("first page = %#v", first)
	}

	next := document(t, first.stdout)["nextPageToken"].(string)
	options = mockJobRead(t, "listLakehouseJobs",
		map[string]any{"collectionId": "collection", "pageSize": "20", "pageToken": next},
		http.StatusOK, `{"jobs":[`+jobReadResponse+`],"nextPageToken":""}`)
	last := execute(t.Context(), options, append(args, "--page-token="+next, "--format=json")...)
	if last.code != 0 || last.stdout != `{"jobs":[`+jobReadResponse+`],"nextPageToken":""}`+"\n" || last.stderr != "" {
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
		{"BOM Job ID", []string{"get", "--job-id=\ufeff"}},
		{"long Job ID", []string{"get", "--job-id=" + strings.Repeat("x", 51)}},
		{"missing collection ID", []string{"list"}},
		{"negative page size", []string{"list", "--collection-id=collection", "--page-size=-1"}},
		{"zero page size", []string{"list", "--collection-id=collection", "--page-size=0"}},
		{"large page size", []string{"list", "--collection-id=collection", "--page-size=101"}},
		{"page size overflows 32-bit int", []string{"list", "--collection-id=collection", "--page-size=4294967297"}},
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

func assertJobReadAPIError(t *testing.T, result execution, status int, code, message string) {
	t.Helper()
	assertFailure(t, result, 1, "API_ERROR")
	failure := document(t, result.stderr)["error"].(map[string]any)
	if failure["httpStatus"] != float64(status) || failure["apiCode"] != code ||
		failure["apiMessage"] != message || failure["requestId"] != "request-1" {
		t.Fatalf("unexpected API error details: %#v", failure)
	}
}
