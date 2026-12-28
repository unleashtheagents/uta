-- Bi-temporal institutional memory ledger.
--
-- Facts are never hard-deleted on supersession or operator forget; instead
-- valid_until records when a fact ceased to be active (NULL = currently
-- valid) and superseded_by links to the replacement fact row. Retrieval
-- queries filter on valid_until IS NULL by default while audit / historical
-- views can inspect the full provenance chain.

ALTER TABLE institutional_facts ADD COLUMN valid_from    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE institutional_facts ADD COLUMN valid_until   INTEGER;
ALTER TABLE institutional_facts ADD COLUMN superseded_by INTEGER REFERENCES institutional_facts(id);
ALTER TABLE institutional_facts ADD COLUMN confidence    REAL NOT NULL DEFAULT 1.0;
ALTER TABLE institutional_facts ADD COLUMN git_commit    TEXT NOT NULL DEFAULT '';

UPDATE institutional_facts SET valid_from = created_at WHERE valid_from = 0;

CREATE INDEX idx_facts_active ON institutional_facts(valid_until, source_mode);
