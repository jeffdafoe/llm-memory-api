package admin

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsonutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/pgbind"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/pgjson"
)

// hasNoteAccess is note-permissions.js hasNoteAccess: a live share of the
// note (its exact slug, or a folder pattern it starts with) to the actor or
// to everyone, with the operation's flag.
func hasNoteAccess(ctx context.Context, conn db.DB, namespace, slug string, actorID int, op permissions.Operation) (bool, error) {
	column := "can_" + string(op)
	var one int
	err := conn.QueryRow(ctx, `SELECT 1 FROM note_permissions
         WHERE owner_namespace = $1
           AND `+permissions.ShareCovers("slug_pattern", "$2")+`
           AND (grantee_actor_id = $3 OR grantee_actor_id IS NULL)
           AND revoked_at IS NULL
           AND `+column+` = true
         LIMIT 1`, namespace, slug, actorID).Scan(&one)
	if err != nil {
		if isNoRows(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// canShareWith reports whether the caller may name the actor in a share: one
// it may see, or one that opted in to being found by the share dialog
// (actorsSearchable). The share lists show the grantee's name, so any other
// actor is the same to the caller as a missing one.
func (rt *ContentRoutes) canShareWith(r *http.Request, actorID int) (bool, error) {
	var searchable bool
	err := rt.DB.QueryRow(r.Context(), "SELECT visible_to_others FROM actors WHERE id = $1", actorID).Scan(&searchable)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil || searchable {
		return searchable, err
	}
	return rt.Visibility.CanSee(r.Context(), httpapi.StateOf(r).ActorID, actorID)
}

// sharesCreate is POST /admin/shares/create: a share of a note or a folder
// (a slug pattern ending in "/") with one actor (canShareWith), or with
// everyone when grantee_actor_id is absent or null. An active share of the
// same pattern to the same grantee has its flags replaced instead.
func (rt *ContentRoutes) sharesCreate(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("owner_namespace")
	}
	if !f.Truthy("owner_namespace") || !f.Truthy("slug_pattern") {
		return httpapi.BadRequest(w, "Required fields: owner_namespace, slug_pattern")
	}
	owner, err := f.RequireString("owner_namespace")
	if err != nil {
		return err
	}
	pattern, err := f.RequireString("slug_pattern")
	if err != nil {
		return err
	}
	if err := permissions.ValidateNamespace(owner); err != nil {
		return err
	}
	// The owner namespace's actor, read before the access check that
	// depends on the namespace, and checked again under the folder-move
	// lock below. A delete that commits between the two cannot erase the
	// caller's grant on the namespace and leave this share to be written.
	// In the caller's own namespace the actor is the caller's session id
	// (targetActor).
	ctx := r.Context()
	ownerID, err := rt.targetActor(r, owner)
	if err != nil {
		return err
	}
	owners := memory.NamespaceOwners{}
	if ownerID != 0 {
		owners[owner] = ownerID
	}
	if err := rt.requireAccess(r, owner, permissions.Write); err != nil {
		return err
	}

	// grantee_actor_id !== undefined ? grantee_actor_id : null
	grantee := f.Raw("grantee_actor_id")
	shareWithAll := grantee == nil || string(grantee) == "null"
	canRead := string(f.Raw("can_read")) != "false"
	canWrite := f.Truthy("can_write")
	canDelete := f.Truthy("can_delete")
	if shareWithAll && canDelete {
		return apierr.New(http.StatusBadRequest, "Share-with-all cannot grant delete permission")
	}
	// The caller must hold each flag it grants (LLM-1283). A namespace
	// grant's three flags are separate and write is all a share needs, so
	// without this a write-only grantee could share a folder to itself with
	// read, or give itself delete. Write is checked above.
	granted := grantedOps(canRead, canDelete)
	id, name := caller(r)
	if err := rt.Namespaces.RequireAll(ctx, id, name, owner, granted...); err != nil {
		return err
	}
	var granteeID int64
	if !shareWithAll {
		// The id checked here is the one the share stores. An actor id is a
		// Postgres integer, so nothing larger can name one.
		granteeID, ok = SafeInt(grantee)
		if !ok || granteeID <= 0 || granteeID > math.MaxInt32 {
			return httpapi.BadRequest(w, "Invalid grantee_actor_id")
		}
		if ok, err := rt.canShareWith(r, int(granteeID)); !ok {
			if err != nil {
				return err
			}
			return notFound(w, "Actor not found")
		}
	}

	// Sharing other people's notes gives an account access that stays, as a
	// namespace grant does.
	if _, name := caller(r); owner != name {
		if ok, err := rt.requirePassword(w, r, f); !ok {
			return err
		}
	}

	// A share is a row keyed by its owner namespace's name, which the admin
	// actor delete erases with the namespace's actor (GDPR Art. 17). The
	// owner's actor, read above, is checked again under the namespace's
	// folder-move lock, shared, which the delete holds exclusive
	// (memory.CheckNamespaceOwners): a share in a namespace erased while
	// this ran is refused, not written after the delete. The lookup of an
	// existing share and the write run in that transaction.
	tx, err := rt.DB.Begin(ctx)
	if err != nil {
		return err
	}
	// Rollback after Commit is a no-op; this covers every early return.
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := memory.LockNamespacesShared(ctx, tx, owner); err != nil {
		return err
	}
	if err := memory.CheckNamespaceOwners(ctx, tx, owners); err != nil {
		return err
	}
	// A name no actor held at the read must still be unowned: a share on
	// it would otherwise apply to the account that registered it while
	// this ran (memory.CheckNamespacesUnowned).
	if err := memory.CheckNamespacesUnowned(ctx, tx, memory.Unowned(owners, owner)...); err != nil {
		return err
	}
	// The caller's write access to the owner namespace, and each flag it
	// grants, checked again in this transaction under the lock, together
	// in one statement (permissions.RecheckAll): a grant the delete removed
	// after the access check above refuses the share, and the flags come
	// from one state of the caller's grants.
	ops := append([]permissions.Operation{permissions.Write}, granted...)
	if err := permissions.RecheckAll(ctx, tx, &permissions.Writer{ActorID: id, ActorName: name}, owner, ops...); err != nil {
		return err
	}
	var existing []pgjson.Row
	if shareWithAll {
		existing, err = pgjson.Query(ctx, tx, `SELECT id FROM note_permissions
         WHERE owner_namespace = $1 AND slug_pattern = $2
           AND grantee_actor_id IS NULL
           AND revoked_at IS NULL`, owner, pattern)
	} else {
		existing, err = pgjson.Query(ctx, tx, `SELECT id FROM note_permissions
         WHERE owner_namespace = $1 AND slug_pattern = $2
           AND grantee_actor_id = $3
           AND revoked_at IS NULL`, owner, pattern, granteeID)
	}
	if err != nil {
		return err
	}
	var share pgjson.Row
	if len(existing) > 0 {
		id, _ := existing[0].Get("id")
		share, _, err = pgjson.QueryOne(ctx, tx, `UPDATE note_permissions SET can_read = $1, can_write = $2, can_delete = $3
             WHERE id = $4 RETURNING *`, canRead, canWrite, canDelete, string(id))
	} else {
		var granteeParam any
		if !shareWithAll {
			granteeParam = granteeID
		}
		share, _, err = pgjson.QueryOne(ctx, tx, `INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, can_write, can_delete, granted_by)
         VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING *`,
			owner, pattern, granteeParam, canRead, canWrite, canDelete, httpapi.StateOf(r).ActorID)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	details := logger.Fields{{Key: "owner_namespace", Value: owner}, {Key: "slug_pattern", Value: pattern}}
	// JSON.stringify leaves out an undefined grantee_actor_id.
	if grantee != nil {
		details = append(details, logger.Field{Key: "grantee_actor_id", Value: grantee})
	}
	details = append(details, logger.Field{Key: "user_id", Value: User(r).ID})
	rt.LogAdmin("share_create", details)
	return httpapi.WriteJSON(w, http.StatusOK, map[string]pgjson.Row{"share": share})
}

// grantedOps are the operations a share with these flags gives, apart from
// write, which every share needs the caller to hold anyway.
func grantedOps(canRead, canDelete bool) []permissions.Operation {
	var ops []permissions.Operation
	if canRead {
		ops = append(ops, permissions.Read)
	}
	if canDelete {
		ops = append(ops, permissions.Delete)
	}
	return ops
}

// sharesRevoke is POST /admin/shares/revoke: revoke one active share, with
// write access to its owner namespace.
func (rt *ContentRoutes) sharesRevoke(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("id")
	}
	if !f.Truthy("id") {
		return httpapi.BadRequest(w, "Required field: id")
	}
	id := pgbind.Value(f.Raw("id"))
	var owner string
	err := rt.DB.QueryRow(r.Context(), "SELECT owner_namespace FROM note_permissions WHERE id = $1 AND revoked_at IS NULL", id).Scan(&owner)
	if isNoRows(err) {
		httpapi.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Share not found")
		return nil
	}
	if err != nil {
		return err
	}
	if err := rt.requireAccess(r, owner, permissions.Write); err != nil {
		return err
	}
	ctx := r.Context()
	share, found, err := pgjson.QueryOne(ctx, rt.DB,
		"UPDATE note_permissions SET revoked_at = NOW() WHERE id = $1 AND revoked_at IS NULL RETURNING *", id)
	if err != nil {
		return err
	}
	if !found {
		return apierr.New(http.StatusNotFound, "Share not found or already revoked")
	}
	rt.LogAdmin("share_revoke", logger.Fields{{Key: "share_id", Value: f.Raw("id")}, {Key: "user_id", Value: User(r).ID}})
	return httpapi.WriteJSON(w, http.StatusOK, map[string]pgjson.Row{"share": share})
}

// sharesList is POST /admin/shares/list: the shares of one owner namespace,
// or with `all` every active share in a namespace the caller may read.
func (rt *ContentRoutes) sharesList(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("owner_namespace")
	}
	if f.Truthy("all") {
		shares, err := pgjson.Query(r.Context(), rt.DB,
			`SELECT np.*, o.name AS owner_name, a.name AS grantee_name, g.name AS granted_by_name
         FROM note_permissions np
         JOIN actors o ON o.name = np.owner_namespace
         LEFT JOIN actors a ON np.grantee_actor_id = a.id
         JOIN actors g ON np.granted_by = g.id
         WHERE np.revoked_at IS NULL
         ORDER BY np.owner_namespace, np.slug_pattern, np.grantee_actor_id`)
		if err != nil {
			return err
		}
		readable, all, err := rt.readable(r)
		if err != nil {
			return err
		}
		if !all {
			shares = filterRows(shares, "owner_namespace", readable)
		}
		return httpapi.WriteJSON(w, http.StatusOK, map[string][]pgjson.Row{"shares": shares})
	}
	if !f.Truthy("owner_namespace") {
		return httpapi.BadRequest(w, "Required field: owner_namespace (or all: true)")
	}
	owner, err := f.RequireString("owner_namespace")
	if err != nil {
		return err
	}
	if err := permissions.ValidateNamespace(owner); err != nil {
		return err
	}
	if err := rt.requireAccess(r, owner, permissions.Read); err != nil {
		return err
	}
	fence, err := rt.startRead(r, owner)
	if err != nil {
		return err
	}
	shares, err := pgjson.Query(r.Context(), rt.DB,
		`SELECT np.*, a.name AS grantee_name, g.name AS granted_by_name
         FROM note_permissions np
         LEFT JOIN actors a ON np.grantee_actor_id = a.id
         JOIN actors g ON np.granted_by = g.id
         WHERE np.owner_namespace = $1 AND np.revoked_at IS NULL
         ORDER BY np.slug_pattern, np.grantee_actor_id`, owner)
	if err != nil {
		return err
	}
	if err := fence.Check(r.Context(), permissions.ReadItem{Namespace: owner}); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string][]pgjson.Row{"shares": shares})
}

// sharesSharedWithMe is POST /admin/shares/shared-with-me: the readable
// shares to the caller or to everyone.
func (rt *ContentRoutes) sharesSharedWithMe(w http.ResponseWriter, r *http.Request) error {
	shares, err := pgjson.Query(r.Context(), rt.DB,
		`SELECT np.*, g.name AS granted_by_name
         FROM note_permissions np
         JOIN actors g ON np.granted_by = g.id
         WHERE (np.grantee_actor_id = $1 OR np.grantee_actor_id IS NULL)
           AND np.revoked_at IS NULL
           AND np.can_read = true
         ORDER BY np.owner_namespace, np.slug_pattern`, httpapi.StateOf(r).ActorID)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string][]pgjson.Row{"shares": shares})
}

// sharesDocuments is POST /admin/shares/documents: the live notes shared
// with the caller, grouped by namespace.
func (rt *ContentRoutes) sharesDocuments(w http.ResponseWriter, r *http.Request) error {
	docs, err := pgjson.Query(r.Context(), rt.DB,
		`SELECT DISTINCT d.namespace, d.slug, d.title, d.updated_at,
                np.can_read, np.can_write, np.can_delete
         FROM note_permissions np
         JOIN documents d ON d.namespace = np.owner_namespace
           AND `+permissions.ShareCovers("np.slug_pattern", "d.slug")+`
         WHERE (np.grantee_actor_id = $1 OR np.grantee_actor_id IS NULL)
           AND np.revoked_at IS NULL AND np.can_read = true
           AND d.deleted_at IS NULL
         ORDER BY d.namespace, d.slug`, httpapi.StateOf(r).ActorID)
	if err != nil {
		return err
	}
	groups := jsGroups{}
	for _, d := range docs {
		ns, _ := d.String("namespace")
		groups.add(ns, d)
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]jsGroups{"namespaces": groups})
}

// sharesForSlug is POST /admin/shares/for-slug: the active shares of one
// exact slug pattern, for the share dialog.
func (rt *ContentRoutes) sharesForSlug(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("owner_namespace")
	}
	if !f.Truthy("owner_namespace") || !f.Truthy("slug_pattern") {
		return httpapi.BadRequest(w, "Required fields: owner_namespace, slug_pattern")
	}
	owner, err := f.RequireString("owner_namespace")
	if err != nil {
		return err
	}
	pattern, err := f.RequireString("slug_pattern")
	if err != nil {
		return err
	}
	if err := permissions.ValidateNamespace(owner); err != nil {
		return err
	}
	if err := rt.requireAccess(r, owner, permissions.Read); err != nil {
		return err
	}
	fence, err := rt.startRead(r, owner)
	if err != nil {
		return err
	}
	shares, err := pgjson.Query(r.Context(), rt.DB,
		`SELECT np.*, a.name AS grantee_name
         FROM note_permissions np
         LEFT JOIN actors a ON np.grantee_actor_id = a.id
         WHERE np.owner_namespace = $1 AND np.slug_pattern = $2 AND np.revoked_at IS NULL
         ORDER BY np.grantee_actor_id`, owner, pattern)
	if err != nil {
		return err
	}
	if err := fence.Check(r.Context(), permissions.ReadItem{Namespace: owner}); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string][]pgjson.Row{"shares": shares})
}

// jsGroups is a plain object of arrays keyed by name, in JavaScript's
// property order: names that are array indices ("0", "17") first in numeric
// order, then the rest in insertion order.
type jsGroups struct {
	keys   []string
	values map[string][]pgjson.Row
}

func (g *jsGroups) add(key string, row pgjson.Row) {
	if g.values == nil {
		g.values = map[string][]pgjson.Row{}
	}
	if _, ok := g.values[key]; !ok {
		g.keys = append(g.keys, key)
	}
	g.values[key] = append(g.values[key], row)
}

// arrayIndex reports whether key is a canonical array index (0 to 2^32-2).
func arrayIndex(key string) (uint64, bool) {
	n, err := strconv.ParseUint(key, 10, 32)
	if err != nil || n == 1<<32-1 || strconv.FormatUint(n, 10) != key {
		return 0, false
	}
	return n, true
}

func (g jsGroups) MarshalJSON() ([]byte, error) {
	keys := append([]string(nil), g.keys...)
	sort.SliceStable(keys, func(i, j int) bool {
		a, aIdx := arrayIndex(keys[i])
		b, bIdx := arrayIndex(keys[j])
		if aIdx && bIdx {
			return a < b
		}
		return aIdx && !bIdx
	})
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		name, err := jsonutil.Marshal(k)
		if err != nil {
			return nil, err
		}
		b.Write(name)
		b.WriteByte(':')
		rows, err := jsonutil.Marshal(g.values[k])
		if err != nil {
			return nil, err
		}
		b.Write(rows)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func isNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}
