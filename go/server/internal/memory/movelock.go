package memory

import (
	"context"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
)

// MoveFolderLockClass is the first key of a namespace's folder-move lock
// (the second key is hashtext of the namespace). A folder move
// (notes.MovePrefix) and the admin actor delete hold it exclusive; a write
// that can put a live note or chunks at a key, or another row keyed by the
// namespace name that the actor delete erases, holds it shared. The rule,
// the erasure fence (CheckNamespaceOwners) and the lock order are written
// at notes.moveFolderLockClass.
const MoveFolderLockClass = 1047001

// locker is the part of a transaction that LockNamespacesShared and
// LockNamespacesExclusive use.
type locker interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// LockNamespacesShared takes the folder-move lock of each namespace in
// shared mode, until tx ends. Shared holders do not wait for each other;
// they wait only for an exclusive holder (a folder move, the admin actor
// delete), and an exclusive holder waits for them.
//
// It must come before any lock on a row that a folder move locks
// (documents, memory_chunks, note_synchronization). With more than one
// namespace the locks are taken in the order of their keys, so two
// transactions that lock the same keys take them in the same order. The
// order of the names would not do: hashtext is a 32-bit hash, so two names
// can share a key, and a key that two names share is locked once.
func LockNamespacesShared(ctx context.Context, tx locker, namespaces ...string) error {
	return lockNamespaces(ctx, tx, "pg_advisory_xact_lock_shared", namespaces)
}

// LockNamespacesExclusive is LockNamespacesShared in exclusive mode: it
// waits until no other transaction holds any of the locks, in either mode,
// and then keeps every writer of those namespaces out until tx ends. The
// key order is the same, so it cannot deadlock with a shared holder of
// several namespaces (a note Move) through the advisory locks alone.
func LockNamespacesExclusive(ctx context.Context, tx locker, namespaces ...string) error {
	return lockNamespaces(ctx, tx, "pg_advisory_xact_lock", namespaces)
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

// NamespaceDeletedError is CheckNamespaceOwners' refusal: 409, because the
// write lost to a concurrent actor delete, as a save answers when its note
// was moved or deleted during the save.
func NamespaceDeletedError(namespace string) error {
	return apierr.WithCode(http.StatusConflict, "NAMESPACE_DELETED",
		`Namespace "`+namespace+`" was deleted during this write; nothing was written.`)
}

// lockNamespaces takes the folder-move lock of each namespace with fn, one
// of the two transaction-level advisory lock functions.
func lockNamespaces(ctx context.Context, tx locker, fn string, namespaces []string) error {
	names := slices.Clone(namespaces)
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) == 0 {
		return nil
	}
	if len(names) == 1 {
		// The key matches the exclusive lock in notes.MovePrefix: the
		// namespace as is, not lowercased.
		_, err := tx.Exec(ctx, "SELECT "+fn+"($1, hashtext($2))", MoveFolderLockClass, names[0])
		return err
	}
	rows, err := tx.Query(ctx, "SELECT DISTINCT hashtext(n) FROM unnest($1::text[]) AS n", names)
	if err != nil {
		return err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return err
	}
	slices.Sort(keys)
	for _, key := range keys {
		if _, err := tx.Exec(ctx, "SELECT "+fn+"($1, $2::int)", MoveFolderLockClass, key); err != nil {
			return err
		}
	}
	return nil
}
