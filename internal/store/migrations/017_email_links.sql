-- A verification or reset link works only for the address it was sent to
-- (CON-105).
ALTER TABLE one_time_tokens ADD COLUMN email_normalized text;
