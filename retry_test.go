package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestRetryWithBackoffUsesExponentialDelay(t *testing.T) {
	var attempts int
	var waits []time.Duration
	value, err := RetryWithBackoff(t.Context(), func() (string, error) {
		attempts++
		if attempts < 3 {
			return "", &RetryableError{}
		}
		return "ok", nil
	}, RetryOptions{
		MaxAttempts: 3,
		BaseDelay:   250 * time.Millisecond,
		Wait: func(_ context.Context, delay time.Duration) error {
			waits = append(waits, delay)
			return nil
		},
	})
	if err != nil || value != "ok" {
		t.Fatalf("RetryWithBackoff() = %q, %v, want ok", value, err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	want := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond}
	if len(waits) != len(want) || waits[0] != want[0] || waits[1] != want[1] {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
}

func TestRetryWithBackoffRespectsRetryAfterAndObserver(t *testing.T) {
	retryable := &RetryableError{RetryAfter: 7 * time.Second, HasRetryAfter: true}
	var attempts int
	var observedAttempt int
	var observedDelay time.Duration
	var observedError *RetryableError
	_, err := RetryWithBackoff(t.Context(), func() (struct{}, error) {
		attempts++
		if attempts == 1 {
			return struct{}{}, fmt.Errorf("rate limited: %w", retryable)
		}
		return struct{}{}, nil
	}, RetryOptions{
		MaxAttempts: 2,
		BaseDelay:   time.Second,
		OnRetry: func(attempt int, delay time.Duration, err *RetryableError) {
			observedAttempt = attempt
			observedDelay = delay
			observedError = err
		},
		Wait: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("RetryWithBackoff() error = %v", err)
	}
	if observedAttempt != 1 || observedDelay != 7*time.Second || observedError != retryable {
		t.Fatalf("observer = (%d, %s, %p), want (1, 7s, %p)", observedAttempt, observedDelay, observedError, retryable)
	}
}

func TestRetryWithBackoffStopsForNonRetryableAndExhaustion(t *testing.T) {
	t.Run("non-retryable", func(t *testing.T) {
		wantErr := errors.New("fatal")
		var attempts int
		_, err := RetryWithBackoff(t.Context(), func() (int, error) {
			attempts++
			return 0, wantErr
		}, RetryOptions{Wait: func(context.Context, time.Duration) error {
			t.Fatal("wait called for non-retryable error")
			return nil
		}})
		if !errors.Is(err, wantErr) || attempts != 1 {
			t.Fatalf("error = %v, attempts = %d, want fatal and 1", err, attempts)
		}
	})

	t.Run("exhausted wrapped error", func(t *testing.T) {
		retryable := &RetryableError{}
		wrapped := fmt.Errorf("request failed: %w", retryable)
		var attempts int
		_, err := RetryWithBackoff(t.Context(), func() (int, error) {
			attempts++
			return 0, wrapped
		}, RetryOptions{
			MaxAttempts: 2,
			Wait:        func(context.Context, time.Duration) error { return nil },
		})
		if err != wrapped || attempts != 2 {
			t.Fatalf("error = %v, attempts = %d, want original wrapper and 2", err, attempts)
		}
	})
}

func TestRetryWithBackoffHonorsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var waitCalls int
	_, err := RetryWithBackoff(ctx, func() (int, error) {
		return 0, &RetryableError{}
	}, RetryOptions{
		MaxAttempts: 2,
		OnRetry: func(int, time.Duration, *RetryableError) {
			cancel()
		},
		Wait: func(context.Context, time.Duration) error {
			waitCalls++
			return nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context canceled", err)
	}
	if waitCalls != 0 {
		t.Fatalf("wait calls = %d, want 0", waitCalls)
	}
}

func TestRetryWithBackoffAllowsExplicitZeroDelay(t *testing.T) {
	var attempts int
	var waits []time.Duration
	_, err := RetryWithBackoff(t.Context(), func() (int, error) {
		attempts++
		if attempts == 1 {
			return 0, &RetryableError{}
		}
		return 1, nil
	}, RetryOptions{
		MaxAttempts:  2,
		BaseDelay:    0,
		BaseDelaySet: true,
		Wait: func(_ context.Context, delay time.Duration) error {
			waits = append(waits, delay)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != 0 {
		t.Fatalf("waits = %v, want [0s]", waits)
	}
}
