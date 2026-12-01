package memory

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// recordingTx records the key of each shared folder-move lock it takes by
// key.
type recordingTx struct {
	pgx.Tx
	keys []int32
}

func (r *recordingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "pg_advisory_xact_lock_shared") && len(args) == 2 {
		if key, ok := args[1].(int32); ok {
			r.keys = append(r.keys, key)
		}
	}
	return r.Tx.Exec(ctx, sql, args...)
}

// Two transactions that lock the same namespaces must take the same keys in
// the same order, or each can hold one key while a folder move queues on
// the other. The names' order is not the keys' order, and hashtext is a
// 32-bit hash, so two names can share a key. LockNamespacesShared takes
// each key once, in ascending order. The names here include two that share
// a key, found among generated names.
func TestLockNamespacesSharedTakesEachKeyOnceInKeyOrder(t *testing.T) {
	pool := testutil.ScratchDB(t, "SELECT 1")
	ctx := context.Background()
	// About ten pairs of 300,000 names share a 32-bit hash.
	var a, c string
	if err := pool.QueryRow(ctx, `
        WITH h AS (SELECT 'ns' || i AS n, hashtext('ns' || i) AS k FROM generate_series(1, 300000) AS i)
        SELECT min(n), max(n) FROM h GROUP BY k HAVING count(*) > 1 LIMIT 1`).Scan(&a, &c); err != nil {
		t.Fatalf("no two names with one key: %v", err)
	}
	names := []string{c, "zeta", a, "alpha", "mid", "zeta"}

	var want []int32
	rows, err := pool.Query(ctx, "SELECT DISTINCT hashtext(n) FROM unnest($1::text[]) AS n ORDER BY 1", names)
	if err != nil {
		t.Fatal(err)
	}
	if want, err = pgx.CollectRows(rows, pgx.RowTo[int32]); err != nil {
		t.Fatal(err)
	}
	if len(want) != 4 {
		t.Fatalf("%d distinct keys for %v, want 4", len(want), names)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	rec := &recordingTx{Tx: tx}
	if err := LockNamespacesShared(ctx, rec, names...); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec.keys, want) {
		t.Errorf("locked keys %v, want %v (each once, ascending)", rec.keys, want)
	}
	// The locks held: a two-key advisory lock shows objsubid 2, the first
	// key as classid.
	var held int
	if err := tx.QueryRow(ctx, `
        SELECT count(*) FROM pg_locks
        WHERE locktype = 'advisory' AND objsubid = 2 AND pid = pg_backend_pid()
          AND classid = $1 AND mode = 'ShareLock'`, MoveFolderLockClass).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != len(want) {
		t.Errorf("%d shared folder-move locks held, want %d", held, len(want))
	}
}
