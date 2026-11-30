package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli"
)

type timedMessages struct {
	start time.Time
	times []time.Duration
	bytes.Buffer
}

func (m *timedMessages) Write(p []byte) (int, error) {
	m.times = append(m.times, time.Since(m.start))
	return m.Buffer.Write(p)
}

func TestRPCContinuesAfterSchemaTimeout(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	options := testOptions(map[string]string{
		"DATALENS_CONFIG_DIR": dir, "DATALENS_TOKEN": "token", "DATALENS_ORG_ID": "org",
	})
	createCloudProfile(t, options)
	files, err := filepath.Glob(filepath.Join(dir, "schema-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one cached schema: %v, %v", files, err)
	}
	if err := os.Chtimes(files[0], time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		format  string
		stalled bool
	}{{"text", false}, {"json", false}, {"text", true}, {"json", true}} {
		name := tc.format
		if tc.stalled {
			name += "/stalled"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				var stdout bytes.Buffer
				stderr := timedMessages{start: time.Now()}
				options.Out, options.Err = &stdout, &stderr
				options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet {
						if tc.stalled {
							<-release
						}
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					if req.URL.Path != "/rpc/getWorkbook" || req.Context().Err() != nil {
						t.Errorf("unexpected fallback RPC: %s, %v", req.URL.Path, req.Context().Err())
					}
					return schemaResponse("{}"), nil
				})
				code := cli.Execute(t.Context(), []string{
					"rpc", "getWorkbook", `{"workbookId":"old"}`, "--format=" + tc.format,
				}, options)
				if code != 0 || stdout.String() != "{}\n" || !slices.Equal(stderr.times, []time.Duration{5 * time.Second, 30 * time.Second}) {
					t.Fatalf("exit %d, stdout %q, stderr %q at %v", code, &stdout, &stderr, stderr.times)
				}
				progress, timeout, _ := strings.Cut(stderr.String(), "\n")
				if !strings.Contains(progress, "Downloading") || !strings.Contains(progress, "cloud") {
					t.Fatalf("missing progress after 5s: %s", progress)
				}
				if tc.format == "json" && document(t, progress)["status"] == nil {
					t.Fatal(progress)
				}
				if !strings.Contains(timeout, "timed out after 30s") {
					t.Fatal(timeout)
				}
				if tc.format == "json" && document(t, timeout)["error"].(map[string]any)["code"] != "SCHEMA_UPDATE_TIMEOUT" {
					t.Fatal(timeout)
				}
			})
		})
	}

	synctest.Test(t, func(t *testing.T) {
		options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return nil, context.DeadlineExceeded
			}
			return schemaResponse("{}"), nil
		})
		for _, format := range []string{"text", "json"} {
			start := time.Now()
			r := execute(t.Context(), options, "rpc", "getWorkbook", `{"workbookId":"old"}`, "--format="+format)
			if r.code != 0 || r.stdout != "{}\n" || r.stderr != "" || time.Since(start) != 0 {
				t.Fatalf("fast schema failure: %#v after %s", r, time.Since(start))
			}
		}
	})

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet {
				t.Errorf("unexpected RPC after interruption: %s", req.URL)
				return schemaResponse("{}"), nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		r := execute(ctx, options, "rpc", "getWorkbook", "--timeout=2s", "--format=json")
		assertFailure(t, r, 1, "TIMEOUT")
		r = execute(ctx, options, "rpc", "getWorkbook", "--timeout=30s", "--format=json")
		if r.code != 1 || !strings.Contains(r.stderr, `"TIMEOUT"`) || strings.Contains(r.stderr, "SCHEMA_UPDATE_TIMEOUT") {
			t.Fatalf("explicit deadline coinciding with the refresh timeout: %#v", r)
		}
		go func() {
			time.Sleep(time.Second)
			cancel()
		}()
		r = execute(ctx, options, "rpc", "getWorkbook", "--format=json")
		assertFailure(t, r, 130, "INTERRUPTED")
	})
}
