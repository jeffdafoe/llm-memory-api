-- Embeddings outage fallback (LLM-1030): embedding_timeout_seconds bounds
-- one embeddings request. Past it, search runs as a keyword search and an
-- ingest writes its chunks without embeddings. The code falls back to 10
-- seconds when the key is missing, so this only makes the value visible
-- and tunable. ON CONFLICT keeps this a no-op on a fresh install, where
-- seed.sql already inserted the key.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('embedding_timeout_seconds', '10', 'Seconds before one embeddings request (search query, note ingest, re-embed pass) is abandoned. On a timeout, search falls back to keyword matches and an ingest writes its chunks without embeddings for the re-embed pass to fill. Fractions allowed; missing, unparseable or not above 0 = 10.')
ON CONFLICT (key) DO NOTHING;

COMMIT;
