package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/output"
)

var errorIdentifier = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{1,128}$`)

func safeErrorID(value, credential string) string {
	if !errorIdentifier.MatchString(value) || strings.Contains(value, credential) {
		return ""
	}
	return value
}

func safeErrorMessage(value, credential string) string {
	value = strings.Join(strings.Fields(value), " ")
	if strings.Contains(value, credential) || strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return ""
	}
	if text := []rune(value); len(text) > 512 {
		return string(text[:512]) + "…"
	}
	return value
}

func readHTTPError(ctx context.Context, resp *http.Response, cancelRequest context.CancelFunc, credential string, failure *output.Error) error {
	setHTTPErrorMetadata(resp, credential, failure)
	const limit = 64 << 10
	if resp.ContentLength > limit {
		return failure
	}
	data, err := readHTTPErrorBody(resp.Body, limit, cancelRequest)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err == nil && len(data) <= limit {
		decodeHTTPErrorDetails(data, credential, failure)
	}
	return failure
}

func readHTTPErrorBody(
	body io.Reader,
	limit int64,
	cancelRequest context.CancelFunc,
) ([]byte, error) {
	// Once the status is known, a stalled error body should not hold up the command.
	timer := time.AfterFunc(time.Second, cancelRequest)
	defer timer.Stop()
	return io.ReadAll(io.LimitReader(body, limit+1))
}

func setHTTPErrorMetadata(resp *http.Response, credential string, failure *output.Error) {
	failure.HTTPStatus = resp.StatusCode
	failure.RequestID = safeErrorID(resp.Header.Get("X-Request-Id"), credential)
}

func decodeHTTPErrorDetails(data []byte, credential string, failure *output.Error) {
	var body struct {
		Code, Message, RequestID string
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &body) != nil {
		return
	}
	failure.APICode = safeErrorID(body.Code, credential)
	failure.APIMessage = safeErrorMessage(body.Message, credential)
	if id := safeErrorID(body.RequestID, credential); id != "" {
		failure.RequestID = id
	}
}
