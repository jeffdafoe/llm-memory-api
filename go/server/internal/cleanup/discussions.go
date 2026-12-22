package cleanup

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// Discussion retention (LLM-1464). A closed discussion (concluded, cancelled
// or timed_out) is deleted discussion_retention_days after it closed, with
// its ballots, votes, participants and chat. One that is waiting or active
// is never deleted, however old it is.
//
// concluded_at is when it closed. A timeout does not set it, and an old
// cancelled row can lack it too: for those the date is the deadline that
// passed, timeout_at. That is only right for one that closed near its
// deadline, because a waiting discussion is timed out when somebody next
// looks at it, which can be much later (LLM-1469 is to set concluded_at
// there). A closed discussion with neither date stays: nothing says when it
// closed.

// expiredDiscussion is true for a discussions row that closed more than $1
// days ago.
const expiredDiscussion = `status IN ('concluded', 'cancelled', 'timed_out')
               AND COALESCE(concluded_at, timeout_at) < NOW() - INTERVAL '1 day' * $1`

const expiredDiscussionsSQL = `SELECT id FROM discussions WHERE ` + expiredDiscussion + ` ORDER BY id`

// discussionLockSQL locks one discussion and checks it again, on the row as
// it is now: one that opened again since the list was read stays. The lock
// also keeps new participants, votes and messages out, because their
// foreign-key check needs the row. SKIP LOCKED gives no row, instead of a
// wait, while another transaction holds it.
const discussionLockSQL = `SELECT id FROM discussions
             WHERE id = $2 AND ` + expiredDiscussion + `
             FOR UPDATE SKIP LOCKED`

// discussionChildLocks lock every row that points at the discussion, before
// anything is deleted. NOWAIT is an error (55P03) instead of a wait when
// another transaction holds one of them. The locked votes and texts keep out
// a late ballot and a late delivery.
var discussionChildLocks = []string{
	`SELECT id FROM discussion_votes WHERE discussion_id = $1 FOR UPDATE NOWAIT`,
	`SELECT vote_id FROM discussion_ballots
             WHERE vote_id IN (SELECT id FROM discussion_votes WHERE discussion_id = $1) FOR UPDATE NOWAIT`,
	`SELECT actor_id FROM discussion_participants WHERE discussion_id = $1 FOR UPDATE NOWAIT`,
	`SELECT id FROM chat_message_texts WHERE discussion_id = $1 FOR UPDATE NOWAIT`,
	`SELECT id FROM chat_messages
             WHERE message_text_id IN (SELECT id FROM chat_message_texts WHERE discussion_id = $1) FOR UPDATE NOWAIT`,
}

const discussionTextsDeleteSQL = `DELETE FROM chat_message_texts WHERE discussion_id = $1`

// discussionDeletes delete the discussion. No foreign key cascades, so the
// rows that point at another go before it (the order of
// admin.actorDeleteSteps).
var discussionDeletes = []string{
	`DELETE FROM discussion_ballots WHERE vote_id IN (SELECT id FROM discussion_votes WHERE discussion_id = $1)`,
	`DELETE FROM discussion_votes WHERE discussion_id = $1`,
	`DELETE FROM discussion_participants WHERE discussion_id = $1`,
	`DELETE FROM chat_messages WHERE message_text_id IN (SELECT id FROM chat_message_texts WHERE discussion_id = $1)`,
	discussionTextsDeleteSQL,
	`DELETE FROM discussions WHERE id = $1`,
}

// lockNotAvailable is Postgres's error code for a row NOWAIT could not lock.
const lockNotAvailable = "55P03"

// PurgeDiscussions hard-deletes the discussions that closed more than
// discussion_retention_days ago (0 or less is off). Each one is its own
// transaction, so it goes completely or not at all. One that fails is logged
// and does not stop the others; the next run tries it again. It returns the
// result object and the number of discussions deleted.
func (j *Job) PurgeDiscussions(ctx context.Context) (logger.Fields, int64, error) {
	const key = "discussion_retention_days"
	days, on, err := j.retentionDays(key)
	if err != nil {
		return nil, 0, err
	}
	if !on {
		return logger.Fields{{Key: "purged", Value: 0}}, 0, nil
	}
	ids, err := queryIDs(ctx, j.DB, expiredDiscussionsSQL, jsutil.Num(days))
	if err != nil {
		return nil, 0, err
	}

	var purged, messages, skipped, failed int64
	var firstErr error
	for _, id := range ids {
		texts, deleted, err := j.purgeDiscussion(ctx, id, days)
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("discussion %d: %w", id, err)
			}
			// Shutdown cancelled the pass: stop, rather than log a failure
			// for every discussion left.
			if ctx.Err() != nil {
				break
			}
			j.log("discussion-purge-error", logger.Fields{{Key: "discussion_id", Value: id}, {Key: "error", Value: message(err)}})
			continue
		}
		if !deleted {
			skipped++
			continue
		}
		purged++
		messages += texts
	}

	result := logger.Fields{
		{Key: "purged", Value: purged},
		{Key: "messages", Value: messages},
		{Key: "skipped", Value: skipped},
		{Key: "failed", Value: failed},
		{Key: "retentionDays", Value: jsNumber(days)},
	}
	// Logged also when one failed: Pass then logs only the error.
	if purged > 0 || skipped > 0 {
		j.log("discussions-purged", result)
	}
	if firstErr != nil {
		return nil, purged, firstErr
	}
	return result, purged, nil
}

// purgeDiscussion deletes one discussion and every row that points at it, in
// one transaction. It first takes all the row locks it needs and never waits
// for one, so it cannot deadlock with a request that locks the same rows in
// another order (an account delete, an ack of many messages). deleted is
// false when it left the discussion alone: it is no longer closed, it is
// already gone, or another transaction holds one of its rows. texts is the
// number of chat texts deleted.
func (j *Job) purgeDiscussion(ctx context.Context, id int64, days float64) (texts int64, deleted bool, err error) {
	tx, err := j.DB.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	err = tx.QueryRow(ctx, discussionLockSQL, jsutil.Num(days), id).Scan(new(int64))
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	for _, sql := range discussionChildLocks {
		if _, err := tx.Exec(ctx, sql, id); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == lockNotAvailable {
				return 0, false, nil
			}
			return 0, false, err
		}
	}
	for _, sql := range discussionDeletes {
		tag, err := tx.Exec(ctx, sql, id)
		if err != nil {
			return 0, false, err
		}
		if sql == discussionTextsDeleteSQL {
			texts = tag.RowsAffected()
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, err
	}
	return texts, true, nil
}
