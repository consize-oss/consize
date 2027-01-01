// Package session gives a signed-in browser a server-side session. The browser
// holds a random token in a cookie that scripts cannot read; the database
// holds only its hash.
package session

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/store"
)

// Lifetimes accepted in ADR 0005, and the limit on a session that has not
// finished MFA from the API contract.
const (
	IdleLifetime     = time.Hour
	AbsoluteLifetime = 12 * time.Hour
	PartialLifetime  = 10 * time.Minute
	RecentAuth       = 10 * time.Minute

	// touchInterval limits how often activity is written. A session can end up
	// to this much earlier than IdleLifetime after the last request.
	touchInterval = time.Minute
)

// State is how far a session has got. Only an active session can reach the
// product.
type State string

const (
	Active               State = "active"
	MFARequired          State = "mfa_required"
	MFAEnrolmentRequired State = "mfa_enrolment_required"
)

var (
	// ErrUnknown means no session has this token.
	ErrUnknown = errors.New("session is not recognized")
	// ErrEnded means the session expired or was revoked.
	ErrEnded = errors.New("session has ended")
)

// Store is the part of the identity store that sessions use.
type Store interface {
	GetUser(ctx context.Context, id string) (store.User, error)
	ListMFAFactors(ctx context.Context, userID string) ([]store.MFAFactor, error)
	CreateSession(ctx context.Context, session store.NewSession) (store.Session, error)
	GetSessionByTokenHash(ctx context.Context, hash []byte) (store.Session, error)
	TouchSession(ctx context.Context, id string, idleExpiresAt time.Time) (store.Session, error)
	RotateSession(ctx context.Context, rotation store.SessionRotation) (store.Session, error)
	RevokeSession(ctx context.Context, id, reason string) error
	ChangePassword(ctx context.Context, change store.PasswordChange) error
}

type Manager struct {
	store Store
	now   func() time.Time
}

func NewManager(st Store) *Manager { return &Manager{store: st, now: time.Now} }

// WithClock replaces the clock, for tests.
func (m *Manager) WithClock(now func() time.Time) *Manager {
	m.now = now
	return m
}

// Current is a live session and the person it belongs to, as stored now.
type Current struct {
	Session store.Session
	User    store.User
	State   State
}

// Identity is who the session acts as. It carries the role as stored now, so a
// role change applies to the next request.
func (c Current) Identity() auth.Identity {
	return auth.Identity{Subject: c.User.ID, Role: c.User.Role, Kind: auth.KindUser, CanApprove: c.User.CanApprove}
}

// RecentAuthUntil is when the session stops counting as recently
// authenticated. It is zero if the person has not authenticated strongly.
func (c Current) RecentAuthUntil() time.Time {
	if c.Session.LastStrongAuthAt == nil {
		return time.Time{}
	}
	return c.Session.LastStrongAuthAt.Add(RecentAuth)
}

// Recent reports whether the person confirmed their identity recently enough
// for a sensitive change.
func (m *Manager) Recent(c Current) bool { return m.now().Before(c.RecentAuthUntil()) }

// needsMFA reports whether a person must use MFA to sign in with a password.
// SSO relies on the provider's MFA.
func needsMFA(user store.User) bool { return user.Role == store.RoleAdmin || user.CanApprove }

// Start begins a session after a correct password or SSO sign-in, and returns
// its token. Nothing about an earlier session is reused. A password session
// stays limited until MFA completes when the person has a factor or needs one.
func (m *Manager) Start(ctx context.Context, userID, method string) (string, Current, error) {
	return m.start(ctx, userID, method, nil)
}

// StartWithPassword begins a session for a password that was correct when it
// was last changed at changedAt. It returns store.ErrCredentialChanged if the
// password has changed since.
func (m *Manager) StartWithPassword(ctx context.Context, userID string, changedAt time.Time) (string, Current, error) {
	return m.start(ctx, userID, store.AuthLocal, &changedAt)
}

func (m *Manager) start(ctx context.Context, userID, method string, passwordChangedAt *time.Time) (string, Current, error) {
	user, err := m.store.GetUser(ctx, userID)
	if err != nil {
		return "", Current{}, err
	}
	enrolled, err := m.enrolled(ctx, userID)
	if err != nil {
		return "", Current{}, err
	}
	now := m.now()
	input := store.NewSession{UserID: userID, AuthMethod: method, MFAState: store.MFANotRequired, StrongAuth: true, CredentialChangedAt: passwordChangedAt,
		IdleExpiresAt: now.Add(IdleLifetime), AbsoluteExpiresAt: now.Add(AbsoluteLifetime)}
	if method == store.AuthLocal && (enrolled || needsMFA(user)) {
		input.MFAState, input.StrongAuth = store.MFAPending, false
		input.IdleExpiresAt, input.AbsoluteExpiresAt = now.Add(PartialLifetime), now.Add(PartialLifetime)
	}
	token, hash, err := store.NewOneTimeSecret()
	if err != nil {
		return "", Current{}, err
	}
	input.TokenHash = hash
	session, err := m.store.CreateSession(ctx, input)
	if err != nil {
		return "", Current{}, err
	}
	return token, Current{Session: session, User: user, State: state(session, user, enrolled)}, nil
}

// Resolve returns the live session for a token. It reads the session and the
// person from the database every time, so revocation, disabling an account and
// role changes apply to the next request.
func (m *Manager) Resolve(ctx context.Context, token string) (Current, error) {
	session, err := m.store.GetSessionByTokenHash(ctx, store.HashOneTimeSecret(token))
	if err != nil {
		return Current{}, lookupError(err)
	}
	user, err := m.store.GetUser(ctx, session.UserID)
	if err != nil {
		return Current{}, lookupError(err)
	}
	if user.Status != store.UserActive {
		return Current{}, ErrEnded
	}
	enrolled := false
	if session.MFAState != store.MFAVerified {
		if enrolled, err = m.enrolled(ctx, user.ID); err != nil {
			return Current{}, err
		}
	}
	current := Current{Session: session, User: user, State: state(session, user, enrolled)}
	// Activity extends only a full session; a partial one has a fixed limit.
	if now := m.now(); current.State == Active && now.Sub(session.LastSeenAt) >= touchInterval {
		if current.Session, err = m.store.TouchSession(ctx, session.ID, now.Add(IdleLifetime)); err != nil {
			return Current{}, lookupError(err)
		}
	}
	return current, nil
}

// CompleteMFA turns a partial session into a full one under a new token. The
// old token stops working. The caller must have checked the factor.
func (m *Manager) CompleteMFA(ctx context.Context, token string) (string, error) {
	now := m.now()
	return m.rotate(ctx, token, func(store.Session) (time.Time, time.Time) {
		return now.Add(IdleLifetime), now.Add(AbsoluteLifetime)
	}, store.MFAVerified)
}

// Reauthenticated records that the person confirmed their identity again, and
// replaces the token. It never extends the absolute expiry.
func (m *Manager) Reauthenticated(ctx context.Context, token string) (string, error) {
	return m.rotate(ctx, token, m.sameExpiry, "")
}

// ChangePassword stores a new password hash, ends the person's other sessions
// and replaces this one's token. It does not count as confirming identity.
func (m *Manager) ChangePassword(ctx context.Context, token, hash string, checkedAt time.Time) (string, error) {
	next, session, rotation, err := m.rotation(ctx, token, m.sameExpiry, "")
	if err != nil {
		return "", err
	}
	rotation.StrongAuth = false
	if err = m.store.ChangePassword(ctx, store.PasswordChange{UserID: session.UserID, Hash: hash, CheckedAt: checkedAt, Session: rotation}); err != nil {
		return "", lookupError(err)
	}
	return next, nil
}

func (m *Manager) sameExpiry(s store.Session) (idle, absolute time.Time) {
	idle = m.now().Add(IdleLifetime)
	if idle.After(s.AbsoluteExpiresAt) {
		idle = s.AbsoluteExpiresAt
	}
	return idle, s.AbsoluteExpiresAt
}

func (m *Manager) rotate(ctx context.Context, token string, expiry func(store.Session) (idle, absolute time.Time), mfaState string) (string, error) {
	next, _, rotation, err := m.rotation(ctx, token, expiry, mfaState)
	if err != nil {
		return "", err
	}
	if _, err = m.store.RotateSession(ctx, rotation); err != nil {
		return "", lookupError(err)
	}
	return next, nil
}

// rotation prepares the replacement of a live session's token.
func (m *Manager) rotation(ctx context.Context, token string, expiry func(store.Session) (idle, absolute time.Time), mfaState string) (string, store.Session, store.SessionRotation, error) {
	fail := func(err error) (string, store.Session, store.SessionRotation, error) {
		return "", store.Session{}, store.SessionRotation{}, err
	}
	old := store.HashOneTimeSecret(token)
	session, err := m.store.GetSessionByTokenHash(ctx, old)
	if err != nil {
		return fail(lookupError(err))
	}
	if mfaState == "" {
		mfaState = session.MFAState
		if mfaState == store.MFAPending {
			return fail(errors.New("a session waiting for MFA cannot be confirmed without it"))
		}
	}
	next, hash, err := store.NewOneTimeSecret()
	if err != nil {
		return fail(err)
	}
	idle, absolute := expiry(session)
	return next, session, store.SessionRotation{ID: session.ID, OldTokenHash: old, NewTokenHash: hash,
		MFAState: mfaState, StrongAuth: true, IdleExpiresAt: idle, AbsoluteExpiresAt: absolute}, nil
}

// End revokes one session.
func (m *Manager) End(ctx context.Context, id, reason string) error {
	return m.store.RevokeSession(ctx, id, reason)
}

func (m *Manager) enrolled(ctx context.Context, userID string) (bool, error) {
	factors, err := m.store.ListMFAFactors(ctx, userID)
	if err != nil {
		return false, err
	}
	for _, factor := range factors {
		if factor.ConfirmedAt != nil {
			return true, nil
		}
	}
	return false, nil
}

// state is decided on every request. A person who gains a role that needs MFA
// is held back even if their session began without it.
func state(session store.Session, user store.User, enrolled bool) State {
	switch {
	case session.MFAState == store.MFAVerified,
		session.MFAState == store.MFANotRequired && (session.AuthMethod == store.AuthOIDC || !needsMFA(user)):
		return Active
	case enrolled:
		return MFARequired
	}
	return MFAEnrolmentRequired
}

func lookupError(err error) error {
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		return ErrUnknown
	case errors.Is(err, store.ErrSessionInactive):
		return ErrEnded
	}
	return err
}

// CSRFToken is the value a page must send back in a header. It is derived from
// the session token, so it belongs to one session, needs no storage and does
// not reveal the token.
func CSRFToken(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("consize/csrf/v1"))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// ValidCSRF reports whether presented is the CSRF token of this session.
func ValidCSRF(token, presented string) bool {
	return hmac.Equal([]byte(CSRFToken(token)), []byte(presented))
}
