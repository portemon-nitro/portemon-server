CREATE TABLE server_meta (
	singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
	service_id TEXT NOT NULL,
	recovery_epoch TEXT NOT NULL
);
