CREATE TABLE trades (
	id TEXT PRIMARY KEY,
	service_id TEXT NOT NULL,
	creation_epoch TEXT NOT NULL,
	session_id TEXT NOT NULL,
	contract_id TEXT NOT NULL,
	contract_json BLOB NOT NULL,
	revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
	state TEXT NOT NULL CHECK (state IN ('negotiating', 'prepared', 'committed', 'aborted')),
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	manifest BLOB,
	manifest_sha256 BLOB CHECK (manifest_sha256 IS NULL OR length(manifest_sha256) = 32),
	terminal_reason TEXT CHECK (terminal_reason IS NULL OR terminal_reason IN ('confirmed', 'user_cancel', 'expired', 'server_restart', 'session_closed')),
	terminal_at INTEGER,
	CHECK ((manifest IS NULL) = (manifest_sha256 IS NULL)),
	CHECK (length(manifest) <= 131072)
) STRICT;

CREATE INDEX trades_by_state_epoch_expiry
	ON trades (state, creation_epoch, expires_at);

CREATE TABLE trade_participants (
	trade_id TEXT NOT NULL REFERENCES trades (id),
	seat INTEGER NOT NULL CHECK (seat IN (0, 1)),
	account_id TEXT NOT NULL REFERENCES accounts (id),
	device_id TEXT NOT NULL REFERENCES devices (id),
	playthrough_id TEXT NOT NULL,
	participant_id TEXT NOT NULL,
	party_revision INTEGER NOT NULL CHECK (party_revision >= 1),
	local_save_sha256 BLOB NOT NULL CHECK (length(local_save_sha256) = 32),
	expected_trade_seq INTEGER NOT NULL CHECK (expected_trade_seq >= 0),
	party_slot INTEGER CHECK (party_slot IS NULL OR party_slot BETWEEN 0 AND 5),
	mon_schema TEXT,
	mon_blob BLOB CHECK (mon_blob IS NULL OR length(mon_blob) <= 16384),
	mon_sha256 BLOB CHECK (mon_sha256 IS NULL OR length(mon_sha256) = 32),
	offer_request_hash BLOB CHECK (offer_request_hash IS NULL OR length(offer_request_hash) = 32),
	offer_base_revision INTEGER CHECK (offer_base_revision IS NULL OR offer_base_revision >= 0),
	confirmed INTEGER NOT NULL DEFAULT 0 CHECK (confirmed IN (0, 1)),
	resulting_trade_seq INTEGER CHECK (resulting_trade_seq IS NULL OR resulting_trade_seq >= 0),
	applied_at INTEGER,
	applied_save_sha256 BLOB CHECK (applied_save_sha256 IS NULL OR length(applied_save_sha256) = 32),
	PRIMARY KEY (trade_id, seat),
	UNIQUE (trade_id, account_id),
	FOREIGN KEY (account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id),
	CHECK (
		(party_slot IS NULL AND mon_schema IS NULL AND mon_blob IS NULL AND mon_sha256 IS NULL AND offer_request_hash IS NULL AND offer_base_revision IS NULL)
		OR (party_slot IS NOT NULL AND mon_schema IS NOT NULL AND mon_blob IS NOT NULL AND mon_sha256 IS NOT NULL AND offer_request_hash IS NOT NULL AND offer_base_revision IS NOT NULL)
	),
	CHECK (
		(applied_at IS NULL AND applied_save_sha256 IS NULL)
		OR (applied_at IS NOT NULL AND applied_save_sha256 IS NOT NULL)
	)
) STRICT;

CREATE INDEX trade_participants_by_account
	ON trade_participants (account_id, playthrough_id, resulting_trade_seq);
