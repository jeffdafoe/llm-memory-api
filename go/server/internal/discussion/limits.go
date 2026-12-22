package discussion

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsonutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// The most a discussion's texts may hold (LLM-1454), in UTF-16 units as
// chat.MaxMessageChars counts: an emoji is two. A longer text is refused when
// it is written; rows stored before the limit stay as they are. When the
// limits were set (2026-12) the longest stored texts were 450, 1175 and 544.
const (
	// MaxTopicChars: a topic is a title, repeated in every list and in every
	// prompt of a virtual agent. Background belongs in the context.
	MaxTopicChars = 1000
	// MaxQuestionChars is larger because a question holds its numbered
	// options.
	MaxQuestionChars = 4000
	// MaxReasonChars: a longer argument belongs in a chat message.
	MaxReasonChars = 2000
)

// checkLength is the 400 for a text over max, nil for one within it. It
// takes the sanitized text, which is what is stored.
func checkLength(name, text string, max int) error {
	if jsutil.UTF16Len(text) > max {
		return apierr.New(http.StatusBadRequest, fmt.Sprintf("%s exceeds %d chars", name, max))
	}
	return nil
}

// CutReason shortens a ballot's reason to MaxReasonChars, ending a cut one
// with "…". It is for the server's own virtual agents, whose ballots do not go
// through VoteCast: refusing one would leave the vote waiting for a ballot
// that never comes.
func CutReason(reason string) string {
	if jsutil.UTF16Len(reason) <= MaxReasonChars {
		return reason
	}
	return jsutil.TruncateUTF16(reason, MaxReasonChars-1) + "…"
}

// The limits of an agent's own discussion list, the same as the admin list's.
// Each row carries its context, up to contextLimit characters.
const (
	maxListRows    = 500
	listByteBudget = 2 * 1024 * 1024
)

// listLimitSQL ends a list's statement. The one row past maxListRows tells a
// cut list from one of exactly maxListRows. The id decides between equal times,
// so that the same rows are left out each time.
var listLimitSQL = fmt.Sprintf(" ORDER BY d.created_at DESC, d.id DESC LIMIT %d", maxListRows+1)

// DiscussionList is the answer of a discussion list, newest first. Truncated
// is set when maxListRows or the byte budget left out discussions (the
// oldest); a full answer has no such key.
type DiscussionList struct {
	Discussions []Discussion `json:"discussions"`
	Truncated   bool         `json:"truncated,omitempty"`
}

// queryDiscussionList runs a list's statement (discussionColumns and the
// creator name) with listLimitSQL added, and keeps the rows that fit the
// limits. The size counted is the row's JSON. The first row is kept whatever
// its size (one stored before MaxTopicChars may be large), so that it cannot
// hide every discussion behind it.
//
// The rows arrive from Postgres one at a time, and a row is dropped before
// the next is read, so those over the budget are never in memory together.
func queryDiscussionList(ctx context.Context, conn db.DB, sql string, args ...any) (DiscussionList, error) {
	list := DiscussionList{Discussions: []Discussion{}}
	rows, err := conn.Query(ctx, sql+listLimitSQL, args...)
	if err != nil {
		return list, err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		if len(list.Discussions) == maxListRows {
			list.Truncated = true
			break
		}
		d, err := scanNamedDiscussion(rows)
		if err != nil {
			return list, err
		}
		text, err := jsonutil.Marshal(d)
		if err != nil {
			return list, err
		}
		size += len(text)
		if len(list.Discussions) > 0 && size > listByteBudget {
			list.Truncated = true
			break
		}
		list.Discussions = append(list.Discussions, d)
	}
	// Closed before Err, because after a cut it is Close that reads the rest
	// of the result, and an error can still arrive in it.
	rows.Close()
	return list, rows.Err()
}
