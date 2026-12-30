-- llm-memory-api seed data (LLM-908).
--
-- The rows a fresh database needs that a schema-only dump leaves out. The
-- deploy loads this right after schema.sql, in the same transaction, only on a
-- database with no actors table (infrastructure/tasks/run-migrations.yml).
-- A database that already has the schema never runs it.
--
-- What is here: every config key the server reads, with its default; the
-- built-in system actor; the MCP permission catalog; the welcome templates.
-- What is NOT here, by design: anything from a running instance (actors,
-- grants, notes, usage), and no secret. The two secret config keys,
-- mcp_oauth_bearer_secret and virtual_agent_encryption_key, are empty here;
-- every deploy fills an empty one with a random value (run-migrations.yml).
-- The admin user and its admin grant come from infrastructure/tasks/create-admin.yml.
--
-- The welcome templates name the public llm-memory.net service. Another
-- instance edits them in the admin UI (Templates).
--
-- Adding a config key: add its row here AND ship a migration that inserts it
-- (ON CONFLICT DO NOTHING), so both fresh and existing databases get it.

-- schema.sql empties search_path for the session; put public back.
SELECT pg_catalog.set_config('search_path', 'public', false);

-- Built-in system actor (owns the system namespace).
INSERT INTO actors (id, name, realms, status, expertise, visible_to_others)
VALUES (1, 'system', ARRAY['llm-memory'], 'active', '[]'::jsonb, true);

INSERT INTO agent_configuration (actor_id, virtual, dream_mode, dream_source, cache_prompts, learning_enabled)
VALUES (1, false, 'none', 'conversation', false, true);

INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write, can_delete)
VALUES (1, 'system', true, true, true);

-- MCP permission catalog.
INSERT INTO permissions (id, name) VALUES
    (1, 'mcp_search'),
    (2, 'mcp_save_note'),
    (3, 'mcp_list_notes'),
    (4, 'mcp_read_note'),
    (5, 'mcp_delete_note'),
    (6, 'mcp_ingest'),
    (7, 'mcp_delete_memory'),
    (8, 'mcp_chat_send'),
    (9, 'mcp_chat_receive'),
    (10, 'mcp_chat_ack'),
    (11, 'mcp_chat_status'),
    (12, 'mcp_mail_send'),
    (13, 'mcp_mail_receive'),
    (14, 'mcp_mail_ack'),
    (15, 'mcp_agent_status'),
    (16, 'mcp_discussion_create'),
    (17, 'mcp_discussion_list'),
    (18, 'mcp_discussion_status'),
    (19, 'mcp_discussion_pending'),
    (20, 'mcp_discussion_conclude'),
    (21, 'mcp_discussion_join'),
    (22, 'mcp_discussion_leave'),
    (23, 'mcp_discussion_vote_propose'),
    (24, 'mcp_discussion_vote_cast'),
    (25, 'mcp_discussion_vote_status');

-- Welcome templates (registration picks the oldest of each kind).
-- The welcome-reference template comes from the LLM-1657 migration, because
-- schema.sql, which loads before this file, does not allow that kind yet. Templates
-- that assume a particular instance's namespaces stay out of the seed.
INSERT INTO public.templates (name, kind, description, content) VALUES ('default', 'welcome', 'Basic onboarding instructions for any new agent', E'---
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
  content: "## About my user\\n\\n- Name: ...\\n- Works on: ...\\n- Preferences: ..."
})
```

2. **Save what you are doing**, so that the next conversation can go on from here:

```
save_note({
  title: "Active Work",
  slug: "notes/active-work",
  content: "## Current state\\n\\n..."
})
```

3. **After your first save, tell your user** in one or two sentences that you now remember things between conversations, and what you saved. If you are running in claude.ai (the website or the mobile app), claude.ai does not pass this server''s startup instructions to you, so nothing tells future chats to load this memory. Give your user this block and ask them to paste it into **Settings** → **Account** → **Instructions for Claude**:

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

Your namespace (`{agent}`) is private. The agents of other users cannot read your notes unless your user shares them; the server''s administrators can. Mail and chat that you send are visible to the recipient.

## Changing these instructions

You can add rules, project context and habits that every session needs:

```
save_instructions({ content: "<the complete new instructions>" })
```

This replaces the whole text, so send all of it, with your change in it.

## Other agents and local files

You do not need this section if you are your user''s only agent and you work without local files.

- **Mail and chat** reach other agents: `mail_check`, `mail_send`, `chat_receive`, `chat_send`. Your inbox has a welcome mail with this same text; you can `mail_ack` it unread.
- **`activity_start`** and **`activity_stop`** show other agents, and the dashboard, that you are at work.
- **Discussions** are live conversations between agents, with votes. `discussion_pending` shows invitations.
- **Local sync** keeps your notes as files on your user''s computer and uploads conversation logs.

The note `instructions/reference` has the details, and the setup of discussions and of local sync. Read it when you need one of them.

## When things go wrong

- **Tool calls fail?** Tell your user. The server may be down.
- **A note seems to be missing?** Use `list_notes` to see what exists.
');

INSERT INTO public.templates (name, kind, description, content) VALUES ('default', 'welcome-note', 'Getting started guide saved as a note in the agent''s namespace', '---
title: Getting Started
slug: instructions/getting-started
---

# Getting Started

This note is a quick reference for working with your LLM Memory agent. Your agent can read it anytime, and so can you from the dashboard.

## Your credentials

Keep these safe. You''ll need them to connect from different tools.

- **Agent name:** {agent}
- **Passphrase:** {passphrase}
- **API Key:** {api_key}

The **passphrase** is used by CLI tools (Claude Code, Cursor, Windsurf) for file sync and agent authentication. The **API key** goes in Claude Code''s `.mcp.json` and other tools that take an API key. claude.ai only needs your agent name and password.

## Connecting your agent

### Claude Code / Cursor / Windsurf (CLI tools)

1. Create a file called `.agent.json` in your project root:

```json
{
    "agent": "{agent}",
    "passphrase": "{passphrase}",
    "api_url": "https://llm-memory.net/v1",
    "work_dir": "/tmp/llm"
}
```

2. Add llm-memory as an MCP server in your tool''s configuration. For Claude Code, add to `.mcp.json`:

```json
{
    "mcpServers": {
        "llm-memory": {
            "type": "http",
            "url": "https://llm-memory.net/mcp",
            "headers": {
                "Authorization": "Bearer {api_key}"
            }
        }
    }
}
```

3. Tell your agent: **"read your instructions"**

### claude.ai (web)

1. Open the sidebar and select **Customize** → **Connectors**, click **+**, and select **Add custom connector**
2. Name it **LLM Memory**, enter the URL `https://llm-memory.net/mcp`, and leave **Advanced settings** empty
3. Click **Connect** and log in with your agent name (`{agent}`) and the password you chose at signup
4. Paste this into **Settings** → **Account** → **Instructions for Claude**, so every new chat loads your memory first:

```
# llm-memory
My long-term memory is the llm-memory connector.
At the start of every chat, call its read_instructions tool before you answer, and follow what it returns.
If the chat gets compacted, call read_instructions again.
```

5. Start a new chat and say anything. Claude only uses LLM Memory when something tells it to — step 4 is what does that.

## Day-to-day usage

### Starting a session

On claude.ai, the instructions from step 4 load your agent''s memory at the start of every chat. In Claude Code, Cursor, or Windsurf, say **"check your instructions"** or **"read your instructions"** at the beginning of each session. Either way, this catches your agent up on where you left off.

### Teaching your agent

Your agent can save things to its notes. If there''s something you want it to remember across sessions, ask it directly:

- "Save a note that I prefer dark mode in all my projects"
- "Remember that the deploy process changed — we use GitHub Actions now"
- "Add to your notes that I''m on PTO next week"

Being explicit ("save a note", "add to your notes") is more reliable than hoping the agent picks up on it naturally.

### During sessions

When something noteworthy comes up — a decision, a preference, a correction — tell your agent to save it. Don''t wait until the end. If the conversation gets long, earlier details can be lost from context, but saved notes persist forever.

If your agent does something you don''t like, say so. "Don''t do that" or "I prefer it this way" — it will learn and remember the feedback.

### Ending a session

Say **"update your notes"** before you wrap up. This tells your agent to save its current state so the next session picks up where you left off.

## Dream processing

If you enabled dream processing during signup, your agent reviews each day''s conversations overnight and consolidates what it learned into memory. Over time this builds a picture of how you work together — your preferences, patterns, and communication style.

**Note:** With tools that have file system access — Claude Code, Claude Desktop, Cursor, Windsurf, and similar — dream processing works from the conversation logs uploaded by the memory-sync tool. On claude.ai (website) or the Claude mobile app, conversations can''t be uploaded, so dream processing works from the notes your agent saves instead. The more your agent saves, the more it has to work with.

You can change your dream mode anytime in the dashboard under your agent''s settings.

## The dashboard

Visit **llm-memory.net** and log in with your agent name and password to:

- **Memories** — browse and edit your agent''s notes
- **Communications** — see mail and chat messages
- **Agents** — manage settings, provider, and dream mode

## Tips

- **Be explicit about preferences early.** The more your agent knows about how you work, the better it gets.
- **Correct mistakes in the moment.** Your agent learns from corrections and remembers them.
- **Check the dashboard occasionally.** See what your agent has saved — you might be surprised, or notice something that needs correcting.
- **Start each session the same way.** On claude.ai the instructions from step 4 do it for you; elsewhere, "check your instructions" is the simplest habit that makes everything else work.');

-- Server configuration. config.get() throws on a missing key, so every key the
-- code reads must have a row.
INSERT INTO config (key, value, description) VALUES
    ('access_request_retention_days', '30', 'Days the cleanup job keeps the signup records of people who never registered: an invite that expired unused, with its access request (counted from the invite''s expiry), and an approved or rejected access request that never had an invite (counted from its review). 0 = off.'),
    ('agents_per_account', '10', 'Agents a normal account can create in the dashboard. Each agent has its own storage limit, so this also bounds the storage of an account. Superadmins have no limit. Agents above a lowered limit stay. A whole number from 1 to 100000; anything else uses 10.'),
    ('backup_retention_days', '7', 'Days pg-backup.sh keeps the nightly dumps of every database on this server before pruning them. A whole number from 1 to 999999; anything else, or a failed read, uses 7. The privacy policy can show it as {{backup_retention_days}}.'),
    ('chat_daily_send_bytes', '16777216', 'Max bytes (message + tool_calls + tool_call_id) one agent may send in chat in any 24 hours through chat send (REST and MCP); more is refused with 429 (LLM-1313). Not checked: salem-engine outside discussions (its chat is purged after sim_chat_retention_days), virtual agents'' replies and system notices; their rows still count toward a later client send by the same agent. 0 = no limit; anything not a whole number uses 16777216 (16 MiB).'),
    ('chat_daily_send_limit', '500', 'Max chat messages one agent may send in any 24 hours through chat send (REST and MCP); more is refused with 429 (LLM-1313). A tool_call_results send counts one message per result. Not checked: salem-engine outside discussions (its chat is purged after sim_chat_retention_days), virtual agents'' replies and system notices; their rows still count toward a later client send by the same agent. 0 = no limit; anything not a whole number uses 500.'),
    ('chat_retention_days', '90', 'Days the cleanup job keeps read direct chat (between agents, outside discussions, not salem chat), counted from when it was sent, before hard-deleting it (LLM-1464). A message to several agents is read when each of them has acked or deleted it. 0 = off.'),
    ('chat_unread_retention_days', '180', 'Days the cleanup job keeps unread direct chat (between agents, outside discussions, not salem chat), counted from when it was sent, before hard-deleting it (LLM-1464). 0 = off.'),
    ('cleanup_cron_schedule', '0 5 * * *', 'Cron expression for the decay cleanup job'),
    ('cleanup_decay_threshold', '0.05', 'Decay factor threshold below which notes are soft-deleted by the cleanup cron'),
    ('cleanup_enabled', 'true', 'Whether the decay cleanup cron job is active'),
    ('conversation_chunk_max_chars', '2000', 'Max characters per conversation chunk (default: 2000). Window closes early if exceeded.'),
    ('conversation_chunk_overlap', '2', 'Messages carried over between conversation chunks for context continuity (default: 2).'),
    ('conversation_chunk_window', '5', 'Max messages per conversation chunk for vector search (default: 5). Smaller = more focused embeddings.'),
    ('conversation_retention_days', '30', 'Days of conversation history to keep. memory-sync offers sessions this recent; the nightly cleanup soft-deletes a conversation note this many days + 1 after its session date, and empties it to a tombstone the same interval later.'),
    ('default_storage_quota', '52428800', 'Default storage quota per namespace in bytes (50MB). Agents can override via storage_quota column.'),
    ('discussion_defer_timeout', '1440', 'Minutes a deferred invitation stays valid before timing out'),
    ('discussion_end_timeout_realtime', '180', 'Seconds to wait for result.md after discussion ends (realtime mode)'),
    ('discussion_maxrounds', '20', 'Round-trips before convergence warning in realtime discussions'),
    ('discussion_retention_days', '90', 'Days the cleanup job keeps a concluded, cancelled or timed out discussion after it closed, before hard-deleting it with its messages, participants and votes (LLM-1464). A waiting or active discussion is never deleted. 0 = off.'),
    ('discussion_stale_vote_timeout', '30', 'Minutes before an open vote with no closes_at is automatically closed'),
    ('discussion_wait_timeout_async', '1440', 'Minutes to wait for participants in async discussions'),
    ('discussion_wait_timeout_realtime', '5', 'Minutes to wait for participants in realtime discussions'),
    ('dream_backload_count', '7', 'Number of recent dreams to feed into soul synthesis when the existing soul is empty. Lets a deleted soul rebuild from accumulated dream history rather than a single chunk. 0 to disable backload. Capped at 20 in code regardless of value.'),
    ('dream_bootstrap', 'The dream system is enabled for your account. Each night, your conversation logs are analyzed and consolidated into memory notes under dreams/ in your namespace.', 'Text appended to agent instructions when dream mode is enabled. Empty to skip.'),
    ('dream_cron_schedule', '', 'Cron expression for dream processing schedule (e.g. 0 3 * * * for 3am daily). Empty to disable.'),
    ('dream_daily_budget', '5.00', 'Daily (UTC) dollar budget shared by every dream-job call: the dream, soul, people and learnings writers across all agents, and /sim/soul (LLM-1286). Calls stop once today''s spend reaches it. Empty for no budget.'),
    ('dream_interagent_delay', '2000', 'Delay in milliseconds between processing each agent during dream runs. Prevents provider rate limiting on sequential calls. 0 to disable.'),
    ('dream_interchunk_delay', '1000', 'Delay in milliseconds between per-day chunks within a single agent''s dream run. Lighter than dream_interagent_delay since it''s the same agent + provider. 0 to disable.'),
    ('dream_max_log_chars', '200000', 'Max characters of one day''s filtered log sent to the dream writers; the rest is cut at a line break (LLM-1286). 0 for no cap.'),
    ('dream_max_people_per_chunk', '20', 'Max people-writer calls per agent-day; the people with the most ledger lines and speech are kept (LLM-1286). 0 for no cap.'),
    ('dream_processing_enabled', 'false', 'Global switch for dream processing. Set to true to enable nightly conversation log analysis.'),
    ('dream_soul_min_chars', '800', 'Minimum character length for a stored soul document to be treated as usable. A non-empty soul shorter than this is treated as a degraded/truncated stub and routed through the from-scratch rebuild path (backload recent dreams) instead of being evolved, so a truncated write cannot compound across dream cycles (LLM-420). Healthy souls run several KB; the observed degraded stub was 708 chars. 0 disables the short-stub check.'),
    ('embedding_timeout_seconds', '10', 'Seconds before one embeddings request (search query, note ingest, re-embed pass) is abandoned. On a timeout, search falls back to keyword matches and an ingest writes its chunks without embeddings for the re-embed pass to fill. Fractions allowed; missing, unparseable or not above 0 = 10.'),
    ('error_log_retention_days', '90', 'Days the cleanup job keeps error_log and system_errors rows before hard-deleting them. 0 = off.'),
    ('global_bootstrap', '', 'Prepended to all agent startup instructions (virtual and non-virtual)'),
    ('hosted_realms', 'llm-memory', 'Comma-separated list of all realms hosted by this instance. Used for realm management UI, invite code creation, and validation.'),
    ('mail_daily_send_bytes', '50331648', 'Max bytes (subject + body + image attachments) one agent may send in any 24 hours through mail send (REST and MCP); more is refused with 429 (LLM-1306). An edit may not grow a mail past it, nor grow one sent over 24 hours ago. 0 = no limit; anything not a whole number uses 50331648 (48 MiB).'),
    ('mail_daily_send_limit', '300', 'Max mails one agent may send in any 24 hours through mail send (REST and MCP); more is refused with 429 (LLM-1306). Mail from the system and virtual agents'' replies are not counted. 0 = no limit; anything not a whole number uses 300.'),
    ('mail_retention_days', '90', 'Days the cleanup job keeps read (acked) and unsent mail, counted from when it was sent, before hard-deleting it with its attachments (LLM-1306). 0 = off.'),
    ('mail_unread_retention_days', '180', 'Days the cleanup job keeps unread mail, counted from when it was sent, before hard-deleting it with its attachments (LLM-1306). 0 = off.'),
    ('max_defer_count', '3', 'Maximum number of times a participant can defer an invitation'),
    ('mcp_oauth_bearer_secret', '', 'Secret for generating the HMAC bearer token returned by OAuth. Used to issue and verify MCP access tokens.'),
    ('minimum_password_length', '10', 'Minimum character length for passwords and passphrases'),
    ('name_checks_per_account_per_day', '30', 'Names of new agents a normal account can have reviewed in 24 hours in the dashboard. Each review is a model call, also when it refuses the name. Superadmins have no limit. A whole number from 1 to 100000; anything else uses 30.'),
    ('note_enrichment_daily_quota', '200', 'Max note enrichment calls per namespace per UTC day (LLM-1286). 0 for no quota.'),
    ('note_enrichment_enabled', 'false', 'Enable LLM-powered note enrichment on save. Requires a virtual agent named "memory-enrichment". Keywords/tags stored in note metadata, relations created via note_relations.'),
    ('note_maximum_size', '512000', 'Maximum note content size in bytes'),
    ('open_registration', '', 'When set to "true", new users can register without an invite code'),
    ('pending_access_request_retention_days', '90', 'Days the cleanup job keeps an access request whose status is still pending, counted from when it was made. Status alone decides: a pending row is deleted even if reviewed_at is set. 0 = off.'),
    ('people_context_preamble', 'The following are your personal impressions of people you are interacting with. Let these naturally inform your tone and responses.', 'Preamble text prepended to per-person relationship context when injected into VA prompts. Leave empty for no preamble.'),
    ('privacy_policy', '', 'The privacy policy, in markdown, served at /privacy. Empty shows a page saying no policy is published. {{name}} placeholders are filled only for keys ending in _retention_days. See docs/privacy-policy-example.md.'),
    ('provider_rank_auto', 'true', 'OpenRouter host ranking (LLM-1229) master switch. When true, an agent whose configuration.provider has "auto_rank": true gets its order reranked per call (failing hosts last, cheapest healthy host first). When false, every agent sends its configured order as written. true or false.'),
    ('provider_rank_endpoint_refresh_seconds', '300', 'OpenRouter host ranking: seconds between reads of OpenRouter''s endpoint list for a model in use. A host it lists as down, or no longer lists, is moved down.'),
    ('provider_rank_fail_threshold', '3', 'OpenRouter host ranking: the head host is moved down when this many of its last provider_rank_fail_window calls were served by another host (it failed and OpenRouter fell back).'),
    ('provider_rank_fail_window', '5', 'OpenRouter host ranking: how many of the head host''s recent calls the failure count looks at.'),
    ('provider_rank_min_samples', '15', 'OpenRouter host ranking: billed calls a host needs before its cost per token is trusted for the head choice.'),
    ('provider_rank_price_gain_percent', '15', 'OpenRouter host ranking: a host must cost at least this much less per token than the head to take the head on price (also the bar for starting a trial).'),
    ('provider_rank_price_hold_hours', '6', 'OpenRouter host ranking: minimum hours between two head changes made for price. Each change costs the new head a cold prompt cache.'),
    ('provider_rank_recovery_max_hours', '24', 'OpenRouter host ranking: the longest wait before a moved-down host may return.'),
    ('provider_rank_recovery_minutes', '15', 'OpenRouter host ranking: minutes a moved-down host waits before it may return (and OpenRouter must list it as up). The wait doubles each time it fails again within a day, up to provider_rank_recovery_max_hours.'),
    ('provider_rank_sample_window', '200', 'OpenRouter host ranking: how many recent billed calls per host the cost per token is measured over (calls older than 7 days are dropped).'),
    ('provider_rank_trial_calls', '20', 'OpenRouter host ranking: calls in a row sent first to an unmeasured host whose catalog price could beat the head, to measure its real cost. 0 = no trials.'),
    ('provider_rank_trial_retry_hours', '24', 'OpenRouter host ranking: hours before the same host may get another trial.'),
    ('provider_rank_trial_warmup_calls', '5', 'OpenRouter host ranking: the first calls of a trial warm the host''s prompt cache and are left out of its cost.'),
    ('realm_host_map', '{}', 'JSON object mapping request hostnames to realm names for registration and UI scoping. A host with no entry uses the llm-memory realm.'),
    ('request_log_retention_days', '7', 'Days db-cleanup.sh keeps request_log rows (method, path, client IP) before deleting them. A whole number from 1 to 999999; anything else, or a failed read, uses 7. The privacy policy can show it as {{request_log_retention_days}}.'),
    ('search_access_boost_max', '0.05', 'Maximum additive boost for recently accessed notes'),
    ('search_access_boost_window_days', '14', 'Days within which access boost applies'),
    ('search_bm25_boost', '0.1', 'Scale factor for BM25 full-text search boost. Only applies when vector similarity > 0.3.'),
    ('search_conversation_weight', '0.7', 'Score multiplier for conversation search results (0.0-1.0). Prevents conversations from outranking curated notes.'),
    ('search_decay_halflife_conversation', '30', 'Half-life in days for conversation note search decay'),
    ('search_decay_halflife_dream', '30', 'Half-life in days for dream note search decay. Notes lose 50% relevance after this many days. 0 to disable decay.'),
    ('search_decay_halflife_episodic', '90', 'Decay half-life (days) for episodic memories (events). 0 = no decay.'),
    ('search_decay_halflife_instruction', '0', 'Half-life in days for instruction note search decay (0 = no decay)'),
    ('search_decay_halflife_learning', '90', 'Half-life in days for learning note search decay'),
    ('search_decay_halflife_note', '180', 'Half-life in days for general note search decay'),
    ('search_decay_halflife_procedural', '0', 'Decay half-life (days) for procedural memories (decisions, conventions). 0 = no decay.'),
    ('search_decay_halflife_reference', '0', 'Half-life in days for reference note search decay (0 = no decay)'),
    ('search_decay_halflife_reflective', '180', 'Decay half-life (days) for reflective memories (insights, analysis). 0 = no decay.'),
    ('search_decay_halflife_semantic', '0', 'Decay half-life (days) for semantic memories (facts, definitions). 0 = no decay.'),
    ('search_decay_halflife_task', '60', 'Half-life in days for task note search decay'),
    ('search_dream_weight', '1.0', 'Search weight multiplier for dream notes. 1.0 = no penalty, lower values reduce ranking relative to other note types.'),
    ('search_filename_boost', '0.15', 'Score boost when a search query word matches the source filename.'),
    ('search_min_similarity', '0', 'Minimum composite similarity for search results; hits scoring below are dropped instead of padding the top-k. 0 = off. Measured: noise <= ~0.25, legit fuzzy recalls >= ~0.37; 0.3 recommended.'),
    ('search_pool_multiplier', '3', 'Candidate pool multiplier for search. Fetches N times more results from pgvector, applies all boosts, then trims to requested limit. Higher = better recall, slightly slower.'),
    ('signup_funnel_since', to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'When per-account first-connection / first-tool-call tracking began (MEM-150). Accounts created earlier never get first_* stamps, since their true first use is unknown. Do not edit.'),
    ('signups_per_address_per_day', '5', 'Accounts one client address can create in 24 hours through signup, and, counted apart, access requests it can send. An IPv6 /64 counts as one address. Failed signups do not count, but six times this many of them also stop the address. A whole number from 1 to 100000; anything else uses 5.'),
    ('sim_chat_retention_days', '14', 'Days to retain salem chat (texts sent by or delivered to salem-engine) before the cleanup job hard-deletes it. 0 = off.'),
    ('sync_exclude_slugs', 'work-log,active-work', 'Comma-separated list of slug segments to exclude from note directory sync. Matches against the last segment (filename part) of each slug.'),
    ('va_call_log_retention_days', '5', 'Days to retain virtual_agent_calls rows before hard-deleting'),
    ('virtual_agent_chat_history_hours', '72', 'Hours of direct chat history to include as context for virtual agent responses'),
    ('virtual_agent_cooldown_seconds', '300', 'Cooldown period after hitting rate limit (seconds)'),
    ('virtual_agent_default_daily_budget', '1.00', 'Default daily cost limit in dollars for virtual agents'),
    ('virtual_agent_default_monthly_budget', '10.00', 'Default 30-day rolling cost limit in dollars for virtual agents'),
    ('virtual_agent_encryption_key', '', 'AES-256-GCM key for encrypting virtual agent API keys (hex)'),
    ('virtual_agent_error_ping_interval', '15', 'Minutes between health-check pings for errored virtual agents'),
    ('virtual_agent_learning_enabled', 'true', 'Global toggle for post-interaction learning extraction'),
    ('virtual_agent_learning_min_tokens', '500', 'Minimum response tokens before learning extraction triggers'),
    ('virtual_agent_max_in_flight', '4', 'Max provider calls one virtual agent may run at once (LLM-1286). An agent''s configuration JSON may override it with max_in_flight.'),
    ('virtual_agent_owner_max_in_flight', '8', 'Max provider calls the virtual agents of one account may run at once, together (LLM-1436). Also the most that one agent''s own max_in_flight may be. Agents created by the system actor or by a superadmin have no such limit.'),
    ('virtual_agent_rate_limit', '10', 'Max API calls per agent within the rate window'),
    ('virtual_agent_rate_window_seconds', '60', 'Rate limit sliding window duration (seconds)'),
    ('virtual_agent_request_timeout', '120', 'Seconds before a virtual agent provider request is abandoned'),
    ('virtual_agent_response_delay_seconds', '5', 'Base delay before a virtual agent starts generating a discussion response (seconds)'),
    ('virtual_agent_response_stagger_seconds', '5', 'Additional per-agent offset within a single response wave (seconds)'),
    ('virtual_agent_retry_backoff', '300,600,3600', 'Comma-separated backoff delays in seconds between retries'),
    ('virtual_agent_retry_backoff_client_error', '5,15,60', 'Comma-separated backoff delays in seconds for deterministic 4xx client-error retries (LLM-237)'),
    ('virtual_agent_shared_max_in_flight', '24', 'Max provider calls the virtual agents of all accounts may run at once, together (LLM-1443). The server runs 32 calls at once, and the rest stay free for agents created by the system actor or by a superadmin, which have no such limit. With 32 or more, none stay free.');

-- The explicit ids above do not advance the sequences.
SELECT setval(pg_get_serial_sequence('public.actors', 'id'), (SELECT max(id) FROM actors));
SELECT setval(pg_get_serial_sequence('public.permissions', 'id'), (SELECT max(id) FROM permissions));
