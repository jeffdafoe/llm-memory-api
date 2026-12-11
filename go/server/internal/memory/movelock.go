package memory

import (
	"context"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/nslock"
)

// MoveFolderLockClass is the first key of a namespace's folder-move lock
// (nslock.MoveFolderLockClass has the rule; the lock order is written at
// notes.moveFolderLockClass).
const MoveFolderLockClass = nslock.MoveFolderLockClass

// locker is the part of a transaction the lock helpers use.
type locker = nslock.Locker

// LockNamespacesShared is nslock.LockNamespacesShared.
func LockNamespacesShared(ctx context.Context, tx locker, namespaces ...string) error {
	return nslock.LockNamespacesShared(ctx, tx, namespaces...)
}

// LockNamespacesExclusive is nslock.LockNamespacesExclusive.
func LockNamespacesExclusive(ctx context.Context, tx locker, namespaces ...string) error {
	return nslock.LockNamespacesExclusive(ctx, tx, namespaces...)
}

// NamespaceOwners maps a namespace to the id of the actor whose namespace it
// is: an actor's namespace is its name. A namespace no actor holds (such as
// "shared", or a name no one uses yet) is not in the map.
type NamespaceOwners map[string]int

// querier is the part of a pool or a transaction that ReadNamespaceOwners
// and CheckNamespaceOwners use.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// ReadNamespaceOwners reads, with no lock, the actor that holds each of the
// names. A write that puts a row keyed by a namespace name reads it before
// its transaction, when it decides to write, and checks it again under the
// folder-move lock (CheckNamespaceOwners).
func ReadNamespaceOwners(ctx context.Context, q querier, namespaces ...string) (NamespaceOwners, error) {
	owners := NamespaceOwners{}
	if len(namespaces) == 0 {
		return owners, nil
	}
	rows, err := q.Query(ctx, "SELECT name, id FROM actors WHERE name = ANY($1::text[])", namespaces)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var id int
		if err := rows.Scan(&name, &id); err != nil {
			return nil, err
		}
		owners[name] = id
	}
	return owners, rows.Err()
}

// ReadTargetActor is ReadNamespaceOwners for one namespace: the id of the
// actor that holds it, or 0 when no actor does. A route that writes into a
// namespace for its caller reads it before its access check and passes it
// to the write (notes.SaveInput.NamespaceActorID, notes.MoveInput
// TargetActorID, IngestFence), so that the owner check compares with a
// read made before the check that depends on the namespace (see
// CheckNamespaceOwners: each write reads as early as it can).
func ReadTargetActor(ctx context.Context, q querier, namespace string) (int, error) {
	owners, err := ReadNamespaceOwners(ctx, q, namespace)
	if err != nil {
		return 0, err
	}
	return owners[namespace], nil
}

// CheckNamespaceOwners refuses a write (409, nothing written) when an actor
// in owners no longer holds its namespace. The caller holds the folder-move
// lock of each of those namespaces, shared, in tx.
//
// The admin actor delete removes every row keyed by the actor's namespace
// name (GDPR Art. 17) and holds the lock exclusive from before its first
// row lock to its commit. Under the shared lock the delete has either not
// started, and then waits for this write and removes its row, or has
// committed, and then the actor is gone and this check refuses. Without the
// check a row written after the delete's commit would survive it, and would
// attach to a later account with the same name.
//
// The database cannot tell an erased namespace from one never used: the
// delete leaves no trace, by design. So the check compares with what the
// write read when it decided to write (ReadNamespaceOwners): the namespace
// was an actor's then, and the same actor (by id) must still hold it. A
// name no actor held at that read is not checked, so namespaces with no
// actor work as before. The id also refuses a write meant for a deleted
// account when a new account has taken the name since.
//
// So the guarantee is: a write whose read saw the erased actor (it came
// before the delete's commit) leaves no row after it. It waits for the lock
// and is refused, or, when it reaches the lock after the commit, is refused
// at once. A read after the commit sees a name no actor holds, and the write
// goes on as a write to a name never used, also when its request started
// before the commit; or it sees the actor that registered the name since,
// and writes for that actor. Each write therefore reads as early as it can,
// before any access check that depends on the namespace.
func CheckNamespaceOwners(ctx context.Context, q querier, owners NamespaceOwners) error {
	if len(owners) == 0 {
		return nil
	}
	ids := make([]int, 0, len(owners))
	for _, id := range owners {
		ids = append(ids, id)
	}
	rows, err := q.Query(ctx, "SELECT id, name FROM actors WHERE id = ANY($1::int[])", ids)
	if err != nil {
		return err
	}
	current := map[int]string{}
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		current[id] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// In name order, so the answer does not depend on map order.
	names := make([]string, 0, len(owners))
	for name := range owners {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if current[owners[name]] != name {
			return NamespaceDeletedError(name)
		}
	}
	return nil
}

// CheckNamespacesUnowned refuses a grant or share write (409, nothing
// written) when one of names, which no actor held at the write's read
// (ReadNamespaceOwners left it out), is held by an actor now. The caller
// holds the folder-move lock of each name, shared, in tx.
//
// Why (LLM-1283): grants (namespace_permissions) and shares
// (note_permissions) are keyed by the namespace's name. One written on a
// name no actor holds would apply to whoever registers the name later. The
// name claim at registration (actors.ClaimNamespace) refuses a name that
// has such rows, and holds the name's lock exclusive until the new actor
// is committed. So under the shared lock the claim has either not started
// (it then waits for this write and sees its row) or has committed (the
// name is held, and this refuses): a grant meant for an unowned name never
// becomes a grant on a new account.
func CheckNamespacesUnowned(ctx context.Context, q querier, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, "SELECT name FROM actors WHERE name = ANY($1::text[]) ORDER BY name", names)
	if err != nil {
		return err
	}
	held, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return apierr.WithCode(http.StatusConflict, "NAMESPACE_REGISTERED",
			`Namespace "`+held[0]+`" was registered during this write; nothing was written.`)
	}
	return nil
}

// Unowned lists the names that owners has no actor for, in their order.
func Unowned(owners NamespaceOwners, names ...string) []string {
	var out []string
	for _, name := range names {
		if _, ok := owners[name]; !ok {
			out = append(out, name)
		}
	}
	return out
}

// NamespaceDeletedError is CheckNamespaceOwners' refusal: 409, because the
// write lost to a concurrent actor delete, as a save answers when its note
// was moved or deleted during the save.
func NamespaceDeletedError(namespace string) error {
	return apierr.WithCode(http.StatusConflict, "NAMESPACE_DELETED",
		`Namespace "`+namespace+`" was deleted during this write; nothing was written.`)
}
