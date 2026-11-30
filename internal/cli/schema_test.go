package cli_test

import (
	_ "embed"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

//go:embed testdata/cloud-api.json
var cloudSpec string

//go:embed testdata/team-api.json
var teamSpec string

func serveSchema(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/3/json/") || req.Header.Get("Authorization") != "" || req.Header.Get("x-dl-org-id") != "" {
		return nil, errors.New("unexpected API schema request")
	}
	switch req.URL.Host {
	case "api.datalens.tech":
		return schemaResponse(cloudSpec), nil
	case "api.datalens.yandex.net":
		return schemaResponse(teamSpec), nil
	}
	return schemaResponse(strings.Replace(cloudSpec, "specified common object", "specified shared entry", 1)), nil
}

func schemaResponse(data string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data))}
}

func TestSchemaUpdateRecoversProfileAndPreservesWorkingCopy(t *testing.T) {
	env := map[string]string{
		"DATALENS_CONFIG_DIR": filepath.Join(t.TempDir(), "config"),
		"DATALENS_ORG_ID":     "org",
		"DATALENS_TOKEN":      "test-token",
	}
	options := testOptions(env)
	schemaStatus := http.StatusServiceUnavailable
	spec := cloudSpec
	var paths []string
	options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		switch req.Method {
		case http.MethodGet:
			if req.URL.String() != "https://api.datalens.tech/3/json/" || req.Header.Get("Authorization") != "" {
				t.Fatalf("unexpected schema request: %s", req.URL)
			}
			resp := schemaResponse(spec)
			resp.StatusCode = schemaStatus
			return resp, nil
		case http.MethodPost:
			if req.URL.Host != "api.datalens.tech" || req.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatalf("unexpected RPC request: %s", req.URL)
			}
			return schemaResponse(`{"ok":true}`), nil
		default:
			t.Fatalf("unexpected method %s", req.Method)
			return nil, nil
		}
	})
	run := func(args ...string) execution {
		t.Helper()
		return execute(t.Context(), options, append(args, "--format=json")...)
	}
	created := run("profiles", "create", "work", "--installation-type=cloud")
	if created.code != 0 || created.stderr != "" {
		t.Fatalf("profile was not saved after the failed download: %#v", created)
	}
	warning, _ := document(t, created.stdout)["schemaWarning"].(string)
	if !strings.Contains(warning, "datalens schema update --profile=work") || !strings.Contains(warning, "503") {
		t.Fatalf("missing recovery instructions: %q", warning)
	}
	assertFailure(t, run("rpc", "getWorkbook"), 2, "SCHEMA_UNAVAILABLE")
	if r := run("tenant", "settings", "show", "--profile=work"); r.code != 0 || r.stdout != "{\"ok\":true}\n" {
		t.Fatalf("tenant settings without a schema: %#v", r)
	}
	assertFailure(t, run("rpc", "getWorkbook", "--help"), 2, "SCHEMA_UNAVAILABLE")
	assertFailure(t, run("schema", "show", "getWorkbook"), 2, "SCHEMA_UNAVAILABLE")
	if r := run("rpc", "getWorkbook", `{"workbookId":"id"}`, "--no-validate"); r.code != 0 || r.stdout != "{\"ok\":true}\n" {
		t.Fatalf("explicit validation bypass failed: %#v", r)
	}
	assertFailure(t, run("rpc", "getWorkbook", "[]", "--no-validate"), 2, "INVALID_USAGE")
	schemaStatus = http.StatusOK
	if r := run("schema", "update", "--profile=work"); r.code != 0 || document(t, r.stdout)["name"] != "work" {
		t.Fatalf("schema update: %#v", r)
	}
	assertFailure(t, run("rpc", "getWorkbook"), 2, "INVALID_USAGE")
	read := func() string {
		t.Helper()
		r := run("schema", "show", "getWorkbook")
		if r.code != 0 {
			t.Fatalf("read schema: %#v", r)
		}
		return r.stdout
	}
	original := read()
	if !strings.Contains(original, "workbookId") {
		t.Fatal(original)
	}
	spec = `{"openapi":"3.1.0","info":{"version":"3"},"paths":{
		"/rpc/getWorkbook":{"post":{"requestBody":{"content":{"application/json":{"schema":{
			"type":"object","properties":{"bookId":{"type":"string"}},"required":["bookId"]
		}}}}}},
		"/rpc/checkName":{"post":{"requestBody":{"content":{"application/json":{"schema":{
			"type":"object","properties":{"name":{"type":"string","pattern":"^(?!x)"}}
		}}}}}}
	}}`
	if r := run("schema", "update"); r.code != 0 {
		t.Fatalf("refresh: %#v", r)
	}
	refreshed := read()
	if refreshed == original || !strings.Contains(refreshed, "bookId") {
		t.Fatal(refreshed)
	}
	if r := run("rpc", "getWorkbook", "--help"); r.code != 0 || !strings.Contains(r.stdout, "Required: bookId") {
		t.Fatalf("help after partial schema update: %#v", r)
	}
	invalid := run("rpc", "getWorkbook", "--profile=work")
	assertFailure(t, invalid, 2, "INVALID_USAGE")
	if !strings.Contains(invalid.stderr, "bookId") || !strings.Contains(invalid.stderr, "--profile=work") {
		t.Fatal(invalid.stderr)
	}
	assertFailure(t, run("schema", "show", "checkName"), 2, "RPC_ACTION_UNDOCUMENTED")
	if r := run("rpc", "checkName", `{"name":"example"}`); r.code != 0 || r.stdout != "{\"ok\":true}\n" {
		t.Fatalf("RPC with an unsupported schema: %#v", r)
	}
	spec = `{"openapi":"3.1.0","info":{"version":"4"},"paths":{}}`
	assertFailure(t, run("schema", "update"), 1, "SCHEMA_UPDATE_FAILED")
	const download = "/3/json/"
	wantPaths := []string{download, download, download, "/rpc/getTenantDetails", download, "/rpc/getWorkbook", download, download, "/rpc/checkName", download}
	if read() != refreshed || !slices.Equal(paths, wantPaths) {
		t.Fatalf("last cached schema was lost or commands made unexpected network calls: %v", paths)
	}
}

func TestRPCRefreshesStaleSchemaForSelectedProfile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	options := testOptions(map[string]string{"DATALENS_CONFIG_DIR": dir, "DATALENS_TOKEN": "token"})
	createCloudProfile(t, options)
	if r := execute(t.Context(), options, "profiles", "create", "work", "--installation-type=on-premises", "--endpoint=https://bi.example/work"); r.code != 0 {
		t.Fatal(r)
	}
	files, err := filepath.Glob(filepath.Join(dir, "schema-on-premises-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one on-premises cache file, got %v (%v)", files, err)
	}
	stale := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(files[0], stale, stale); err != nil {
		t.Fatal(err)
	}
	var methods []string
	status := http.StatusServiceUnavailable
	options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		methods = append(methods, req.Method)
		switch req.Method {
		case http.MethodGet:
			if req.URL.String() != "https://bi.example/work/api/docs/swagger/3/json/" || req.Header.Get("Authorization") != "" {
				t.Errorf("unexpected schema request: %s", req.URL)
			}
			res := schemaResponse(strings.ReplaceAll(cloudSpec, "workbookId", "newBookId"))
			res.StatusCode = status
			return res, nil
		case http.MethodPost:
			if req.URL.String() != "https://bi.example/work/api/rpc/getWorkbook" {
				t.Errorf("unexpected RPC request: %s", req.URL)
			}
			return schemaResponse(`{"ok":true}`), nil
		default:
			return nil, errors.New("unexpected request method")
		}
	})
	run := func(args ...string) execution {
		return execute(t.Context(), options, append(args, "--profile=work", "--format=json")...)
	}
	for _, args := range [][]string{{"rpc", "getWorkbook", "--help"}, {"schema", "show", "getWorkbook"}} {
		if r := run(args...); r.code != 0 || !strings.Contains(r.stdout, "workbookId") || len(methods) != 0 {
			t.Fatalf("offline lookup %v: %#v, requests %v", args, r, methods)
		}
	}
	invalid := run("rpc", "getWorkbook", `{"newBookId":"new"}`)
	assertFailure(t, invalid, 2, "INVALID_USAGE")
	if !strings.Contains(invalid.stderr, "workbookId") || !slices.Equal(methods, []string{"GET"}) {
		t.Fatalf("failed refresh should validate against the cached schema: %#v, requests %v", invalid, methods)
	}
	for _, tc := range []struct {
		status  int
		args    string
		methods []string
	}{
		{http.StatusServiceUnavailable, `{"workbookId":"old"}`, []string{"GET", "POST"}},
		{http.StatusOK, `{"newBookId":"new"}`, []string{"GET", "POST"}},
		{http.StatusOK, `{"newBookId":"fresh"}`, []string{"POST"}},
	} {
		status = tc.status
		methods = nil
		r := run("rpc", "getWorkbook", tc.args)
		if r.code != 0 || r.stderr != "" || r.stdout != "{\"ok\":true}\n" || !slices.Equal(methods, tc.methods) {
			t.Fatalf("%s: %#v, requests %v (want %v)", tc.args, r, methods, tc.methods)
		}
	}
}

func TestOnPremisesProfileDownloadsSchemaAtCreationAndUpdate(t *testing.T) {
	for _, installation := range []string{"on-premises", "stackland"} {
		t.Run(installation, func(t *testing.T) {
			options := testOptions(map[string]string{"DATALENS_CONFIG_DIR": filepath.Join(t.TempDir(), "config")})
			downloads := 0
			options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://example.com/site/api/docs/swagger/3/json/" || req.Method != http.MethodGet || req.Header.Get("Authorization") != "" || req.Header.Get("x-dl-org-id") != "" {
					t.Fatalf("unexpected schema request: %s %s %v", req.Method, req.URL, req.Header)
				}
				downloads++
				return schemaResponse(strings.ReplaceAll(cloudSpec, "workbookId", "customBookId")), nil
			})
			run := func(args ...string) execution {
				t.Helper()
				return execute(t.Context(), options, args...)
			}
			if r := run("profiles", "create", "work", "--installation-type="+installation, "--endpoint=https://example.com/site"); r.code != 0 || strings.Contains(r.stdout, "retry") || downloads != 1 {
				t.Fatalf("create: %#v, downloads %d", r, downloads)
			}
			if r := run("schema", "update", "--profile=work"); r.code != 0 || downloads != 2 {
				t.Fatalf("update: %#v, downloads %d", r, downloads)
			}
			options.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("offline commands contacted the server")
				return nil, nil
			})
			if r := run("rpc", "getWorkbook", "--help"); r.code != 0 || !strings.Contains(r.stdout, "Required: customBookId") {
				t.Fatalf("offline help: %#v", r)
			}
			schema := run("schema", "show", "getWorkbook")
			if schema.code != 0 || !strings.Contains(schema.stdout, "customBookId") {
				t.Fatalf("offline schema: %#v", schema)
			}
			invalid := run("rpc", "getWorkbook", "--profile=work", "--format=json")
			assertFailure(t, invalid, 2, "INVALID_USAGE")
			if !strings.Contains(invalid.stderr, "customBookId") || !strings.Contains(invalid.stderr, "--profile=work") {
				t.Fatalf("validation used a different schema: %s", invalid.stderr)
			}
		})
	}
}

var windowsInstallConfig = flag.String("windows-install-config", "", "fixture directory containing the installed CLI's smoke profile")

func TestRefreshInstalledProfileSchema(t *testing.T) {
	if *windowsInstallConfig == "" {
		t.Skip("run by the Windows installer test")
	}
	options := testOptions(map[string]string{"DATALENS_CONFIG_DIR": *windowsInstallConfig})
	requests := 0
	options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != "https://127.0.0.1:1/api/docs/swagger/3/json/" {
			t.Fatalf("unexpected installer test endpoint: %s", req.URL)
		}
		return serveSchema(req)
	})
	if r := execute(t.Context(), options, "schema", "update", "--profile=smoke"); r.code != 0 || requests != 1 {
		t.Fatalf("smoke schema download: %#v, requests %d", r, requests)
	}
}
