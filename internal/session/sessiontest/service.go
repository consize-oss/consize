package sessiontest

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/consize-oss/consize/internal/store"
)

// serviceEntry is one credential with the digests that open it. The rules for
// revocation, expiry and overlap follow the PostgreSQL store.
type serviceEntry struct {
	credential    store.ServiceCredential
	current       string
	previous      string
	previousUntil time.Time
}

func (s *Store) CreateServiceCredential(_ context.Context, in store.NewServiceCredential) (store.ServiceCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.service == nil {
		s.service = map[string]*serviceEntry{}
	}
	id := fmt.Sprintf("svc_%032d", len(s.service)+1)
	c := store.ServiceCredential{ID: id, Name: in.Name, Purpose: in.Purpose, Permissions: in.Permissions, CreatedBy: in.CreatedBy, CreatedAt: s.Now, ExpiresAt: in.ExpiresAt}
	s.service[id] = &serviceEntry{credential: c, current: string(in.Digest)}
	return c, nil
}

func (s *Store) ListServiceCredentials(context.Context) ([]store.ServiceCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.ServiceCredential{}
	for _, e := range s.service {
		out = append(out, e.credential)
	}
	slices.SortFunc(out, func(a, b store.ServiceCredential) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func (s *Store) RotateServiceCredential(_ context.Context, id string, in store.ServiceCredentialRotation) (store.ServiceCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.service[id]
	if e == nil || e.credential.RevokedAt != nil {
		return store.ServiceCredential{}, store.ErrIdentityNotFound
	}
	next := e.credential.ExpiresAt
	if in.ExpiresAt != nil {
		next = *in.ExpiresAt
	}
	if !next.After(s.Now) {
		return store.ServiceCredential{}, store.ErrInvalidIdentityInput
	}
	until := s.Now.Add(in.Overlap)
	if e.credential.ExpiresAt.Before(until) {
		until = e.credential.ExpiresAt
	}
	e.previous, e.previousUntil, e.current = e.current, until, string(in.Digest)
	now := s.Now
	e.credential.ExpiresAt, e.credential.RotatedBy, e.credential.RotatedAt = next, in.RotatedBy, &now
	return e.credential, nil
}

func (s *Store) RevokeServiceCredential(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.service[id]
	if e == nil {
		return store.ErrIdentityNotFound
	}
	if e.credential.RevokedAt == nil {
		now := s.Now
		e.credential.RevokedAt = &now
	}
	return nil
}

func (s *Store) UseServiceCredential(_ context.Context, digest []byte) (store.ServiceCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return store.ServiceCredential{}, s.Err
	}
	for _, e := range s.service {
		matches := e.current == string(digest) || e.previous == string(digest) && e.previousUntil.After(s.Now)
		if matches && e.credential.RevokedAt == nil && e.credential.ExpiresAt.After(s.Now) {
			now := s.Now
			e.credential.LastUsedAt = &now
			return e.credential, nil
		}
	}
	return store.ServiceCredential{}, store.ErrCredentialRejected
}

func (s *Store) ServiceCredentialActive(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.service[id]
	return e != nil && e.credential.RevokedAt == nil && e.credential.ExpiresAt.After(s.Now), nil
}

func (s *Store) RecordExpiredServiceCredentials(context.Context) error { return nil }
