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
	wallpaper INTEGER CHECK (wallpaper IS NULL OR wallpaper BETWEEN 0 AND 39),
	species INTEGER CHECK (species IS NULL OR species BETWEEN 1 AND 493),
	backdrop INTEGER CHECK (backdrop IS NULL OR backdrop BETWEEN 0 AND 17),
	facility TEXT CHECK (
		facility IS NULL
		OR facility IN ('colosseum', 'union_room', 'wifi_club', 'tower', 'factory', 'hall', 'castle', 'arcade')
	),
	country INTEGER NOT NULL CHECK (country BETWEEN 0 AND 255),
	region INTEGER NOT NULL CHECK (region BETWEEN 0 AND 255),
	views INTEGER NOT NULL DEFAULT 0 CHECK (views >= 0),
	saves INTEGER NOT NULL DEFAULT 0 CHECK (saves >= 0),
	CHECK (expires_at > created_at),
	CHECK ((kind = 'video') = (video_number IS NOT NULL)),
	CHECK (kind <> 'box' OR (box_name IS NOT NULL AND category IS NOT NULL AND wallpaper IS NOT NULL)),
	CHECK (kind <> 'dress_up' OR (species IS NOT NULL AND backdrop IS NOT NULL)),
	CHECK (kind <> 'video' OR facility IS NOT NULL)
) STRICT;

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

CREATE TABLE terminal_video_species (
	publication_id TEXT NOT NULL REFERENCES terminal_publications (id) ON DELETE CASCADE,
	species INTEGER NOT NULL CHECK (species BETWEEN 1 AND 493),
	PRIMARY KEY (publication_id, species)
) STRICT;

CREATE INDEX terminal_video_species_by_species
	ON terminal_video_species (species, publication_id);

CREATE TABLE terminal_views (
	publication_id TEXT NOT NULL REFERENCES terminal_publications (id) ON DELETE CASCADE,
	viewer_account_id TEXT NOT NULL REFERENCES accounts (id),
	kind TEXT NOT NULL CHECK (kind IN ('view', 'saved')),
	created_at INTEGER NOT NULL,
	PRIMARY KEY (publication_id, viewer_account_id, kind)
) STRICT;

CREATE INDEX terminal_views_by_viewer
	ON terminal_views (viewer_account_id, kind, created_at);

CREATE TABLE terminal_rankings (
	account_id TEXT NOT NULL REFERENCES accounts (id),
	week INTEGER NOT NULL CHECK (week >= 0),
	record_id INTEGER NOT NULL CHECK (record_id BETWEEN 1 AND 87),
	trainer_type INTEGER NOT NULL CHECK (trainer_type BETWEEN 0 AND 15),
	birth_month INTEGER NOT NULL CHECK (birth_month BETWEEN 1 AND 12),
	favorite_species INTEGER NOT NULL CHECK (favorite_species BETWEEN 0 AND 493),
	value INTEGER NOT NULL CHECK (value BETWEEN 0 AND 4294967295),
	profile_json TEXT NOT NULL CHECK (length(profile_json) BETWEEN 1 AND 4096),
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (account_id, week, record_id)
) STRICT;

CREATE INDEX terminal_rankings_by_week_record
	ON terminal_rankings (week, record_id, trainer_type, birth_month, favorite_species);

CREATE TABLE terminal_geonet (
	account_id TEXT PRIMARY KEY REFERENCES accounts (id),
	country INTEGER NOT NULL CHECK (country BETWEEN 0 AND 255),
	region INTEGER NOT NULL CHECK (region BETWEEN 0 AND 255),
	updated_at INTEGER NOT NULL,
	CHECK (country <> 0 OR region = 0)
) STRICT;
