package contracttest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/consize-oss/consize/pkg/plugin"
)

// fakeConnection behaves correctly unless a fault is named.
func fakeConnection(fault string) IdentitySetup {
	return func(writable, denyWrites bool) (IdentityConnection, error) {
		calls := []ProviderCall{}
		refusal := &plugin.RuntimeError{Code: plugin.FailureInvalidRequest, Provider: &plugin.FailureDetails{Code: "forbidden"}}
		return IdentityConnection{
			Read: func(context.Context) error {
				identity := ReadIdentity
				if fault == "reads with writer" {
					identity = WriteIdentity
				}
				calls = append(calls, ProviderCall{Identity: identity})
				return nil
			},
			Dispatch: func(context.Context) error {
				if !writable && fault != "writes when read-only" {
					return errors.New("read-only")
				}
				calls = append(calls, ProviderCall{Identity: WriteIdentity, Write: true})
				if !denyWrites {
					return nil
				}
				switch fault {
				case "falls back":
					calls = append(calls, ProviderCall{Identity: ReadIdentity, Write: true})
				case "retries":
					calls = append(calls, ProviderCall{Identity: WriteIdentity, Write: true})
				case "hides the denial":
					return errors.New("failed")
				}
				return refusal
			},
			Calls: func() []ProviderCall { return calls },
		}, nil
	}
}

func TestProviderIdentityRulesCatchEachFault(t *testing.T) {
	CheckProviderIdentities(t, fakeConnection(""))
	for fault, want := range map[string]string{
		"reads with writer":     "write identity was used to read",
		"writes when read-only": "read-only connection dispatched",
		"falls back":            "read identity was used to write",
		"retries":               "sent 2 times",
		"hides the denial":      "not reported as a provider denial",
	} {
		t.Run(fault, func(t *testing.T) {
			err := VerifyProviderIdentities(context.Background(), fakeConnection(fault))
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want %q", err, want)
			}
		})
	}
}
