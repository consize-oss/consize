-- User directory and access management (CON-95).

-- version lets an administrator's change be refused when someone else changed
-- the same access first. The trigger bumps it, so no code path can forget.
ALTER TABLE users ADD COLUMN version bigint NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN last_sign_in_at timestamptz;

CREATE FUNCTION users_bump_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (NEW.role, NEW.can_approve, NEW.status) IS DISTINCT FROM (OLD.role, OLD.can_approve, OLD.status) THEN
        NEW.version := OLD.version + 1;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER users_bump_version BEFORE UPDATE ON users
FOR EACH ROW EXECUTE FUNCTION users_bump_version();

-- A browser and system name, never the raw User-Agent.
ALTER TABLE auth_sessions ADD COLUMN browser text NOT NULL DEFAULT '';

-- A sign-in is complete when a session is created without pending MFA, or its
-- pending MFA is satisfied. Kept on the user so purging sessions keeps it.
CREATE FUNCTION auth_sessions_record_sign_in() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.mfa_state <> 'pending' AND (TG_OP = 'INSERT' OR OLD.mfa_state = 'pending') THEN
        UPDATE users SET last_sign_in_at = NEW.last_seen_at WHERE id = NEW.user_id;
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER auth_sessions_record_sign_in AFTER INSERT OR UPDATE OF mfa_state ON auth_sessions
FOR EACH ROW EXECUTE FUNCTION auth_sessions_record_sign_in();

-- created_by is the subject of the administrator who made a reset link; empty
-- for a link the account holder asked for.
ALTER TABLE one_time_tokens ADD COLUMN created_by text NOT NULL DEFAULT '';

-- A credential an administrator reset. For 24 hours that account cannot approve
-- the same administrator's change requests. Never purged with tokens.
CREATE TABLE credential_resets (
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    reset_by text NOT NULL CHECK (reset_by <> ''),
    reset_at timestamptz NOT NULL
);
CREATE INDEX credential_resets_user ON credential_resets(user_id, reset_at);

-- Set when an administrator resets someone's factors, so they must enrol again
-- whatever their role. Confirming a factor clears it.
ALTER TABLE users ADD COLUMN mfa_enrolment_required boolean NOT NULL DEFAULT false;

CREATE FUNCTION mfa_factors_satisfy_enrolment() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.confirmed_at IS NOT NULL THEN
        UPDATE users SET mfa_enrolment_required = false WHERE id = NEW.user_id AND mfa_enrolment_required;
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER mfa_factors_satisfy_enrolment AFTER INSERT OR UPDATE OF confirmed_at ON mfa_factors
FOR EACH ROW EXECUTE FUNCTION mfa_factors_satisfy_enrolment();
