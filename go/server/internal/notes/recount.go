package notes

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
)

// RecountChange is one namespace whose usage counters the recount set. Old
// is what the row held (0 and 0 for a row the recount created), New what
// its live notes add up to.
type RecountChange struct {
	Namespace string
	Created   bool
	OldCount  int
	OldBytes  int64
	NewCount  int
	NewBytes  int64
}

// RecountFailure is one namespace the recount could not check, with the
// reason (a lock wait past the timeout, or another database error). A
// later run checks it again.
type RecountFailure struct {
	Namespace string
	Err       error
}

// RecountReport is what one recount did: how many namespaces it checked,
// the ones it changed and the ones it could not check.
type RecountReport struct {
	Checked int
	Changed []RecountChange
	Failed  []RecountFailure
}

// RecountUsage sets every namespace's namespace_usage counters to what its
// live notes add up to: the number of live notes and the sum of their
// octet_length(content), the unit every writer charges (usageSQL). It is
// the repair for counters that drifted (older writers charged UTF-16 code
// units or characters, and some read sizes before their lock), run once
// after a deploy that changes how the counters are charged, with the new
// server live. It is safe to run while the server writes, and to run
// again: a namespace already right is not written.
//
// Each namespace is one transaction, so a run holds one usage row at a
// time and a writer waits for at most one namespace's count. lockTimeout
// bounds each lock wait (lock_timeout); a namespace that waits longer is
// reported in Failed and the run goes on. A cancelled ctx ends the run
// with its error.
func RecountUsage(ctx context.Context, pool db.DB, lockTimeout time.Duration) (RecountReport, error) {
	var report RecountReport
	// Every namespace with a usage row or a live note. A namespace whose
	// row is missing gets one; one whose notes are all gone goes to 0.
	rows, err := pool.Query(ctx, `
        SELECT namespace FROM namespace_usage
        UNION
        SELECT namespace FROM documents WHERE deleted_at IS NULL
        ORDER BY 1`)
	if err != nil {
		return report, err
	}
	namespaces, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return report, err
	}
	for _, namespace := range namespaces {
		change, changed, err := recountNamespace(ctx, pool, namespace, lockTimeout)
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		report.Checked++
		if err != nil {
			report.Failed = append(report.Failed, RecountFailure{Namespace: namespace, Err: err})
			continue
		}
		if changed {
			report.Changed = append(report.Changed, change)
		}
	}
	return report, nil
}

// recountNamespace recounts one namespace in its own transaction. changed
// is false when the row was already right, or when the namespace has no
// row and no live note.
//
// Why the steps are in this order, under READ COMMITTED:
//
//  1. The folder-move lock, shared, as Save takes it. The admin actor
//     delete holds it exclusive while it erases a namespace, so the two run
//     one after the other: the recount cannot give an erased namespace a
//     usage row again, also when the namespace list above was read before
//     the delete.
//  2. A row for a namespace that has live notes and none. Only then: a
//     namespace with no note and no row needs nothing.
//  3. The usage row's lock, in a statement of its own. Every writer
//     changes its documents rows and the usage row in one transaction,
//     with the usage row last; so while this lock is held, no writer of the
//     namespace can commit. With no row, step 2 saw no live note, and a
//     save after it creates the row with its own charge: there is nothing
//     to correct, and step 4 must not run without the lock.
//  4. The count, in a new statement, which takes a new snapshot: it sees
//     every writer that committed before step 3 got the lock, and no
//     writer after it. A writer that has not committed is not counted and
//     adds its delta after this commit, on the right total. The count is a
//     plain read and locks no documents row; locking them after the usage
//     row would invert the lock order (notes.moveFolderLockClass). Steps 3
//     and 4 cannot be one UPDATE: an UPDATE that waits for the row lock
//     checks again only its own row, and its subquery keeps the snapshot
//     taken before the wait, which can miss a write that committed during
//     it.
func recountNamespace(ctx context.Context, pool db.DB, namespace string, lockTimeout time.Duration) (RecountChange, bool, error) {
	change := RecountChange{Namespace: namespace}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return change, false, err
	}
	// Rollback after Commit is a no-op; the uncancelled context lets it run
	// if ctx is cancelled mid-recount.
	defer tx.Rollback(context.WithoutCancel(ctx))

	// set_config with is_local true is SET LOCAL: the timeout ends with the
	// transaction. It takes the value as a parameter, which SET cannot.
	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", lockTimeout.String()); err != nil {
		return change, false, err
	}
	if err := memory.LockNamespacesShared(ctx, tx, namespace); err != nil {
		return change, false, err
	}
	// $1 appears twice and Postgres deduces one type per parameter. Without
	// the cast, the WHERE comparison with documents.namespace resolves $1
	// as text (character varying compares through text's = operator) and
	// the select list, stored in namespace_usage.namespace, resolves it as
	// character varying: 42P08 on the production schema. The explicit cast
	// fixes the type once. It is varchar without a length, so a too-long
	// value is refused by the column, not cut short by the cast.
	tag, err := tx.Exec(ctx, `
        INSERT INTO namespace_usage (namespace, note_count, total_bytes, updated_at)
        SELECT $1::varchar, 0, 0, NOW()
        WHERE EXISTS (SELECT 1 FROM documents WHERE namespace = $1 AND deleted_at IS NULL)
        ON CONFLICT (namespace) DO NOTHING`, namespace)
	if err != nil {
		return change, false, err
	}
	change.Created = tag.RowsAffected() == 1
	err = tx.QueryRow(ctx,
		"SELECT note_count, total_bytes FROM namespace_usage WHERE namespace = $1 FOR UPDATE",
		namespace).Scan(&change.OldCount, &change.OldBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return change, false, tx.Commit(ctx)
	}
	if err != nil {
		return change, false, err
	}
	err = tx.QueryRow(ctx, `
        SELECT COUNT(*)::integer, COALESCE(SUM(octet_length(content)), 0)::bigint
        FROM documents WHERE namespace = $1 AND deleted_at IS NULL`,
		namespace).Scan(&change.NewCount, &change.NewBytes)
	if err != nil {
		return change, false, err
	}
	if !change.Created && change.NewCount == change.OldCount && change.NewBytes == change.OldBytes {
		return change, false, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx,
		"UPDATE namespace_usage SET note_count = $2, total_bytes = $3, updated_at = NOW() WHERE namespace = $1",
		namespace, change.NewCount, change.NewBytes); err != nil {
		return change, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return change, false, err
	}
	return change, true, nil
}
