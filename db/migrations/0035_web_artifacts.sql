-- Web engagement artifact ledger: every file/row/endpoint an agent creates on a
-- target, so the engagement can be cleaned up and verified at the end instead of
-- leaving shells and uploads behind. Per task; survives across workers.
CREATE TABLE IF NOT EXISTS web_artifacts (
	id          BIGSERIAL PRIMARY KEY,
	task_id     TEXT NOT NULL,
	target      TEXT NOT NULL,              -- base URL / host the artifact lives on
	url         TEXT NOT NULL,              -- full URL or path
	kind        TEXT NOT NULL DEFAULT 'other', -- shell | upload | temp | dir | db-row | other
	method      TEXT NOT NULL DEFAULT 'DELETE', -- HTTP method that removes it (DELETE | GET)
	remove_cmd  TEXT NOT NULL DEFAULT '',   -- shell command for non-HTTP removals
	note        TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL DEFAULT 'present', -- present | removed | leftover
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	removed_at  TIMESTAMPTZ,
	verified_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_web_artifacts_task ON web_artifacts(task_id, status);
