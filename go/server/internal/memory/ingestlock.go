package memory

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
)

// IngestKey is one chunk key: a namespace and a source file. Note chunks
// and raw-file chunks share this key space, matched as (namespace,
// LOWER(source_file)).
type IngestKey struct {
	Namespace, SourceFile string
}

// LockIngestKeys takes the ingest's per-file lock (ingestLockClass) of each
// key, exclusive, until tx ends. A write outside this package that moves
// chunks onto or off a key holds it, so that an ingest at the key cannot
// write in the middle of it: the ingest waits for the write to commit, or
// the write waits for the ingest and then sees its chunks (a later
// statement under READ COMMITTED).
//
// The lock key is the one ingestOnce takes: the namespace as is, the source
// file lowercased, hashed together by Postgres (hashtext, under the
// database's collation, as the chunk match lowers). The locks are taken in
// the order of their hashed keys, deduplicated, so two writes that lock the
// same keys take them in the same order and cannot deadlock on them. Two
// keys whose hashes collide are locked once.
//
// In the lock order at notes.moveFolderLockClass this is step 4: after the
// folder-move lock and the documents rows, before the memory_chunks rows.
func LockIngestKeys(ctx context.Context, tx locker, keys ...IngestKey) error {
	if len(keys) == 0 {
		return nil
	}
	namespaces := make([]string, len(keys))
	files := make([]string, len(keys))
	for i, k := range keys {
		namespaces[i] = k.Namespace
		files[i] = k.SourceFile
	}
	// unnest of two arrays pairs them index by index. The expression must
	// stay the same as ingestOnce's lock statement.
	rows, err := tx.Query(ctx, `
        SELECT DISTINCT hashtext(k.namespace || '/' || LOWER(k.source_file))
        FROM unnest($1::text[], $2::text[]) AS k(namespace, source_file)
    `, namespaces, files)
	if err != nil {
		return err
	}
	hashes, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return err
	}
	// Sorted in Go, not with ORDER BY, so the order is that of the int32
	// keys whatever the plan, and each lock is its own statement in that
	// order.
	slices.Sort(hashes)
	for _, h := range hashes {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2::int)", ingestLockClass, h); err != nil {
			return err
		}
	}
	return nil
}
