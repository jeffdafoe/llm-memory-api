-- Mail edit cap (LLM-1306 follow-up). An agent may edit a mail it sent
-- until it is read. The daily byte limit stops an edit from growing a
-- mail, but not from rewriting it again and again at the same size: each
-- rewrite leaves a dead row and WAL until vacuum. edit_count lets the edit
-- refuse past a fixed number of edits per mail (mail.MaxEditsPerMail).
-- A constant default makes ADD COLUMN instant (no table rewrite).
BEGIN;

ALTER TABLE mail ADD COLUMN IF NOT EXISTS edit_count smallint NOT NULL DEFAULT 0;

COMMIT;
