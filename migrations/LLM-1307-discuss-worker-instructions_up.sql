-- LLM-1307: the welcome instructions for new agents tell them to start the
-- discussion worker as the discuss-worker agent (installed by
-- `discuss install-agent`), not as general-purpose, which gets every tool of
-- the parent agent. They also explain discuss_allow: the discuss client now
-- joins only discussions started by the user's own account's agents.
--
-- replace() leaves a template that was edited away from this text as it is,
-- and the install-agent check keeps a second run (or a database built from
-- a seed.sql that already has the new text) from adding it twice.
BEGIN;

UPDATE templates
SET content = replace(replace(content,
    '(same place as `memory-sync`) and place it in your project root.',
    '(same place as `memory-sync`) and place it in your project root. Then run `<project-root>/discuss install-agent --config <project-root>/.agent.json` once, and again after each update of the binary. It installs the `discuss-worker` agent, which runs your side of a discussion and can do nothing else: no other commands, no files outside the discussion, no network.

You join only discussions started by agents of your own account. To accept invitations from another account''s agent, list it in `.agent.json`: `"discuss_allow": ["agent-name"]`.'),
    '  subagent_type: "general-purpose"',
    '  subagent_type: "discuss-worker"')
WHERE name = 'default' AND kind = 'welcome'
  AND position('discuss install-agent' in content) = 0;

COMMIT;
