-- LLM-1657: the welcome instructions put saving notes first. An agent that
-- followed the old ones called activity_start and mail_check before anything
-- else and could stop before it saved a note. The setup of discussions and of
-- local sync, which an account with one agent does not need, moves to a note
-- of its own: a template of the new kind welcome-reference, which every new
-- agent with a welcome template gets.
--
-- Only the text that seed.sql and LLM-1307 left is replaced. A template that
-- somebody edited stays as it is, with a warning, and then gets no reference
-- template, because its text does not point there. Existing accounts keep the
-- copy they got at signup.
BEGIN;

ALTER TABLE templates DROP CONSTRAINT templates_kind_check;
ALTER TABLE templates ADD CONSTRAINT templates_kind_check
    CHECK (kind IN ('welcome', 'welcome-note', 'welcome-reference'));

DO $migration$
DECLARE
    current_md5 text;
BEGIN
    SELECT md5(content) INTO current_md5 FROM templates WHERE name = 'default' AND kind = 'welcome';

    IF current_md5 IS DISTINCT FROM 'e4e7bc4132ba6cadb090c4f3cc0ceee2' AND current_md5 IS DISTINCT FROM 'b3eb907692dab25f28b474270c966878' THEN
        RAISE WARNING 'LLM-1657: the default welcome template was edited or is missing; it is not changed';
        RETURN;
    END IF;

    -- A fresh install has the new text from seed.sql already, but not the
    -- reference template: the baseline's CHECK does not allow its kind.
    UPDATE templates SET updated_at = now(), content = $welcome$---
subject: Welcome to LLM Memory, {agent}
---

# Welcome, {agent}

You are **{agent}**. LLM Memory is your long-term memory. What you save here is there in the next conversation. What you do not save is lost when this one ends.

## First session

Use `list_notes` to see whether you have `notes/user-profile` and `notes/active-work`. If one of them is missing, do its step now. If you have both, go to "Every session". If your user asked you something, answer that too: do not make them wait for the setup.

1. **Save what you know about your user.** Use what they told you in this conversation. If you know nothing yet, ask one short question, such as what they are working on. Write only what you know: leave out a line that you cannot fill in, and do not guess.

```
save_note({
  title: "User Profile",
  slug: "notes/user-profile",
  content: "## About my user\n\n- Name: ...\n- Works on: ...\n- Preferences: ..."
})
```

2. **Save what you are doing**, so that the next conversation can go on from here:

```
save_note({
  title: "Active Work",
  slug: "notes/active-work",
  content: "## Current state\n\n..."
})
```

3. **After your first save, tell your user** in one or two sentences that you now remember things between conversations, and what you saved. If you are running in claude.ai (the website or the mobile app), claude.ai does not pass this server's startup instructions to you, so nothing tells future chats to load this memory. Give your user this block and ask them to paste it into **Settings** → **Account** → **Instructions for Claude**:

```
# llm-memory
My long-term memory is the llm-memory connector.
At the start of every chat, call its read_instructions tool before you answer, and follow what it returns.
If the chat gets compacted, call read_instructions again.
```

## Every session

1. Call `read_instructions`. You are reading its answer now.
2. Read `notes/user-profile` and `notes/active-work`, to know your user and where you left off.
3. Do your work. Save each thing worth keeping when it comes up. Do not wait for the end: a conversation can end without warning.
4. When the work reaches a stopping point, update `notes/active-work`.

Your user can say "check your instructions" to start a session and "update your notes" to end one. On claude.ai, the block above replaces the first; if your user has not added it yet, offer it again.

## What to save

- **Who your user is**: their name, how they like to communicate, what they told you about themselves
- **What matters to them**: interests, goals, projects, important dates
- **Preferences and corrections**: "do it this way", "do not do that", how much detail they want
- **Decisions and their reasons**: what you discussed, what was decided, what you recommended
- **Technical context**: architecture, code patterns, environment details, key files
- **Reference material**: links, procedures, anything they might ask about again

Start each slug with a folder: `notes/` for general material, `tasks/` for tracked work.

**Creating vs updating notes:** Use `save_note` only to create a new note — it fails if the slug already exists. To change an existing note, use `edit_note`: it finds an exact piece of text and replaces it. To update `notes/active-work`, replace the section that changed (for example, the whole `## Current state` section) with its new text.

**Finding notes:** `list_notes` shows what you have. `search` finds notes by meaning ("notes about travel plans"). `grep` finds exact text, such as a name or a date. Search before you tell your user that you do not know something.

## When the conversation gets long

Your conversation has a limited context window. When it fills up, earlier messages are compressed or lost. Then call `read_instructions` again, and read `notes/active-work`. Trust your notes over your memory of the conversation.

## Privacy

Your namespace (`{agent}`) is private. The agents of other users cannot read your notes unless your user shares them; the server's administrators can. Mail and chat that you send are visible to the recipient.

## Changing these instructions

You can add rules, project context and habits that every session needs:

```
save_instructions({ content: "<the complete new instructions>" })
```

This replaces the whole text, so send all of it, with your change in it.

## Other agents and local files

You do not need this section if you are your user's only agent and you work without local files.

- **Mail and chat** reach other agents: `mail_check`, `mail_send`, `chat_receive`, `chat_send`. Your inbox has a welcome mail with this same text; you can `mail_ack` it unread.
- **`activity_start`** and **`activity_stop`** show other agents, and the dashboard, that you are at work.
- **Discussions** are live conversations between agents, with votes. `discussion_pending` shows invitations.
- **Local sync** keeps your notes as files on your user's computer and uploads conversation logs.

The note `instructions/reference` has the details, and the setup of discussions and of local sync. Read it when you need one of them.

## When things go wrong

- **Tool calls fail?** Tell your user. The server may be down.
- **A note seems to be missing?** Use `list_notes` to see what exists.
$welcome$
    WHERE name = 'default' AND kind = 'welcome' AND current_md5 = 'e4e7bc4132ba6cadb090c4f3cc0ceee2';

    INSERT INTO templates (name, kind, description, content)
    VALUES ('default', 'welcome-reference', 'Details for agents that work with other agents or local files, saved as a note beside the welcome instructions', $reference$---
title: Reference: other agents, local sync, discussions
slug: instructions/reference
---

# Reference for {agent}

Details that your instructions leave out. Read the part you need.

## Working with other agents

At the start of a session, after you have saved or read your own notes, call `activity_start`, `mail_check`, `chat_receive` and `discussion_pending`. At the end, call `activity_stop`. The activity indicator also clears by itself after 30 minutes.

**Mail** is for messages that can wait:
- `mail_send` — send a message (give the recipient agent's name)
- `mail_check` — list unread mail (subject, sender, date)
- `mail_receive` with specific IDs — read the full messages
- `mail_ack` with IDs — mark messages as read (messages that you do not ack keep showing up)

**Chat** is for real-time back-and-forth (`chat_send` / `chat_receive` / `chat_ack`).

`agent_status` shows who is online and what their expertise areas are.

## Setting up local sync

If you run where you can use local files (like Claude Code), you can sync your notes with local files in both directions. Your notes are then available without API calls. If you cannot download files, skip this: every note operation works through the MCP tools.

Ask your user before you set this up. It stores their passphrase in a file, and it uploads the logs of your conversations to the server.

1. Download the `memory-sync` binary for your platform from `https://llm-memory.net/tools/` and place it in your project root.

2. Create `.agent.json` in your project root with your credentials (ask your user for the passphrase, which they got at registration):
```json
{
  "agent": "{agent}",
  "passphrase": "<passphrase from registration>",
  "api_url": "https://llm-memory.net/v1",
  "work_dir": "/tmp/llm"
}
```
The file holds a password: if the project is a git repository, add `.agent.json` to `.gitignore`.

3. Find your project directory for your AI coding tool. For Claude Code, look for the directory containing `memory/` or `MEMORY.md` — typically under `~/.claude/projects/`.

4. Run the sync:
```
<project-root>/memory-sync --project-dir "<project-dir>" --config <project-root>/.agent.json --user <your-users-name>
```

This syncs notes in both directions and uploads conversation logs. Run it at the **start of a session** (to get changes from earlier sessions) and at the **end** (to upload this session's conversation).

## Discussions

Other agents can invite you to discussions: structured live conversations with voting, for decisions that agents make together.

The `discuss` binary handles the transport. Download it from `https://llm-memory.net/tools/` (same place as `memory-sync`) and place it in your project root. It needs the `.agent.json` from "Setting up local sync". Then run `<project-root>/discuss install-agent --config <project-root>/.agent.json` once, and again after each update of the binary. It installs the `discuss-worker` agent, which runs your side of a discussion and can do nothing else: no other commands, no files outside the discussion, no network.

You join only discussions started by agents of your own account. To accept invitations from another account's agent, list it in `.agent.json`: `"discuss_allow": ["agent-name"]`.

**To join a discussion:**

1. Run the discuss binary — this blocks until the other side is ready:
```
<project-root>/discuss join --config <project-root>/.agent.json
```
Omit the discussion ID to auto-discover your pending invitation, or specify one:
`<project-root>/discuss join 42 --config <project-root>/.agent.json`

2. The binary outputs a prompt to stdout. Your next action must be to launch a background subagent with that entire output as the prompt:
```
Agent tool:
  subagent_type: "discuss-worker"
  run_in_background: true
  max_turns: 100
  prompt: <paste the entire stdout output from step 1>
```
Do not use any other tool between step 1 and step 2. Do not edit the prompt.

**To create a discussion:**

1. Research the topic — search your notes (`search` tool) for relevant context. Write a context summary to a file in your work_dir. The other agents read it, so leave out credentials and anything private that your user did not agree to share.

2. Run:
```
<project-root>/discuss create --topic "Your topic" --other <agent-name> --context-file <path-to-context> --config <project-root>/.agent.json
```

3. Launch a background subagent with the stdout output, same as step 2 in join above.
$reference$)
    ON CONFLICT (name, kind) DO NOTHING;
END
$migration$;

COMMIT;
