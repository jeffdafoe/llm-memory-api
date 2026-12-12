package cleanup

import (
	"context"
	"errors"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// Mail retention (LLM-1306). Mail was never deleted, so stored mail grew
// without bound. Two rules, each on its own key, both counted from sent_at:
//   - mail_retention_days: read (acked) mail and mail its sender unsent.
//   - mail_unread_retention_days: mail still unread. It is kept longer, for
//     an agent that is away, but not forever: an agent could otherwise mail
//     itself every day and never read it.
//
// Attachments go with their mail (mail_attachment ON DELETE CASCADE). A kept
// reply to a deleted mail loses its in_reply_to link (ON DELETE SET NULL,
// LLM-1306 migration). Nothing reads old mail back except mail_history,
// mail_sent and the admin views, which then list less.

// mailPurgeBatch is the mails one purge statement deletes. A mail can carry
// 3 MiB of images, so batches are smaller than the error logs'.
const mailPurgeBatch = 500

// mailRules are the two purges: the key that sets the age and the rows it
// applies to. The conditions are constants, never input.
var mailRules = []struct{ key, result, where string }{
	{"mail_retention_days", "read", "(acked_at IS NOT NULL OR deleted_at IS NOT NULL)"},
	{"mail_unread_retention_days", "unread", "acked_at IS NULL AND deleted_at IS NULL"},
}

// mailPurgeSQL is one batch of a rule. The rule's condition is in both
// the batch query and the DELETE: a row an ack or unsend changes while the
// DELETE waits for it is re-checked on its new version (Postgres re-runs a
// waiting UPDATE or DELETE's own WHERE on the updated row), so a mail that
// no longer fits the rule stays. SKIP LOCKED leaves a row a request holds
// for the next run instead of waiting on it.
func mailPurgeSQL(where string) string {
	return `DELETE FROM mail WHERE id IN (
                 SELECT id FROM mail
                 WHERE ` + where + `
                   AND sent_at < NOW() - INTERVAL '1 day' * $1
                 LIMIT $2
                 FOR UPDATE SKIP LOCKED)
               AND ` + where + `
               AND sent_at < NOW() - INTERVAL '1 day' * $1`
}

// PurgeMail hard-deletes mail past its retention age, in batches. A rule
// whose key is 0 or less is off. The two rules run on their own: a
// malformed key or a failed batch in one does not stop the other, and the
// errors are returned together. Each batch is its own statement, so a
// failure keeps what earlier batches deleted; the next run deletes the
// rest. It returns the result object and the total mails deleted.
func (j *Job) PurgeMail(ctx context.Context) (logger.Fields, int64, error) {
	result := logger.Fields{}
	var total int64
	var errs []error
	for _, rule := range mailRules {
		purged, days, on, err := j.purgeMailRule(ctx, rule.key, rule.where)
		if err != nil {
			if purged > 0 {
				// Earlier batches are already committed. Pass logs only
				// the error, so say here what was deleted before it.
				j.log("mail-partial", logger.Fields{{Key: rule.result, Value: purged}, {Key: "failedRule", Value: rule.key}})
			}
			total += purged
			errs = append(errs, err)
			continue
		}
		if !on {
			continue
		}
		result = append(result,
			logger.Field{Key: rule.result, Value: purged},
			logger.Field{Key: rule.key, Value: jsNumber(days)})
		total += purged
	}
	// A rule that worked is logged also when the other failed: Pass logs
	// only the error.
	if len(result) > 0 && total > 0 {
		j.log("mail-purged", result)
	}
	if len(errs) > 0 {
		return nil, total, errors.Join(errs...)
	}
	return result, total, nil
}

// purgeMailRule runs one rule's batches until a batch deletes fewer than
// mailPurgeBatch. purged counts what it deleted, also when it then fails.
func (j *Job) purgeMailRule(ctx context.Context, key, where string) (purged int64, days float64, on bool, err error) {
	days, on, err = j.retentionDays(key)
	if err != nil || !on {
		return 0, days, on, err
	}
	sql := mailPurgeSQL(where)
	for {
		tag, err := j.DB.Exec(ctx, sql, jsutil.Num(days), mailPurgeBatch)
		if err != nil {
			return purged, days, on, err
		}
		purged += tag.RowsAffected()
		if tag.RowsAffected() < mailPurgeBatch {
			return purged, days, on, nil
		}
	}
}
