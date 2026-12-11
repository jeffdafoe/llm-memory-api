package permissions

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
)

// Writer is the actor a delegated write is done for, as the route's access
// check (HasAccess, RequireAccess) saw it. The write passes it on to the
// transaction that writes, which checks it again there (RecheckAccess).
type Writer struct {
	ActorID   int
	ActorName string
	// ShareSlug is set when the route's access check also accepts a live
	// note share of this slug (note_permissions) in place of a namespace
	// grant, as the admin and MCP note saves do. It is the slug that check
	// used. nil: only a namespace grant counts.
	ShareSlug *string
}

// rowQuerier is the part of a transaction that RecheckAccess uses.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// RecheckAccess checks the writer's access to namespace again, against the
// database, in the write's transaction. The caller holds the namespace's
// folder-move lock, shared, in q (memory.LockNamespacesShared), and calls
// this right after the owner check (memory.CheckNamespaceOwners). It refuses
// with 403 when the writer no longer holds op there; then nothing is
// written. A nil writer (a write for no request, such as a background job)
// and a write into the writer's own namespace are not checked.
//
// Why: the route's access check reads the writer's grants from the cache or
// the database before the write's transaction, with no lock. The admin
// actor delete removes the grants on the namespace it erases and the shares
// out of it (GDPR Art. 17), and holds the namespace's lock exclusive until
// it commits. A grantee whose check read the grant before that commit, and
// whose write runs after it, would otherwise write into the erased
// namespace when the write's owner read also came after the commit (it then
// sees a name no actor holds, which CheckNamespaceOwners does not check).
// Under the shared lock the delete has either not started (it then waits for
// this write and removes its rows) or has committed (the grant is gone, and
// this refuses). The rule is the same as HasAccess: a wildcard grant ("/")
// or a grant on the namespace with op's flag; and, with ShareSlug, a live
// share of the slug to the writer or to everyone. A wildcard grant is not
// removed by the delete, so a wildcard writer still passes; the owner check
// is what fences it.
//
// The guarantee holds against the actor delete only, because the delete
// holds the folder-move lock exclusive. A plain grant or share revoke
// takes no lock the write holds: a revoke that commits after this read
// does not stop the write, as with any access check before a write.
//
// It is a plain read with no row lock, so it keeps the lock order at
// notes.moveFolderLockClass: nothing comes before the folder-move lock.
func RecheckAccess(ctx context.Context, q rowQuerier, w *Writer, namespace string, op Operation) error {
	if w == nil {
		return nil
	}
	if w.ActorName != "" && namespace == w.ActorName {
		return nil
	}
	// op is one of three constants, so the column name is safe to build.
	column := "can_" + string(op)
	var allowed bool
	err := q.QueryRow(ctx, `SELECT EXISTS (
            SELECT 1 FROM namespace_permissions
             WHERE actor_id = $1 AND namespace IN ($2, '`+WildcardNamespace+`') AND `+column+` = true)
         OR ($3::text IS NOT NULL AND EXISTS (
            SELECT 1 FROM note_permissions
             WHERE owner_namespace = $2
               AND `+ShareCovers("slug_pattern", "$3::text")+`
               AND (grantee_actor_id = $1 OR grantee_actor_id IS NULL)
               AND revoked_at IS NULL
               AND `+column+` = true))`,
		w.ActorID, namespace, w.ShareSlug).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return AccessGoneError(w.ActorName, namespace, op)
	}
	return nil
}

// RecheckAll is RecheckAccess for each op in turn, as RequireAll is for
// RequireAccess.
func RecheckAll(ctx context.Context, q rowQuerier, w *Writer, namespace string, ops ...Operation) error {
	for _, op := range ops {
		if err := RecheckAccess(ctx, q, w, namespace, op); err != nil {
			return err
		}
	}
	return nil
}

// AccessGoneError is RecheckAccess' refusal: 403, the answer the route's
// own access check gives when the writer has no access, because that is
// what the writer has now; a retry gets the same answer from the route.
func AccessGoneError(actorName, namespace string, op Operation) error {
	return apierr.New(http.StatusForbidden,
		fmt.Sprintf("Actor \"%s\" no longer has %s access to namespace \"%s\"; nothing was written.", actorName, op, namespace))
}
