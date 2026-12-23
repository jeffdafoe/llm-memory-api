package admin

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// adminPermAllowlist is the server-side authority for the admin
// permissions a save may grant. A pair not listed here is dropped by the
// replace-all save, so every capability a consumer checks must be listed,
// plugins:administer included (the salem umbilical reads it through
// /auth/verify's permission map).
var adminPermAllowlist = map[string][]string{
	"dashboard": {"read"},
	"agents":    {"read", "write", "create_system_equivalent"},
	"comms":     {"read", "write", "delete"},
	"notes":     {"read", "write", "delete"},
	"config":    {"read", "write"},
	"actors":    {"read", "write"},
	"templates": {"read", "write", "delete"},
	"logs":      {"read"},
	"access":    {"read", "write"},
	"plugins":   {"administer"},
}

// objectPrototypeMembers are the names a plain JavaScript object inherits.
// ADMIN_PERM_ALLOWLIST[resource] found one of them for such a resource, and
// allowed.includes then threw.
var objectPrototypeMembers = map[string]bool{
	"constructor": true, "__defineGetter__": true, "__defineSetter__": true, "hasOwnProperty": true,
	"__lookupGetter__": true, "__lookupSetter__": true, "isPrototypeOf": true, "propertyIsEnumerable": true,
	"toString": true, "valueOf": true, "__proto__": true, "toLocaleString": true,
}

// validAdminPerm is isValidAdminPerm.
func validAdminPerm(resource, action string) (bool, error) {
	if resource == "*" && action == "*" {
		return true, nil
	}
	if objectPrototypeMembers[resource] {
		return false, errors.New("allowed.includes is not a function")
	}
	for _, a := range adminPermAllowlist[resource] {
		if a == action {
			return true, nil
		}
	}
	return false, nil
}

type adminPermission struct {
	Resource string `json:"resource"`
	Action   string `json:"action"`
}

func positiveActorID(f httpapi.Fields) (int, bool) {
	n, ok := SafeInt(f.Raw("actor_id"))
	if !ok || n <= 0 {
		return 0, false
	}
	return int(n), true
}

// actorsAdminPermissionsRead is POST /admin/actors/admin-permissions/read.
func (rt *Routes) actorsAdminPermissionsRead(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return readError("actor_id")
	}
	actorID, ok := positiveActorID(f)
	if !ok {
		return httpapi.BadRequest(w, "Required field: actor_id (positive integer)")
	}
	// Only an actor the caller may see; a hidden one reads as missing.
	visible, err := rt.Visibility.CanSee(r.Context(), httpapi.StateOf(r).ActorID, actorID)
	if err != nil {
		return err
	}
	if !visible {
		httpapi.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Actor not found")
		return nil
	}
	rows, err := rt.DB.Query(r.Context(),
		"SELECT resource, action FROM admin_permissions WHERE actor_id = $1 ORDER BY resource, action", actorID)
	if err != nil {
		return err
	}
	defer rows.Close()
	list := []adminPermission{}
	for rows.Next() {
		var p adminPermission
		if err := rows.Scan(&p.Resource, &p.Action); err != nil {
			return err
		}
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string][]adminPermission{"permissions": list})
}

// permString is String(perm.<name> || ”).trim().
func permString(elem any, name string) (string, error) {
	v, err := member(elem, name)
	if err != nil {
		return "", err
	}
	if !jsutil.Truthy(v) {
		return "", nil
	}
	s, err := jsutil.ValueString(v)
	if err != nil {
		return "", err
	}
	return jsutil.Trim(s), nil
}

// actorsAdminPermissionsSave is POST /admin/actors/admin-permissions/save:
// replaces an actor's admin permissions with the allowed, deduplicated
// pairs of the request. Superadmin only, or any account with agents:write
// could grant itself *:*.
func (rt *Routes) actorsAdminPermissionsSave(w http.ResponseWriter, r *http.Request) error {
	if ok, err := rt.requireSuperadmin(w, r, "Managing admin permissions requires superadmin"); !ok {
		return err
	}
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return readError("actor_id")
	}
	actorID, idOK := positiveActorID(f)
	raw, isArray := f.Array("permissions")
	if !idOK || !isArray {
		return httpapi.BadRequest(w, "Required fields: actor_id (positive integer), permissions[]")
	}
	var one int
	err := rt.DB.QueryRow(r.Context(), "SELECT id FROM actors WHERE id = $1", actorID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		httpapi.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Actor not found")
		return nil
	}
	if err != nil {
		return err
	}

	validated := []adminPermission{}
	seen := map[string]bool{}
	for _, elemRaw := range raw {
		elem, err := jsutil.Parse(elemRaw)
		if err != nil {
			return err
		}
		resource, err := permString(elem, "resource")
		if err != nil {
			return err
		}
		action, err := permString(elem, "action")
		if err != nil {
			return err
		}
		if resource == "" || action == "" {
			continue
		}
		valid, err := validAdminPerm(resource, action)
		if err != nil {
			return err
		}
		key := resource + ":" + action
		if !valid || seen[key] {
			continue
		}
		seen[key] = true
		validated = append(validated, adminPermission{resource, action})
	}
	// Also when the account is a superadmin already: one that is losing the
	// permission right now would get it back.
	proven := false
	if seen["*:*"] || f.Truthy("current_password") {
		if ok, err := rt.requirePassword(w, r, f); !ok {
			return err
		}
		proven = true
	}

	// One transaction, where Node ran the delete and each insert on their
	// own: a crash part way no longer leaves the actor with a partial set.
	// The end state on success is the same.
	ctx := r.Context()
	tx, err := rt.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if ok, err := lockActorRow(ctx, w, tx, actorID); !ok {
		return err
	}
	rows, err := tx.Query(ctx, "DELETE FROM admin_permissions WHERE actor_id = $1 RETURNING resource, action", actorID)
	if err != nil {
		return err
	}
	before, err := pgx.CollectRows(rows, pgx.RowToStructByPos[adminPermission])
	if err != nil {
		return err
	}
	// Any permission the account did not have needs the password, not only
	// *:*: config:write or actors:write given from a stolen session would
	// outlive it (LLM-1288). What the account had is known only here, in the
	// transaction; the deferred Rollback undoes the delete.
	if !proven && addsAdminPermission(before, validated) {
		return passwordNeeded(w)
	}
	for _, p := range validated {
		if _, err := tx.Exec(ctx, "INSERT INTO admin_permissions (actor_id, resource, action) VALUES ($1, $2, $3)", actorID, p.Resource, p.Action); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	rt.Admin.ClearCache(actorID)
	// The superadmin grant decides what an account sees.
	rt.Visibility.ClearCache(actorID)
	rt.LogAdmin("admin_permissions_save", logger.Fields{{Key: "actor_id", Value: actorID}, {Key: "count", Value: len(validated)}, {Key: "user_id", Value: User(r).ID}})

	resp := struct {
		Message            string                     `json:"message"`
		Count              int                        `json:"count"`
		UpdatedPermissions *permissions.PermissionMap `json:"updated_permissions,omitempty"`
	}{Message: "Admin permissions saved", Count: len(validated)}
	// Editing one's own permissions returns the new map, so the dashboard
	// can refresh.
	if actorID == httpapi.StateOf(r).ActorID {
		perms, err := rt.Admin.PermissionMap(ctx, actorID)
		if err != nil {
			return err
		}
		resp.UpdatedPermissions = &perms
	}
	return httpapi.WriteJSON(w, http.StatusOK, resp)
}

// lockActorRow locks the actor's row for the rest of the transaction, so that
// two saves that replace one actor's set of rows run one after the other.
// Without it, a save whose DELETE waits on another save's delete skips the
// rows that save inserts: in READ COMMITTED a waiting DELETE re-checks only
// the rows it saw, and answers success with the other save's rows still there
// (LLM-1288). The lock is its own statement, so the DELETE after it takes its
// snapshot once the other save has committed. NO KEY UPDATE, not UPDATE: it
// does not block rows that only reference the actor. An actor deleted since
// the handler found it answers 404.
func lockActorRow(ctx context.Context, w http.ResponseWriter, tx pgx.Tx, actorID int) (bool, error) {
	err := tx.QueryRow(ctx, "SELECT id FROM actors WHERE id = $1 FOR NO KEY UPDATE", actorID).Scan(new(int))
	if errors.Is(err, pgx.ErrNoRows) {
		httpapi.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Actor not found")
		return false, nil
	}
	return err == nil, err
}

// addsAdminPermission reports whether after holds a pair that before lacks.
func addsAdminPermission(before, after []adminPermission) bool {
	held := map[adminPermission]bool{}
	for _, p := range before {
		held[p] = true
	}
	for _, p := range after {
		if !held[p] {
			return true
		}
	}
	return false
}

// actorDeleteSteps are the per-actor statements of actors/delete, in
// dependency order.
var actorDeleteSteps = []string{
	// Discussion system. The discussions the actor created are deleted after
	// these steps, so every row that points at them goes here too, other
	// actors' included: their ballots, votes and participation, and the
	// discussion's chat. Other actors' ballots on a vote the actor proposed
	// go before that vote.
	"DELETE FROM discussion_ballots WHERE actor_id = $1",
	"DELETE FROM discussion_ballots WHERE vote_id IN (SELECT id FROM discussion_votes WHERE proposed_by_actor_id = $1 OR discussion_id IN (SELECT id FROM discussions WHERE created_by_actor_id = $1))",
	"DELETE FROM discussion_votes WHERE proposed_by_actor_id = $1 OR discussion_id IN (SELECT id FROM discussions WHERE created_by_actor_id = $1)",
	"DELETE FROM discussion_participants WHERE actor_id = $1 OR discussion_id IN (SELECT id FROM discussions WHERE created_by_actor_id = $1)",
	// Chat and mail: delivery rows first (FK to chat_message_texts), then the texts
	"DELETE FROM chat_messages WHERE to_actor_id = $1",
	"DELETE FROM chat_messages WHERE message_text_id IN (SELECT id FROM chat_message_texts WHERE from_actor_id = $1 OR discussion_id IN (SELECT id FROM discussions WHERE created_by_actor_id = $1))",
	"DELETE FROM chat_message_texts WHERE from_actor_id = $1 OR discussion_id IN (SELECT id FROM discussions WHERE created_by_actor_id = $1)",
	"DELETE FROM mail WHERE from_actor_id = $1 OR to_actor_id = $1",
	// Sessions and keys
	"DELETE FROM sessions WHERE actor_id = $1",
	"DELETE FROM agent_api_keys WHERE actor_id = $1",
	// Permissions
	"DELETE FROM agent_permissions WHERE actor_id = $1",
	"DELETE FROM namespace_permissions WHERE actor_id = $1",
	"DELETE FROM admin_permissions WHERE actor_id = $1",
	"DELETE FROM actor_visibility_configuration WHERE actor_id = $1 OR target_actor_id = $1",
	"DELETE FROM note_permissions WHERE grantee_actor_id = $1 OR granted_by = $1",
	"DELETE FROM virtual_agent_access WHERE virtual_agent_id = $1 OR grantee_actor_id = $1",
	// Usage and sync. virtual_agent_calls.actor_id is NOT NULL with no ON
	// DELETE, so it is deleted, not detached.
	"DELETE FROM virtual_agent_usage WHERE actor_id = $1",
	"DELETE FROM virtual_agent_calls WHERE actor_id = $1",
	"DELETE FROM note_synchronization WHERE actor_id = $1",
	// Logs keep their history, detached from the actor
	"UPDATE system_errors SET actor_id = NULL WHERE actor_id = $1",
	"UPDATE error_log SET actor_id = NULL WHERE actor_id = $1",
	"UPDATE request_log SET actor_id = NULL WHERE actor_id = $1",
	// Documents the actor created elsewhere stay, without the creator
	"UPDATE documents SET created_by_actor_id = NULL WHERE created_by_actor_id = $1",
}

// lockActorDiscussions locks the discussions of the actors, those they
// created and those they take part in, before the steps above remove rows of
// them. A transaction that opens or closes a discussion locks that row first
// and then its votes and participants (discussion.Service.changeStatus). The
// steps go the other way round, from the ballots up, so without this each
// could wait for the other. NO KEY UPDATE is the lock such a transaction
// takes. It does not hold off a new message or participant, whose foreign-key
// check can already hold up this delete at the end (retryLateDependent).
const lockActorDiscussions = `SELECT id FROM discussions
         WHERE created_by_actor_id = ANY($1::int[])
            OR id IN (SELECT discussion_id FROM discussion_participants WHERE actor_id = ANY($1::int[]))
         ORDER BY id
           FOR NO KEY UPDATE`

// actorNamespaceDeleteSteps are the rows keyed by the actor's namespace (its
// name) rather than its id, so no foreign key reaches them (GDPR Art. 17,
// LLM-1022). The grants matter beyond tidiness: a grant left on the namespace
// would apply to a later account that signs up with the same name. Every
// write that adds such a row checks under the namespace's folder-move lock
// that the actor it read still holds the name (memory.CheckNamespaceOwners),
// and this delete holds that lock exclusive, so a write that read the actor
// before the commit leaves no such row after it (the erasure fence at
// notes.moveFolderLockClass).
var actorNamespaceDeleteSteps = []string{
	// Grants other actors hold on this namespace
	"DELETE FROM namespace_permissions WHERE namespace = $1",
	// Note shares out of this namespace, whoever granted them
	"DELETE FROM note_permissions WHERE owner_namespace = $1",
	// Other actors' sync state for this namespace
	"DELETE FROM note_synchronization WHERE namespace = $1",
	// The note count and size row (the cleanup job only adjusts it, never
	// removes it)
	"DELETE FROM namespace_usage WHERE namespace = $1",
}

// signupInvitesSQL locks the invites that tie an account to its signup: the
// ones it registered with, and every invite on the access requests behind
// them. Only that provenance counts; a request is not the account's just
// because it carries the same email address, and other requests from that
// address age out under the LLM-1024 retention rules. FOR UPDATE is the lock
// registration takes on an invite before it marks it used, so a redemption
// running alongside either finishes first (and the delete then sees it) or
// waits and finds the invite gone.
const signupInvitesSQL = `
        SELECT id, access_request_id, used_by FROM invite_codes
         WHERE used_by = $1
            OR access_request_id IN (
               SELECT access_request_id FROM invite_codes
                WHERE used_by = $1 AND access_request_id IS NOT NULL)
           FOR UPDATE`

// deleteSignupRecords removes an account's invites and access requests
// inside the delete's transaction (GDPR Art. 17, LLM-1022).
//
// A request goes only when no OTHER account registered with one of its
// invites: an admin can issue more than one invite per request, and the
// other account's record must survive. The account's own invites always go;
// an unused invite goes with its request. invite_codes.access_request_id is a
// NO ACTION foreign key, so the invites are deleted first. An invite the
// account issued (created_by, an admin's name) stays, with the name cleared.
func deleteSignupRecords(ctx context.Context, tx pgx.Tx, name string) error {
	type invite struct {
		id        int
		requestID *int
		usedBy    *string
	}
	rows, err := tx.Query(ctx, signupInvitesSQL, name)
	if err != nil {
		return err
	}
	invites, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (invite, error) {
		var inv invite
		err := row.Scan(&inv.id, &inv.requestID, &inv.usedBy)
		return inv, err
	})
	if err != nil {
		return err
	}
	// A request is the account's alone unless another name redeemed one of
	// its invites.
	shared := map[int]bool{}
	requests := map[int]bool{}
	for _, inv := range invites {
		if inv.requestID == nil {
			continue
		}
		requests[*inv.requestID] = true
		if inv.usedBy != nil && *inv.usedBy != name {
			shared[*inv.requestID] = true
		}
	}
	inviteIDs := []int{}
	for _, inv := range invites {
		mine := inv.usedBy != nil && *inv.usedBy == name
		unusedOnMyRequest := inv.usedBy == nil && inv.requestID != nil && !shared[*inv.requestID]
		if mine || unusedOnMyRequest {
			inviteIDs = append(inviteIDs, inv.id)
		}
	}
	requestIDs := []int{}
	for id := range requests {
		if !shared[id] {
			requestIDs = append(requestIDs, id)
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM invite_codes WHERE id = ANY($1::int[])", inviteIDs); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM access_requests WHERE id = ANY($1::int[])", requestIDs); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE invite_codes SET created_by = NULL WHERE created_by = $1", name); err != nil {
		return err
	}
	return nil
}

// actorsDelete is POST /admin/actors/delete: deletes an actor, the virtual
// agents it created, and everything that belongs to them, in one
// transaction. Not oneself; only an actor one created, unless superadmin.
// An attempt that deadlocks or meets a late dependent is rolled back and run
// again (retryDeadlock and the reasons with it); after the last one the
// answer is a 409.
func (rt *Routes) actorsDelete(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return readError("actor_id")
	}
	actorID, ok := positiveActorID(f)
	if !ok {
		return httpapi.BadRequest(w, "Required field: actor_id (positive integer)")
	}
	if actorID == httpapi.StateOf(r).ActorID {
		return httpapi.BadRequest(w, "Cannot delete your own account")
	}
	var name string
	err := rt.DB.QueryRow(r.Context(), "SELECT id, name FROM actors WHERE id = $1", actorID).Scan(new(int), &name)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// A hidden actor answers the same 404 as a missing one, not the 403
	// below (LLM-1288).
	if found {
		found, err = rt.Visibility.CanSee(r.Context(), httpapi.StateOf(r).ActorID, actorID)
		if err != nil {
			return err
		}
	}
	if !found {
		httpapi.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Actor not found")
		return nil
	}
	if ok, err := rt.RequireOwnershipID(w, r, actorID); !ok {
		return err
	}

	// The deadline bounds the attempts and the pauses between them, not the
	// rollback of a failed attempt (deleteActorOnce bounds that itself). A
	// deadline that ends an attempt or a pause takes the error path, not the
	// 409. WithTimeout returns a child context; cancel releases its timer.
	ctx, cancel := context.WithTimeout(r.Context(), actorDeleteDeadline)
	defer cancel()
	var res actorDeleted
	for attempt := 1; ; attempt++ {
		var found, changed bool
		res, found, changed, err = rt.deleteActorOnce(ctx, actorID)
		reason := ""
		if err != nil {
			reason = actorDeleteRetryReason(err)
			if reason == "" {
				return err
			}
		} else if !found {
			httpapi.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Actor not found")
			return nil
		} else if changed {
			reason = retryVirtualAgentsChanged
		}
		if reason == "" {
			break
		}
		fields := logger.Fields{
			{Key: "actor_id", Value: actorID},
			{Key: "attempt", Value: attempt},
			{Key: "reason", Value: reason},
		}
		if err != nil {
			fields = append(fields, logger.Field{Key: "error", Value: err.Error()})
			// The table and constraint tell a late dependent from a missing
			// step, which fails the same way on every attempt.
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) {
				fields = append(fields,
					logger.Field{Key: "table", Value: pgErr.TableName},
					logger.Field{Key: "constraint", Value: pgErr.ConstraintName})
			}
		}
		// The bound stops a delete that keeps losing from looping. The
		// attempt that failed was rolled back whole, so nothing is left
		// half done.
		if attempt == maxActorDeleteAttempts {
			rt.LogAdmin("actor_delete_gave_up", fields)
			httpapi.WriteError(w, http.StatusConflict, "CONFLICT", actorDeleteConflictMessages[reason])
			return nil
		}
		rt.LogAdmin("actor_delete_retry", fields)
		if err := pauseBeforeRetry(ctx, actorDeleteBackoff()); err != nil {
			return err
		}
	}
	name, ids, vaNames := res.name, res.ids, res.vaNames

	rt.Actors.Clear()
	// The delete removed every grant on the erased namespaces, other
	// actors' too (actorNamespaceDeleteSteps), but permissions.Namespaces
	// keeps each actor's grants for two minutes. A former grantee would
	// pass the access check on its cached grant until then, and its write
	// would land under a name no actor holds, past the erasure fence. So
	// every actor's grants are dropped: deletes are rare, and a full clear
	// cannot miss a grantee. The server is one process with one Namespaces,
	// so this reaches every request. Clear also stops a load that read the
	// old rows before the commit from being cached after it.
	rt.Namespaces.ClearCache(0)
	for _, id := range ids {
		rt.Admin.ClearCache(id)
		rt.Visibility.ClearCache(id)
		// Node left a deleted actor's cached sessions and keys working for
		// up to the cache's five minutes; the port drops them at once.
		rt.SessionAuth.ForgetActor(id)
	}
	rt.LogAdmin("actor_delete", logger.Fields{
		{Key: "actor_id", Value: actorID},
		{Key: "actor_name", Value: name},
		{Key: "deleted_virtual_agents", Value: vaNames},
		{Key: "user_id", Value: User(r).ID},
	})
	type deleted struct {
		Actor         string   `json:"actor"`
		VirtualAgents []string `json:"virtual_agents"`
	}
	return httpapi.WriteJSON(w, http.StatusOK, struct {
		Message string  `json:"message"`
		Deleted deleted `json:"deleted"`
	}{"Actor deleted", deleted{name, vaNames}})
}

// maxActorDeleteAttempts bounds deleteActorOnce's attempts in actorsDelete,
// and actorDeleteDeadline the time they and the pauses between them take.
// The rollback of a failed attempt has its own short bound
// (actorDeleteRollbackTimeout), which can run past the deadline.
const (
	maxActorDeleteAttempts     = 3
	actorDeleteDeadline        = 30 * time.Second
	actorDeleteRollbackTimeout = 5 * time.Second
)

// The reasons an attempt of the actor delete is run again, as logged.
//
// The delete keeps one lock order (notes.moveFolderLockClass), but it removes
// rows of many tables that other writers lock in their own orders: two
// deletes of actors that wrote to each other, a save or a mail that names
// the actor, a purge job over many actors. Such a pair can deadlock, and
// Postgres then rolls one of them back (LLM-1078, LLM-1079). This handler
// acts only when Postgres picks this delete: it runs it again. When Postgres
// picks the other writer, that writer gets the error: another actor delete
// runs again the same way, a write that names this actor would fail anyway
// once the delete commits, and a job runs again on its next pass.
//
// A late dependent is a row another actor added after the delete removed
// that table's rows, pointing at a row the delete removes later: a join to
// one of the actor's discussions, for one. The foreign key then fails the
// delete's later DELETE (23503); the next attempt removes the new row too.
// Only the foreign keys in lateDependentConstraints count: any other 23503
// means a step is missing or wrong, and fails the request as an error.
const (
	retryDeadlock             = "deadlock"
	retryLateDependent        = "late_dependent"
	retryVirtualAgentsChanged = "virtual_agents_changed"
)

// actorDeleteConflictMessages is the 409's message after the last attempt,
// by reason.
var actorDeleteConflictMessages = map[string]string{
	retryDeadlock:             "The delete kept deadlocking with other writes to the actor's data; delete it again.",
	retryLateDependent:        "Rows that point at the actor's data blocked the delete on every attempt; delete it again.",
	retryVirtualAgentsChanged: "The actor's virtual agents changed during the delete; delete it again.",
}

// actorDeleteRetryReason is the reason to run an attempt that failed with err
// again, or "" when err is not one to retry.
func actorDeleteRetryReason(err error) string {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return ""
	}
	switch pgErr.Code {
	case "40P01":
		return retryDeadlock
	case "23503":
		if lateDependentConstraints[pgErr.ConstraintName] {
			return retryLateDependent
		}
	}
	return ""
}

// lateDependentConstraints are the foreign keys a late dependent can fail:
// those of a child row that another actor can still add after the delete
// removed that table's rows and before it removes the parent. Every other
// child of the delete's rows points at an actors row the delete holds FOR
// UPDATE, so its foreign-key check waits for the commit and then fails.
var lateDependentConstraints = map[string]bool{
	"discussion_ballots_vote_id_fkey":            true, // a ballot on a vote it removes
	"discussion_votes_discussion_id_fkey":        true, // a vote in a discussion it removes
	"discussion_participants_discussion_id_fkey": true, // a join to such a discussion
	"chat_message_texts_discussion_id_fkey":      true, // a message in such a discussion
	"chat_messages_message_text_id_fkey":         true, // a delivery of a text it removes
}

// actorDeleteBackoff is the pause before the next attempt: 100 to 500 ms, at
// random, so two deletes that deadlocked with each other do not meet again
// in step.
func actorDeleteBackoff() time.Duration {
	return 100*time.Millisecond + rand.N(400*time.Millisecond)
}

// pauseBeforeRetry waits d, or less when ctx ends first; it then returns
// ctx's error.
func pauseBeforeRetry(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// actorDeleted is what one committed actor delete removed: the actor's
// name, every deleted actor id (the actor first) and its virtual agents'
// names.
type actorDeleted struct {
	name    string
	ids     []int
	vaNames []string
}

// deleteActorOnce deletes the actor, its virtual agents and everything that
// belongs to them in one transaction. Each call reads everything it acts on
// again: the actor, its virtual agents and their namespaces. found is false
// when the actor no longer exists. retry reports that the actor's virtual
// agents changed between the unlocked read of their namespaces and the row
// locks; nothing was written, and the caller runs it again.
func (rt *Routes) deleteActorOnce(ctx context.Context, actorID int) (res actorDeleted, found, retry bool, err error) {
	tx, err := rt.DB.Begin(ctx)
	if err != nil {
		return res, false, false, err
	}
	// The rollback runs even when ctx has ended (the deadline), on a context
	// of its own with a short bound, so a stalled rollback cannot hold the
	// request. After a commit it is a no-op; when it fails, pgx closes the
	// connection instead of returning it to the pool.
	defer func() {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), actorDeleteRollbackTimeout)
		defer cancel()
		tx.Rollback(rbCtx)
	}()

	// The namespaces this delete empties (each actor's namespace is its
	// name), read without a lock: they are needed before any row lock.
	rows, err := tx.Query(ctx,
		`SELECT name FROM actors WHERE id = $1
         UNION ALL
         SELECT a.name FROM actors a
           JOIN agent_configuration ac ON ac.actor_id = a.id
          WHERE a.created_by = $1 AND ac.virtual = true`, actorID)
	if err != nil {
		return res, false, false, err
	}
	locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return res, false, false, err
	}
	// The folder-move lock of each of those namespaces, exclusive, before any
	// row lock (the order is at notes.moveFolderLockClass). Exclusive keeps
	// out every write that holds it shared (save, restore, note move, the
	// ingest): this transaction deletes a namespace's chunks before its
	// documents, and an ingest holds its note's row FOR UPDATE and then
	// deletes the note's chunks, so with both holding the lock shared each
	// could wait for a row the other holds. Before the actors rows, because
	// a save that holds the lock shared can wait for those rows (the
	// foreign-key check of documents.created_by_actor_id): with the actors
	// rows locked first, this delete would wait for the save and the save
	// for this delete.
	if err := memory.LockNamespacesExclusive(ctx, tx, locked...); err != nil {
		return res, false, false, err
	}

	// Re-read and lock the actor inside the transaction. Several steps below
	// delete by name, and names are unique only among live actors: if a
	// second delete of the same id committed after the read above and the
	// name was then registered again, those steps would hit the new account.
	// While this row is locked and still has its name, no other actor can.
	// The ownership check above is by id, and no route renames an actor, so
	// the locked row is the one that was authorized.
	var name string
	err = tx.QueryRow(ctx, "SELECT name FROM actors WHERE id = $1 FOR UPDATE", actorID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, false, false, nil
	}
	if err != nil {
		return res, false, false, err
	}

	rows, err = tx.Query(ctx,
		`SELECT a.id, a.name FROM actors a
         JOIN agent_configuration ac ON ac.actor_id = a.id
         WHERE a.created_by = $1 AND ac.virtual = true
           FOR UPDATE OF a`, actorID)
	if err != nil {
		return res, false, false, err
	}
	ids := []int{actorID}
	names := []string{name}
	vaIDs := []int{}
	vaNames := []string{}
	for rows.Next() {
		var id int
		var n string
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return res, false, false, err
		}
		vaIDs = append(vaIDs, id)
		vaNames = append(vaNames, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, false, false, err
	}
	ids = append(ids, vaIDs...)
	names = append(names, vaNames...)

	// A virtual agent created between the unlocked read and the actor's row
	// lock has a namespace this transaction did not lock, and the lock
	// cannot be taken now, after the row locks, without breaking the lock
	// order. Start again; the deferred Rollback releases every lock first.
	// The locked actor row stops any further creation (its foreign-key
	// check waits for the row), so the next attempt reads the full set. A
	// virtual agent removed in the meantime only leaves an extra lock.
	for _, n := range names {
		if !slices.Contains(locked, n) {
			return res, true, true, nil
		}
	}

	if _, err := tx.Exec(ctx, lockActorDiscussions, ids); err != nil {
		return res, false, false, err
	}
	for _, id := range ids {
		for _, sql := range actorDeleteSteps {
			if _, err := tx.Exec(ctx, sql, id); err != nil {
				return res, false, false, err
			}
		}
	}
	// Discussions they created, after every row that points at them.
	for _, id := range ids {
		if _, err := tx.Exec(ctx, "DELETE FROM discussions WHERE created_by_actor_id = $1", id); err != nil {
			return res, false, false, err
		}
	}
	// Each actor's namespace is its name.
	for _, n := range names {
		if _, err := tx.Exec(ctx, "DELETE FROM memory_chunks WHERE namespace = $1", n); err != nil {
			return res, false, false, err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM documents WHERE namespace = $1", n); err != nil {
			return res, false, false, err
		}
		for _, sql := range actorNamespaceDeleteSteps {
			if _, err := tx.Exec(ctx, sql, n); err != nil {
				return res, false, false, err
			}
		}
	}
	// Signup records. Virtual agents never register by invite, but a match
	// on their names costs nothing.
	for _, n := range names {
		if err := deleteSignupRecords(ctx, tx, n); err != nil {
			return res, false, false, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE actors SET created_by = NULL WHERE created_by = ANY($1::int[])", ids); err != nil {
		return res, false, false, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, "DELETE FROM agent_configuration WHERE actor_id = $1", id); err != nil {
			return res, false, false, err
		}
	}
	// The owned virtual agents first, then the actor.
	for _, id := range append(vaIDs, actorID) {
		if _, err := tx.Exec(ctx, "DELETE FROM actors WHERE id = $1", id); err != nil {
			return res, false, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return res, false, false, err
	}
	return actorDeleted{name: name, ids: ids, vaNames: vaNames}, true, false, nil
}
