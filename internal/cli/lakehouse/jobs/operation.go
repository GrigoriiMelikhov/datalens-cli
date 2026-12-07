package jobs

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const (
	RequestInterval      = time.Second
	MaxRequestRetryDelay = 10 * time.Second
)

func PollOperation(
	ctx context.Context,
	client api.LakehouseClient,
	operationID string,
	shouldContinue func(api.JobOperation) bool,
) (api.JobOperation, error) {
	delay := RequestInterval
	for {
		if err := WaitForRequest(ctx, delay); err != nil {
			return api.JobOperation{}, err
		}
		operation, err := client.GetOperation(ctx, operationID)
		if err != nil {
			if CannotRetryRequest(err) {
				return api.JobOperation{}, err
			}
			delay = min(delay*2, MaxRequestRetryDelay)
			continue
		}
		if operation.ID != operationID {
			return api.JobOperation{}, InvalidOperationResponse()
		}
		if shouldContinue(operation) {
			delay = RequestInterval
			continue
		}
		return operation, nil
	}
}

func WaitForRequest(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	return context.Cause(ctx)
}

func CannotRetryRequest(err error) bool {
	var failure *output.Error
	if !errors.As(err, &failure) {
		return true
	}
	return !(failure.Code == "API_UNAVAILABLE" || failure.Code == "API_READ_FAILED" ||
		failure.HTTPStatus == http.StatusTooManyRequests ||
		(failure.HTTPStatus >= http.StatusInternalServerError && failure.HTTPStatus < 600))
}

func InvalidOperationResponse() error {
	return &output.Error{Code: "API_INVALID_RESPONSE", Message: "Invalid Lakehouse Job operation response.", ExitCode: 1}
}
