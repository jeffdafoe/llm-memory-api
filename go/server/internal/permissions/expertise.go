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

// CheckExpertiseChange refuses, with a 403, an expertise update that adds
// a reserved tag, unless the caller is a superadmin. A reserved tag the
// target already carries may stay: the admin dashboard and the agent tools
// send the whole list, so an owner who edits another tag keeps it. admin
// may be nil (a test that wires none), which is never a superadmin.
func CheckExpertiseChange(ctx context.Context, conn db.DB, admin *Admin, callerID, targetID int, next []string) error {
	var reserved []string
	for _, tag := range next {
		if IsReservedExpertise(tag) {
			reserved = append(reserved, tag)
		}
	}
	if len(reserved) == 0 {
		return nil
	}

	// The expertise column is jsonb; read as text it is the JSON array.
	var raw *string
	err := conn.QueryRow(ctx, "SELECT expertise::text FROM actors WHERE id = $1", targetID).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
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
	for _, tag := range reserved {
		if !held[tag] {
			added = tag
			break
		}
	}
	if added == "" {
		return nil
	}
	if admin != nil {
		super, err := admin.IsSuperadmin(ctx, callerID)
		if err != nil {
			return err
		}
		if super {
			return nil
		}
	}
	return apierr.New(http.StatusForbidden,
		`Only a superadmin may set the expertise tag "`+added+`": `+ReservedExpertisePrefix+`* tags choose the agents that write every account's dreams`)
}
