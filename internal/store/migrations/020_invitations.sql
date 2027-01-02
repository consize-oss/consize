-- Invitations API (CON-116).
--
-- expires_at is kept on the invitation, so it can still be shown after the
-- one-time token has been purged. delivery says how the current link reached
-- the person: by email that Consize queued, or by hand from an administrator.
-- Only a link that went by email can mark the address verified.
ALTER TABLE invitations
    ADD COLUMN expires_at timestamptz,
    ADD COLUMN delivery text NOT NULL DEFAULT 'not_configured' CHECK (delivery IN ('not_configured', 'email', 'failed')),
    ADD COLUMN resent_at timestamptz;

UPDATE invitations i
   SET expires_at = COALESCE((SELECT t.expires_at FROM one_time_tokens t WHERE t.id = i.token_id), i.created_at + interval '24 hours');

ALTER TABLE invitations ALTER COLUMN expires_at SET NOT NULL;

CREATE INDEX invitations_newest ON invitations (created_at DESC, id DESC);
CREATE INDEX invitations_inviter ON invitations (invited_by) WHERE status = 'pending';

-- An invitation accepted through single sign-on travels with the sign-in
-- attempt on the server. Only the token's hash is kept, and the row is removed
-- when the attempt is used.
ALTER TABLE sso_sign_in_attempts
    ADD COLUMN invitation_token_hash bytea CHECK (invitation_token_hash IS NULL OR octet_length(invitation_token_hash) = 32);
