BEGIN;

ALTER TABLE actors ADD COLUMN oauth_salt character varying(32);

ALTER TABLE actors ALTER COLUMN oauth_salt SET DEFAULT replace(gen_random_uuid()::text, '-', '');

COMMIT;
