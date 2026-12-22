// discussion-messages.js — Reads the messages of one discussion

// The server returns at most 500 messages and sets `truncated` when it left
// out some that were asked for. One more than 500 is asked for, so that this is
// also set for a discussion that has more than 500. maxListRows in
// go/server/internal/admin/comms.go is that 500.
const MESSAGE_LIMIT = 501;

// Oldest message first, as the transcripts show them (the server sends the
// newest first). `cut` is true when older messages are missing.
async function fetchDiscussionMessages(api, discussionId) {
    const data = await api('/admin/chat', { discussion_id: discussionId, limit: MESSAGE_LIMIT });
    return {
        messages: data.messages.reverse(),
        cut: data.truncated === true
    };
}

export { fetchDiscussionMessages };
