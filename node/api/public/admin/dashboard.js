// dashboard.js — Dashboard view with live discussion polling
import { ref, computed, nextTick } from 'vue';
import { fetchDiscussionMessages } from './discussion-messages.js';

function useDashboard({ api, authenticated, onEvent }) {
    const dashboard = ref(null);
    const liveDiscussions = ref([]);

    // The number a tile shows for the rows that match. The server sends unread
    // mail before read mail, and active discussions before the others. So when
    // it cut the list and every row it sent matches, there can be more: "9+".
    function tileCount(rows, cut, matches) {
        const count = rows.filter(matches).length;
        if (cut && count === rows.length) {
            return count + '+';
        }
        return String(count);
    }

    // computed() is a value that Vue works out again when `dashboard` changes.
    const unreadMailCount = computed(() => {
        if (!dashboard.value) return '';
        return tileCount(dashboard.value.mail, dashboard.value.mail_truncated, m => !m.acked_at);
    });
    const activeDiscussionCount = computed(() => {
        if (!dashboard.value) return '';
        return tileCount(dashboard.value.discussions, dashboard.value.discussions_truncated, d => d.status === 'active');
    });

    const LIVE_POLL_MS = 5000;
    let liveTimer = null;

    // Late-answer guard for the dashboard and its live panels. A load takes the
    // next number, a refresh of the panels keeps the current one, and an answer
    // whose number is no longer the current one is dropped. The number also goes
    // up when a load has changed the panels, and when the page is left.
    let currentLiveRequest = 0;

    async function loadDashboard() {
        const requestId = ++currentLiveRequest;
        try {
            const data = await api('/admin/dashboard');
            if (requestId !== currentLiveRequest) return;
            dashboard.value = data;
            loadLiveDiscussions(requestId);
        } catch (err) {
            console.error('Failed to load dashboard:', err);
        }
    }

    let livePolling = false;

    async function loadLiveDiscussions(requestId) {
        if (!dashboard.value) return;

        const active = dashboard.value.discussions.filter(d => d.status === 'active');
        if (active.length === 0) {
            // A refresh that started during this load would put the old panels back.
            currentLiveRequest++;
            liveDiscussions.value = [];
            clearLiveTimer();
            return;
        }

        const results = await Promise.all(active.map(async d => {
            try {
                const [detail, chat] = await Promise.all([
                    api('/admin/discussions/detail', { discussion_id: d.id }),
                    fetchDiscussionMessages(api, d.id)
                ]);
                return {
                    discussion: detail.discussion,
                    participants: detail.participants,
                    votes: detail.votes,
                    chat: chat.messages,
                    chatCut: chat.cut
                };
            } catch (err) {
                console.error('Failed to load live discussion ' + d.id + ':', err);
                return null;
            }
        }));

        if (requestId !== currentLiveRequest) return;
        currentLiveRequest++; // the same as above
        liveDiscussions.value = results.filter(Boolean);
        scrollLiveChats(true);
        startLivePolling();
    }

    async function refreshLiveChats() {
        if (livePolling) return; // Guard against overlapping polls
        livePolling = true;
        const requestId = currentLiveRequest;
        try {
            // Snapshot which transcripts are near the bottom BEFORE we replace
            // liveDiscussions.value. After the replace, Vue rerenders and the
            // element's scrollHeight grows for any new messages — checking
            // "atBottom" after the update misclassifies a user who WAS at the
            // bottom as no-longer-at-bottom, and auto-scroll skips. Keying by
            // discussion id lets us restore the right transcript's scroll.
            const nearBottomByDiscussionId = new Map();
            document.querySelectorAll('.live-discussion-panel').forEach(panel => {
                const transcript = panel.querySelector('.live-chat-transcript');
                if (!transcript) return;
                const discussionId = panel.getAttribute('data-discussion-id');
                if (!discussionId) return;
                // 200px of slack so a fresh long message doesn't exit the
                // "near bottom" zone in the tiny window between arrival and
                // the scroll fire.
                const nearBottom = (transcript.scrollHeight - transcript.scrollTop - transcript.clientHeight) < 200;
                nearBottomByDiscussionId.set(discussionId, nearBottom);
            });

            const results = await Promise.all(liveDiscussions.value.map(async live => {
                try {
                    const [detail, chat] = await Promise.all([
                        api('/admin/discussions/detail', { discussion_id: live.discussion.id }),
                        fetchDiscussionMessages(api, live.discussion.id)
                    ]);
                    if (detail.discussion.status !== 'active') return null;
                    return {
                        discussion: detail.discussion,
                        participants: detail.participants,
                        votes: detail.votes,
                        chat: chat.messages,
                        chatCut: chat.cut
                    };
                } catch (err) {
                    console.error('Failed to refresh live chat:', err);
                    return live; // Keep on error
                }
            }));
            if (requestId !== currentLiveRequest) return;
            const stillActive = results.filter(Boolean);
            liveDiscussions.value = stillActive;
            if (stillActive.length === 0) {
                clearLiveTimer();
            }
            scrollLiveChats(false, nearBottomByDiscussionId);
        } finally {
            livePolling = false;
        }
    }

    // Scrolls each live-discussion transcript to the bottom.
    // - force=true: always scroll (used on initial load and after sending).
    // - nearBottomByDiscussionId: pre-refresh snapshot keyed by discussion id.
    //   An entry of `true` means the user was at the bottom before the refresh,
    //   so we should re-pin them to the bottom after the new messages render.
    //   Omitted entries / falsy values mean "leave scroll alone".
    function scrollLiveChats(force, nearBottomByDiscussionId) {
        nextTick(() => {
            document.querySelectorAll('.live-discussion-panel').forEach(panel => {
                const transcript = panel.querySelector('.live-chat-transcript');
                if (!transcript) return;
                if (force) {
                    transcript.scrollTop = transcript.scrollHeight;
                    return;
                }
                const discussionId = panel.getAttribute('data-discussion-id');
                if (nearBottomByDiscussionId && nearBottomByDiscussionId.get(discussionId)) {
                    transcript.scrollTop = transcript.scrollHeight;
                }
            });
        });
    }

    function startLivePolling() {
        if (liveTimer) return;
        liveTimer = setInterval(() => {
            if (authenticated.value) {
                refreshLiveChats();
            }
        }, LIVE_POLL_MS);
    }

    // For when the page is left, hidden or logged out. An answer still on its
    // way would start the timer again, so it is dropped.
    function stopLivePolling() {
        currentLiveRequest++;
        clearLiveTimer();
    }

    function clearLiveTimer() {
        if (liveTimer) {
            clearInterval(liveTimer);
            liveTimer = null;
        }
    }

    // Real-time activity updates from WebSocket
    if (onEvent) {
        onEvent('agent_activity', (data) => {
            if (dashboard.value && dashboard.value.agents) {
                const agent = dashboard.value.agents.find(a => a.agent === data.agent);
                if (agent) {
                    agent.active_since = data.active ? new Date().toISOString() : null;
                }
            }
        });
    }

    // Live chat input
    const liveChatText = ref('');
    const liveChatSending = ref(false);

    async function sendLiveChat(discussionId) {
        const message = liveChatText.value.trim();
        if (!message || liveChatSending.value) return;
        liveChatSending.value = true;
        try {
            await api('/admin/discussions/send', { discussion_id: discussionId, message });
            liveChatText.value = '';
            await refreshLiveChats();
            scrollLiveChats(true);
        } catch (err) {
            console.error('Failed to send chat:', err);
        } finally {
            liveChatSending.value = false;
        }
    }

    return {
        dashboard, liveDiscussions, unreadMailCount, activeDiscussionCount,
        loadDashboard, startLivePolling, stopLivePolling,
        liveChatText, liveChatSending, sendLiveChat
    };
}

export { useDashboard };
