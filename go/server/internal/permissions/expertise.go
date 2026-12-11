package permissions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
)

// ReservedExpertisePrefix starts the expertise tags the dream job finds
// its writers by (dream-companion, dream-sim-people, ...). The agent that
// carries one reads every dreaming account's logs and writes their soul
// and people notes, so the tags are not self-service (LLM-1286).
const ReservedExpertisePrefix = "dream-"

// IsReservedExpertise reports whether a cleaned (trimmed, lower-case)
// expertise tag is reserved.
func IsReservedExpertise(tag string) bool {
	return strings.HasPrefix(tag, ReservedExpertisePrefix)
}

// HasReservedExpertise reports whether any of the cleaned tags is
// reserved. An update without one needs no check and is written as
// before; one with any goes through SaveReservedExpertise.
func HasReservedExpertise(tags []string) bool {
	for _, tag := range tags {
		if IsReservedExpertise(tag) {
			return true
		}
	}
	return false
}

// SaveReservedExpertise writes an expertise list that holds a reserved
// tag (stored is tags as the JSON the column takes). A reserved tag the
// target does not already hold may only be added by a superadmin; any
// other caller gets a 403 and nothing is written. A reserved tag the
// target already holds may stay: the admin dashboard and the agent tools
// send the whole list, so an owner who edits another tag keeps it. admin
// may be nil (a test that wires none), which is never a superadmin. found
// is false when no actor has targetID.
//
// The check and the write share one transaction holding the actor's row
// lock (SELECT ... FOR UPDATE), so an edit checked before a superadmin
// removed a tag cannot commit afterwards and put it back: it waits for
// the removal and then reads the list without the tag. Whether the caller
// is a superadmin is read before the transaction: that lookup goes
// through admin's own pool, and a transaction waiting on a second
// connection while it holds one can use up the pool under load.
func SaveReservedExpertise(ctx context.Context, conn db.DB, admin *Admin, callerID, targetID int, tags []string, stored string) (found bool, err error) {
	super := false
	if admin != nil {
		if super, err = admin.IsSuperadmin(ctx, callerID); err != nil {
			return false, err
		}
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return false, err
	}
	// Rollback after Commit does nothing; on any early return it ends the
	// transaction and frees the row lock.
	defer tx.Rollback(ctx)

	// The expertise column is jsonb; read as text it is the JSON array.
	var raw *string
	err = tx.QueryRow(ctx, "SELECT expertise::text FROM actors WHERE id = $1 FOR UPDATE", targetID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	held := map[string]bool{}
	if raw != nil {
		var current []any
		// A value that is not an array of strings holds no reserved tag.
		if json.Unmarshal([]byte(*raw), &current) == nil {
			for _, v := range current {
				if s, ok := v.(string); ok {
					held[s] = true
				}
			}
		}
	}
	added := ""
	for _, tag := range tags {
		if IsReservedExpertise(tag) && !held[tag] {
			added = tag
			break
		}
	}
	if added != "" && !super {
		return true, apierr.New(http.StatusForbidden,
			`Only a superadmin may set the expertise tag "`+added+`": `+ReservedExpertisePrefix+`* tags choose the agents that write every account's dreams`)
	}
	if _, err := tx.Exec(ctx, "UPDATE actors SET expertise = $1 WHERE id = $2", stored, targetID); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
