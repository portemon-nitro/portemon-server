-- Per-playthrough monotonic attempt generation for asynchronous
-- exchanges. An operation request carries the generation it was
-- journaled at; cancelling an attempt advances the generation
-- in place on the existing playthrough row, which durably
-- fences every attempt journaled at an older generation without
-- retaining one row per aborted attempt. The generation is
-- distinct from the ownership trade sequence, which only ever
-- advances on committed operations.
ALTER TABLE playthroughs
	ADD COLUMN gts_attempt_generation INTEGER NOT NULL DEFAULT 0
	CHECK (gts_attempt_generation >= 0);
