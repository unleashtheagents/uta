-- Tamper-evident trajectory (internal/ledger).
--
-- Every event carries its position in the session's chain, the hash of the
-- event before it and its own hash. The session row holds the seal the chain
-- starts from (who started the session, from which surface) and where the
-- chain currently ends.
--
-- Rows written before this migration keep the defaults: an empty hash means
-- "recorded before the ledger existed". ledger_base counts such events for a
-- session that is continued afterwards, so events cannot be slipped in or
-- taken out of the unchained part unnoticed.

ALTER TABLE sessions ADD COLUMN principal_id     TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN principal_source TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN surface          TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN ledger_head      TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN ledger_count     INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN ledger_base      INTEGER NOT NULL DEFAULT 0;
-- '' for sessions recorded here; 'import' or 'import-redacted' for sessions
-- restored from an export file.
ALTER TABLE sessions ADD COLUMN ledger_origin    TEXT NOT NULL DEFAULT '';

ALTER TABLE trajectory_events ADD COLUMN ledger_pos INTEGER NOT NULL DEFAULT 0;
ALTER TABLE trajectory_events ADD COLUMN prev_hash  TEXT NOT NULL DEFAULT '';
ALTER TABLE trajectory_events ADD COLUMN event_hash TEXT NOT NULL DEFAULT '';
