package contracttest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/consize-oss/consize/pkg/plugin"
)

// Provider identity rules apply to every action plugin, whatever the provider:
//
//   - A connection reads with its read identity and writes with its write
//     identity. Neither does the other's work.
//   - A connection with no write identity refuses to dispatch.
//   - A provider refusal is reported as one (plugin.ProviderDenied) and ends the
//     attempt: no second write, and no other identity.

// Identity roles a ProviderCall can be made under.
const (
	ReadIdentity  = "read"
	WriteIdentity = "write"
)

// ProviderCall is one request the plugin sent to the provider. Reads fetch or
// list state. Writes are everything that needs write permission, including dry
// runs and permission reviews made on the write identity's behalf.
type ProviderCall struct {
	Identity string
	Write    bool
}

// IdentityConnection is a plugin connection to a recording provider.
type IdentityConnection struct {
	// Read performs the plugin's discovery, preflight reads and verification.
	Read func(context.Context) error
	// Dispatch applies one authorized change.
	Dispatch func(context.Context) error
	// Calls lists what reached the provider so far.
	Calls func() []ProviderCall
}

// IdentitySetup builds a fresh connection. writable gives it a write identity;
// denyWrites makes the provider refuse that identity's writes.
type IdentitySetup func(writable, denyWrites bool) (IdentityConnection, error)

// CheckProviderIdentities fails the test if the plugin breaks an identity rule.
func CheckProviderIdentities(t *testing.T, setup IdentitySetup) {
	t.Helper()
	if err := VerifyProviderIdentities(context.Background(), setup); err != nil {
		t.Fatal(err)
	}
}

// VerifyProviderIdentities reports the first identity rule the plugin breaks.
func VerifyProviderIdentities(ctx context.Context, setup IdentitySetup) error {
	crossed := func(calls []ProviderCall) error {
		for _, call := range calls {
			switch {
			case call.Identity == WriteIdentity && !call.Write:
				return errors.New("the write identity was used to read")
			case call.Identity == ReadIdentity && call.Write:
				return errors.New("the read identity was used to write")
			case call.Identity != ReadIdentity && call.Identity != WriteIdentity:
				return fmt.Errorf("an unknown identity %q was used", call.Identity)
			}
		}
		return nil
	}
	writes := func(calls []ProviderCall) int {
		return len(slices.DeleteFunc(slices.Clone(calls), func(c ProviderCall) bool { return !c.Write }))
	}

	connection, err := setup(true, false)
	if err != nil {
		return err
	}
	if err := connection.Read(ctx); err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if writes(connection.Calls()) != 0 {
		return errors.New("reading sent a write")
	}
	if err := connection.Dispatch(ctx); err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	if err := crossed(connection.Calls()); err != nil {
		return err
	}
	if writes(connection.Calls()) == 0 {
		return errors.New("dispatch sent no write")
	}

	readOnly, err := setup(false, false)
	if err != nil {
		return err
	}
	if err := readOnly.Read(ctx); err != nil {
		return fmt.Errorf("read on a read-only connection: %w", err)
	}
	if err := readOnly.Dispatch(ctx); err == nil {
		return errors.New("a read-only connection dispatched")
	}
	if writes(readOnly.Calls()) != 0 {
		return errors.New("a read-only connection sent a write")
	}

	denied, err := setup(true, true)
	if err != nil {
		return err
	}
	err = denied.Dispatch(ctx)
	if !plugin.ProviderDenied(err) {
		return fmt.Errorf("a refused dispatch was not reported as a provider denial: %v", err)
	}
	if err := crossed(denied.Calls()); err != nil {
		return fmt.Errorf("after a denial, %w", err)
	}
	if n := writes(denied.Calls()); n != 1 {
		return fmt.Errorf("a refused write was sent %d times", n)
	}
	return nil
}
