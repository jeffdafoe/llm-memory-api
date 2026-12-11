-- LLM-1285: name the counterpart on the learnings virtual agents saved
-- before the server started to (metadata.counterpart). Recall now offers a
-- learning only in a reply to the counterpart it names: "actor:<id>" for a
-- mail or direct chat, "discussion:<id>" for a discussion. A learning this
-- cannot attribute keeps no counterpart and is no longer recalled: the safe
-- side. Transcripts (conversations/) are never recalled and stay as they are.
--
-- No learning recorded its sender. Each was saved seconds after the reply it
-- was drawn from (one model call, with no retries), and its title ends with
-- the kind of exchange: "(mail)", "(chat)" or "(discussion)". So the
-- counterpart is whoever the agent's replies of that kind went to in the ten
-- minutes before the learning was saved, when they all went to one
-- counterpart. Replies to two or more counterparts in that window leave the
-- learning without one. Mail and direct chat are never purged, so the reply a
-- learning came from is still there to be found.
--
-- Only these agents' learnings are named (Jeff's choice): their senders are
-- Jeff's own agents, home and work (code_review also had one mail from
-- wendy), so a learning that also holds another sender's facts (older
-- learnings were drawn from prompts whose recall was not yet scoped) or a
-- wrong match stays within one household. Agents with outside
-- correspondents (claude-general, dream-sim: sirius42) keep their older
-- learnings unnamed, so those are no longer recalled.
--
-- The one counterpart found must also be home or work (eligible below): a
-- learning whose replies went only to someone else, or to someone else and
-- home or work in the same window, stays unnamed. The check comes after the
-- count, so a mixed window is ambiguous, not narrowed to its eligible half.
-- Discussions are not eligible: other people take part in them.
WITH va AS (
    SELECT ac.id, ac.name FROM actors ac
    JOIN agent_configuration agc ON agc.actor_id = ac.id
    WHERE agc.virtual
      AND ac.name IN ('code_review', 'search-general', 'designer', 'design_review', 'openai-general')
),
eligible AS (
    SELECT 'actor:' || ac.id AS counterpart FROM actors ac WHERE ac.name IN ('home', 'work')
),
replies AS (
    SELECT 'mail' AS kind, m.from_actor_id AS va_id, m.sent_at AS at, 'actor:' || m.to_actor_id AS counterpart
    FROM mail m
    WHERE m.from_actor_id IN (SELECT id FROM va)
    UNION ALL
    SELECT 'chat', cmt.from_actor_id, cmt.sent_at, 'actor:' || cm.to_actor_id
    FROM chat_message_texts cmt
    JOIN chat_messages cm ON cm.message_text_id = cmt.id
    WHERE cmt.discussion_id IS NULL AND cm.to_actor_id IS NOT NULL
      AND cmt.from_actor_id IN (SELECT id FROM va)
    UNION ALL
    SELECT 'discussion', cmt.from_actor_id, cmt.sent_at, 'discussion:' || cmt.discussion_id
    FROM chat_message_texts cmt
    WHERE cmt.discussion_id IS NOT NULL AND cmt.from_actor_id IN (SELECT id FROM va)
),
learning AS (
    SELECT d.id, va.id AS va_id, d.created_at,
           substring(d.title from '\((mail|chat|discussion)\)$') AS kind
    FROM documents d JOIN va ON va.name = d.namespace
    WHERE d.slug LIKE 'learnings/%' AND d.deleted_at IS NULL
      AND NOT (COALESCE(d.metadata, '{}'::jsonb) ? 'counterpart')
),
matched AS (
    SELECT l.id, min(r.counterpart) AS counterpart
    FROM learning l
    JOIN replies r ON r.va_id = l.va_id AND r.kind = l.kind
        AND r.at <= l.created_at AND r.at > l.created_at - interval '10 minutes'
    GROUP BY l.id
    HAVING count(DISTINCT r.counterpart) = 1
),
attributed AS (
    SELECT matched.id, matched.counterpart FROM matched
    WHERE matched.counterpart IN (SELECT counterpart FROM eligible)
)
UPDATE documents d
SET metadata = COALESCE(d.metadata, '{}'::jsonb) || jsonb_build_object('counterpart', attributed.counterpart)
FROM attributed
WHERE attributed.id = d.id;
