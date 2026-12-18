package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func TestResolveToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("from-file\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DATALENS_TOKEN": "from-env", "DATALENS_TOKEN_PATH": path}
	lookup := func(name string) string { return env[name] }
	profile := config.Profile{Installation: "yateam"}
	explicit := "from-flag"
	check := func(flag *string, want string) {
		t.Helper()
		got, err := ResolveToken(t.Context(), nil, flag, profile, lookup, nil)
		if err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	env["DATALENS_OAUTH_TOKEN"] = "from-oauth"
	check(&explicit, "from-flag")
	check(nil, "from-oauth")
	explicit = ""
	_, err := ResolveToken(t.Context(), nil, &explicit, profile, lookup, nil)
	requireCode(t, err, "AUTH_TOKEN_INVALID", 3)
	env["DATALENS_OAUTH_TOKEN"] = "invalid token"
	_, err = ResolveToken(t.Context(), nil, nil, profile, lookup, nil)
	requireCode(t, err, "AUTH_TOKEN_INVALID", 3)
	delete(env, "DATALENS_OAUTH_TOKEN")
	check(nil, "from-env")
	delete(env, "DATALENS_TOKEN")
	check(nil, "from-file")
	if err := os.WriteFile(path, []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = ResolveToken(t.Context(), nil, nil, profile, lookup, nil)
	requireCode(t, err, "AUTH_TOKEN_INVALID", 3)
	env["DATALENS_TOKEN_PATH"] = filepath.Dir(path)
	_, err = ResolveToken(t.Context(), nil, nil, profile, lookup, nil)
	requireCode(t, err, "AUTH_TOKEN_FILE_INVALID", 2)
	delete(env, "DATALENS_TOKEN_PATH")
	_, err = ResolveToken(t.Context(), nil, nil, profile, lookup, nil)
	requireCode(t, err, "AUTH_TOKEN_REQUIRED", 3)
	if !strings.Contains(err.Error(), "DATALENS_OAUTH_TOKEN") {
		t.Fatal("missing YaTeam token hint")
	}
	env["DATALENS_OAUTH_TOKEN"] = "from-oauth"
	for _, installation := range []string{"cloud", "on-premises", "stackland"} {
		_, err := ResolveToken(t.Context(), nil, nil, config.Profile{Installation: installation}, lookup, nil)
		requireCode(t, err, "AUTH_TOKEN_REQUIRED", 3)
		if strings.Contains(err.Error(), "DATALENS_OAUTH_TOKEN") {
			t.Errorf("unexpected YaTeam token hint for %s", installation)
		}
	}
}

func TestRPCInstallationHeadersAndPayload(t *testing.T) {
	for _, test := range []struct{ installation, scheme, org string }{
		{"cloud", "Bearer", "test-org"},
		{"yateam", "OAuth", ""},
		{"on-premises", "Bearer", ""},
		{"stackland", "Bearer", "test-org"},
	} {
		t.Run(test.installation, func(t *testing.T) {
			const args = `{"id":9007199254740993}`
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.RequestURI() != "/custom/api/rpc/getDetails" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if got := r.Header.Get("Authorization"); got != test.scheme+" fake-token" {
					t.Error("unexpected auth header")
				}
				if r.Header.Get("x-dl-org-id") != test.org || r.Header.Get("x-dl-api-version") != "3" ||
					r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" ||
					!strings.HasPrefix(r.UserAgent(), "datalens-cli/") {
					t.Error("unexpected request headers")
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != args {
					t.Errorf("unexpected arguments: %s %v", body, err)
				}
				io.WriteString(w, "[9007199254740993]")
			}))
			defer srv.Close()
			p := config.Profile{Installation: test.installation, APIEndpoint: srv.URL + "/custom/api/", Endpoint: srv.URL, OrganizationID: test.org}
			if test.org != "" {
				missingOrg := p
				missingOrg.OrganizationID = ""
				_, err := Call(t.Context(), srv.Client().Transport, missingOrg, "getDetails", json.RawMessage(args), new("fake-token"), nil, nil)
				requireCode(t, err, "ORGANIZATION_REQUIRED", 2)
			}
			res, err := Call(t.Context(), srv.Client().Transport, p, "getDetails", json.RawMessage(args), new("fake-token"), nil, nil)
			if err != nil || string(res) != "[9007199254740993]" {
				t.Fatalf("got %s, %v", res, err)
			}
		})
	}
}

func TestValidateRPC(t *testing.T) {
	for _, tc := range []struct{ action, args string }{
		{"getTenantDetails", "[]"}, {"getTenantDetails", "null"}, {"getTenantDetails", "{} {}"},
		{"getTenantDetails", "\u00a0{}"},
		{"getTenantDetails", "{\"label\":\"\xff\"}"},
		{"../settings", "{}"}, {"path/action", "{}"}, {"get?query=1", "{}"}, {"get%2Faction", "{}"},
	} {
		requireCode(t, ValidateRPC(tc.action, json.RawMessage(tc.args)), "INVALID_USAGE", 2)
	}
}

func TestRPCErrorHandling(t *testing.T) {
	for _, tc := range []struct {
		status, exit int
		code, body   string
	}{
		{401, 3, "AUTH_REJECTED", "server-only-detail"},
		{403, 1, "API_ERROR", "server-only-detail"},
		{500, 1, "API_ERROR", "server-only-detail"},
		{307, 1, "API_ERROR", "server-only-detail"},
		{200, 1, "API_INVALID_RESPONSE", "server-only-detail"},
		{200, 1, "API_INVALID_RESPONSE", "{\"label\":\"\xff\"}"},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/rpc/test" {
				t.Error("followed a redirect")
			}
			w.Header().Set("Location", "/unexpected")
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		p := config.Profile{Installation: "on-premises", Endpoint: srv.URL, APIEndpoint: srv.URL}
		_, err := Call(t.Context(), srv.Client().Transport, p, "test", json.RawMessage("{}"), new("fake-token"), nil, nil)
		srv.Close()
		requireCode(t, err, tc.code, tc.exit)
		if strings.Contains(err.Error(), "server-only-detail") {
			t.Fatal("exposed the error body")
		}
	}
}

func TestPermanentTransportError(t *testing.T) {
	for _, test := range []struct {
		err       error
		permanent bool
	}{
		{&tls.CertificateVerificationError{Err: errors.New("certificate rejected")}, true},
		{x509.HostnameError{}, true},
		{x509.CertificateInvalidError{}, true},
		{x509.UnknownAuthorityError{}, true},
		{x509.SystemRootsError{}, true},
		{http.ErrSchemeMismatch, true},
		{&net.AddrError{Err: "missing port"}, true},
		{&net.DNSError{IsNotFound: true}, true},
		{&net.DNSError{IsTemporary: true}, false},
		{errors.New("connection dropped"), false},
	} {
		wrapped := &url.Error{Op: http.MethodPost, Err: test.err}
		if got := IsPermanentTransportError(wrapped); got != test.permanent {
			t.Errorf("%T: permanent=%t, want %t", test.err, got, test.permanent)
		}
	}
}

func TestRPCCancelDuringResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	p := config.Profile{Installation: "on-premises", Endpoint: srv.URL, APIEndpoint: srv.URL}
	done := make(chan error, 1)
	go func() {
		_, err := Call(ctx, srv.Client().Transport, p, "test", json.RawMessage("{}"), new("fake-token"), nil, nil)
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case err := <-done:
		t.Fatalf("call failed before reaching server: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server never received the request")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v; want cancellation", err)
	}
}

func TestRPCCancelAtResponseEOF(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("stop reading the response")
	body := responseReaderFunc(func(p []byte) (int, error) {
		cancel(cause)
		// The transport can complete the body before delivering the cancellation.
		return copy(p, "{}"), io.EOF
	})
	transport := exchangeTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
	})
	profile := config.Profile{Installation: "yateam"}
	result, err := Call(ctx, transport, profile, "test", json.RawMessage("{}"), new("fake-token"), nil, nil)
	if result != nil || !errors.Is(err, cause) {
		t.Fatalf("got %s, %v; want cancellation cause %v", result, err, cause)
	}
}

type responseReaderFunc func([]byte) (int, error)

func (read responseReaderFunc) Read(p []byte) (int, error) { return read(p) }

func requireCode(t *testing.T, err error, code string, exit int) {
	t.Helper()
	var failure *output.Error
	if !errors.As(err, &failure) || failure.Code != code || failure.ExitCode != exit {
		t.Fatalf("got %v; want %s and exit %d", err, code, exit)
	}
}
