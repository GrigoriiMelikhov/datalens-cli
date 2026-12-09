package schemacache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/config"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const spec = `{"openapi":"3.1.0","info":{"title":"API","version":"3"},"paths":{"/rpc/testAction":{"post":{"description":"Test action","responses":{}}}}}`

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func currentPath(t *testing.T, loc schemaLocation) string {
	t.Helper()
	path, err := loc.selectedPath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNeedsUpdate(t *testing.T) {
	dir := t.TempDir()
	profile := config.Profile{Installation: "cloud", APIEndpoint: "https://api.example/"}
	if !NeedsUpdate(dir, profile) {
		t.Fatal("missing cache should be refreshed")
	}
	loc, err := location(dir, profile)
	if err != nil {
		t.Fatal(err)
	}
	path := currentPath(t, loc)
	if err := os.WriteFile(path, []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	sameEndpoint := config.Profile{Installation: "cloud", APIEndpoint: "https://api.example"}
	if NeedsUpdate(dir, sameEndpoint) {
		t.Fatal("new cache should be fresh")
	}
	other := config.Profile{Installation: "cloud", APIEndpoint: "https://other.example"}
	if !NeedsUpdate(dir, other) {
		t.Fatal("another endpoint needs its own cache")
	}
	synctest.Test(t, func(t *testing.T) {
		cutoff := time.Now().Add(-24 * time.Hour)
		if err := os.Chtimes(path, cutoff, cutoff); err != nil {
			t.Fatal(err)
		}
		if NeedsUpdate(dir, sameEndpoint) {
			t.Fatal("the same endpoint's cache is still fresh at exactly 24 hours")
		}
		time.Sleep(time.Nanosecond)
		if !NeedsUpdate(dir, sameEndpoint) {
			t.Fatal("cache older than 24 hours should be refreshed")
		}
	})
}

func TestUpdateAndLoad(t *testing.T) {
	dir := t.TempDir()
	for _, installation := range []string{"cloud", "yateam", "on-premises", "stackland"} {
		profile := config.Profile{Installation: installation, Endpoint: "https://ui.example", APIEndpoint: "https://schemas.example:443/prefix/"}
		if _, err := Load(dir, profile); err == nil {
			t.Fatal("unexpected schema before update for", installation)
		}
		err := Update(t.Context(), dir, profile, roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://schemas.example/prefix/3/json/" || r.Method != http.MethodGet ||
				r.Header.Get("Authorization") != "" || r.Header.Get("X-Dl-Org-Id") != "" || r.Header.Get("X-Dl-Api-Version") != "3" {
				t.Fatalf("unexpected schema request: %s %s %v", r.Method, r.URL, r.Header)
			}
			return response(200, spec), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		profile.APIEndpoint = "https://schemas.example/prefix"
		catalog, err := Load(dir, profile)
		if err != nil || catalog.Actions["testAction"].Description != "Test action" {
			t.Fatalf("load %s schema: %v", installation, err)
		}
		loc, err := location(dir, profile)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(currentPath(t, loc)); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatal("expected private cache file", err)
		}
		profile.APIEndpoint = "https://schemas.example/other"
		if _, err := Load(dir, profile); err == nil {
			t.Fatal("reused schema for a different API endpoint")
		}
	}
}

func TestOnPremisesSchemaRoutes(t *testing.T) {
	dir := t.TempDir()
	for _, installation := range []string{"on-premises", "stackland"} {
		t.Run(installation, func(t *testing.T) {
			profile := config.Profile{Installation: installation, Endpoint: "https://ui.example/datalens/"}
			if installation == "stackland" {
				profile.OrganizationID = "org"
			}
			const mounted = "https://ui.example/datalens/api"
			err := Update(t.Context(), dir, profile, roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != mounted+"/docs/swagger/3/json/" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Dl-Org-Id") != "" {
					t.Fatalf("unexpected schema request: %s %v", r.URL, r.Header)
				}
				return response(http.StatusOK, spec), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			profile.APIEndpoint = mounted
			if _, err := Load(dir, profile); err != nil {
				t.Fatalf("explicit UI-mounted endpoint: %v", err)
			}
			profile.Endpoint = "https://another-ui.example"
			if _, err := Load(dir, profile); err == nil {
				t.Fatal("reused UI-mounted schema for a dedicated API endpoint")
			}
			loc, err := location(dir, profile)
			if err != nil || !slices.Equal(loc.sources, []string{mounted + "/3/json/", mounted + "/docs/swagger/3/json/"}) {
				t.Fatalf("dedicated API: %q, %v", loc.sources, err)
			}
		})
	}
}

func TestExplicitUIRootSchemaFallback(t *testing.T) {
	const ui = "https://ui.example/site"
	profile := config.Profile{Installation: "on-premises", Endpoint: ui, APIEndpoint: ui}
	want := []string{ui + "/3/json/", ui + "/docs/swagger/3/json/", ui + "/api/docs/swagger/3/json/"}
	var got []string
	err := Update(t.Context(), t.TempDir(), profile, roundTrip(func(req *http.Request) (*http.Response, error) {
		got = append(got, req.URL.String())
		if req.URL.String() == want[2] {
			return response(http.StatusOK, spec), nil
		}
		return response(http.StatusNotFound, ""), nil
	}))
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("schema requests %q, %v; want %q", got, err, want)
	}
}

func TestUIRootSharesLastSuccessfulSchemaSource(t *testing.T) {
	const api = "https://api.example/site"
	dir := t.TempDir()
	dedicated := config.Profile{Installation: "on-premises", Endpoint: "https://ui.example", APIEndpoint: api}
	sameRoot := config.Profile{Installation: "on-premises", Endpoint: api, APIEndpoint: api}
	defaultRoot := config.Profile{Installation: "on-premises", Endpoint: api}
	update := func(p config.Profile, route, description string) error {
		return Update(t.Context(), dir, p, roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != api+route {
				return response(http.StatusNotFound, ""), nil
			}
			return response(http.StatusOK, strings.Replace(spec, "Test action", description, 1)), nil
		}))
	}
	schema := func(p config.Profile, want string) {
		t.Helper()
		got, err := Load(dir, p)
		if err != nil || got.Actions["testAction"].Description != want {
			t.Errorf("schema for UI %s, API %s: got %v, %v; want %s", p.Endpoint, p.APIEndpoint, got, err, want)
		}
	}
	if err := update(defaultRoot, "/api/docs/swagger/3/json/", "initial mounted"); err != nil {
		t.Fatal(err)
	}
	if !NeedsUpdate(dir, sameRoot) {
		t.Fatal("a same-root override must discover its source before using the mounted schema")
	}
	if err := update(dedicated, "/3/json/", "direct"); err != nil {
		t.Fatal(err)
	}
	schema(sameRoot, "direct")
	if err := update(sameRoot, "/docs/swagger/3/json/", "shared"); err != nil {
		t.Fatal(err)
	}
	schema(dedicated, "shared")
	if err := update(sameRoot, "/api/docs/swagger/3/json/", "mounted"); err != nil {
		t.Fatal(err)
	}
	schema(sameRoot, "mounted")
	schema(defaultRoot, "mounted")
	schema(dedicated, "shared")
	loc, err := location(dir, sameRoot)
	if err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(currentPath(t, loc), stale, stale); err != nil {
		t.Fatal(err)
	}
	if !NeedsUpdate(dir, sameRoot) || NeedsUpdate(dir, dedicated) {
		t.Fatal("UI-mounted and direct schemas should have independent refresh times")
	}
	if err := update(dedicated, "/3/json/", "refreshed direct"); err != nil {
		t.Fatal(err)
	}
	schema(sameRoot, "mounted")
	if err := update(sameRoot, "/missing", ""); err == nil {
		t.Fatal("expected update to fail")
	}
	schema(sameRoot, "mounted")
	if err := update(sameRoot, "/3/json/", "restored"); err != nil {
		t.Fatal(err)
	}
	schema(sameRoot, "restored")
	schema(dedicated, "restored")
	schema(defaultRoot, "mounted")
}

func TestUpgradeWithLockedMountedSelector(t *testing.T) {
	const api = "https://api.example/site"
	dir := t.TempDir()
	dedicated := config.Profile{Installation: "on-premises", Endpoint: "https://ui.example", APIEndpoint: api}
	sameRoot := config.Profile{Installation: "on-premises", Endpoint: api, APIEndpoint: api}
	mounted := config.Profile{Installation: "on-premises", Endpoint: api}
	loc, err := location(dir, sameRoot)
	if err != nil {
		t.Fatal(err)
	}
	for path, description := range map[string]string{loc.directPath: "old direct", loc.mountedPath: "mounted"} {
		data := `{"actions":{"testAction":{"description":"` + description + `"}}}`
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	marker := loc.directPath + ".mounted"
	if err := os.Mkdir(marker, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marker, "occupied"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(directWant, sameRootWant string) {
		t.Helper()
		for _, tc := range []struct {
			profile config.Profile
			want    string
		}{{dedicated, directWant}, {sameRoot, sameRootWant}, {mounted, "mounted"}} {
			got, err := Load(dir, tc.profile)
			if err != nil || got.Actions["testAction"].Description != tc.want {
				t.Errorf("schema for %s with API %s: got %v, %v; want %s", tc.profile.Endpoint, tc.profile.APIEndpoint, got, err, tc.want)
			}
		}
	}
	check("old direct", "mounted")
	if err := loc.commit(t.Context(), filepath.Join(dir, "missing-staged-file"), loc.sources[0]); err == nil {
		t.Fatal("expected failed publication")
	}
	check("old direct", "mounted")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	staged := filepath.Join(dir, ".schema-cancelled")
	if err := os.WriteFile(staged, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loc.commit(ctx, staged, loc.sources[0]); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled publication: %v", err)
	}
	check("old direct", "mounted")
	err = Update(t.Context(), dir, sameRoot, roundTrip(func(req *http.Request) (*http.Response, error) {
		return response(http.StatusOK, strings.Replace(spec, "Test action", "new direct", 1)), nil
	}))
	if err != nil {
		check("old direct", "mounted")
		t.Fatal(err)
	}
	check("new direct", "new direct")
}

func TestReadSelectedRetriesSupersededGeneration(t *testing.T) {
	base := filepath.Join(t.TempDir(), "schema")
	loc := schemaLocation{directPath: base + ".json", versioned: true}
	original := base + ".0000000000000001-original.shared.json"
	replacement := base + ".0000000000000002-replacement.shared.json"
	if err := os.WriteFile(original, nil, 0600); err != nil {
		t.Fatal(err)
	}

	got, err := readSelected(loc, func(path string) (string, error) {
		if path != original {
			return path, nil
		}
		if err := os.WriteFile(replacement, nil, 0600); err != nil {
			t.Fatal(err)
		}
		return "", &os.PathError{Op: "open", Path: original, Err: os.ErrPermission}
	})
	if err != nil || got != replacement {
		t.Fatalf("read selected schema: got %q, %v; want %q", got, err, replacement)
	}
}

func TestConcurrentSchemaPublication(t *testing.T) {
	const api = "https://api.example/site"
	dir := t.TempDir()
	sameRoot := config.Profile{Installation: "on-premises", Endpoint: api, APIEndpoint: api}
	dedicated := config.Profile{Installation: "on-premises", Endpoint: "https://ui.example", APIEndpoint: api}
	defaultRoot := config.Profile{Installation: "on-premises", Endpoint: api}
	refresh := func(p config.Profile, mounted bool) error {
		return Update(t.Context(), dir, p, roundTrip(func(req *http.Request) (*http.Response, error) {
			label := "direct"
			if mounted {
				label = "mounted"
				if req.URL.Path != "/site/api/docs/swagger/3/json/" {
					return response(http.StatusNotFound, ""), nil
				}
			}
			return response(http.StatusOK, strings.Replace(spec, "Test action", label, 1)), nil
		}))
	}
	for _, sameRootMounted := range []bool{false, true} {
		if err := refresh(sameRoot, sameRootMounted); err != nil {
			t.Fatal(err)
		}
	}
	var workers sync.WaitGroup
	for i := range 4 {
		workers.Go(func() {
			for range 12 {
				if err := refresh(sameRoot, i%2 == 0); err != nil {
					t.Error(err)
					return
				}
				for _, tc := range []struct {
					p    config.Profile
					want string
				}{{dedicated, "direct"}, {defaultRoot, "mounted"}} {
					if NeedsUpdate(dir, tc.p) {
						t.Errorf("fresh %s schema marked stale during publication", tc.want)
						return
					}
					catalog, err := Load(dir, tc.p)
					if err != nil || catalog.Actions["testAction"].Description != tc.want {
						t.Errorf("expected %s schema during publication, got %v, %v", tc.want, catalog, err)
						return
					}
				}
			}
		})
	}
	workers.Wait()
	for _, mounted := range []bool{true, false} {
		if err := refresh(sameRoot, mounted); err != nil {
			t.Fatal(err)
		}
	}
	loc, err := location(dir, sameRoot)
	if err != nil {
		t.Fatal(err)
	}
	files, err := loc.generations()
	if err != nil || len(files) != 2 {
		t.Fatalf("expected one catalog per published source, got %v, %v", files, err)
	}
}

func TestSchemaRouteFallback(t *testing.T) {
	for _, tc := range []struct {
		name, installation, endpoint string
		status                       int
		fallback                     bool
	}{
		{"proxied on-premises API", "on-premises", "https://api.example/prefix", 404, true},
		{"proxied Stackland API", "stackland", "https://api.example/prefix", 404, true},
		{"permission denied", "stackland", "https://api.example/prefix", 401, false},
		{"unavailable", "on-premises", "https://api.example/prefix", 503, false},
		{"wrong version", "on-premises", "https://api.example/prefix", 200, false},
		{"UI-mounted API", "stackland", "https://ui.example/api", 404, false},
		{"Cloud", "cloud", "https://api.example/prefix", 404, false},
		{"YaTeam", "yateam", "https://api.example/prefix", 404, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := config.Profile{Installation: tc.installation, Endpoint: "https://ui.example", APIEndpoint: tc.endpoint}
			requests := []string{}
			err := Update(t.Context(), t.TempDir(), profile, roundTrip(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.String())
				if req.Method != http.MethodGet || req.Header.Get("Authorization") != "" || req.Header.Get("x-dl-org-id") != "" || req.Header.Get("x-dl-api-version") != "3" {
					t.Fatal("unexpected request", req.Method, req.Header)
				}
				if len(requests) == 1 {
					return response(tc.status, strings.Replace(spec, `"version":"3"`, `"version":"4"`, 1)), nil
				}
				return response(http.StatusOK, spec), nil
			}))
			want := []string{tc.endpoint + "/3/json/"}
			if tc.endpoint == "https://ui.example/api" {
				want[0] = tc.endpoint + "/docs/swagger/3/json/"
			}
			if tc.fallback {
				want = append(want, tc.endpoint+"/docs/swagger/3/json/")
			}
			if !slices.Equal(requests, want) || (err == nil) != tc.fallback {
				t.Fatalf("got %v, %v; want %v, success=%v", requests, err, want, tc.fallback)
			}
		})
	}
}

func TestFailedUpdatePreservesCache(t *testing.T) {
	dir := t.TempDir()
	profile := config.Profile{Installation: "cloud"}
	if err := Update(t.Context(), dir, profile, roundTrip(func(*http.Request) (*http.Response, error) {
		return response(200, spec), nil
	})); err != nil {
		t.Fatal(err)
	}
	loc, err := location(dir, profile)
	if err != nil {
		t.Fatal(err)
	}
	path := currentPath(t, loc)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{"http error", 403, "server-private-value"},
		{"invalid JSON", 200, "server-private-value"},
		{"only templated route", 200, strings.Replace(spec, "/rpc/testAction", "/rpc/{action}", 1)},
		{"all actions unsupported", 200, strings.Replace(spec, `"responses":{}`, `"requestBody":{"$ref":"#/components/requestBodies/Missing"}`, 1)},
		{"wrong API version", 200, strings.Replace(spec, `"version":"3"`, `"version":"4"`, 1)},
		{"oversized", 200, strings.Repeat(" ", maxSchemaSize+1)},
		{"redirect", 302, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			err := Update(t.Context(), dir, profile, roundTrip(func(*http.Request) (*http.Response, error) {
				calls++
				resp := response(test.status, test.body)
				resp.Header.Set("Location", "https://other.example/")
				return resp, nil
			}))
			if err == nil || strings.Contains(err.Error(), "server-private-value") || calls != 1 {
				t.Fatalf("unexpected result: %v, calls=%d", err, calls)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatal("previous schema changed", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	err = Update(ctx, dir, profile, roundTrip(func(*http.Request) (*http.Response, error) {
		cancel()
		return response(http.StatusOK, spec), nil
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled update: %v", err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, profile); err == nil {
		t.Fatal("accepted corrupt cached schema")
	}
}
