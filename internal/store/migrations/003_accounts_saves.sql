CREATE TABLE accounts (
	id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	friend_code TEXT NOT NULL UNIQUE CHECK (length(friend_code) = 12),
	recovery_hash BLOB NOT NULL UNIQUE CHECK (length(recovery_hash) = 32),
	created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE friend_registrations (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	friend_account_id TEXT NOT NULL REFERENCES accounts (id),
	created_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, friend_account_id),
	CHECK (account_id <> friend_account_id)
) STRICT;

CREATE INDEX friend_registrations_by_friend
	ON friend_registrations (friend_account_id, account_id);

CREATE TABLE devices (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts (id),
	name TEXT NOT NULL,
	token_hash BLOB NOT NULL UNIQUE CHECK (length(token_hash) = 32),
	issued_epoch TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	revoked_at INTEGER
) STRICT;

CREATE INDEX devices_by_account ON devices (account_id);

CREATE TABLE pairings (
	id TEXT PRIMARY KEY,
	code_hash BLOB NOT NULL UNIQUE CHECK (length(code_hash) = 32),
	claim_hash BLOB NOT NULL UNIQUE CHECK (length(claim_hash) = 32),
	device_name TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('pending', 'approved', 'consumed')),
	issued_epoch TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	approved_account_id TEXT REFERENCES accounts (id)
) STRICT;

CREATE INDEX pairings_by_expiry ON pairings (expires_at);

CREATE TABLE playthroughs (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	playthrough_id TEXT NOT NULL,
	trade_seq INTEGER NOT NULL DEFAULT 0 CHECK (trade_seq >= 0),
	active_trade_id TEXT,
	PRIMARY KEY (account_id, playthrough_id)
) STRICT;

CREATE TABLE save_heads (
	account_id TEXT NOT NULL,
	save_id TEXT NOT NULL,
	revision INTEGER NOT NULL CHECK (revision >= 1),
	deleted INTEGER NOT NULL CHECK (deleted IN (0, 1)),
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, save_id),
	FOREIGN KEY (account_id, save_id) REFERENCES playthroughs (account_id, playthrough_id)
) STRICT;

CREATE TABLE save_versions (
	account_id TEXT NOT NULL,
	save_id TEXT NOT NULL,
	revision INTEGER NOT NULL CHECK (revision >= 1),
	payload BLOB NOT NULL,
	sha256 BLOB NOT NULL CHECK (length(sha256) = 32),
	game_id TEXT NOT NULL,
	save_schema TEXT NOT NULL,
	payload_codec TEXT NOT NULL,
	metadata_json TEXT NOT NULL,
	trade_seq INTEGER NOT NULL CHECK (trade_seq >= 0),
	device_id TEXT NOT NULL REFERENCES devices (id),
	created_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, save_id, revision),
	FOREIGN KEY (account_id, save_id) REFERENCES save_heads (account_id, save_id)
) STRICT;

CREATE TABLE mutation_receipts (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	device_id TEXT NOT NULL REFERENCES devices (id),
	method TEXT NOT NULL,
	path TEXT NOT NULL,
	"key" TEXT NOT NULL,
	request_hash BLOB NOT NULL CHECK (length(request_hash) = 32),
	status INTEGER NOT NULL,
	response BLOB NOT NULL CHECK (length(response) > 0),
	created_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, device_id, method, path, "key")
) STRICT;

CREATE INDEX mutation_receipts_by_created_at ON mutation_receipts (created_at);
