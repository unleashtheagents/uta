-- Persistent HITL webhook callback nonce replay protection across restarts.
CREATE TABLE IF NOT EXISTS hitl_nonces (
  nonce      TEXT PRIMARY KEY,
  expires_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_hitl_nonces_expires ON hitl_nonces(expires_at);
