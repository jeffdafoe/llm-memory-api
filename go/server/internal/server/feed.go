package server

import (
	"context"
	"encoding/json"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/events"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/visibility"
)

// feedRule decides which live events an account receives (events.Hub.Allow).
// It follows the dashboard's lists: an account gets an event about data that
// the matching list or note page would show it.
type feedRule struct {
	actors     *actors.Cache
	visibility *visibility.Visibility
	namespaces *permissions.Namespaces
	shares     *permissions.NoteShares
	admin      *permissions.Admin
	errorf     func(format string, args ...any)
}

// feedData is the fields of the events' payloads that say whom an event is
// about.
type feedData struct {
	// agent_activity
	Agent string `json:"agent"`
	// chat_message
	FromAgent    string   `json:"from_agent"`
	ToAgents     []string `json:"to_agents"`
	DiscussionID *int64   `json:"discussion_id"`
	// note_updated
	Namespace string `json:"namespace"`
	Slug      string `json:"slug"`
}

// allow is false when a lookup fails.
func (f *feedRule) allow(ctx context.Context, viewer events.Viewer, event string, message []byte) bool {
	var envelope struct {
		Data feedData `json:"data"`
	}
	err := json.Unmarshal(message, &envelope)
	ok := false
	if err == nil {
		ok, err = f.check(ctx, viewer, event, envelope.Data)
	}
	if err != nil {
		f.errorf("Live event %s for %s: %s", event, viewer.Username, err)
		return false
	}
	return ok
}

// check knows every event by name, so a new kind of event reaches nobody
// until it has a rule here.
func (f *feedRule) check(ctx context.Context, viewer events.Viewer, event string, data feedData) (bool, error) {
	switch event {
	case "agent_activity":
		// The agents list (agents:read) and the dashboard (dashboard:read)
		// both show who is active (LLM-1288).
		ok, err := f.hasAny(ctx, viewer, "agents", "dashboard")
		if !ok || err != nil {
			return false, err
		}
		return f.seesAll(ctx, viewer, data.Agent)
	case "chat_message":
		// /admin/chat needs comms:read, which an account can lose (LLM-1288).
		ok, err := f.admin.HasPermission(ctx, viewer.ActorID, "comms", "read")
		if !ok || err != nil {
			return false, err
		}
		// As /admin/chat: a discussion message by its sender, a direct one
		// by its sender or its recipient. One event names every recipient,
		// so without the sender all of them must be visible.
		ok, err = f.seesAll(ctx, viewer, data.FromAgent)
		if ok || err != nil || data.DiscussionID != nil {
			return ok, err
		}
		return f.seesAll(ctx, viewer, data.ToAgents...)
	case "note_updated":
		// As /admin/notes/read: a namespace grant or a share of the note.
		ok, err := f.namespaces.HasAccess(ctx, viewer.ActorID, viewer.Username, data.Namespace, permissions.Read)
		if ok || err != nil {
			return ok, err
		}
		return f.shares.HasNoteAccess(ctx, data.Namespace, &data.Slug, viewer.ActorID, permissions.Read)
	}
	return false, nil
}

// hasAny reports whether the viewer holds read on any of the resources.
func (f *feedRule) hasAny(ctx context.Context, viewer events.Viewer, resources ...string) (bool, error) {
	for _, resource := range resources {
		ok, err := f.admin.HasPermission(ctx, viewer.ActorID, resource, "read")
		if ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

// seesAll reports whether the viewer may see every named account. No name
// at all is false.
func (f *feedRule) seesAll(ctx context.Context, viewer events.Viewer, names ...string) (bool, error) {
	visible, err := f.visibility.VisibleActorIDs(ctx, viewer.ActorID)
	if err != nil {
		return false, err
	}
	if visible.All {
		return true, nil
	}
	for _, name := range names {
		actor, found, err := f.actors.ResolveByName(ctx, name)
		if err != nil {
			return false, err
		}
		if !found || !visible.Has(actor.ID) {
			return false, nil
		}
	}
	return len(names) > 0, nil
}
