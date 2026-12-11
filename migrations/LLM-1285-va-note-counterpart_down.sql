-- LLM-1285 down: nothing to undo. The server of before this change never
-- reads metadata.counterpart, and the key cannot be told apart from one the
-- newer server wrote after the up ran, so it is left in place.
SELECT 1;
