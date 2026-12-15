-- portemon-server database schema, version 1 (PRAGMA user_version).
-- Applied whole by init in a single transaction; there is no
-- migration chain to replay. This is the final shape assembled by
-- the former numbered migrations: later definitions supersede
-- earlier ones, ALTER-added columns are folded into their tables,
-- and migration-only statements (cutover guards, the moderation
-- backfill over existing accounts) are omitted because init always
-- applies the schema to an empty database.

CREATE TABLE account_moderation (
	account_id TEXT PRIMARY KEY REFERENCES accounts (id),
	report_ref TEXT NOT NULL UNIQUE CHECK (length(report_ref) = 32),
	banned_at INTEGER,
	reason TEXT,
	CHECK ((banned_at IS NULL) = (reason IS NULL))
) STRICT;
CREATE TABLE accounts (
	id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	friend_code TEXT NOT NULL UNIQUE CHECK (length(friend_code) = 12),
	recovery_hash BLOB NOT NULL UNIQUE CHECK (length(recovery_hash) = 32),
	created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE devices (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts (id),
	name TEXT NOT NULL,
	token_hash BLOB NOT NULL UNIQUE CHECK (length(token_hash) = 32),
	issued_epoch TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	revoked_at INTEGER
) STRICT;
CREATE TABLE friend_registrations (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	friend_account_id TEXT NOT NULL REFERENCES accounts (id),
	created_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, friend_account_id),
	CHECK (account_id <> friend_account_id)
) STRICT;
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
CREATE TABLE playthroughs (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	playthrough_id TEXT NOT NULL,
	trade_seq INTEGER NOT NULL DEFAULT 0 CHECK (trade_seq >= 0),
	active_trade_id TEXT,
	gts_attempt_generation INTEGER NOT NULL DEFAULT 0
	CHECK (gts_attempt_generation >= 0),
	PRIMARY KEY (account_id, playthrough_id)
) STRICT;
CREATE TABLE restore_history (
	id INTEGER PRIMARY KEY,
	source_epoch TEXT NOT NULL,
	target_epoch TEXT NOT NULL UNIQUE,
	snapshot_created_at TEXT NOT NULL,
	restored_at TEXT NOT NULL,
	snapshot_sha256 TEXT NOT NULL
);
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
	required_capabilities_json TEXT NOT NULL DEFAULT '[]'
	CHECK (length(required_capabilities_json) BETWEEN 2 AND 4096
		AND json_valid(required_capabilities_json)
		AND json_type(required_capabilities_json) = 'array'
		AND json_array_length(required_capabilities_json) <= 128),
	PRIMARY KEY (account_id, save_id, revision),
	FOREIGN KEY (account_id, save_id) REFERENCES save_heads (account_id, save_id)
) STRICT;
CREATE TABLE server_meta (
	singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
	service_id TEXT NOT NULL,
	recovery_epoch TEXT NOT NULL
);
CREATE TABLE terminal_geonet (
	account_id TEXT PRIMARY KEY REFERENCES accounts (id),
	country INTEGER NOT NULL CHECK (country BETWEEN 0 AND 255),
	region INTEGER NOT NULL CHECK (region BETWEEN 0 AND 255),
	updated_at INTEGER NOT NULL,
	CHECK (country <> 0 OR region = 0)
) STRICT;
CREATE TABLE terminal_publications (
	id TEXT PRIMARY KEY,
	owner_account_id TEXT NOT NULL REFERENCES accounts (id),
	kind TEXT NOT NULL CHECK (kind IN ('box', 'dress_up', 'video')),
	game_id TEXT NOT NULL CHECK (game_id IN ('heartgold', 'soulsilver')),
	profile_json TEXT NOT NULL CHECK (length(profile_json) BETWEEN 1 AND 4096),
	payload BLOB NOT NULL CHECK (length(payload) BETWEEN 1 AND 262144),
	payload_sha256 BLOB NOT NULL CHECK (length(payload_sha256) = 32),
	request_sha256 BLOB NOT NULL CHECK (length(request_sha256) = 32),
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	deleted_at INTEGER,
	video_number TEXT UNIQUE CHECK (
		video_number IS NULL
		OR (length(video_number) = 12 AND video_number NOT GLOB '*[^0-9]*')
	),
	box_name TEXT CHECK (box_name IS NULL OR length(box_name) BETWEEN 1 AND 256),
	category INTEGER CHECK (category IS NULL OR category BETWEEN 0 AND 5),
	wallpaper TEXT COLLATE BINARY CHECK (wallpaper IS NULL OR length(wallpaper) BETWEEN 3 AND 161),
	species TEXT COLLATE BINARY CHECK (species IS NULL OR length(species) BETWEEN 3 AND 161),
	backdrop TEXT COLLATE BINARY CHECK (backdrop IS NULL OR length(backdrop) BETWEEN 3 AND 161),
	facility TEXT CHECK (
		facility IS NULL
		OR facility IN ('colosseum', 'union_room', 'wifi_club', 'tower', 'factory', 'hall', 'castle', 'arcade')
	),
	country INTEGER NOT NULL CHECK (country BETWEEN 0 AND 255),
	region INTEGER NOT NULL CHECK (region BETWEEN 0 AND 255),
	views INTEGER NOT NULL DEFAULT 0 CHECK (views >= 0),
	saves INTEGER NOT NULL DEFAULT 0 CHECK (saves >= 0),
	compatibility_json TEXT NOT NULL CHECK (length(compatibility_json) BETWEEN 2 AND 12288
		AND json_valid(compatibility_json)
		AND json_type(compatibility_json) = 'object'),
	CHECK (expires_at > created_at),
	CHECK ((kind = 'video') = (video_number IS NOT NULL)),
	CHECK (kind <> 'box' OR (box_name IS NOT NULL AND category IS NOT NULL AND wallpaper IS NOT NULL)),
	CHECK (kind <> 'dress_up' OR (species IS NOT NULL AND backdrop IS NOT NULL)),
	CHECK (kind <> 'video' OR facility IS NOT NULL)
) STRICT;
CREATE TABLE terminal_rankings (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	week INTEGER NOT NULL CHECK (week >= 0),
	competition_ruleset TEXT COLLATE BINARY NOT NULL CHECK (length(competition_ruleset) BETWEEN 1 AND 96),
	record_id INTEGER NOT NULL CHECK (record_id BETWEEN 1 AND 87),
	trainer_type INTEGER NOT NULL CHECK (trainer_type BETWEEN 0 AND 15),
	birth_month INTEGER NOT NULL CHECK (birth_month BETWEEN 1 AND 12),
	favorite_species TEXT COLLATE BINARY NOT NULL CHECK (length(favorite_species) BETWEEN 3 AND 161),
	value INTEGER NOT NULL CHECK (value BETWEEN 0 AND 4294967295),
	profile_json TEXT NOT NULL CHECK (length(profile_json) BETWEEN 1 AND 4096),
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, week, competition_ruleset, record_id)
) STRICT;
CREATE TABLE terminal_video_species (
	publication_id TEXT NOT NULL REFERENCES terminal_publications (id) ON DELETE CASCADE,
	species TEXT COLLATE BINARY NOT NULL CHECK (length(species) BETWEEN 3 AND 161),
	PRIMARY KEY (publication_id, species)
) STRICT;
CREATE TABLE terminal_views (
	publication_id TEXT NOT NULL REFERENCES terminal_publications (id) ON DELETE CASCADE,
	viewer_account_id TEXT NOT NULL REFERENCES accounts (id),
	kind TEXT NOT NULL CHECK (kind IN ('view', 'saved')),
	created_at INTEGER NOT NULL,
	PRIMARY KEY (publication_id, viewer_account_id, kind)
) STRICT;
CREATE TABLE tower_challenges (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	playthrough_id TEXT NOT NULL,
	competition_ruleset TEXT COLLATE BINARY NOT NULL CHECK (length(competition_ruleset) BETWEEN 1 AND 96),
	creation_epoch TEXT NOT NULL,
	rank INTEGER NOT NULL CHECK (rank BETWEEN 1 AND 10),
	room INTEGER NOT NULL CHECK (room BETWEEN 1 AND 50),
	mode TEXT NOT NULL CHECK (mode IN ('ranked', 'practice')),
	state TEXT NOT NULL CHECK (state IN ('open', 'completed', 'abandoned', 'expired')),
	request_hash BLOB NOT NULL CHECK (length(request_hash) = 32),
	snapshot BLOB NOT NULL CHECK (length(snapshot) <= 131072),
	snapshot_sha256 TEXT NOT NULL CHECK (
		length(snapshot_sha256) = 64 AND snapshot_sha256 NOT GLOB '*[^0-9a-f]*'
	),
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	terminal_at INTEGER,
	result_json TEXT CHECK (result_json IS NULL OR length(result_json) BETWEEN 1 AND 8192),
	result_sha256 TEXT CHECK (
		result_sha256 IS NULL
		OR (length(result_sha256) = 64 AND result_sha256 NOT GLOB '*[^0-9a-f]*')
	),
	result_hash BLOB CHECK (result_hash IS NULL OR length(result_hash) = 32),
	result_key TEXT,
	published_team_id TEXT,
	CHECK (expires_at > created_at),
	CHECK ((state = 'open') = (terminal_at IS NULL)),
	FOREIGN KEY (account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id)
) STRICT;
CREATE TABLE tower_ranks (
	account_id TEXT NOT NULL,
	playthrough_id TEXT NOT NULL,
	competition_ruleset TEXT COLLATE BINARY NOT NULL CHECK (length(competition_ruleset) BETWEEN 1 AND 96),
	rank INTEGER NOT NULL CHECK (rank BETWEEN 1 AND 10),
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, playthrough_id, competition_ruleset),
	FOREIGN KEY (account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id)
) STRICT;
CREATE TABLE tower_teams (
	id TEXT PRIMARY KEY,
	owner_account_id TEXT NOT NULL,
	playthrough_id TEXT NOT NULL,
	competition_ruleset TEXT COLLATE BINARY NOT NULL CHECK (length(competition_ruleset) BETWEEN 1 AND 96),
	required_capabilities_json TEXT NOT NULL CHECK (length(required_capabilities_json) BETWEEN 2 AND 4096
		AND json_valid(required_capabilities_json)
		AND json_type(required_capabilities_json) = 'array'
		AND json_array_length(required_capabilities_json) <= 128),
	rank INTEGER NOT NULL CHECK (rank BETWEEN 1 AND 10),
	room INTEGER NOT NULL CHECK (room BETWEEN 1 AND 50),
	profile_json TEXT NOT NULL CHECK (length(profile_json) BETWEEN 1 AND 4096),
	team_json TEXT NOT NULL CHECK (length(team_json) BETWEEN 1 AND 16384),
	team_sha256 TEXT NOT NULL CHECK (
		length(team_sha256) = 64 AND team_sha256 NOT GLOB '*[^0-9a-f]*'
	),
	wins INTEGER NOT NULL CHECK (wins BETWEEN 0 AND 7),
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	CHECK (expires_at > created_at),
	FOREIGN KEY (owner_account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id)
) STRICT;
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
	mon_requirements_json TEXT
	CHECK ((party_slot IS NULL AND mon_requirements_json IS NULL)
		OR (party_slot IS NOT NULL AND mon_requirements_json IS NOT NULL
			AND length(mon_requirements_json) BETWEEN 2 AND 3169
			AND json_valid(mon_requirements_json)
			AND json_type(mon_requirements_json) = 'array'
			AND json_array_length(mon_requirements_json) <= 32)),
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
CREATE INDEX friend_registrations_by_friend
	ON friend_registrations (friend_account_id, account_id);
CREATE INDEX devices_by_account ON devices (account_id);
CREATE INDEX pairings_by_expiry ON pairings (expires_at);
CREATE INDEX mutation_receipts_by_created_at ON mutation_receipts (created_at);
CREATE INDEX trades_by_state_epoch_expiry
	ON trades (state, creation_epoch, expires_at);
CREATE INDEX trade_participants_by_account
	ON trade_participants (account_id, playthrough_id, resulting_trade_seq);
CREATE INDEX gift_receipts_by_playthrough_created
	ON gift_receipts (account_id, playthrough_id, created_at, week, gift_id);
CREATE UNIQUE INDEX gts_listings_one_outstanding
	ON gts_listings (owner_account_id, owner_playthrough_id)
	WHERE state IN ('open', 'fulfilled');
CREATE INDEX gts_listings_search
	ON gts_listings (state, creation_epoch, offered_species, id);
CREATE INDEX gts_listings_by_owner
	ON gts_listings (owner_account_id, owner_playthrough_id, created_at, id);
CREATE UNIQUE INDEX gts_operations_one_resulting_seq
	ON gts_operations (account_id, playthrough_id, resulting_seq)
	WHERE resulting_seq IS NOT NULL;
CREATE INDEX gts_operations_by_account_seq
	ON gts_operations (account_id, playthrough_id, resulting_seq, id);
CREATE INDEX terminal_publications_kind_recent
	ON terminal_publications (kind, created_at, id);
CREATE INDEX terminal_publications_kind_category
	ON terminal_publications (kind, category, created_at, id);
CREATE INDEX terminal_publications_kind_name
	ON terminal_publications (kind, box_name, id);
CREATE INDEX terminal_publications_kind_species
	ON terminal_publications (kind, species, created_at, id);
CREATE INDEX terminal_publications_kind_backdrop
	ON terminal_publications (kind, backdrop, created_at, id);
CREATE INDEX terminal_publications_kind_facility
	ON terminal_publications (kind, facility, created_at, id);
CREATE INDEX terminal_publications_kind_popularity
	ON terminal_publications (kind, views, created_at, id);
CREATE INDEX terminal_publications_by_owner
	ON terminal_publications (owner_account_id, kind, created_at, id);
CREATE INDEX terminal_video_species_by_species
	ON terminal_video_species (species, publication_id);
CREATE INDEX terminal_views_by_viewer
	ON terminal_views (viewer_account_id, kind, created_at);
CREATE UNIQUE INDEX tower_challenges_one_open
	ON tower_challenges (account_id, playthrough_id)
	WHERE state = 'open';
CREATE INDEX tower_challenges_by_owner
	ON tower_challenges (account_id, playthrough_id, created_at, id);
CREATE INDEX tower_challenges_by_expiry
	ON tower_challenges (state, expires_at, id);
CREATE UNIQUE INDEX tower_teams_one_per_slot
	ON tower_teams (owner_account_id, playthrough_id, competition_ruleset, rank, room);
CREATE INDEX tower_teams_by_room
	ON tower_teams (competition_ruleset, rank, room, created_at, id);
CREATE INDEX tower_teams_by_owner
	ON tower_teams (owner_account_id, created_at, id);
CREATE INDEX terminal_rankings_by_week_record
	ON terminal_rankings (week, competition_ruleset, record_id, trainer_type, birth_month, favorite_species);
