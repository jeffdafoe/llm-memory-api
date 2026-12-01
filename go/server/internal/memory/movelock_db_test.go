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

// CheckNamespaceOwners compares the actor a write read before its lock with
// the one that holds the name under the lock, by id (LLM-1083). A deleted
// actor fails the check, and so does a new actor that took the name since:
// the write was meant for the deleted account. A name no actor held at the
// read is not checked, and neither is the same actor still holding it.
func TestCheckNamespaceOwnersDB(t *testing.T) {
	pool := testutil.ScratchDB(t, `CREATE TABLE actors (id int PRIMARY KEY, name text UNIQUE NOT NULL)`)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO actors (id, name) VALUES (1, 'kept'), (2, 'gone'), (3, 'taken')`); err != nil {
		t.Fatal(err)
	}
	owners, err := ReadNamespaceOwners(ctx, pool, "kept", "gone", "taken", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if want := (NamespaceOwners{"kept": 1, "gone": 2, "taken": 3}); !reflect.DeepEqual(owners, want) {
		t.Fatalf("owners %v, want %v", owners, want)
	}
	// "gone" is deleted; "taken" is deleted and its name registered again.
	if _, err := pool.Exec(ctx, `DELETE FROM actors WHERE id IN (2, 3)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO actors (id, name) VALUES (4, 'taken')`); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		owners NamespaceOwners
		want   string // the refused namespace, or "" for no error
	}{
		{NamespaceOwners{}, ""},
		{NamespaceOwners{"kept": 1}, ""},
		{NamespaceOwners{"kept": 1, "gone": 2}, "gone"},
		{NamespaceOwners{"taken": 3}, "taken"},
		// In name order: "gone" before "taken".
		{NamespaceOwners{"taken": 3, "gone": 2, "kept": 1}, "gone"},
	}
	for _, c := range cases {
		err := CheckNamespaceOwners(ctx, pool, c.owners)
		if c.want == "" {
			if err != nil {
				t.Errorf("%v: %v, want no error", c.owners, err)
			}
			continue
		}
		if err == nil || err.Error() != NamespaceDeletedError(c.want).Error() {
			t.Errorf("%v: %v, want the refusal of %q", c.owners, err, c.want)
		}
	}
}
