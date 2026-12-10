package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

const jobInstanceResponse = `{"id":"instance-1","jobId":"job-1","createdById":"user",` +
	`"createdAt":{"seconds":"1796119200","nanos":0},"jobParameters":null,` +
	`"state":{"status":"EXECUTING","statusDetails":"","startedAt":{"seconds":"1796119201"},"finishedAt":null,"actualCloudInstanceType":"c2-m8"},` +
	`"originalYamlConfig":"cmd: echo a && echo b > out\n","yamlConfig":"cmd: echo a && echo b > out\n","outputFiles":[],"outputFileErrors":[],"logFiles":[],` +
	`"diagnosticFiles":[{"fileDescriptor":{"path":"run.log","alias":""},"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",` +
	`"sizeBytes":"9007199254740993","compressionType":"NONE"}]}`

const jobInstancePage = `{"jobInstances":[` + jobInstanceResponse + `],"nextPageToken":""}`

func TestLakehouseGetJobInstance(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			options := mockJobInstanceRead(t, "getLakehouseJobInstance",
				map[string]any{"jobInstanceId": "instance-1"}, http.StatusOK, jobInstanceResponse)
			result := execute(t.Context(), options, jobInstanceArgs("get", "--job-instance-id=instance-1", "--format="+format)...)
			assertJobInstanceOutput(t, result, jobInstanceResponse, format)
		})
	}
}

func TestLakehouseGetJobInstancePreservesAdditionalFields(t *testing.T) {
	body := strings.TrimSuffix(jobInstanceResponse, "}") + `,"ID":"unrelated"}`
	options := mockJobInstanceRead(t, "getLakehouseJobInstance",
		map[string]any{"jobInstanceId": "instance-1"}, http.StatusOK, body)
	result := execute(t.Context(), options, jobInstanceArgs("get", "--job-instance-id=instance-1", "--format=json")...)
	assertJobInstanceOutput(t, result, body, "json")
}

func TestLakehouseListJobInstances(t *testing.T) {
	for _, test := range []struct {
		name, response, want, format string
	}{
		{"populated JSON", jobInstancePage, jobInstancePage, "json"},
		{"populated text", jobInstancePage, jobInstancePage, "text"},
		{"empty", `{"jobInstances":[],"nextPageToken":""}`, `{"jobInstances":[],"nextPageToken":""}`, "text"},
		{"omitted array", `{"nextPageToken":"next"}`, `{"jobInstances":[],"nextPageToken":"next"}`, "json"},
		{"similar token key", `{"jobInstances":[],"nextPageToken":"next","NEXTPAGETOKEN":""}`, `{"jobInstances":[],"nextPageToken":"next"}`, "json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := mockJobInstanceRead(t, "listLakehouseJobInstances",
				map[string]any{"jobId": "job-1", "pageSize": "10"}, http.StatusOK, test.response)
			result := execute(t.Context(), options, jobInstanceArgs("list", "--job-id=job-1", "--format="+test.format)...)
			assertJobInstanceOutput(t, result, test.want, test.format)
		})
	}
}

func TestLakehouseGetJobInstanceRejectsInvalidResponse(t *testing.T) {
	for _, test := range []struct {
		name, body string
	}{
		{"empty object", `{}`},
		{"wrong instance", strings.Replace(jobInstanceResponse, `"id":"instance-1"`, `"id":"instance-2"`, 1)},
		{"missing parent", `{"id":"instance-1"}`},
		{"invalid parent type", `{"id":"instance-1","jobId":42}`},
		{"shadowed ID", `{"id":"instance-2","jobId":"job-1","ID":"instance-1"}`},
		{"duplicate ID", `{"id":"instance-2","jobId":"job-1","id":"instance-1"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := mockJobInstanceRead(t, "getLakehouseJobInstance",
				map[string]any{"jobInstanceId": "instance-1"}, http.StatusOK, test.body)
			result := execute(t.Context(), options, jobInstanceArgs("get", "--job-instance-id=instance-1", "--format=json")...)
			assertFailure(t, result, 1, "API_INVALID_RESPONSE")
		})
	}
}

func TestLakehouseListJobInstancesRejectsInvalidPage(t *testing.T) {
	for _, test := range []struct {
		name, body string
	}{
		{"error envelope", `{"error":{"code":"DENIED"}}`},
		{"unrelated list", `{"jobs":[{"id":"job-1"}]}`},
		{"unrelated field with token", `{"jobs":[],"nextPageToken":""}`},
		{"missing token on populated page", `{"jobInstances":[` + jobInstanceResponse + `]}`},
		{"null token", `{"jobInstances":[],"nextPageToken":null}`},
		{"null array without continuation", `{"jobInstances":null,"nextPageToken":""}`},
		{"null array with continuation", `{"jobInstances":null,"nextPageToken":"continue"}`},
		{"nonstring token", `{"jobInstances":[],"nextPageToken":123}`},
		{"wrong token spelling", `{"jobInstances":[],"NEXTPAGETOKEN":""}`},
		{"wrong array spelling", `{"JOBINSTANCES":[],"nextPageToken":""}`},
		{"duplicate token", `{"jobInstances":[],"nextPageToken":"next","nextPageToken":""}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := mockJobInstanceRead(t, "listLakehouseJobInstances",
				map[string]any{"jobId": "job-1", "pageSize": "10"}, http.StatusOK, test.body)
			result := execute(t.Context(), options, jobInstanceArgs("list", "--job-id=job-1", "--format=json")...)
			assertFailure(t, result, 1, "API_INVALID_RESPONSE")
		})
	}
}

func TestLakehouseListJobInstancesRejectsInvalidItems(t *testing.T) {
	for _, test := range []struct {
		name, item string
	}{
		{"null", `null`},
		{"number", `42`},
		{"missing ID", `{"jobId":"job-1"}`},
		{"blank ID", `{"id":" ","jobId":"job-1"}`},
		{"invalid ID type", `{"id":42,"jobId":"job-1"}`},
		{"shadowed parent", `{"id":"instance-1","jobId":"job-2","JOBID":"job-1"}`},
		{"wrong parent", strings.Replace(jobInstanceResponse, `"jobId":"job-1"`, `"jobId":"job-2"`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := `{"jobInstances":[` + jobInstanceResponse + "," + test.item + `],"nextPageToken":"continue"}`
			options := mockJobInstanceRead(t, "listLakehouseJobInstances",
				map[string]any{"jobId": "job-1", "pageSize": "10"}, http.StatusOK, page)
			result := execute(t.Context(), options, jobInstanceArgs("list", "--job-id=job-1", "--format=json")...)
			assertFailure(t, result, 1, "API_INVALID_RESPONSE")
		})
	}
}

func TestLakehouseListJobInstancesContinuesAfterEmptyPage(t *testing.T) {
	const token = "next+/=="
	const emptyPage = `{"jobInstances":[],"nextPageToken":"` + token + `"}`
	args := jobInstanceArgs("list", "--job-id=job-1", "--page-size=020", "--format=json")
	options := mockJobInstanceRead(t, "listLakehouseJobInstances",
		map[string]any{"jobId": "job-1", "pageSize": "20"}, http.StatusOK, emptyPage)
	first := execute(t.Context(), options, args...)
	assertJobInstanceOutput(t, first, emptyPage, "json")

	next := document(t, first.stdout)["nextPageToken"].(string)
	options = mockJobInstanceRead(t, "listLakehouseJobInstances",
		map[string]any{"jobId": "job-1", "pageSize": "20", "pageToken": token}, http.StatusOK, jobInstancePage)
	last := execute(t.Context(), options, append(args, "--page-token="+next)...)
	assertJobInstanceOutput(t, last, jobInstancePage, "json")
}

func TestLakehouseJobInstanceReadValidatesBeforeOpeningProfile(t *testing.T) {
	longID := strings.Repeat("x", 51)
	for _, test := range []struct {
		name string
		args []string
	}{
		{"get missing ID", []string{"get"}},
		{"get blank ID", []string{"get", "--job-instance-id= \t"}},
		{"get BOM ID", []string{"get", "--job-instance-id=\ufeff"}},
		{"get long ID", []string{"get", "--job-instance-id=" + longID}},
		{"get positional ID", []string{"get", "instance-1"}},
		{"list missing ID", []string{"list"}},
		{"list blank ID", []string{"list", "--job-id= "}},
		{"list BOM and space ID", []string{"list", "--job-id=\t\ufeff "}},
		{"list long ID", []string{"list", "--job-id=" + longID}},
		{"list positional ID", []string{"list", "job-1"}},
		{"list negative size", []string{"list", "--job-id=job-1", "--page-size=-1"}},
		{"list zero size", []string{"list", "--job-id=job-1", "--page-size=0"}},
		{"list oversized page", []string{"list", "--job-id=job-1", "--page-size=101"}},
		{"list overflowing size", []string{"list", "--job-id=job-1", "--page-size=4294967297"}},
		{"list nonnumeric size", []string{"list", "--job-id=job-1", "--page-size=large"}},
		{"list unsupported filter", []string{"list", "--job-id=job-1", "--status=SUCCESS"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := testOptions(nil)
			options.UserConfigDir = func() (string, error) {
				t.Fatal("opened profile before validating arguments")
				return "", nil
			}
			options.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			})
			args := append(jobInstanceArgs("--format=json"), test.args...)
			assertFailure(t, execute(t.Context(), options, args...), 2, "INVALID_USAGE")
		})
	}
}

func TestLakehouseListJobInstancesAcceptsIDWithNextLineCharacter(t *testing.T) {
	const jobID = "\u0085"
	const emptyPage = `{"jobInstances":[],"nextPageToken":""}`
	options := mockJobInstanceRead(t, "listLakehouseJobInstances",
		map[string]any{"jobId": jobID, "pageSize": "10"}, http.StatusOK, emptyPage)
	result := execute(t.Context(), options, jobInstanceArgs("list", "--job-id="+jobID, "--format=json")...)
	assertJobInstanceOutput(t, result, emptyPage, "json")
}

func TestLakehouseJobInstanceReadReportsHTTPErrors(t *testing.T) {
	t.Run("unknown instance", func(t *testing.T) {
		options := mockJobInstanceRead(t, "getLakehouseJobInstance",
			map[string]any{"jobInstanceId": "unknown"}, http.StatusForbidden,
			`{"code":"GATEWAY_REQUEST_ERROR","message":"Permission denied","requestId":"request-1"}`)
		result := execute(t.Context(), options, jobInstanceArgs("get", "--job-instance-id=unknown", "--format=json")...)
		assertJobReadAPIError(t, result, http.StatusForbidden, "GATEWAY_REQUEST_ERROR", "Permission denied")
	})
	t.Run("invalid continuation token", func(t *testing.T) {
		options := mockJobInstanceRead(t, "listLakehouseJobInstances",
			map[string]any{"jobId": "job-1", "pageSize": "10", "pageToken": "bad-token"}, http.StatusBadRequest,
			`{"code":"GATEWAY_REQUEST_ERROR","message":"page_token is invalid","requestId":"request-1"}`)
		result := execute(t.Context(), options, jobInstanceArgs("list", "--job-id=job-1", "--page-token=bad-token", "--format=json")...)
		assertJobReadAPIError(t, result, http.StatusBadRequest, "GATEWAY_REQUEST_ERROR", "page_token is invalid")
	})
}

func TestLakehouseJobInstanceReadStopsOnTimeoutOrCancellation(t *testing.T) {
	const timeout = time.Second
	for _, command := range [][]string{{"get", "--job-instance-id=instance-1"}, {"list", "--job-id=job-1"}} {
		for _, test := range []struct {
			name, code string
			cancel     bool
			exit       int
		}{
			{"timeout", "TIMEOUT", false, 1},
			{"cancellation", "INTERRUPTED", true, 130},
		} {
			t.Run(command[0]+"/"+test.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					calls := 0
					options := mockJobOptions(t, "", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
						calls++
						deadline, ok := r.Context().Deadline()
						if !ok || time.Until(deadline) != timeout {
							t.Errorf("request deadline = %v (set: %t), want %s from now", deadline, ok, timeout)
						}
						if test.cancel {
							cancel()
						}
						<-r.Context().Done()
						return nil, r.Context().Err()
					}))
					args := append(jobInstanceArgs("--timeout="+timeout.String(), "--format=json"), command...)
					assertFailure(t, execute(ctx, options, args...), test.exit, test.code)
					if calls != 1 {
						t.Errorf("HTTP calls = %d, want 1", calls)
					}
				})
			})
		}
	}
}

func jobInstanceArgs(args ...string) []string {
	return append([]string{"lakehouse", "jobs", "instances"}, args...)
}

func mockJobInstanceRead(t *testing.T, action string, payload map[string]any, status int, body string) cli.Options {
	t.Helper()
	options := mockJobRead(t, action, payload, status, body)
	transport := options.Transport
	options.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.RawQuery != "" || r.Header.Get("Idempotency-Key") != "" ||
			r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
			t.Error("expected a JSON RPC request without query parameters or an idempotency key")
		}
		return transport.RoundTrip(r)
	})
	return options
}

func assertJobInstanceOutput(t *testing.T, result execution, body, format string) {
	t.Helper()
	if format == "text" {
		var indented bytes.Buffer
		if err := json.Indent(&indented, []byte(body), "", "  "); err != nil {
			t.Fatal(err)
		}
		body = indented.String()
	}
	if result.code != 0 || result.stdout != body+"\n" || result.stderr != "" {
		t.Fatalf("result = %#v, want %s", result, body)
	}
}
