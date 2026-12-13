-- Direct trade selections and GTS listings carry the content
-- capabilities each record requires. The service has not shipped,
-- so this migration applies only while the accounts table is still
-- empty: a database that already holds accounts is refused (with
-- this migration rolled back) and must be recreated explicitly with
-- init rather than upgraded in place. The empty GTS tables are
-- recreated in dependency order with qualified species keys, a
-- wider preview bound, and the immutable requirement/seller
-- sidecars; the operations ledger is recreated identically.
CREATE TEMP TABLE capability_cutover_guard (n INTEGER CHECK(n=0));
INSERT INTO capability_cutover_guard SELECT COUNT(*) FROM accounts;
DROP TABLE capability_cutover_guard;

ALTER TABLE trade_participants
	ADD COLUMN mon_requirements_json TEXT
	CHECK ((party_slot IS NULL AND mon_requirements_json IS NULL)
		OR (party_slot IS NOT NULL AND mon_requirements_json IS NOT NULL
			AND length(mon_requirements_json) BETWEEN 2 AND 3169
			AND json_valid(mon_requirements_json)
			AND json_type(mon_requirements_json) = 'array'
			AND json_array_length(mon_requirements_json) <= 32));

DROP TABLE gts_operations;
DROP TABLE gts_listings;

CREATE TABLE gts_listings (
	id TEXT PRIMARY KEY,
	owner_account_id TEXT NOT NULL REFERENCES accounts (id),
	owner_playthrough_id TEXT NOT NULL,
	creation_epoch TEXT NOT NULL,
	game_id TEXT NOT NULL CHECK (game_id IN ('heartgold', 'soulsilver')),
	state TEXT NOT NULL CHECK (state IN ('open', 'fulfilled', 'claimed', 'withdrawn')),
	offered_blob BLOB NOT NULL CHECK (length(offered_blob) BETWEEN 1 AND 16384),
	offered_sha256 BLOB NOT NULL CHECK (length(offered_sha256) = 32),
	offered_preview_json TEXT NOT NULL CHECK (length(offered_preview_json) BETWEEN 1 AND 4096),
	offered_species TEXT COLLATE BINARY NOT NULL CHECK (length(offered_species) BETWEEN 3 AND 161),
	offered_gender TEXT NOT NULL CHECK (offered_gender IN ('male', 'female', 'genderless')),
	offered_level INTEGER NOT NULL CHECK (offered_level BETWEEN 1 AND 100),
	wanted_species TEXT COLLATE BINARY NOT NULL CHECK (length(wanted_species) BETWEEN 3 AND 161),
	wanted_gender TEXT NOT NULL CHECK (wanted_gender IN ('any', 'male', 'female', 'genderless')),
	wanted_min_level INTEGER NOT NULL CHECK (wanted_min_level BETWEEN 1 AND 100),
	wanted_max_level INTEGER NOT NULL CHECK (wanted_max_level BETWEEN 1 AND 100),
	trainer_name TEXT NOT NULL CHECK (length(trainer_name) BETWEEN 1 AND 128),
	avatar_id TEXT NOT NULL CHECK (length(avatar_id) BETWEEN 1 AND 96),
	language TEXT NOT NULL CHECK (length(language) BETWEEN 1 AND 16),
	country INTEGER NOT NULL CHECK (country BETWEEN 0 AND 255),
	region INTEGER NOT NULL CHECK (region BETWEEN 0 AND 255),
	report_ref TEXT NOT NULL CHECK (length(report_ref) = 32),
	offered_requirements_json TEXT NOT NULL CHECK (length(offered_requirements_json) BETWEEN 2 AND 3169
		AND json_valid(offered_requirements_json)
		AND json_type(offered_requirements_json) = 'array'
		AND json_array_length(offered_requirements_json) <= 32),
	seller_capabilities_json TEXT NOT NULL CHECK (length(seller_capabilities_json) BETWEEN 2 AND 4096
		AND json_valid(seller_capabilities_json)
		AND json_type(seller_capabilities_json) = 'array'
		AND json_array_length(seller_capabilities_json) <= 128),
	created_at INTEGER NOT NULL,
	fulfilled_at INTEGER,
	withdrawn_at INTEGER,
	claimed_at INTEGER,
	buyer_account_id TEXT REFERENCES accounts (id),
	buyer_playthrough_id TEXT,
	buyer_operation_id TEXT,
	incoming_blob BLOB CHECK (incoming_blob IS NULL OR length(incoming_blob) BETWEEN 1 AND 16384),
	incoming_sha256 BLOB CHECK (incoming_sha256 IS NULL OR length(incoming_sha256) = 32),
	incoming_preview_json TEXT CHECK (incoming_preview_json IS NULL OR length(incoming_preview_json) BETWEEN 1 AND 4096),
	incoming_requirements_json TEXT CHECK (incoming_requirements_json IS NULL OR (length(incoming_requirements_json) BETWEEN 2 AND 3169
		AND json_valid(incoming_requirements_json)
		AND json_type(incoming_requirements_json) = 'array'
		AND json_array_length(incoming_requirements_json) <= 32)),
	FOREIGN KEY (owner_account_id, owner_playthrough_id) REFERENCES playthroughs (account_id, playthrough_id),
	CHECK (wanted_min_level <= wanted_max_level),
	CHECK ((incoming_blob IS NULL) = (incoming_sha256 IS NULL)),
	CHECK ((incoming_blob IS NULL) = (incoming_preview_json IS NULL)),
	CHECK ((incoming_blob IS NULL) = (incoming_requirements_json IS NULL)),
	CHECK (
		(state = 'open' AND buyer_account_id IS NULL AND buyer_playthrough_id IS NULL
			AND buyer_operation_id IS NULL AND incoming_blob IS NULL
			AND fulfilled_at IS NULL AND withdrawn_at IS NULL AND claimed_at IS NULL)
		OR (state = 'fulfilled' AND buyer_account_id IS NOT NULL AND buyer_playthrough_id IS NOT NULL
			AND buyer_operation_id IS NOT NULL AND incoming_blob IS NOT NULL
			AND fulfilled_at IS NOT NULL AND withdrawn_at IS NULL AND claimed_at IS NULL)
		OR (state = 'claimed' AND buyer_account_id IS NOT NULL AND buyer_playthrough_id IS NOT NULL
			AND buyer_operation_id IS NOT NULL AND incoming_blob IS NOT NULL
			AND fulfilled_at IS NOT NULL AND withdrawn_at IS NULL AND claimed_at IS NOT NULL)
		OR (state = 'withdrawn' AND buyer_account_id IS NULL AND buyer_playthrough_id IS NULL
			AND buyer_operation_id IS NULL AND incoming_blob IS NULL
			AND fulfilled_at IS NULL AND withdrawn_at IS NOT NULL AND claimed_at IS NULL)
	)
) STRICT;

CREATE UNIQUE INDEX gts_listings_one_outstanding
	ON gts_listings (owner_account_id, owner_playthrough_id)
	WHERE state IN ('open', 'fulfilled');

CREATE INDEX gts_listings_search
	ON gts_listings (state, creation_epoch, offered_species, id);

CREATE INDEX gts_listings_by_owner
	ON gts_listings (owner_account_id, owner_playthrough_id, created_at, id);

CREATE TABLE gts_operations (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts (id),
	playthrough_id TEXT NOT NULL,
	creation_epoch TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('deposit', 'exchange', 'withdraw', 'claim', 'abort')),
	listing_id TEXT REFERENCES gts_listings (id),
	request_sha256 BLOB NOT NULL CHECK (length(request_sha256) = 32),
	state TEXT NOT NULL CHECK (state IN ('committed', 'aborted')),
	expected_seq INTEGER CHECK (expected_seq IS NULL OR expected_seq >= 0),
	resulting_seq INTEGER CHECK (resulting_seq IS NULL OR resulting_seq >= 0),
	decision BLOB NOT NULL CHECK (length(decision) BETWEEN 1 AND 98304),
	decision_sha256 BLOB NOT NULL CHECK (length(decision_sha256) = 32),
	created_at INTEGER NOT NULL,
	applied_at INTEGER,
	applied_save_sha256 BLOB CHECK (applied_save_sha256 IS NULL OR length(applied_save_sha256) = 32),
	FOREIGN KEY (account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id),
	CHECK ((kind = 'abort') = (state = 'aborted')),
	CHECK ((resulting_seq IS NOT NULL) = (state = 'committed')),
	CHECK ((expected_seq IS NULL) = (state = 'aborted')),
	CHECK ((applied_at IS NULL) = (applied_save_sha256 IS NULL))
) STRICT;

CREATE UNIQUE INDEX gts_operations_one_resulting_seq
	ON gts_operations (account_id, playthrough_id, resulting_seq)
	WHERE resulting_seq IS NOT NULL;

CREATE INDEX gts_operations_by_account_seq
	ON gts_operations (account_id, playthrough_id, resulting_seq, id);
