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
	// ErrMFAIncomplete means the session has not passed its second factor.
	ErrMFAIncomplete = errors.New("session has not completed multi-factor authentication")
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

// Now is the time sessions are judged by.
func (m *Manager) Now() time.Time { return m.now() }

// Current is a live session and the person it belongs to, as stored now.
type Current struct {
	Session store.Session
	User    store.User
	State   State
	// Recovered is set when the person signed in with a recovery code and has
	// not yet set up a replacement factor. Such a session reaches only the
	// routes that manage factors.
	Recovered bool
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
func needsMFA(user store.User) bool {
	return user.Role == store.RoleAdmin || user.CanApprove || user.MustEnrolMFA
}

// NeedsMFA reports whether a person must use a second factor to sign in with a
// password: an Instance administrator, or anyone who can approve changes.
func NeedsMFA(user store.User) bool { return needsMFA(user) }

// Start begins a session after a correct password or SSO sign-in, and returns
// its token. Nothing about an earlier session is reused. A password session
// stays limited until MFA completes when the person has a factor or needs one.
func (m *Manager) Start(ctx context.Context, userID, method string) (string, Current, error) {
	return m.start(ctx, userID, method, nil, nil)
}

// StartWithSSO begins a session for a sign-in the provider verified and Consize
// allowed. It returns store.ErrSSOChanged if the provider's settings or the
// person's access have changed since that decision.
func (m *Manager) StartWithSSO(ctx context.Context, userID string, proof store.SSOSessionProof) (string, Current, error) {
	return m.start(ctx, userID, store.AuthOIDC, nil, &proof)
}

// StartWithPassword begins a session for a password that was correct when it
// was last changed at changedAt. It returns store.ErrCredentialChanged if the
// password has changed since.
func (m *Manager) StartWithPassword(ctx context.Context, userID string, changedAt time.Time) (string, Current, error) {
	return m.start(ctx, userID, store.AuthLocal, &changedAt, nil)
}

func (m *Manager) start(ctx context.Context, userID, method string, passwordChangedAt *time.Time, proof *store.SSOSessionProof) (string, Current, error) {
	user, err := m.store.GetUser(ctx, userID)
	if err != nil {
		return "", Current{}, err
	}
	enrolled, err := m.enrolled(ctx, userID)
	if err != nil {
		return "", Current{}, err
	}
	now := m.now()
	input := store.NewSession{UserID: userID, AuthMethod: method, MFAState: store.MFANotRequired, StrongAuth: true, CredentialChangedAt: passwordChangedAt, SSO: proof,
		IdleExpiresAt: now.Add(IdleLifetime), AbsoluteExpiresAt: now.Add(AbsoluteLifetime)}
	if method == store.AuthLocal && (enrolled || needsMFA(user)) {
		input.MFAState, input.StrongAuth = store.MFAPending, false
		input.IdleExpiresAt, input.AbsoluteExpiresAt = now.Add(PartialLifetime), now.Add(PartialLifetime)
		// A person with no factor yet has only just typed their password, which
		// is what lets them start enrolment without a second prompt. A person
		// with a factor has not finished signing in, so nothing is recent.
		input.StrongAuth = !enrolled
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
	// Every request looks at the person's factors, so a session that was fully
	// signed in cannot outlive the removal of the factor that made it so, for a
	// person who must have one.
	enrolled := false
	if session.AuthMethod == store.AuthLocal {
		if enrolled, err = m.enrolled(ctx, user.ID); err != nil {
			return Current{}, err
		}
	}
	current := Current{Session: session, User: user, State: state(session, user, enrolled), Recovered: session.MFAState == store.MFARecovered}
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

// EnrolmentConfirmed makes a session that has just activated a factor a fully
// verified one, under a new token. A session that was limited for lack of a
// factor gets the full lifetimes; one that was already active keeps its own.
func (m *Manager) EnrolmentConfirmed(ctx context.Context, token string) (string, error) {
	now := m.now()
	return m.rotate(ctx, token, func(s store.Session) (time.Time, time.Time) {
		if s.MFAState == store.MFAPending || s.MFAState == store.MFARecovered {
			return now.Add(IdleLifetime), now.Add(AbsoluteLifetime)
		}
		return m.sameExpiry(s)
	}, store.MFAVerified)
}

// RecoveryUsed turns a partial session into a restricted one after a recovery
// code. The session reaches only what is needed to set up a replacement factor,
// and for no longer than a partial session does.
func (m *Manager) RecoveryUsed(ctx context.Context, token string) (string, error) {
	now := m.now()
	return m.rotate(ctx, token, func(store.Session) (time.Time, time.Time) {
		return now.Add(PartialLifetime), now.Add(PartialLifetime)
	}, store.MFARecovered)
}

// Reauthenticated records that the person confirmed their identity again, and
// replaces the token. It never extends the absolute expiry.
//
// A session that still owes its second factor cannot be confirmed: that would
// open the recent-authentication window without the factor.
func (m *Manager) Reauthenticated(ctx context.Context, token string) (string, error) {
	current, err := m.Resolve(ctx, token)
	if err != nil {
		return "", err
	}
	if current.State == MFARequired {
		return "", ErrMFAIncomplete
	}
	next, _, rotation, err := m.rotation(ctx, token, m.sameExpiry, current.Session.MFAState)
	if err != nil {
		return "", err
	}
	if _, err = m.store.RotateSession(ctx, rotation); err != nil {
		return "", lookupError(err)
	}
	return next, nil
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
			return fail(ErrMFAIncomplete)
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
	// A provider's sign-in carries the provider's MFA. The person's local
	// factors are not looked up for it, so they must not decide anything here.
	if session.AuthMethod == store.AuthOIDC {
		return Active
	}
	required := needsMFA(user)
	switch session.MFAState {
	case store.MFAVerified:
		if required && !enrolled {
			return MFAEnrolmentRequired
		}
		return Active
	case store.MFARecovered:
		// Limited until the lost factor is replaced. A person who has no factor
		// and does not need one has nothing to replace.
		if required || enrolled {
			return MFAEnrolmentRequired
		}
		return Active
	case store.MFANotRequired:
		switch {
		case enrolled:
			// A factor was added after this session began, so it must pass it.
			return MFARequired
		case required:
			return MFAEnrolmentRequired
		}
		return Active
	}
	// Pending: the password is checked and the second factor is not.
	switch {
	case enrolled:
		return MFARequired
	case required:
		return MFAEnrolmentRequired
	}
	// The role that needed MFA was taken away before it was done, and there is no
	// factor to ask for.
	return Active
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
