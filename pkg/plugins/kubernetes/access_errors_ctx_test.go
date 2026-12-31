package kubernetes

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestExpiredScanDeadlineIsReportedAsTimeout(t *testing.T) {
	expired, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-expired.Done()
	// A transport error that wraps neither the context error nor a timeout.
	opaque := errors.New("fixture-private-handshake aborted")
	if got := safeScanError(attributeToContext(expired, opaque)); got.Code != "timeout" {
		t.Fatalf("expired deadline reported as %q", got.Code)
	}
	live := context.Background()
	if got := safeScanError(attributeToContext(live, opaque)); got.Code != "provider_failure" {
		t.Fatalf("live context changed the classification: %q", got.Code)
	}
	if got := safeScanError(attributeToContext(expired, scanFailure("unauthorized"))); got.Code != "unauthorized" {
		t.Fatalf("a specific failure was overridden: %q", got.Code)
	}
}
