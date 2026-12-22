-- Reverts LLM-1443's config key. The agents keep the system actor as their
-- creator: the server of before this change treats such an agent the same way,
-- and a down file cannot tell which rows the up file changed. The creators of
-- before are in the ticket. A value set for the key is lost: the up file adds
-- it again with 24.
BEGIN;

DELETE FROM config WHERE key = 'virtual_agent_shared_max_in_flight';

COMMIT;
