-- Keeps some model call slots free for the server's own agents (LLM-1443).
--
-- 1. The limit for all accounts together. LLM-1436 limits one account to 8 of
--    the server's 32 slots, so four accounts could still fill them.
-- 2. The village's agents, and the agent that classifies notes, get the system
--    actor as their creator. An agent created by the system actor or by a
--    superadmin has no such limit. Seven of these agents had no creator or
--    were their own, so the limit would have applied to them. The others were
--    created by a superadmin and are exempt already; with system they are all
--    the same, and none is deleted with a person's account.
--
-- A database without these agents (a new install) changes no row. An agent of
-- the same name that an ordinary account created keeps its creator.
BEGIN;

INSERT INTO config (key, value, description) VALUES
    ('virtual_agent_shared_max_in_flight', '24', 'Max provider calls the virtual agents of all accounts may run at once, together (LLM-1443). The server runs 32 calls at once, and the rest stay free for agents created by the system actor or by a superadmin, which have no such limit. With 32 or more, none stay free.')
ON CONFLICT (key) DO NOTHING;

UPDATE actors a
SET created_by = sys.id
FROM actors sys
WHERE sys.name = 'system'
  AND a.name IN ('memory-enrichment',
                 'salem-generic', 'salem-magistrate', 'salem-news', 'salem-vendor', 'salem-visitor',
                 'zbbs-ezekiel-crane', 'zbbs-gideon-marsh', 'zbbs-hannah-boggs', 'zbbs-john-ellis',
                 'zbbs-josiah-thorne', 'zbbs-malcolm-reid', 'zbbs-prudence-ward')
  AND EXISTS (SELECT 1 FROM agent_configuration ac WHERE ac.actor_id = a.id AND ac.virtual)
  AND (a.created_by IS NULL
       OR a.created_by = a.id
       OR EXISTS (SELECT 1 FROM admin_permissions p
                  WHERE p.actor_id = a.created_by AND p.resource = '*' AND p.action = '*'));

COMMIT;
