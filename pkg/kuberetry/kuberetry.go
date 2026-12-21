// Package kuberetry retries Kubernetes API calls that failed for a
// transient reason (network blip, API server overloaded or restarting), so
// that such a blip does not fail a user request or drop a write.
package kuberetry

import (
	"context"
	"errors"
	"net"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
)

// backoff: 3 attempts, 200ms then 400ms apart (with jitter).
var backoff = wait.Backoff{Steps: 3, Duration: 200 * time.Millisecond, Factor: 2, Jitter: 0.2}

// Do calls fn until it succeeds, fails for a reason a retry cannot fix, the
// attempts run out or ctx ends. attempt counts from 1: a create that gets
// AlreadyExists on attempt > 1 may have succeeded on an earlier one whose
// answer was lost (the caller decides).
func Do(ctx context.Context, fn func(ctx context.Context, attempt int) error) error {
	var err error
	delay := backoff
	for attempt := 1; attempt <= backoff.Steps; attempt++ {
		if err = fn(ctx, attempt); err == nil || !Transient(err) || attempt == backoff.Steps {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay.Step()):
		}
	}
	return err
}

// Transient reports errors a retry may fix. Conflicts are not among them:
// they need a fresh read first (the caller's business).
func Transient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch {
	case apierrors.IsServerTimeout(err), apierrors.IsTimeout(err), apierrors.IsTooManyRequests(err),
		apierrors.IsInternalError(err), apierrors.IsServiceUnavailable(err), apierrors.IsUnexpectedServerError(err):
		return true
	case utilnet.IsConnectionReset(err), utilnet.IsConnectionRefused(err), utilnet.IsProbableEOF(err):
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}
