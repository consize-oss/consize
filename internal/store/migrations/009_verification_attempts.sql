-- One row per observation of a verification run. Rows are append-only: an
-- attempt is evidence for a conclusion and must not be edited or removed.
CREATE TABLE verification_attempts (
    job_id bigint NOT NULL REFERENCES jobs(id) ON DELETE RESTRICT,
    run_attempt integer NOT NULL CHECK (run_attempt >= 1),
    slot bigint NOT NULL CHECK (slot >= 0),
    collected_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL,
    outcome text NOT NULL,
    payload jsonb NOT NULL,
    PRIMARY KEY (job_id, run_attempt, slot)
);
CREATE INDEX verification_attempts_recent ON verification_attempts(job_id, collected_at DESC);
CREATE FUNCTION verification_attempts_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'verification attempts are append-only';
END;
$$;
CREATE TRIGGER verification_attempts_no_change BEFORE UPDATE OR DELETE ON verification_attempts
FOR EACH ROW EXECUTE FUNCTION verification_attempts_append_only();
