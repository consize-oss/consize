package store

import "testing"

func TestLeaseNoiseMatchesOnlyWorkerBookkeeping(t *testing.T) {
	for message, noise := range map[string]bool{
		"Worker claimed phase verifying":                    true,
		"Worker host-1:42 claimed phase verifying":          true,
		"Worker phase attempt finished: completed":          true,
		"Worker phase attempt finished: lease_released":     true,
		"Worker phase attempt finished: operator_reconcile": false,
		"Worker phase attempt finished: operator_recovery":  false,
		"Durable action prepared before mutation":           false,
		"Operator cancelled before dispatch":                false,
	} {
		if leaseNoisePattern.MatchString(message) != noise {
			t.Errorf("%q: noise should be %v", message, noise)
		}
	}
}
