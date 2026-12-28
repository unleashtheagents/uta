-- Durable run suspension checkpoints, content-addressed DAG node output cache,
-- and persistent A2A JSON-RPC task state.

CREATE TABLE IF NOT EXISTS suspended_runs (
  session_id  TEXT PRIMARY KEY,
  kind        TEXT NOT NULL CHECK (kind IN ('dag', 'reflector')),
  action_id   TEXT NOT NULL,
  state_json  TEXT NOT NULL,
  deadline_at TEXT,
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_suspended_runs_action ON suspended_runs(action_id);
CREATE INDEX IF NOT EXISTS idx_suspended_runs_deadline ON suspended_runs(deadline_at);

CREATE TABLE IF NOT EXISTS node_cache (
  cache_key      TEXT PRIMARY KEY,
  output_blob_id TEXT NOT NULL,
  provider       TEXT,
  model          TEXT,
  expires_at     TEXT NOT NULL,
  created_at     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_node_cache_expires ON node_cache(expires_at);

CREATE TABLE IF NOT EXISTS a2a_tasks (
  task_id      TEXT PRIMARY KEY,
  context_id   TEXT NOT NULL,
  state        TEXT NOT NULL,
  payload_json TEXT NOT NULL,
  updated_at   TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_a2a_tasks_context ON a2a_tasks(context_id);
CREATE INDEX IF NOT EXISTS idx_a2a_tasks_state_updated ON a2a_tasks(state, updated_at);
