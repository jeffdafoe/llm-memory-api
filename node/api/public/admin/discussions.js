// discussions.js — Discussions list, detail, chat transcript, create, send, conclude
import { ref, nextTick } from 'vue';
import { fetchDiscussionMessages } from './discussion-messages.js';

function useDiscussions({ api, showToast, onEvent }) {
    const discussions = ref([]);
    // True when the server left out older discussions.
    const discussionsCut = ref(false);
    const discussionFilter = ref('');
    const selectedDiscussion = ref(null);
    const discussionChat = ref(null);
    // True when discussionChat does not start at the discussion's first message.
    const discussionChatCut = ref(false);

    // Create discussion form state
    const discussionCreating = ref(false);
    const discussionTopic = ref('');
    const discussionParticipants = ref([]);
    const discussionMode = ref('realtime');
    const discussionContext = ref('');
    const discussionCreateSaving = ref(false);

    // Chat input state
    const discussionMessage = ref('');
    const discussionSending = ref(false);

    // Late-answer guards. Another click can run while a function waits at an
    // `await`, so an answer can arrive after the page moved on. Each load takes
    // the next number and keeps it. If the number is higher when the answer
    // arrives, a newer load started (or the dialog was closed), and the answer
    // is dropped.
    let currentDiscussionRequest = 0; // the discussion dialog
    let currentChatRequest = 0;       // its transcript, which can load again alone
    let currentListRequest = 0;       // the discussion list

    // The discussion the dialog is for, set when its load starts. null: closed.
    let openDiscussionId = null;

    // The live messages that came since a transcript load started. null: no
    // load runs.
    let liveDuringLoad = null;

    async function loadDiscussions() {
        const requestId = ++currentListRequest;
        try {
            const body = {};
            if (discussionFilter.value) {
                body.status = discussionFilter.value;
            }
            const data = await api('/admin/discussions', body);
            if (requestId !== currentListRequest) return;
            discussions.value = data.discussions;
            discussionsCut.value = data.truncated === true;
        } catch (err) {
            console.error('Failed to load discussions:', err);
        }
    }

    async function viewDiscussion(id) {
        const requestId = ++currentDiscussionRequest;
        openDiscussionId = id;
        dropTranscript();
        try {
            const data = await api('/admin/discussions/detail', { discussion_id: id });
            if (requestId !== currentDiscussionRequest) return;
            selectedDiscussion.value = data;
            // Auto-load transcript
            await loadDiscussionChat(id);
        } catch (err) {
            console.error('Failed to load discussion:', err);
        }
    }

    // Scroll the discussion dialog body to the bottom so the chat input is visible
    function scrollDiscussionToBottom() {
        const dialog = document.querySelector('.discussion-detail-dialog .dialog-body');
        if (dialog) {
            dialog.scrollTop = dialog.scrollHeight;
        }
    }

    async function loadDiscussionChat(id) {
        const requestId = ++currentChatRequest;
        liveDuringLoad = [];
        try {
            const chat = await fetchDiscussionMessages(api, id);
            if (requestId !== currentChatRequest) return;
            discussionChat.value = chat.messages;
            discussionChatCut.value = chat.cut;
            // The server can have read the transcript before a message that
            // has arrived live since, so add those.
            liveDuringLoad.forEach(appendLiveMessage);
            liveDuringLoad = null;
            // Scroll dialog to bottom so chat input is visible
            await nextTick();
            scrollDiscussionToBottom();
        } catch (err) {
            if (requestId === currentChatRequest) {
                liveDuringLoad = null;
            }
            console.error('Failed to load discussion chat:', err);
        }
    }

    // Takes the transcript off the page, and drops one that is still loading.
    function dropTranscript() {
        currentChatRequest++;
        liveDuringLoad = null;
        discussionChat.value = null;
    }

    function startCreateDiscussion() {
        discussionCreating.value = true;
        discussionTopic.value = '';
        discussionParticipants.value = [];
        discussionMode.value = 'realtime';
        discussionContext.value = '';
    }

    function cancelCreateDiscussion() {
        discussionCreating.value = false;
    }

    async function createDiscussion() {
        discussionTopic.value = discussionTopic.value.trim();
        if (!discussionTopic.value || discussionParticipants.value.length === 0) return;
        discussionCreateSaving.value = true;
        const requestId = currentDiscussionRequest;
        try {
            const data = await api('/admin/discussions/create', {
                topic: discussionTopic.value,
                participants: discussionParticipants.value,
                mode: discussionMode.value,
                context: discussionContext.value || undefined
            });
            discussionCreating.value = false;
            const newId = data.discussion ? data.discussion.id : data.discussion_id;
            showToast('Discussion #' + newId + ' created');
            await loadDiscussions();
            // Open the new discussion, unless the user pressed Escape or
            // opened another one meanwhile
            if (requestId === currentDiscussionRequest) {
                await viewDiscussion(newId);
            }
        } catch (err) {
            showToast(err.message || 'Failed to create discussion', 'error');
        } finally {
            discussionCreateSaving.value = false;
        }
    }

    async function sendDiscussionMessage() {
        discussionMessage.value = discussionMessage.value.trim();
        if (!discussionMessage.value || !selectedDiscussion.value) return;
        discussionSending.value = true;
        const id = selectedDiscussion.value.discussion.id;
        const message = discussionMessage.value;
        try {
            await api('/admin/discussions/send', {
                discussion_id: id,
                message
            });
            // Keep what was typed while the request ran.
            if (discussionMessage.value === message) {
                discussionMessage.value = '';
            }
            // The live feed may be down, so read the sent message back,
            // unless the dialog was closed or changed meanwhile.
            if (openDiscussionId === id) {
                await loadDiscussionChat(id);
            }
        } catch (err) {
            showToast(err.message || 'Failed to send message', 'error');
        } finally {
            discussionSending.value = false;
        }
    }

    async function concludeDiscussion() {
        if (!selectedDiscussion.value) return;
        const id = selectedDiscussion.value.discussion.id;
        try {
            await api('/admin/discussions/conclude', {
                discussion_id: id
            });
            showToast('Discussion concluded');
            // Refresh the detail, unless the dialog was closed or changed meanwhile
            if (openDiscussionId === id) {
                await viewDiscussion(id);
            }
            await loadDiscussions();
        } catch (err) {
            showToast(err.message || 'Failed to conclude discussion', 'error');
        }
    }

    // Handle incoming WebSocket chat_message events — append to transcript if relevant
    function handleChatMessage(data) {
        if (openDiscussionId === null || data.discussion_id !== openDiscussionId) return;
        if (liveDuringLoad) {
            liveDuringLoad.push(data);
        }
        if (discussionChat.value) {
            appendLiveMessage(data);
            nextTick().then(scrollDiscussionToBottom);
        }
    }

    function appendLiveMessage(data) {
        // Avoid duplicates (use message_text_id to prevent fan-out duplication)
        var dedupId = data.message_text_id || data.id;
        if (discussionChat.value.some(function(m) { return (m.message_text_id || m.id) === dedupId; })) return;
        discussionChat.value.push({
            id: data.id,
            message_text_id: data.message_text_id,
            from_agent: data.from_agent,
            message: data.message,
            discussion_id: data.discussion_id,
            sent_at: data.sent_at
        });
    }

    // Register WebSocket handler for live transcript updates
    if (onEvent) {
        onEvent('chat_message', handleChatMessage);
    }

    function closeDiscussion() {
        currentDiscussionRequest++; // an answer still on its way must not open it again
        openDiscussionId = null;
        selectedDiscussion.value = null;
        dropTranscript();
    }

    function closeDialogs() {
        closeDiscussion();
        discussionCreating.value = false;
    }

    return {
        discussions, discussionsCut, discussionFilter, selectedDiscussion, discussionChat, discussionChatCut,
        discussionCreating, discussionTopic, discussionParticipants, discussionMode, discussionContext, discussionCreateSaving,
        discussionMessage, discussionSending,
        loadDiscussions, viewDiscussion, loadDiscussionChat,
        startCreateDiscussion, cancelCreateDiscussion, createDiscussion,
        sendDiscussionMessage, concludeDiscussion,
        handleChatMessage, closeDiscussion, closeDialogs
    };
}

export { useDiscussions };
