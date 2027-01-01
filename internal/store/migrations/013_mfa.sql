-- Second factors: replay protection for one-time codes, a session state for
-- sign-in with a recovery code, and counters that stop guessing.

-- The last time step of a one-time code that was accepted for this factor. A
-- code for the same step or an earlier one is refused, so no code is used twice.
ALTER TABLE mfa_factors ADD COLUMN last_totp_step bigint CHECK (last_totp_step IS NULL OR last_totp_step >= 0);

-- A session that signed in with a recovery code is 'recovered': it can read and
-- manage its own factors but cannot change anything until a new factor is set up.
ALTER TABLE auth_sessions DROP CONSTRAINT auth_sessions_mfa_state_check;
ALTER TABLE auth_sessions ADD CONSTRAINT auth_sessions_mfa_state_check
    CHECK (mfa_state IN ('not_required', 'pending', 'verified', 'recovered'));

-- Second-factor attempts made in this session. Counted before a code is
-- checked, so parallel requests cannot exceed the limit.
ALTER TABLE auth_sessions ADD COLUMN mfa_attempts integer NOT NULL DEFAULT 0 CHECK (mfa_attempts >= 0);

-- Second-factor attempts by one person across all their sessions.
CREATE TABLE mfa_attempts (
    user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE RESTRICT,
    attempts integer NOT NULL CHECK (attempts >= 0),
    window_started_at timestamptz NOT NULL
);
