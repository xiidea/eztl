package domain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

var (
	// ErrLeaseLost means another replica may own the pipeline; stop writing.
	ErrLeaseLost = errors.New("lease lost")
	// ErrFenced means a write carried a stale fencing token and was rejected.
	ErrFenced = errors.New("write fenced: stale fencing token")
	// ErrShutdown is the cancellation cause used when the process drains.
	ErrShutdown = errors.New("shutting down")
	// ErrRunTimeout is the cancellation cause when a run exceeds run_timeout.
	ErrRunTimeout = errors.New("run timeout exceeded")
)

// RetryableError marks a transient failure. RetryAfter, when non-zero, is a
// server-requested minimum delay (e.g. HTTP Retry-After).
type RetryableError struct {
	Err        error
	RetryAfter time.Duration
}

func (e *RetryableError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("retryable (after %s): %v", e.RetryAfter, e.Err)
	}
	return "retryable: " + e.Err.Error()
}
func (e *RetryableError) Unwrap() error { return e.Err }

// Retryable wraps err as transient.
func Retryable(err error, after time.Duration) error {
	if err == nil {
		return nil
	}
	return &RetryableError{Err: err, RetryAfter: after}
}

// PermanentError marks a failure that must not be retried (bad config,
// schema mismatch, 4xx, constraint violation...).
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return "permanent: " + e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// Permanent wraps err as non-retryable.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &PermanentError{Err: err}
}

// Classify decides whether err is worth retrying. Explicit markers win;
// end-of-stream, cancellation and fencing are never retried; anything else is
// treated as transient (adapters mark known-permanent failures explicitly).
func Classify(err error) (retry bool, after time.Duration) {
	if err == nil {
		return false, 0
	}
	var perm *PermanentError
	if errors.As(err, &perm) {
		return false, 0
	}
	var re *RetryableError
	if errors.As(err, &re) {
		return true, re.RetryAfter
	}
	switch {
	case errors.Is(err, io.EOF),
		errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, ErrLeaseLost),
		errors.Is(err, ErrFenced),
		errors.Is(err, ErrShutdown):
		return false, 0
	}
	return true, 0
}
