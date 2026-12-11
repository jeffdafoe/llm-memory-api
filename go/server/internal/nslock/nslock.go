// Package nslock holds the folder-move lock of a namespace: a
// transaction-level Postgres advisory lock keyed by the namespace's name.
// It is its own package so that both memory (and the note writers through
// it) and actors (the name claim at registration) can take it; actors
// cannot import memory, which imports actors.
package nslock

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// MoveFolderLockClass is the first key of a namespace's folder-move lock
// (the second key is hashtext of the namespace). A folder move
// (notes.MovePrefix), the admin actor delete and the name claim at
// registration (actors.ClaimNamespace) hold it exclusive; a write
// that can put a live note or chunks at a key, or another row keyed by the
// namespace name that the actor delete erases, holds it shared. The rule,
// the erasure fence (CheckNamespaceOwners) and the lock order are written
// at notes.moveFolderLockClass.
const MoveFolderLockClass = 1047001

// Locker is the part of a transaction that LockNamespacesShared and
// LockNamespacesExclusive use.
type Locker interface {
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
func LockNamespacesShared(ctx context.Context, tx Locker, namespaces ...string) error {
	return lockNamespaces(ctx, tx, "pg_advisory_xact_lock_shared", namespaces)
}

// LockNamespacesExclusive is LockNamespacesShared in exclusive mode: it
// waits until no other transaction holds any of the locks, in either mode,
// and then keeps every writer of those namespaces out until tx ends. The
// key order is the same, so it cannot deadlock with a shared holder of
// several namespaces (a note Move) through the advisory locks alone.
func LockNamespacesExclusive(ctx context.Context, tx Locker, namespaces ...string) error {
	return lockNamespaces(ctx, tx, "pg_advisory_xact_lock", namespaces)
}

// lockNamespaces takes the folder-move lock of each namespace with fn, one
// of the two transaction-level advisory lock functions.
func lockNamespaces(ctx context.Context, tx Locker, fn string, namespaces []string) error {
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
