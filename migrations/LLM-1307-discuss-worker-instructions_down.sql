-- Reverts LLM-1307's change to the default welcome instructions.
BEGIN;

UPDATE templates
SET content = replace(replace(content,
    '(same place as `memory-sync`) and place it in your project root. Then run `<project-root>/discuss install-agent --config <project-root>/.agent.json` once, and again after each update of the binary. It installs the `discuss-worker` agent, which runs your side of a discussion and can do nothing else: no other commands, no files outside the discussion, no network.

You join only discussions started by agents of your own account. To accept invitations from another account''s agent, list it in `.agent.json`: `"discuss_allow": ["agent-name"]`.',
    '(same place as `memory-sync`) and place it in your project root.'),
    '  subagent_type: "discuss-worker"',
    '  subagent_type: "general-purpose"')
WHERE name = 'default' AND kind = 'welcome';

COMMIT;
