package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/store"
)

const (
	// A credential expiring within this is reported as expiring.
	expiringWithin = 14 * 24 * time.Hour
	// A live credential not used for this long is reported as unused.
	unusedAfter = 30 * 24 * time.Hour
)

var (
	refuseBearer         = &refusal{http.StatusUnauthorized, "not_signed_in", "invalid bearer token"}
	refuseCredentialGone = &refusal{http.StatusNotFound, "not_found", "there is no active service credential with that ID"}
	refuseNotGrantable   = &refusal{http.StatusConflict, "permission_not_grantable", "that permission cannot be given to a service credential"}
	refuseNotAdmin       = &refusal{http.StatusForbidden, "permission_denied", "only an active administrator manages service credentials"}
	noCredentialStore    = "service credentials need the postgres store"
)

// serviceCredential returns a presented bearer value that names itself a
// managed credential.
func (s *Server) serviceCredential(r *http.Request) (string, bool) {
	value, ok := auth.Bearer(r)
	return value, ok && s.auth.Enabled() && s.credentials != nil && strings.HasPrefix(value, auth.ServiceCredentialPrefix)
}

func (s *Server) identifyService(r *http.Request, presented string) (caller, *refusal) {
	found, err := s.credentials.UseServiceCredential(r.Context(), serviceCredentialDigest(presented))
	switch {
	case errors.Is(err, store.ErrCredentialRejected):
		return caller{}, refuseBearer
	case err != nil:
		slog.Error("service credential lookup failed", "error", err)
		return caller{}, refuseUnavailable
	}
	return caller{identity: auth.Identity{Subject: found.ID, Name: found.Name, Kind: auth.KindService, Grants: auth.NewPermissionSet(found.Permissions...)}}, nil
}

func serviceCredentialDigest(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

// newCredentialValue returns 256 random bits behind the recognizable prefix,
// and the digest that is stored instead of it.
func newCredentialValue() (string, []byte, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", nil, err
	}
	value := auth.ServiceCredentialPrefix + base64.RawURLEncoding.EncodeToString(random[:])
	return value, serviceCredentialDigest(value), nil
}

type serviceCredentialView struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Purpose     string            `json:"purpose,omitempty"`
	Permissions []auth.Permission `json:"permissions"`
	Status      string            `json:"status"`
	Unused      bool              `json:"unused"`
	CreatedBy   string            `json:"created_by"`
	CreatedAt   time.Time         `json:"created_at"`
	ExpiresAt   time.Time         `json:"expires_at"`
	RotatedBy   string            `json:"rotated_by,omitempty"`
	RotatedAt   *time.Time        `json:"rotated_at,omitempty"`
	LastUsedAt  *time.Time        `json:"last_used_at,omitempty"`
	RevokedAt   *time.Time        `json:"revoked_at,omitempty"`
}

type issuedCredential struct {
	Credential serviceCredentialView `json:"credential"`
	Value      string                `json:"value"`
}

func viewCredential(c store.ServiceCredential, now time.Time) serviceCredentialView {
	view := serviceCredentialView{ID: c.ID, Name: c.Name, Purpose: c.Purpose, Permissions: c.Permissions, Status: "active",
		CreatedBy: c.CreatedBy, CreatedAt: c.CreatedAt, ExpiresAt: c.ExpiresAt, RotatedBy: c.RotatedBy, RotatedAt: c.RotatedAt,
		LastUsedAt: c.LastUsedAt, RevokedAt: c.RevokedAt}
	switch {
	case c.RevokedAt != nil:
		view.Status = "revoked"
	case !c.ExpiresAt.After(now):
		view.Status = "expired"
	case c.ExpiresAt.Sub(now) <= expiringWithin:
		view.Status = "expiring"
	}
	if view.Status == "active" || view.Status == "expiring" {
		last := c.CreatedAt
		if c.LastUsedAt != nil {
			last = *c.LastUsedAt
		}
		view.Unused = now.Sub(last) >= unusedAfter
	}
	return view
}

func (s *Server) writeCredentialError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrIdentityNotFound):
		refuseCredentialGone.write(w)
	case errors.Is(err, store.ErrNotAdministrator):
		refuseNotAdmin.write(w)
	case errors.Is(err, store.ErrInvalidIdentityInput):
		refuseInvalidRequest.write(w)
	default:
		slog.Error("service credential change failed", "error", err)
		refuseUnavailable.write(w)
	}
}

func (s *Server) credentialStore(w http.ResponseWriter) bool {
	if s.credentials == nil {
		writeConflict(w, http.StatusServiceUnavailable, "unavailable", noCredentialStore)
		return false
	}
	return true
}

func expiryProblem(expires, now time.Time) []violation {
	if !expires.After(now) || expires.After(now.Add(store.MaxServiceCredentialLifetime)) {
		return []violation{{"expires_at", "choose a time in the future, at most 365 days from now"}}
	}
	return nil
}

func (s *Server) handleServiceCredentials(w http.ResponseWriter, r *http.Request) {
	if !s.credentialStore(w) {
		return
	}
	ctx, now := r.Context(), s.now()
	if r.Method == http.MethodGet {
		found, err := s.credentials.ListServiceCredentials(ctx)
		if err != nil {
			s.writeCredentialError(w, err)
			return
		}
		views := make([]serviceCredentialView, 0, len(found))
		for _, c := range found {
			views = append(views, viewCredential(c, now))
		}
		writeJSON(w, http.StatusOK, map[string]any{"credentials": views})
		return
	}
	var in struct {
		Name        string            `json:"name"`
		Purpose     string            `json:"purpose"`
		Permissions []auth.Permission `json:"permissions"`
		ExpiresAt   time.Time         `json:"expires_at"`
	}
	if !decodeAccess(w, r, &in) {
		return
	}
	in.Name, in.Purpose = strings.TrimSpace(in.Name), strings.TrimSpace(in.Purpose)
	var problems []violation
	if in.Name == "" || !store.ValidCredentialText(in.Name, 128) {
		problems = append(problems, violation{"name", "enter a name of up to 128 printable characters"})
	}
	if !store.ValidCredentialText(in.Purpose, 512) {
		problems = append(problems, violation{"purpose", "use up to 512 printable characters"})
	}
	if len(in.Permissions) == 0 || slices.ContainsFunc(in.Permissions, func(p auth.Permission) bool { return !p.Valid() }) {
		problems = append(problems, violation{"permissions", "choose at least one known permission"})
	}
	problems = append(problems, expiryProblem(in.ExpiresAt, now)...)
	if len(problems) > 0 {
		writeViolations(w, problems...)
		return
	}
	if slices.ContainsFunc(in.Permissions, func(p auth.Permission) bool { return !auth.Grantable(p) }) {
		refuseNotGrantable.write(w)
		return
	}
	value, digest, err := newCredentialValue()
	if err != nil {
		s.writeCredentialError(w, err)
		return
	}
	identity, _ := auth.FromContext(ctx)
	created, err := s.credentials.CreateServiceCredential(ctx, store.NewServiceCredential{
		Name: in.Name, Purpose: in.Purpose, Permissions: in.Permissions, ExpiresAt: in.ExpiresAt, CreatedBy: identity.Subject, Digest: digest})
	if err != nil {
		s.writeCredentialError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, issuedCredential{viewCredential(created, now), value})
}

func (s *Server) handleRotateServiceCredential(w http.ResponseWriter, r *http.Request) {
	if !s.credentialStore(w) {
		return
	}
	var in struct {
		ExpiresAt *time.Time `json:"expires_at"`
		Overlap   *int64     `json:"overlap_seconds"`
	}
	// The body is optional.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || len(body) > 0 && !decodeStrict(body, &in) {
		refuseInvalidRequest.write(w)
		return
	}
	now := s.now()
	overlap := store.DefaultRotationOverlap
	var problems []violation
	if in.Overlap != nil {
		if *in.Overlap < 0 || *in.Overlap > int64(store.MaxRotationOverlap/time.Second) {
			problems = append(problems, violation{"overlap_seconds", "choose from 0 to 86400 seconds"})
		}
		overlap = time.Duration(*in.Overlap) * time.Second
	}
	if in.ExpiresAt != nil {
		problems = append(problems, expiryProblem(*in.ExpiresAt, now)...)
	}
	if len(problems) > 0 {
		writeViolations(w, problems...)
		return
	}
	value, digest, err := newCredentialValue()
	if err != nil {
		s.writeCredentialError(w, err)
		return
	}
	identity, _ := auth.FromContext(r.Context())
	rotated, err := s.credentials.RotateServiceCredential(r.Context(), r.PathValue("id"),
		store.ServiceCredentialRotation{RotatedBy: identity.Subject, Digest: digest, ExpiresAt: in.ExpiresAt, Overlap: overlap})
	if errors.Is(err, store.ErrInvalidIdentityInput) {
		// The request was checked above, so the kept expiry has passed.
		writeViolations(w, violation{"expires_at", "this credential has expired; choose a new expiry"})
		return
	}
	if err != nil {
		s.writeCredentialError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, issuedCredential{viewCredential(rotated, now), value})
}

func (s *Server) handleRevokeServiceCredential(w http.ResponseWriter, r *http.Request) {
	if !s.credentialStore(w) {
		return
	}
	if err := s.credentials.RevokeServiceCredential(r.Context(), r.PathValue("id")); err != nil {
		s.writeCredentialError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
