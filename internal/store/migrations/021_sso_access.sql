-- Access through single sign-on (CON-106).
--
-- access_source says who decides a person's role. 'manual' is an administrator
-- of Consize. 'sso' is the provider's groups, read again at every sign-in. It is
-- never both. sso_groups holds only those groups of the last sign-in that had a
-- mapping, so a mapping change can find the people it affects.
ALTER TABLE users
    ADD COLUMN access_source text NOT NULL DEFAULT 'manual' CHECK (access_source IN ('manual', 'sso')),
    ADD COLUMN sso_groups text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT users_sso_groups CHECK (access_source = 'sso' OR sso_groups = '{}');
CREATE INDEX users_group_managed ON users (id) WHERE access_source = 'sso';

-- One person has at most one identity at a provider.
CREATE UNIQUE INDEX external_identities_user_issuer ON external_identities (user_id, issuer);

CREATE TABLE sso_group_mappings (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    group_name text NOT NULL CHECK (char_length(group_name) BETWEEN 1 AND 256),
    role text NOT NULL CHECK (role IN ('viewer', 'operator', 'admin')),
    can_approve boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    CONSTRAINT sso_group_mappings_group UNIQUE (group_name),
    CONSTRAINT sso_group_mappings_approval CHECK (role <> 'viewer' OR NOT can_approve)
);

-- Set when a signed-in person is connecting their account, and then only that
-- session can finish the attempt.
ALTER TABLE sso_sign_in_attempts
    ADD COLUMN link_session_id uuid REFERENCES auth_sessions(id) ON DELETE CASCADE;

-- A password would let someone sign in without their groups being read, and so
-- keep access that the provider has taken away.
CREATE FUNCTION password_needs_manual_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM users WHERE id = NEW.user_id AND access_source = 'sso') THEN
        RAISE EXCEPTION 'access is managed by the sign-in provider' USING ERRCODE = 'CN005';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER password_needs_manual_access BEFORE INSERT OR UPDATE ON password_credentials
FOR EACH ROW EXECUTE FUNCTION password_needs_manual_access();

-- While local sign-in is off, an administrator who cannot sign in through the
-- provider does not count as one that is left.
CREATE OR REPLACE FUNCTION users_keep_an_administrator() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.role = 'admin' AND OLD.status = 'active' AND (NEW.role <> 'admin' OR NEW.status <> 'active') THEN
        PERFORM pg_advisory_xact_lock(7340290614118201);
        IF NOT EXISTS (
            SELECT 1 FROM users u WHERE u.role = 'admin' AND u.status = 'active'
               AND ((SELECT local_sign_in_enabled FROM identity_instance)
                    OR EXISTS (SELECT 1 FROM external_identities e JOIN sso_provider s ON s.issuer_url = e.issuer WHERE e.user_id = u.id))
        ) THEN
            RAISE EXCEPTION 'the last active administrator cannot be disabled, demoted or removed' USING ERRCODE = 'CN001';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;
