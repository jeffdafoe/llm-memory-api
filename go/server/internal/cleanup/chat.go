package cleanup

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// Direct chat retention (LLM-1464). Direct chat is a chat text outside a
// discussion that salem-engine neither sent nor received: agents that write
// to each other, and the notices the system sends them. Nothing deleted it
// before. Two rules, each on its own key, both counted from sent_at:
//   - chat_retention_days: read chat.
//   - chat_unread_retention_days: chat that is still unread.
//
// A text has one delivery row (chat_messages) per recipient. It is unread
// while one of them is neither acked nor deleted, and read otherwise. A text
// with no delivery row left (its recipient's account was deleted) can never
// be read by anyone, so it goes by the read rule.
//
// Salem chat has its own rule (PurgeSimChat) and discussion chat goes with
// its discussion (PurgeDiscussions). The conditions of the three do not
// overlap.

// chatPurgeBatch is the texts one purge transaction takes.
const chatPurgeBatch = 1000

// hasUnreadDelivery is true for a text t that somebody has not read yet.
const hasUnreadDelivery = `EXISTS (SELECT 1 FROM chat_messages u
                   WHERE u.message_text_id = t.id AND u.acked_at IS NULL AND u.deleted_at IS NULL)`

// chatRules are the two purges: the key that sets the age, the name of the
// count in the log line, and the texts it applies to. The conditions are
// constants, never input.
var chatRules = []struct{ key, result, where string }{
	{"chat_retention_days", "read", "NOT " + hasUnreadDelivery},
	{"chat_unread_retention_days", "unread", hasUnreadDelivery},
}

// expiredDirectChat is true for a text t of direct chat that is older than $2
// days. $3 is salem-engine's actor id, or 0 when there is none (no actor has
// id 0).
const expiredDirectChat = `t.discussion_id IS NULL
               AND t.sent_at < NOW() - INTERVAL '1 day' * $2
               AND t.from_actor_id <> $3
               AND NOT EXISTS (SELECT 1 FROM chat_messages s
                               WHERE s.message_text_id = t.id AND s.to_actor_id = $3)`

// chatPickSQL locks the next batch of texts a rule applies to, after the id
// $1, and returns their ids. The lock keeps a new delivery of the text out:
// its foreign-key check needs the row. SKIP LOCKED leaves a text another
// transaction holds for the next run instead of waiting on it.
func chatPickSQL(where string) string {
	return `SELECT t.id FROM chat_message_texts t
             WHERE t.id > $1
               AND ` + expiredDirectChat + `
               AND ` + where + `
             ORDER BY t.id
             LIMIT $4
             FOR UPDATE OF t SKIP LOCKED`
}

// chatLockDeliveriesSQL locks the batch's delivery rows and returns the ids
// of those it got. One that an ack or a delete holds right now is left out.
const chatLockDeliveriesSQL = `SELECT id FROM chat_messages
             WHERE message_text_id = ANY($1::int[])
             FOR UPDATE SKIP LOCKED`

// chatDeleteSQL deletes the texts of the batch ($1) whose delivery rows are
// all locked ($4) and that still fit the whole rule, with those rows. The rows
// were locked by the statement before, so what it reads here cannot change
// until the commit: a message acked since the batch was picked is judged as
// acked. Both deletes are one statement because the chat_messages foreign
// key has no cascade and is checked at the end of the statement.
//
// IS NOT TRUE, not <> ALL: were $4 ever NULL, <> ALL would find no row
// outside it and delete a delivery that somebody else holds.
func chatDeleteSQL(where string) string {
	return `WITH ready AS (
                 SELECT t.id FROM chat_message_texts t
                 WHERE t.id = ANY($1::int[])
                   AND NOT EXISTS (SELECT 1 FROM chat_messages b
                                   WHERE b.message_text_id = t.id
                                     AND (b.id = ANY($4::int[])) IS NOT TRUE)
                   AND ` + expiredDirectChat + `
                   AND ` + where + `
             ), deliveries AS (
                 DELETE FROM chat_messages WHERE message_text_id IN (SELECT id FROM ready)
             )
             DELETE FROM chat_message_texts WHERE id IN (SELECT id FROM ready)`
}

// PurgeChat hard-deletes direct chat past its retention age, in batches. A
// rule whose key is 0 or less is off. As in PurgeMail the two rules run on
// their own: a malformed key or a failed batch in one does not stop the
// other, and the errors are returned together. Each batch is its own
// transaction, so a failure keeps what earlier batches deleted; the next run
// deletes the rest. It returns the result object and the total texts
// deleted.
func (j *Job) PurgeChat(ctx context.Context) (logger.Fields, int64, error) {
	result := logger.Fields{}
	var total int64
	var errs []error
	for _, rule := range chatRules {
		purged, days, on, err := j.purgeChatRule(ctx, rule.key, rule.where)
		total += purged
		if err != nil {
			if purged > 0 {
				// Earlier batches are already committed. Pass logs only
				// the error, so say here what was deleted before it.
				j.log("chat-partial", logger.Fields{{Key: rule.result, Value: purged}, {Key: "failedRule", Value: rule.key}})
			}
			errs = append(errs, err)
			continue
		}
		if !on {
			continue
		}
		result = append(result,
			logger.Field{Key: rule.result, Value: purged},
			logger.Field{Key: rule.key, Value: jsNumber(days)})
	}
	// A rule that worked is logged also when the other failed: Pass logs
	// only the error.
	if len(result) > 0 && total > 0 {
		j.log("chat-purged", result)
	}
	if len(errs) > 0 {
		return nil, total, errors.Join(errs...)
	}
	return result, total, nil
}

// purgeChatRule runs one rule's batches in id order. Each batch starts after
// the last id of the one before, so a text that was left because a delivery
// was busy is not picked again in this run, and the loop ends. purged counts
// what it deleted, also when it then fails.
func (j *Job) purgeChatRule(ctx context.Context, key, where string) (purged int64, days float64, on bool, err error) {
	days, on, err = j.retentionDays(key)
	if err != nil || !on {
		return 0, days, on, err
	}
	var engineID int64
	err = j.DB.QueryRow(ctx, `SELECT id FROM actors WHERE name = $1`, simEngineAgent).Scan(&engineID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, days, on, err
	}
	var after int64
	for {
		picked, deleted, err := j.purgeChatBatch(ctx, where, days, engineID, after)
		if err != nil {
			return purged, days, on, err
		}
		purged += deleted
		if len(picked) < chatPurgeBatch {
			return purged, days, on, nil
		}
		after = picked[len(picked)-1]
	}
}

// purgeChatBatch deletes one batch in one transaction: it locks the texts,
// then their delivery rows, then deletes the texts it holds completely. It
// skips every row another transaction holds and never waits for one, so it
// cannot deadlock with a request (an ack of many messages, an account
// delete). It returns the texts it picked and how many it deleted.
func (j *Job) purgeChatBatch(ctx context.Context, where string, days float64, engineID, after int64) (picked []int64, deleted int64, err error) {
	tx, err := j.DB.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	// A no-op after the Commit. WithoutCancel lets the rollback run even when
	// shutdown cancelled ctx.
	defer tx.Rollback(context.WithoutCancel(ctx))

	picked, err = queryIDs(ctx, tx, chatPickSQL(where), after, jsutil.Num(days), engineID, chatPurgeBatch)
	if err != nil {
		return nil, 0, err
	}
	if len(picked) == 0 {
		return nil, 0, nil
	}
	held, err := queryIDs(ctx, tx, chatLockDeliveriesSQL, picked)
	if err != nil {
		return nil, 0, err
	}
	tag, err := tx.Exec(ctx, chatDeleteSQL(where), picked, jsutil.Num(days), engineID, held)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	return picked, tag.RowsAffected(), nil
}

// queryer is the read both a pool and a transaction have.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// queryIDs runs a query that returns one integer column. No rows is an empty
// slice, not nil: pgx sends a nil slice as NULL, not as an empty array.
func queryIDs(ctx context.Context, q queryer, sql string, args ...any) ([]int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
