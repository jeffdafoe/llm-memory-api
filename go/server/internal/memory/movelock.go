package memory

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// MoveFolderLockClass is the first key of a namespace's folder-move lock
// (the second key is hashtext of the namespace). A folder move
// (notes.MovePrefix) holds it exclusive; a write that can put a live note or
// chunks at a key holds it shared. The rule and the lock order are written
// at notes.moveFolderLockClass.
const MoveFolderLockClass = 1047001

// locker is the part of a transaction that LockNamespacesShared uses.
type locker interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// LockNamespacesShared takes the folder-move lock of each namespace in
// shared mode, until tx ends. Shared holders do not wait for each other;
// they wait only for a folder move, and a folder move waits for them.
//
// It must come before any lock on a row that a folder move locks
// (documents, memory_chunks, note_synchronization). With more than one
// namespace the locks are taken in the order of their keys, so two
// transactions that lock the same keys take them in the same order. The
// order of the names would not do: hashtext is a 32-bit hash, so two names
// can share a key, and a key that two names share is locked once.
func LockNamespacesShared(ctx context.Context, tx locker, namespaces ...string) error {
	names := slices.Clone(namespaces)
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) == 0 {
		return nil
	}
	if len(names) == 1 {
		// The key matches the exclusive lock in notes.MovePrefix: the
		// namespace as is, not lowercased.
		_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1, hashtext($2))", MoveFolderLockClass, names[0])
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
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1, $2::int)", MoveFolderLockClass, key); err != nil {
			return err
		}
	}
	return nil
}
