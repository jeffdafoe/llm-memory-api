package admin

import (
	"net/http"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/discussion"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// ContentRoutes are the content, log and live-view admin routes: notes,
// shares, sync mappings, the reindex, the comms views (discussions, mail,
// chat), the logs, the dashboard and the funnel.
type ContentRoutes struct {
	*Common
	Config      *config.Store
	Notes       *notes.Service
	Memory      *memory.Service
	Namespaces  *permissions.Namespaces
	Discussions *discussion.Service
	Chat        *chat.Service

	reindex reindexState
	// treeLimit replaces maxTreeNotes in tests, when not 0.
	treeLimit int
}

// Register adds the routes to the admin mux.
func (rt *ContentRoutes) Register(mux *httpapi.RawMux) {
	rt.Handle(mux, "/admin/notes/list", "notes", "read", "notes-list", rt.notesList)
	rt.Handle(mux, "/admin/notes/tree", "notes", "read", "notes-tree", rt.notesTree)
	rt.Handle(mux, "/admin/notes/read", "notes", "read", "notes-read", rt.notesRead)
	rt.Handle(mux, "/admin/notes/save", "notes", "write", "notes-save", rt.notesSave)
	rt.Handle(mux, "/admin/notes/delete", "notes", "delete", "notes-delete", rt.notesDelete)
	rt.Handle(mux, "/admin/notes/move", "notes", "write", "notes-move", rt.notesMove)
	rt.Handle(mux, "/admin/notes/move-prefix", "notes", "write", "notes-move-prefix", rt.notesMovePrefix)
	rt.Handle(mux, "/admin/notes/search", "notes", "read", "notes-search", rt.notesSearch)
	rt.Handle(mux, "/admin/notes/namespaces", "notes", "read", "notes-namespaces", rt.notesNamespaces)
	// The reindex covers every account's notes, so its routes need the
	// superadmin grant (*:*).
	rt.Handle(mux, "/admin/notes/reindex", "*", "*", "notes-reindex", rt.notesReindex)
	// These two have no adminRoute wrapper in Node: nothing in them throws.
	mux.Handle(http.MethodPost, "/admin/notes/reindex-status", detach(rt.Admin.RequirePerm("*", "*", http.HandlerFunc(rt.notesReindexStatus))))
	mux.Handle(http.MethodPost, "/admin/notes/reindex-clear", detach(rt.Admin.RequirePerm("*", "*", http.HandlerFunc(rt.notesReindexClear))))
	rt.Handle(mux, "/admin/notes/usage", "notes", "read", "notes-usage", rt.notesUsage)
	rt.Handle(mux, "/admin/notes/sync/list", "notes", "read", "sync-list", rt.syncList)
	rt.Handle(mux, "/admin/notes/sync/save", "notes", "write", "sync-save", rt.syncSave)
	rt.Handle(mux, "/admin/notes/sync/delete", "notes", "write", "sync-delete", rt.syncDelete)

	rt.Handle(mux, "/admin/shares/create", "notes", "write", "shares-create", rt.sharesCreate)
	rt.Handle(mux, "/admin/shares/revoke", "notes", "write", "shares-revoke", rt.sharesRevoke)
	rt.Handle(mux, "/admin/shares/list", "notes", "read", "shares-list", rt.sharesList)
	rt.Handle(mux, "/admin/shares/shared-with-me", "notes", "read", "shares-shared-with-me", rt.sharesSharedWithMe)
	rt.Handle(mux, "/admin/shares/documents", "notes", "read", "shares-documents", rt.sharesDocuments)
	rt.Handle(mux, "/admin/shares/for-slug", "notes", "read", "shares-for-slug", rt.sharesForSlug)

	rt.Handle(mux, "/admin/discussions", "comms", "read", "discussions-list", rt.discussionsList)
	rt.Handle(mux, "/admin/discussions/detail", "comms", "read", "discussions-detail", rt.discussionsDetail)
	rt.Handle(mux, "/admin/discussions/create", "comms", "write", "discussions-create", rt.discussionsCreate)
	rt.Handle(mux, "/admin/discussions/send", "comms", "write", "discussions-send", rt.discussionsSend)
	rt.Handle(mux, "/admin/discussions/conclude", "comms", "write", "discussions-conclude", rt.discussionsConclude)
	rt.Handle(mux, "/admin/chat", "comms", "read", "chat-list", rt.chatList)
	rt.Handle(mux, "/admin/mail", "comms", "read", "mail-list", rt.mailList)
	rt.Handle(mux, "/admin/mail/delete", "comms", "delete", "mail-delete", rt.mailDelete)
	rt.Handle(mux, "/admin/chat/delete", "comms", "delete", "chat-delete", rt.chatDelete)
	rt.Handle(mux, "/admin/mail/send", "comms", "write", "mail-send", rt.mailSend)

	rt.Handle(mux, "/admin/dashboard", "dashboard", "read", "dashboard", rt.dashboardSummary)
	rt.Handle(mux, "/admin/api-log", "logs", "read", "api-log", rt.apiLog)
	rt.Handle(mux, "/admin/error-log", "logs", "read", "error-log", rt.errorLog)
	rt.Handle(mux, "/admin/funnel", "access", "read", "funnel", rt.funnel)
}

// caller is the admin user as Node's routes name it for namespace checks:
// req.actorId and req.authenticatedUser.username, actor type 'user'.
func caller(r *http.Request) (id int, name string) {
	return httpapi.StateOf(r).ActorID, User(r).Username
}

// requireAccess is requireAccess(req.actorId, username, 'user', ns, op).
func (rt *ContentRoutes) requireAccess(r *http.Request, namespace string, op permissions.Operation) error {
	id, name := caller(r)
	return rt.Namespaces.RequireAccess(r.Context(), id, name, namespace, op)
}

// targetActor is the id of the actor that holds namespace, which a route
// that writes there reads before its access check (memory.ReadTargetActor
// says why), or 0 when no actor holds it. In the caller's own namespace it
// is the caller's session id, not a read by name: the session gives the id
// and the name together, so the write is held to the caller's own account.
// A delete of that account then refuses the write (409), also when the name
// was registered again since, and the write's access re-check, which skips
// the caller's own namespace, never has to stand in for it.
func (rt *ContentRoutes) targetActor(r *http.Request, namespace string) (int, error) {
	id, name := caller(r)
	if id != 0 && name == namespace {
		return id, nil
	}
	return memory.ReadTargetActor(r.Context(), rt.DB, namespace)
}

// fence is the notes.Fence of a write on an existing note in namespace,
// read before the route's access check (targetActor, notes.Fence says why),
// with the caller as the writer. shareSlug is the slug of a note-share
// access check (noteAccess), or nil when the route accepts only a namespace
// grant.
func (rt *ContentRoutes) fence(r *http.Request, namespace string, shareSlug *string) (notes.Fence, error) {
	actorID, err := rt.targetActor(r, namespace)
	if err != nil {
		return notes.Fence{}, err
	}
	id, name := caller(r)
	return notes.Fence{
		NamespaceActorID: actorID,
		Writer:           &permissions.Writer{ActorID: id, ActorName: name, ShareSlug: shareSlug},
	}, nil
}

// startRead begins the caller's read fence (permissions.ReadFence says
// why) right before a read of namespaces; the route checks it after its
// read, before the answer goes out.
func (rt *ContentRoutes) startRead(r *http.Request, namespaces ...string) (*permissions.ReadFence, error) {
	id, name := caller(r)
	return permissions.StartRead(r.Context(), rt.DB, id, name, namespaces...)
}

// readable is getReadableNamespaces for the caller: nil and all true for a
// wildcard reader (Node's null).
func (rt *ContentRoutes) readable(r *http.Request) (namespaces []string, all bool, err error) {
	id, name := caller(r)
	return rt.Namespaces.ReadableNamespaces(r.Context(), id, name)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
