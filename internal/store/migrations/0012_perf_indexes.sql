-- Composite and single-column performance indexes for high-frequency dashboard,
-- ledger verification, cost rollup, file checkpoint, and RAG lookup queries.

CREATE INDEX IF NOT EXISTS idx_traj_kind_ts ON trajectory_events(kind, ts DESC);
CREATE INDEX IF NOT EXISTS idx_traj_session_id ON trajectory_events(session_id, id);
CREATE INDEX IF NOT EXISTS idx_subtasks_completed_at ON subtasks(completed_at);
CREATE INDEX IF NOT EXISTS idx_sessions_mode_created ON sessions(mode_name, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_file_checkpoints_ts ON file_checkpoints(ts DESC);
CREATE INDEX IF NOT EXISTS idx_rag_documents_ref_only ON rag_documents(ref);
