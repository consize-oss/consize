package policy

import (
	"context"
	"errors"
	"time"
)

const (
	EventLoaded       = "policy.loaded"
	EventReloaded     = "policy.reloaded"
	EventReloadFailed = "policy.reload.failed"
	EventEvaluated    = "policy.evaluated"
)

// Event is reported to the observer for audit recording.
type Event struct {
	Type       string
	Actor      string
	ResourceID string
	Digest     string
	Error      string
	Rules      []Rule // the activated set, on load and reload
	Decision   *Decision
	At         time.Time
}

// Open loads the policy file and returns an engine that enforces it. An invalid
// file is an error: the caller must not fall back to the built-in policy.
func Open(ctx context.Context, path string, observer func(context.Context, Event)) (*Engine, error) {
	s, err := load(path)
	if err != nil {
		return nil, err
	}
	e := &Engine{path: path, observer: observer}
	e.active.Store(s)
	e.notify(ctx, Event{Type: EventLoaded, Digest: s.digest, Rules: s.rules})
	return e, nil
}

// Observe sets the audit observer. Call before the engine is shared.
func (e *Engine) Observe(observer func(context.Context, Event)) { e.observer = observer }

// Reload validates the configured file and swaps it in atomically. On failure
// the previous policy set stays active.
func (e *Engine) Reload(ctx context.Context) error {
	if e.path == "" {
		return errors.New("no policy file is configured")
	}
	s, err := load(e.path)
	if err != nil {
		e.notify(ctx, Event{Type: EventReloadFailed, Digest: e.Digest(), Error: PublicError(err)})
		return err
	}
	e.active.Store(s)
	e.notify(ctx, Event{Type: EventReloaded, Digest: s.digest, Rules: s.rules})
	return nil
}

// Digest identifies the active policy file, or "" for the built-in policy.
func (e *Engine) Digest() string {
	if s := e.active.Load(); s != nil {
		return s.digest
	}
	return ""
}

func (e *Engine) notify(ctx context.Context, event Event) {
	if e.observer == nil {
		return
	}
	event.At = time.Now().UTC()
	e.observer(ctx, event)
}
