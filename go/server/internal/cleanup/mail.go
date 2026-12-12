package cleanup

import (
	"context"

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

// PurgeMail hard-deletes mail past its retention age, in batches. A rule
// whose key is 0 or less is off. Each batch is its own statement, so a
// failure keeps what earlier batches deleted; the next run deletes the
// rest. It returns the result object and the total mails deleted.
func (j *Job) PurgeMail(ctx context.Context) (logger.Fields, int64, error) {
	result := logger.Fields{}
	var total int64
	for _, rule := range mailRules {
		days, on, err := j.retentionDays(rule.key)
		if err != nil {
			return nil, 0, err
		}
		if !on {
			continue
		}
		sql := `DELETE FROM mail WHERE id IN (
                 SELECT id FROM mail
                 WHERE ` + rule.where + `
                   AND sent_at < NOW() - INTERVAL '1 day' * $1
                 LIMIT $2)`
		var purged int64
		for {
			tag, err := j.DB.Exec(ctx, sql, jsutil.Num(days), mailPurgeBatch)
			if err != nil {
				// Earlier batches are already committed. Pass logs only the
				// error, so say here what was deleted before it.
				partial := append(result, logger.Field{Key: rule.result, Value: purged})
				j.log("mail-partial", append(partial, logger.Field{Key: "failedRule", Value: rule.key}))
				return nil, 0, err
			}
			purged += tag.RowsAffected()
			if tag.RowsAffected() < mailPurgeBatch {
				break
			}
		}
		result = append(result,
			logger.Field{Key: rule.result, Value: purged},
			logger.Field{Key: rule.key, Value: jsNumber(days)})
		total += purged
	}
	if total > 0 {
		j.log("mail-purged", result)
	}
	return result, total, nil
}
