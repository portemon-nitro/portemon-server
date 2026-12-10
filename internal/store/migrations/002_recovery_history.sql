CREATE TABLE restore_history (
	id INTEGER PRIMARY KEY,
	source_epoch TEXT NOT NULL,
	target_epoch TEXT NOT NULL UNIQUE,
	snapshot_created_at TEXT NOT NULL,
	restored_at TEXT NOT NULL,
	snapshot_sha256 TEXT NOT NULL
);
