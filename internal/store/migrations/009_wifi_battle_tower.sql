CREATE TABLE tower_ranks (
	account_id TEXT NOT NULL,
	playthrough_id TEXT NOT NULL,
	rank INTEGER NOT NULL CHECK (rank BETWEEN 1 AND 10),
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, playthrough_id),
	FOREIGN KEY (account_id, playthrough_id) REFERENCES playthroughs (account_id, playthrough_id)
) STRICT;

CREATE TABLE tower_challenges (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	playthrough_id TEXT NOT NULL,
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
	abandon_hash BLOB CHECK (abandon_hash IS NULL OR length(abandon_hash) = 32),
	abandon_key TEXT,
	reserved_charge INTEGER NOT NULL CHECK (reserved_charge >= 0),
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
	ON tower_teams (owner_account_id, playthrough_id, rank, room);

CREATE INDEX tower_teams_by_room
	ON tower_teams (rank, room, created_at, id);

CREATE INDEX tower_teams_by_owner
	ON tower_teams (owner_account_id, created_at, id);
