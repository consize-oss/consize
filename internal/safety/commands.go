package safety

import (
	"errors"
	"fmt"

	"github.com/consize-oss/consize/internal/store"
)

// Why an operator command on a job was refused. The API turns each into a
// stable code, so the text can change without breaking a client.
var (
	ErrNotUnresolved       = errors.New("the job is not waiting for an operator")
	ErrRecoveryUnavailable = errors.New("recovery plugin unavailable")
	ErrExternalDrift       = errors.New("external drift must be reconciled by the operator before retrying recovery")
	ErrRecoveryBlocked     = errors.New("policy blocked recovery")
	ErrInspectionFailed    = errors.New("resource inspection failed")
	ErrStoreUnavailable    = errors.New("job store unavailable")
)

// storeFailure marks a store error that does not say anything about the job, so
// its text is not returned to the caller.
func storeFailure(err error) error {
	for _, known := range []error{store.ErrNotFound, store.ErrJobBusy, store.ErrJobChanged, store.ErrLeaseLost} {
		if errors.Is(err, known) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
}
