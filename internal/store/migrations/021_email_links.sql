-- A verification or reset link works only for the address it was sent to
-- (CON-105).
ALTER TABLE one_time_tokens ADD COLUMN email_normalized text;

-- Messages owed to a person for a change to their account. A row is written in
-- the transaction that makes the change, and the server sends it afterwards, so
-- a change made by a local command is covered and a mail problem never undoes it.
CREATE TABLE account_mail (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind text NOT NULL,
    recipient text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    next_attempt_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX account_mail_due ON account_mail (next_attempt_at);

-- A new address is not verified, whatever the old one was.
CREATE FUNCTION unverify_changed_email() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.email_normalized IS DISTINCT FROM OLD.email_normalized
        AND NEW.email_verified_at IS NOT DISTINCT FROM OLD.email_verified_at THEN
        NEW.email_verified_at := NULL;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER users_unverify_changed_email BEFORE UPDATE OF email_normalized ON users
    FOR EACH ROW EXECUTE FUNCTION unverify_changed_email();

-- A new or changed address is asked to verify itself. A change is also reported
-- to the old address, if that one was verified, and to the new one.
CREATE FUNCTION queue_address_mail() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.email_normalized IS NOT DISTINCT FROM OLD.email_normalized THEN
            RETURN NEW;
        END IF;
        IF OLD.email_verified_at IS NOT NULL THEN
            INSERT INTO account_mail (user_id, kind, recipient)
                SELECT NEW.id, 'email.changed', address FROM unnest(ARRAY[OLD.email, NEW.email]) AS address
                WHERE address <> '';
        END IF;
    END IF;
    IF NEW.email <> '' AND NEW.email_verified_at IS NULL THEN
        INSERT INTO account_mail (user_id, kind, recipient) VALUES (NEW.id, 'verification', NEW.email);
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER users_queue_address_mail AFTER INSERT OR UPDATE OF email_normalized ON users
    FOR EACH ROW EXECUTE FUNCTION queue_address_mail();
