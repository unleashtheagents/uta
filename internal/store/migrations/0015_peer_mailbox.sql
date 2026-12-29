-- Mid-turn cross-vendor peer mailbox messages and atomic task claims.

CREATE TABLE IF NOT EXISTS peer_messages (
  seq        INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  sender     TEXT NOT NULL,
  recipient  TEXT NOT NULL,
  kind       TEXT NOT NULL DEFAULT 'note',
  body       TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_peer_messages_session_seq ON peer_messages(session_id, seq);

CREATE TABLE IF NOT EXISTS peer_task_claims (
  session_id TEXT NOT NULL,
  task_id    TEXT NOT NULL,
  owner      TEXT NOT NULL,
  status     TEXT NOT NULL CHECK (status IN ('claimed', 'done', 'released')),
  note       TEXT,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (session_id, task_id)
);
