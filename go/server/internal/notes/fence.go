package notes

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// Fence is who a write on a note that already exists is done for, as the
// route saw it before its access check: the actor whose namespace the note
// is in, and the caller. DeleteFor, EditInput, RestoreFor and
// MovePrefixInput take it; Move has the same two values as
// MoveInput.SourceActorID and MoveInput.Writer. The write checks both again
// in its transaction, under the namespace's folder-move lock (check).
//
// Why: in its own namespace a caller needs no grant, only its name
// (permissions.Namespaces.HasAccess), and the route's access check runs
// before the write's transaction. When the admin actor delete of the
// caller's account commits between that check and the write, and a new
// account registers the name and writes a note at the slug (the delete
// leaves the name free, actors.ClaimNamespace), the write would act on the
// new account's note. A grantee has the same window: its check can answer
// from a grant that the delete removes. With the fence the write is held to
// the account the route saw: the owner check refuses with 409
// NAMESPACE_DELETED, the grant re-check with 403, and nothing is changed.
// The zero Fence checks nothing (a write for no request, as the retention
// jobs and the tests make).
type Fence struct {
	// NamespaceActorID is the id of the actor whose namespace the note is
	// in, as SaveInput.NamespaceActorID is for a save: the caller's session
	// id in its own namespace (the session gives the id and the name
	// together), else the actor a route read before its access check
	// (memory.ReadTargetActor). 0: no actor held the namespace at that read
	// ("shared", for example), and the owner check is skipped, as
	// memory.CheckNamespaceOwners skips a name no actor held.
	NamespaceActorID int
	// Writer is the caller, as SaveInput.Writer is for a save, with the
	// slug of its access check when that check also accepts a note share.
	// Its access is checked again under the lock (permissions.RecheckAccess),
	// which skips the caller's own namespace: there the owner check is the
	// fence. nil: not checked.
	Writer *permissions.Writer
}

// check runs the fence's two checks in tx, for each op on namespace. The
// caller holds the namespace's folder-move lock in tx (shared, or exclusive
// for a folder move): under it the actor delete has either not started, and then
// waits for this write and removes what it leaves, or has committed, and
// then the actor is gone (409) or its grants are (403). Both are plain
// reads with no row lock, so they keep the lock order at
// moveFolderLockClass: right after the folder-move lock, before any row.
func (f Fence) check(ctx context.Context, tx pgx.Tx, namespace string, ops ...permissions.Operation) error {
	if f.NamespaceActorID != 0 {
		owners := memory.NamespaceOwners{namespace: f.NamespaceActorID}
		if err := memory.CheckNamespaceOwners(ctx, tx, owners); err != nil {
			return err
		}
	}
	return permissions.RecheckAll(ctx, tx, f.Writer, namespace, ops...)
}
