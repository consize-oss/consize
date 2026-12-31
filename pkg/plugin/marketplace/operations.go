package marketplace

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

const (
	OutcomeStarted   = "started"
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
)

// Operation is one durable line about a change to the installed plugins. A
// started operation with no later outcome was interrupted.
type Operation struct {
	OperationID string    `json:"operation_id"`
	Time        time.Time `json:"time"`
	Actor       string    `json:"actor"`
	Action      string    `json:"action"`
	ID          string    `json:"id"`
	Version     string    `json:"version,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	Source      string    `json:"source,omitempty"`
	Signer      string    `json:"signer_sha256,omitempty"`
	Outcome     string    `json:"outcome"`
	Detail      string    `json:"detail,omitempty"`
}

func operationsPath(root string) string { return filepath.Join(root, "operations.jsonl") }

func record(root string, o Operation) error {
	if o.OperationID == "" {
		o.OperationID = uuid.NewString()
	}
	o.Time = time.Now().UTC()
	if u, err := user.Current(); err == nil {
		o.Actor = u.Username
	}
	if len(o.Detail) > 1000 {
		o.Detail = o.Detail[:1000]
	}
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(operationsPath(root), os.O_CREATE|os.O_APPEND|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	// End a line that a crash left unfinished, so it cannot swallow this one.
	if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if _, readErr := f.ReadAt(last, info.Size()-1); readErr == nil && last[0] != '\n' {
			b = append([]byte{'\n'}, b...)
		}
	}
	// One write call keeps concurrent writers from interleaving a line.
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Sync(), f.Close())
}

// track records that an operation started and returns how to record its end.
// The operation must not run if its start cannot be recorded.
func track(root string, o Operation) (func(*Operation, error) error, error) {
	o.OperationID, o.Outcome = uuid.NewString(), OutcomeStarted
	if err := record(root, o); err != nil {
		return nil, err
	}
	return func(done *Operation, failure error) error {
		if done != nil {
			done.OperationID = o.OperationID
			o = *done
		}
		o.Outcome, o.Detail = OutcomeSucceeded, ""
		if failure != nil {
			o.Outcome, o.Detail = OutcomeFailed, failure.Error()
		}
		return errors.Join(failure, record(root, o))
	}, nil
}

// History returns the recorded operations, oldest first.
func History(root, id string) ([]Operation, error) {
	f, err := os.Open(operationsPath(root))
	if os.IsNotExist(err) {
		return []Operation{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := []Operation{}
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		var o Operation
		// A line torn by a crash is skipped; its started record remains.
		if json.Unmarshal(lines.Bytes(), &o) == nil && (id == "" || o.ID == id) {
			out = append(out, o)
		}
	}
	return out, lines.Err()
}
