CREATE TABLE gift_receipts (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	playthrough_id TEXT NOT NULL,
	gift_id TEXT NOT NULL,
	receipt_id TEXT NOT NULL UNIQUE,
	service_id TEXT NOT NULL,
	creation_epoch TEXT NOT NULL,
	game_id TEXT NOT NULL CHECK (game_id IN ('heartgold', 'soulsilver')),
	variant_id TEXT NOT NULL,
	week INTEGER NOT NULL CHECK (week >= 0),
	rotation_revision TEXT NOT NULL CHECK (length(rotation_revision) BETWEEN 1 AND 32),
	created_at INTEGER NOT NULL,
	template BLOB NOT NULL CHECK (length(template) BETWEEN 1 AND 16384),
	template_sha256 BLOB NOT NULL CHECK (length(template_sha256) = 32),
	catalog_version TEXT NOT NULL CHECK (length(catalog_version) BETWEEN 1 AND 32),
	PRIMARY KEY (account_id, playthrough_id, gift_id),
	FOREIGN KEY (account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id)
) STRICT;

CREATE INDEX gift_receipts_by_playthrough_created
	ON gift_receipts (account_id, playthrough_id, created_at, week, gift_id);
