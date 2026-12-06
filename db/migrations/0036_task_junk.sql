-- Junk cleanup bookkeeping: declared regenerable artifacts and what the
-- sweeper removed. Bulk here means update-package downloads, extracted image
-- trees, Ghidra projects and similar scaffolding — results and evidence are
-- never swept.
CREATE TABLE IF NOT EXISTS task_junk (
	task_id TEXT NOT NULL,
	path    TEXT NOT NULL,
	note    TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (task_id, path)
);

CREATE TABLE IF NOT EXISTS junk_log (
	id      BIGSERIAL PRIMARY KEY,
	task_id TEXT NOT NULL,
	path    TEXT NOT NULL,
	bytes   BIGINT NOT NULL DEFAULT 0,
	declared BOOLEAN NOT NULL DEFAULT false,
	removed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_junk_log_task ON junk_log(task_id, removed_at);
