package jobs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/output"
)

const (
	RunPollInterval      = 3 * time.Second
	maxRetries           = 5
	maxRequestRetryDelay = 10 * time.Second
)

// Polling coordinates requests for one run. Create and delete already have an
// overall deadline and use the zero value to keep their existing cadence.
type Polling struct {
	run    bool
	notice func(context.Context, string) error

	mu          sync.Mutex
	pausedUntil time.Time
	nextNotice  time.Time
	nextSlot    time.Time
}

func NewRunPolling(notice func(context.Context, string) error) *Polling {
	return &Polling{run: true, notice: notice}
}

func (p *Polling) wait(ctx context.Context) error {
	for p.run {
		delay := p.reserve()
		if delay <= 0 {
			break
		}
		if err := WaitForNextRead(ctx, delay); err != nil {
			return err
		}
	}
	return context.Cause(ctx)
}

// Allow four immediate requests, then replenish one slot every 1.25s.
// Both pollers and back-to-back pages draw from the same allowance.
func (p *Polling) reserve() time.Duration {
	const (
		spacing = time.Minute / 48
		burst   = 4
	)
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if now.Before(p.pausedUntil) {
		return p.pausedUntil.Sub(now)
	}
	if p.nextSlot.Before(now) {
		p.nextSlot = now
	}
	if delay := p.nextSlot.Sub(now) - (burst-1)*spacing; delay > 0 {
		return delay
	}
	p.nextSlot = p.nextSlot.Add(spacing)
	return 0
}

func (p *Polling) pause(ctx context.Context, delay time.Duration) error {
	p.mu.Lock()
	now := time.Now()
	announce := !now.Before(p.pausedUntil)
	if until := now.Add(delay); until.After(p.pausedUntil) {
		p.pausedUntil = until
	}
	p.mu.Unlock()
	if announce && p.notice != nil {
		return p.notice(ctx, fmt.Sprintf("Rate limit reached (HTTP 429). Waiting %s before retrying.", delay.Round(time.Millisecond)))
	}
	return nil
}

func (p *Polling) reportRetry(ctx context.Context, delay time.Duration) error {
	if p.notice == nil {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	report := !now.Before(p.nextNotice)
	if report {
		p.nextNotice = now.Add(10 * time.Second)
	}
	p.mu.Unlock()
	if report {
		return p.notice(ctx, fmt.Sprintf("Temporary API failure. Retrying in %s.", delay))
	}
	return nil
}

// Each call owns its failure count. Successful reads start a fresh budget,
// even if the other poller is still retrying.
func retry[T any](
	ctx context.Context,
	p *Polling,
	request func() (T, error),
	canRetry func(error) bool,
	delay time.Duration,
) (T, error) {
	var zero T
	network := retryBudget{delay: delay}
	quota := retryBudget{delay: delay}
	for {
		if err := p.wait(ctx); err != nil {
			return zero, err
		}
		result, err := request()
		if err == nil || !canRetry(err) {
			return result, err
		}
		failure, _ := errors.AsType[*output.Error](err)
		budget := &network
		if p.run && failure != nil && failure.HTTPStatus == http.StatusTooManyRequests {
			budget = &quota
		}
		if p.run && budget.retries >= maxRetries {
			return result, err
		}
		if err := p.backoff(ctx, failure, budget.nextDelay()); err != nil {
			return zero, err
		}
	}
}

type retryBudget struct {
	retries int
	delay   time.Duration
}

func (budget *retryBudget) nextDelay() time.Duration {
	delay := budget.delay
	budget.delay = min(delay*2, maxRequestRetryDelay)
	budget.retries++
	return delay
}

func (p *Polling) backoff(
	ctx context.Context,
	failure *output.Error,
	delay time.Duration,
) error {
	if failure == nil || failure.HTTPStatus != http.StatusTooManyRequests {
		if err := p.reportRetry(ctx, delay); err != nil {
			return err
		}
		return WaitForNextRead(ctx, delay)
	}
	if failure.RetryAfter != nil {
		delay = *failure.RetryAfter + time.Duration(1+rand.IntN(250))*time.Millisecond
	}
	if !p.run {
		return WaitForNextRead(ctx, delay)
	}
	return p.pause(ctx, delay)
}

func WaitForNextRead(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	return context.Cause(ctx)
}
