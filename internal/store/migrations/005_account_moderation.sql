CREATE TABLE account_moderation (
	account_id TEXT PRIMARY KEY REFERENCES accounts (id),
	report_ref TEXT NOT NULL UNIQUE CHECK (length(report_ref) = 32),
	banned_at INTEGER,
	reason TEXT,
	CHECK ((banned_at IS NULL) = (reason IS NULL))
) STRICT;

INSERT INTO account_moderation (account_id, report_ref)
SELECT id, lower(hex(randomblob(16))) FROM accounts;
