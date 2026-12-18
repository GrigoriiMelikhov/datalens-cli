package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/buildinfo"
	"github.com/datalens-tech/datalens-cli/internal/config"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

var actionName = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_]*$")

func ValidateAction(action string) error {
	if !actionName.MatchString(action) {
		return &output.Error{Code: "INVALID_USAGE", Message: "Use an RPC action name beginning with a letter and containing only letters, digits, or underscores.", ExitCode: 2}
	}
	return nil
}

func ValidateRPC(action string, args json.RawMessage) error {
	if err := ValidateAction(action); err != nil {
		return err
	}
	body := bytes.TrimSpace(args)
	if len(body) == 0 || body[0] != '{' || !utf8.Valid(args) || !json.Valid(args) {
		return &output.Error{Code: "INVALID_USAGE", Message: "RPC arguments must be a UTF-8 JSON object. In bash or zsh, wrap the object in single quotes to preserve its double quotes.", ExitCode: 2}
	}
	return nil
}

func Call(
	ctx context.Context,
	transport http.RoundTripper,
	profile config.Profile,
	action string,
	args json.RawMessage,
	explicitToken *string,
	lookupEnv func(string) string,
	helperStderr io.Writer,
) (json.RawMessage, error) {
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	request, token, err := newRPCRequest(requestCtx, transport, profile, action, args, explicitToken, lookupEnv, helperStderr)
	if err != nil {
		return nil, err
	}
	response, err := sendRPCRequest(transport, request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return readRPCResponse(ctx, response, cancelRequest, token)
}

func newRPCRequest(
	ctx context.Context,
	transport http.RoundTripper,
	profile config.Profile,
	action string,
	args json.RawMessage,
	explicitToken *string,
	lookupEnv func(string) string,
	helperStderr io.Writer,
) (*http.Request, string, error) {
	if err := ValidateRPC(action, args); err != nil {
		return nil, "", err
	}
	profile, err := normalizeRPCProfile(profile)
	if err != nil {
		return nil, "", err
	}
	target := strings.TrimRight(profile.RPCBaseURL(), "/") + "/rpc/" + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(args))
	if err != nil {
		return nil, "", &output.Error{Code: "PROFILE_INVALID", Message: "Cannot build a request with the configured API endpoint.", ExitCode: 2}
	}
	if profile.RequiresOrganization() {
		req.Header.Set("x-dl-org-id", profile.OrganizationID)
	}
	token, err := ResolveToken(ctx, transport, explicitToken, profile, lookupEnv, helperStderr)
	if err != nil {
		return nil, "", err
	}
	scheme := "Bearer"
	if profile.Installation == "yateam" {
		scheme = "OAuth"
	}
	req.Header.Set("Authorization", scheme+" "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-dl-api-version", buildinfo.APIVersion)
	req.Header.Set("User-Agent", "datalens-cli/"+buildinfo.Version)
	return req, token, nil
}

func normalizeRPCProfile(profile config.Profile) (config.Profile, error) {
	profile, err := config.NormalizeProfile(profile)
	if err != nil {
		return config.Profile{}, err
	}
	if profile.RequiresOrganization() && profile.OrganizationID == "" {
		return config.Profile{}, &output.Error{Code: "ORGANIZATION_REQUIRED", Message: "Set DATALENS_ORG_ID or specify --organization=ID when creating the profile.", ExitCode: 2}
	}
	return profile, nil
}

func sendRPCRequest(transport http.RoundTripper, request *http.Request) (*http.Response, error) {
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		if cause := context.Cause(request.Context()); cause != nil {
			return nil, cause
		}
		return nil, &output.Error{
			Code: "API_UNAVAILABLE", ExitCode: 1,
			Message:                 "Cannot reach the DataLens API. Check the API endpoint and network connection.",
			PermanentTransportError: IsPermanentTransportError(err),
		}
	}
	return response, nil
}

// IsPermanentTransportError leaves unclassified failures to the caller's retry policy.
// Stream resets and socket errors differ across HTTP versions and platforms.
func IsPermanentTransportError(err error) bool {
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return dns.IsNotFound
	}
	var address *net.AddrError
	var invalidAddress net.InvalidAddrError
	return errors.Is(err, http.ErrSchemeMismatch) ||
		errors.As(err, &address) || errors.As(err, &invalidAddress) ||
		certificateError(err)
}

func certificateError(err error) bool {
	var verification *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var roots x509.SystemRootsError
	return errors.As(err, &verification) || errors.As(err, &authority) ||
		errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &roots)
}

func readRPCResponse(
	ctx context.Context,
	resp *http.Response,
	cancelRequest context.CancelFunc,
	token string,
) (json.RawMessage, error) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failure := rpcHTTPError(resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized {
			failure = &output.Error{Code: "AUTH_REJECTED", Message: "The DataLens API rejected the token (HTTP 401).", ExitCode: 3}
		}
		return nil, readHTTPError(ctx, resp, cancelRequest, token, failure)
	}
	const maxResponseSize = 64 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if err != nil {
		return nil, &output.Error{
			Code: "API_READ_FAILED", Message: "Cannot read the DataLens API response.", ExitCode: 1,
			PermanentTransportError: IsPermanentTransportError(err),
		}
	}
	if len(data) > maxResponseSize {
		return nil, &output.Error{Code: "API_RESPONSE_TOO_LARGE", Message: "The DataLens API response exceeds 64 MiB.", ExitCode: 1}
	}
	if len(data) == 0 {
		return json.RawMessage("null"), nil
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, &output.Error{Code: "API_INVALID_RESPONSE", Message: "The DataLens API response must be valid UTF-8 JSON.", ExitCode: 1}
	}
	return data, nil
}

func rpcHTTPError(statusCode int) *output.Error {
	return &output.Error{Code: "API_ERROR", Message: fmt.Sprintf("The DataLens API returned HTTP %d.", statusCode), ExitCode: 1}
}
