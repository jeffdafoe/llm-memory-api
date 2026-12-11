package actors

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/nslock"
)

// Availability is checkNameAvailability's answer; Reason is set only when
// the name is taken.
type Availability struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// CheckNameAvailability reports whether name can be used for a new actor:
// no actor has it, and no note namespace (such as "shared") uses it, with
// notes, grants or shares (namespaceInUseSQL).
func (c *Cache) CheckNameAvailability(ctx context.Context, conn db.DB, name string) (Availability, error) {
	_, found, err := c.ResolveByName(ctx, name)
	if err != nil {
		return Availability{}, err
	}
	if found {
		return Availability{Reason: "Name already taken."}, nil
	}
	return namespaceInUse(ctx, conn, name)
}

const namespaceConflict = "This name conflicts with an existing namespace."

// namespaceInUseSQL finds a namespace that is in use with no actor of its
// name: a note in it, or a grant or a live share on it. The grants and
// shares count too (LLM-1283): both are rows keyed by the namespace's name,
// so one made before the name was registered (by an admin's grant, or a
// share from a "/" writer) would apply to the notes of whoever registers it
// later. A share-with-all would expose them to every account. The name is
// refused rather than the rows deleted: they may be the setup of a
// namespace that is meant to be shared and has no notes yet, and deleting
// them would take access away from the accounts that hold it. An admin who
// wants the name for an account removes them first. A revoked share gives
// nothing and does not count.
const namespaceInUseSQL = `SELECT EXISTS (SELECT 1 FROM documents WHERE namespace = $1)
     OR EXISTS (SELECT 1 FROM namespace_permissions WHERE namespace = $1)
     OR EXISTS (SELECT 1 FROM note_permissions WHERE owner_namespace = $1 AND revoked_at IS NULL)`

// rowQuerier is the part of a pool or a transaction namespaceInUse uses.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// namespaceInUse is the namespace half of CheckNameAvailability and
// ClaimNamespace (namespaceInUseSQL).
func namespaceInUse(ctx context.Context, q rowQuerier, name string) (Availability, error) {
	var inUse bool
	if err := q.QueryRow(ctx, namespaceInUseSQL, name).Scan(&inUse); err != nil {
		return Availability{}, err
	}
	if inUse {
		return Availability{Reason: namespaceConflict}, nil
	}
	return Availability{Available: true}, nil
}

// ClaimNamespace checks the namespace half of CheckNameAvailability again
// inside the transaction that inserts a new actor, just before the insert
// (LLM-931). The first check runs outside any transaction, and registration
// then spends the moderation call and the hashes before the insert. A note
// saved or moved into namespace name in that gap would belong to the new
// actor, which has its own namespace with no grant.
//
// SHARE mode conflicts with the ROW EXCLUSIVE lock every INSERT, UPDATE and
// DELETE on documents takes: the LOCK waits for in-flight writers to commit,
// the SELECT after it sees their rows, and no new row lands until tx ends,
// when the actor exists. lock_timeout bounds the wait, because every new note
// write queues behind a waiting LOCK.
//
// Grants and shares on the name (LLM-1283) are held off by the name's
// folder-move lock, taken exclusive first (nslock): the grant save and the
// share create hold it shared, so one in flight commits before the SELECT
// and is seen, and a later one waits until tx ends and then refuses the
// name the new actor holds (memory.CheckNamespacesUnowned). The lock comes
// before the documents lock, because a note writer holds the folder-move
// lock shared while it waits for documents. It is not the first lock of
// the registration transaction (that locks its invite row first); no
// writer of this name's key waits for an invite row, and lock_timeout
// bounds this wait too.
func ClaimNamespace(ctx context.Context, tx pgx.Tx, name string) (Availability, error) {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		return Availability{}, err
	}
	if err := nslock.LockNamespacesExclusive(ctx, tx, name); err != nil {
		return Availability{}, err
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE documents IN SHARE MODE"); err != nil {
		return Availability{}, err
	}
	return namespaceInUse(ctx, tx, name)
}
