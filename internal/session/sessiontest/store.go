// Package sessiontest is an in-memory identity store for tests of sessions. It
// follows the rules of the PostgreSQL store for the methods it implements.
package sessiontest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/consize-oss/consize/internal/limit"
	"github.com/consize-oss/consize/internal/store"
)

// Store implements what sessions need. Any other identity method panics.
type Store struct {
	store.IdentityStore

	mu       sync.Mutex
	Now      time.Time
	Users    map[string]store.User
	Factors  map[string][]store.MFAFactor
	Codes    map[string][]store.RecoveryCode
	Instance store.IdentityInstance
	// Credentials holds stored hashes by user ID.
	Credentials map[string]store.PasswordCredential
	// OneTime holds one-time tokens by their stored hash.
	OneTime map[string]store.OneTimeToken
	// Limits holds attempt counters, and LimitErr makes them unavailable.
	Limits   map[limit.Key]limit.State
	LimitErr error
	// Err is returned by every session lookup when set.
	Err      error
	sessions map[string]store.Session
	service  map[string]*serviceEntry
	Touches  int
}

func New() *Store {
	return &Store{Now: time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC), Users: map[string]store.User{},
		Factors: map[string][]store.MFAFactor{}, Codes: map[string][]store.RecoveryCode{}, sessions: map[string]store.Session{}, Credentials: map[string]store.PasswordCredential{}, OneTime: map[string]store.OneTimeToken{}, Limits: map[limit.Key]limit.State{},
		Instance: store.IdentityInstance{LocalSignInEnabled: true}}
}

// AddUser adds an active person whose ID and username are name.
func (s *Store) AddUser(name, role string, canApprove bool) {
	s.Users[name] = store.User{ID: name, Username: name, Email: name + "@example.com", DisplayName: name, Role: role, CanApprove: canApprove, Status: store.UserActive}
}

// AddFactor adds a factor, confirmed or not.
func (s *Store) AddFactor(userID, kind string, confirmed bool) {
	factor := store.MFAFactor{ID: fmt.Sprint(kind, len(s.Factors[userID])), UserID: userID, Type: kind}
	if confirmed {
		factor.ConfirmedAt = &s.Now
	}
	s.Factors[userID] = append(s.Factors[userID], factor)
}

// SetUser changes a person, as another request would.
func (s *Store) SetUser(id string, change func(*store.User)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user := s.Users[id]
	change(&user)
	s.Users[id] = user
}

func (s *Store) Advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Now = s.Now.Add(d)
}

func (s *Store) Clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Now
}

// Stored returns every key and value held, to check what was kept.
func (s *Store) Stored() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("%v", s.sessions)
}

func (s *Store) GetUser(_ context.Context, id string) (store.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.Users[id]
	if !ok {
		return store.User{}, store.ErrIdentityNotFound
	}
	return user, nil
}

func (s *Store) FindUser(_ context.Context, identifier string) (store.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return store.User{}, s.Err
	}
	for _, user := range s.Users {
		if strings.EqualFold(user.Username, identifier) || strings.EqualFold(user.Email, identifier) {
			return user, nil
		}
	}
	return store.User{}, store.ErrIdentityNotFound
}

// SetPasswordHash stores a hash as changed now.
func (s *Store) SetPasswordHash(_ context.Context, userID, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Credentials[userID] = store.PasswordCredential{UserID: userID, Hash: hash, ChangedAt: s.Now}
	return nil
}

func (s *Store) GetPasswordCredential(_ context.Context, userID string) (store.PasswordCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	credential, ok := s.Credentials[userID]
	if !ok {
		return store.PasswordCredential{}, store.ErrIdentityNotFound
	}
	return credential, nil
}

func (s *Store) UpgradePasswordHash(_ context.Context, userID, old, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if credential := s.Credentials[userID]; credential.Hash == old {
		credential.Hash = hash
		s.Credentials[userID] = credential
	}
	return nil
}

func (s *Store) ChangePassword(ctx context.Context, c store.PasswordChange) error {
	s.mu.Lock()
	credential := s.Credentials[c.UserID]
	s.mu.Unlock()
	if !credential.ChangedAt.Equal(c.CheckedAt) {
		return store.ErrCredentialChanged
	}
	if _, err := s.RotateSession(ctx, c.Session); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Now
	s.Credentials[c.UserID] = store.PasswordCredential{UserID: c.UserID, Hash: c.Hash, ChangedAt: credential.ChangedAt.Add(time.Microsecond)}
	for hash, session := range s.sessions {
		if session.UserID == c.UserID && session.ID != c.Session.ID && session.RevokedAt == nil {
			session.RevokedAt, session.RevokedReason = &now, "password_changed"
			s.sessions[hash] = session
		}
	}
	return nil
}

func (s *Store) ListMFAFactors(_ context.Context, userID string) ([]store.MFAFactor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Factors[userID], nil
}

func (s *Store) ListUnusedRecoveryCodes(_ context.Context, userID string) ([]store.RecoveryCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Codes[userID], nil
}

func (s *Store) GetIdentityInstance(context.Context) (store.IdentityInstance, error) {
	return s.Instance, s.Err
}

// LocalSignInExceptionsActive and the methods after it answer for a store where
// an operator has allowed nobody and left no notice.
func (s *Store) LocalSignInExceptionsActive(context.Context) (bool, error) { return false, s.Err }

func (s *Store) LocalSignInAllowed(context.Context, string) (bool, error) { return false, s.Err }

func (s *Store) ListAdministratorNotices(context.Context, string) ([]store.AdministratorNotice, error) {
	return nil, s.Err
}

func (s *Store) ReserveAttempt(_ context.Context, rules []limit.Rule) (limit.Decision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.LimitErr != nil {
		return limit.Decision{}, s.LimitErr
	}
	return limit.Reserve(rules, s.Limits, s.Now), nil
}

func (s *Store) SettleAttempt(_ context.Context, counted []limit.Rule, succeeded bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rule := range counted {
		s.Limits[rule.Key()] = rule.Settle(s.Limits[rule.Key()], succeeded, s.Now)
	}
	return nil
}

func (s *Store) GetOneTimeToken(_ context.Context, purpose string, hash []byte) (store.OneTimeToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.OneTime[string(hash)]
	if !ok || token.Purpose != purpose {
		return store.OneTimeToken{}, store.ErrIdentityNotFound
	}
	return token, nil
}

func (s *Store) live(session store.Session) bool {
	return session.RevokedAt == nil && session.IdleExpiresAt.After(s.Now) && session.AbsoluteExpiresAt.After(s.Now)
}

func (s *Store) CreateSession(_ context.Context, in store.NewSession) (store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Users[in.UserID].Status != store.UserActive {
		return store.Session{}, store.ErrIdentityNotFound
	}
	if in.CredentialChangedAt != nil && !s.Credentials[in.UserID].ChangedAt.Equal(*in.CredentialChangedAt) {
		return store.Session{}, store.ErrCredentialChanged
	}
	now := s.Now
	session := store.Session{ID: fmt.Sprint("session-", len(s.sessions)+1), UserID: in.UserID, AuthMethod: in.AuthMethod, MFAState: in.MFAState,
		CreatedAt: now, LastSeenAt: now, IdleExpiresAt: in.IdleExpiresAt, AbsoluteExpiresAt: in.AbsoluteExpiresAt}
	if in.StrongAuth {
		session.LastStrongAuthAt = &now
	}
	s.sessions[string(in.TokenHash)] = session
	return session, nil
}

func (s *Store) GetSessionByTokenHash(_ context.Context, hash []byte) (store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return store.Session{}, s.Err
	}
	session, ok := s.sessions[string(hash)]
	if !ok {
		return store.Session{}, store.ErrIdentityNotFound
	}
	if !s.live(session) {
		return store.Session{}, store.ErrSessionInactive
	}
	return session, nil
}

// update changes the live session with this ID.
func (s *Store) update(id string, change func(hash string, session *store.Session) string) (store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, session := range s.sessions {
		if session.ID != id || !s.live(session) {
			continue
		}
		next := change(hash, &session)
		if next == "" {
			break
		}
		delete(s.sessions, hash)
		s.sessions[next] = session
		return session, nil
	}
	return store.Session{}, store.ErrSessionInactive
}

func (s *Store) TouchSession(_ context.Context, id string, idle time.Time) (store.Session, error) {
	return s.update(id, func(hash string, session *store.Session) string {
		s.Touches++
		session.LastSeenAt, session.IdleExpiresAt = s.Now, idle
		if idle.After(session.AbsoluteExpiresAt) {
			session.IdleExpiresAt = session.AbsoluteExpiresAt
		}
		return hash
	})
}

func (s *Store) RotateSession(_ context.Context, r store.SessionRotation) (store.Session, error) {
	return s.update(r.ID, func(hash string, session *store.Session) string {
		if hash != string(r.OldTokenHash) {
			return ""
		}
		now := s.Now
		session.MFAState, session.LastSeenAt, session.IdleExpiresAt, session.AbsoluteExpiresAt = r.MFAState, now, r.IdleExpiresAt, r.AbsoluteExpiresAt
		if r.StrongAuth {
			session.LastStrongAuthAt = &now
		}
		return string(r.NewTokenHash)
	})
}

func (s *Store) RevokeSession(_ context.Context, id, reason string) error {
	_, err := s.update(id, func(hash string, session *store.Session) string {
		now := s.Now
		session.RevokedAt, session.RevokedReason = &now, reason
		return hash
	})
	return err
}
