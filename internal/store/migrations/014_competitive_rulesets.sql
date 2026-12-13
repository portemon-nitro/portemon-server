-- Competitive records are scoped by an explicit competition
-- ruleset: tower ranks, challenges, and published teams, plus
-- weekly terminal rankings, are partitioned by the opaque
-- ruleset identifier the client declares. The service has not
-- shipped, so this migration applies only while the accounts
-- table is still empty: a database that already holds accounts
-- is refused (with this migration rolled back) and must be
-- recreated explicitly with init rather than upgraded in place.
-- The empty competitive tables are recreated in dependency
-- order; every other table is untouched.
CREATE TEMP TABLE capability_cutover_guard (n INTEGER CHECK(n=0));
INSERT INTO capability_cutover_guard SELECT COUNT(*) FROM accounts;
DROP TABLE capability_cutover_guard;

DROP TABLE tower_teams;
DROP TABLE tower_challenges;
DROP TABLE tower_ranks;

CREATE TABLE tower_ranks (
	account_id TEXT NOT NULL,
	playthrough_id TEXT NOT NULL,
	competition_ruleset TEXT COLLATE BINARY NOT NULL CHECK (length(competition_ruleset) BETWEEN 1 AND 96),
	rank INTEGER NOT NULL CHECK (rank BETWEEN 1 AND 10),
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, playthrough_id, competition_ruleset),
	FOREIGN KEY (account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id)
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

CREATE UNIQUE INDEX tower_challenges_one_open
	ON tower_challenges (account_id, playthrough_id)
	WHERE state = 'open';

CREATE INDEX tower_challenges_by_owner
	ON tower_challenges (account_id, playthrough_id, created_at, id);

CREATE INDEX tower_challenges_by_expiry
	ON tower_challenges (state, expires_at, id);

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

CREATE UNIQUE INDEX tower_teams_one_per_slot
	ON tower_teams (owner_account_id, playthrough_id, competition_ruleset, rank, room);

CREATE INDEX tower_teams_by_room
	ON tower_teams (competition_ruleset, rank, room, created_at, id);

CREATE INDEX tower_teams_by_owner
	ON tower_teams (owner_account_id, created_at, id);

DROP TABLE terminal_rankings;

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

CREATE INDEX terminal_rankings_by_week_record
	ON terminal_rankings (week, competition_ruleset, record_id, trainer_type, birth_month, favorite_species);
