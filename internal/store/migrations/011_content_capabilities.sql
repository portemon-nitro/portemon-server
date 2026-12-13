-- Cloud save revisions carry the content capabilities their
-- payload bytes require. The service has not shipped, so this
-- migration applies only while the accounts table is still empty:
-- a database that already holds accounts is refused (with this
-- migration rolled back) and must be recreated explicitly with
-- init rather than upgraded in place. The '[]' default only
-- accommodates the ALTER on that empty table; every application
-- insert supplies the validated set explicitly.
CREATE TEMP TABLE capability_cutover_guard (n INTEGER CHECK(n=0));
INSERT INTO capability_cutover_guard SELECT COUNT(*) FROM accounts;
DROP TABLE capability_cutover_guard;

ALTER TABLE save_versions
	ADD COLUMN required_capabilities_json TEXT NOT NULL DEFAULT '[]'
	CHECK (length(required_capabilities_json) BETWEEN 2 AND 4096
		AND json_valid(required_capabilities_json)
		AND json_type(required_capabilities_json) = 'array'
		AND json_array_length(required_capabilities_json) <= 128);
