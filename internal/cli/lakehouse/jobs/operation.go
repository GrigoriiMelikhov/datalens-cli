package jobs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func NewIdempotencyKey() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func (p *Polling) RetrySubmission(ctx context.Context, submit func() (api.JobOperation, error)) (api.JobOperation, error) {
	return retry(ctx, p, submit, canRetryRequest, time.Second)
}

func RetryRead[T any](
	ctx context.Context,
	p *Polling,
	read func() (T, error),
) (T, error) {
	return retry(ctx, p, read, canRetryPoll, time.Second)
}

// ShouldReportProgress reports whether to print a text update for a pending operation.
func ShouldReportProgress(operation api.JobOperation, format string) bool {
	return strings.TrimSpace(operation.ID) != "" && !operation.Done && format == "text"
}

func WaitForCompletion(
	ctx context.Context,
	client api.LakehouseClient,
	operation api.JobOperation,
) (api.JobOperation, error) {
	if strings.TrimSpace(operation.ID) == "" {
		return api.JobOperation{}, InvalidOperationResponse()
	}
	if operation.Done {
		return operation, nil
	}
	return new(Polling).PollOperation(ctx, client, operation.ID, func(operation api.JobOperation) bool {
		return !operation.Done
	})
}

func (p *Polling) PollOperation(
	ctx context.Context,
	client api.LakehouseClient,
	operationID string,
	shouldContinue func(api.JobOperation) bool,
) (api.JobOperation, error) {
	interval := time.Second
	if p.run {
		interval = RunPollInterval
	}
	for {
		if err := WaitForNextRead(ctx, interval); err != nil {
			return api.JobOperation{}, err
		}
		operation, err := retry(ctx, p, func() (api.JobOperation, error) {
			return client.GetOperation(ctx, operationID)
		}, canRetryPoll, 2*time.Second)
		if err != nil {
			return api.JobOperation{}, err
		}
		if operation.ID != operationID {
			return api.JobOperation{}, InvalidOperationResponse()
		}
		if !shouldContinue(operation) {
			return operation, nil
		}
	}
}

func canRetryPoll(err error) bool {
	var failure *output.Error
	return canRetryRequest(err) || (errors.As(err, &failure) && failure.HTTPStatus == http.StatusRequestTimeout)
}

func canRetryRequest(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var failure *output.Error
	if !errors.As(err, &failure) || failure.PermanentTransportError {
		return false
	}
	return failure.Code == "API_REQUEST_TIMEOUT" || failure.Code == "API_UNAVAILABLE" || failure.Code == "API_READ_FAILED" ||
		failure.HTTPStatus == http.StatusTooManyRequests ||
		(failure.HTTPStatus >= http.StatusInternalServerError && failure.HTTPStatus < 600)
}

func OperationFailure(
	client api.LakehouseClient,
	failure *api.OperationError,
	code string,
	message string,
) *output.Error {
	return &output.Error{
		Code:               code,
		Message:            message,
		APIMessage:         failure.DisplayMessage(*client.ExplicitToken),
		OperationErrorCode: failure.Code,
		ExitCode:           1,
	}
}

func InvalidOperationResponse() error {
	return &output.Error{Code: "API_INVALID_RESPONSE", Message: "Invalid Lakehouse Job operation response.", ExitCode: 1}
}
