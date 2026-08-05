package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	MaxRetries = 3
	BaseDelay  = time.Second
)

// RetryObserver 在等待下一次尝试前接收重试信息。
type RetryObserver func(attempt int, delay time.Duration, err *RetryableError)

// RetryWaiter 等待退避间隔，并应响应上下文取消。
type RetryWaiter func(context.Context, time.Duration) error

// RetryOptions 配置指数退避重试。
type RetryOptions struct {
	MaxAttempts  int
	BaseDelay    time.Duration
	BaseDelaySet bool
	OnRetry      RetryObserver
	Wait         RetryWaiter
}

// RetryWithBackoff 对包装后的可重试错误执行指数退避重试。
func RetryWithBackoff[T any](
	ctx context.Context,
	fn func() (T, error),
	options RetryOptions,
) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return zero, errors.New("retry function is nil")
	}

	maxAttempts := options.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = MaxRetries
	}
	if maxAttempts < 1 {
		return zero, fmt.Errorf("max attempts must be at least 1: %d", maxAttempts)
	}
	baseDelay := options.BaseDelay
	if baseDelay == 0 && !options.BaseDelaySet {
		baseDelay = BaseDelay
	}
	if baseDelay < 0 {
		return zero, fmt.Errorf("base delay must not be negative: %s", baseDelay)
	}
	wait := options.Wait
	if wait == nil {
		wait = waitForRetry
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}

		value, err := fn()
		if err == nil {
			return value, nil
		}

		var retryable *RetryableError
		if !errors.As(err, &retryable) || retryable == nil {
			return zero, err
		}
		if attempt == maxAttempts-1 {
			return zero, err
		}

		delay := exponentialDelay(baseDelay, attempt)
		if retryable.HasRetryAfter && retryable.RetryAfter > delay {
			delay = retryable.RetryAfter
		}
		if options.OnRetry != nil {
			options.OnRetry(attempt+1, delay, retryable)
		}
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if err := wait(ctx, delay); err != nil {
			return zero, err
		}
	}

	panic("unreachable")
}

func exponentialDelay(base time.Duration, attempt int) time.Duration {
	if base == 0 || attempt == 0 {
		return base
	}
	if attempt >= 63 || base > time.Duration(math.MaxInt64)>>attempt {
		return time.Duration(math.MaxInt64)
	}
	return base << attempt
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
