package kubernetes

import (
	"context"
	"errors"
	"net"

	"github.com/consize-oss/consize/pkg/plugin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// What is known about a write that failed.
const (
	// OutcomeNotApplied means the API server refused the write.
	OutcomeNotApplied = "not_applied"
	// OutcomeUnknown means the write may have happened. Read the live object
	// before doing anything else.
	OutcomeUnknown = "unknown"
)

// ActionError is a Kubernetes failure without the server's text, which can carry
// object contents and identities.
type ActionError struct {
	Operation string
	// Outcome is set for writes only.
	Outcome string
	Failure *plugin.RuntimeError
}

func (e *ActionError) Error() string {
	message := "kubernetes " + e.Operation + " failed: " + e.Failure.Provider.Code
	switch e.Outcome {
	case OutcomeNotApplied:
		message += " (nothing was written)"
	case OutcomeUnknown:
		message += " (the write may have happened; reconcile before retrying)"
	}
	return message
}

func (e *ActionError) Unwrap() error { return e.Failure }

// apiError reduces an API failure to fixed codes. Context errors are returned
// unchanged so callers still recognize them, unless a write is in doubt.
func apiError(operation string, write bool, err error) error {
	if err == nil {
		return nil
	}
	code, runtime, retryable, refused := "server", plugin.FailureUnavailable, true, false
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		if !write {
			return err
		}
		code, runtime = "canceled", plugin.FailureCanceled
		if errors.Is(err, context.DeadlineExceeded) {
			code, runtime = "timeout", plugin.FailureTimeout
		}
	case apierrors.IsUnauthorized(err):
		code, runtime, retryable, refused = "authentication", plugin.FailureInvalidRequest, false, true
	case apierrors.IsForbidden(err):
		code, runtime, retryable, refused = "forbidden", plugin.FailureInvalidRequest, false, true
	case apierrors.IsNotFound(err), apierrors.IsInvalid(err), apierrors.IsBadRequest(err), apierrors.IsMethodNotSupported(err), apierrors.IsRequestEntityTooLargeError(err):
		code, runtime, retryable, refused = "request", plugin.FailureInvalidRequest, false, true
	case apierrors.IsConflict(err):
		code, runtime, refused = "conflict", plugin.FailureUnavailable, true
	case apierrors.IsTooManyRequests(err):
		code, runtime, refused = "rate_limited", plugin.FailureBusy, true
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.As(err, &network) && network.Timeout():
		code, runtime = "timeout", plugin.FailureTimeout
	case errors.As(err, &network):
		code = "network"
	}
	out := &ActionError{Operation: operation, Failure: &plugin.RuntimeError{Code: runtime, Provider: &plugin.FailureDetails{Code: code, Retryable: retryable}}}
	if write {
		out.Outcome = OutcomeUnknown
		if refused {
			out.Outcome = OutcomeNotApplied
		}
	}
	return out
}
