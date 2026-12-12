package mail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
)

// Daily send quota (LLM-1306). Mail is stored until the cleanup job's
// retention purge, so without a quota one agent could fill the disk: about
// 4 MiB a send (body, subject, images) and any number of sends. The quota
// applies to what an agent sends through REST /v1/mail/send and MCP
// mail_send (SendFromAgent) and to its edits. Mail the system and the
// virtual agents send (Send, SendWithAttachments) is not counted: it only
// answers other mail, which is counted.
//
// The window is the last 24 hours, not a calendar day, so a burst around
// midnight cannot double the limit. Mail the sender has since unsent still
// counts: an unsend keeps the row, so send and unsend would otherwise store
// without limit.
const (
	DailySendLimitKey = "mail_daily_send_limit"
	DailySendBytesKey = "mail_daily_send_bytes"

	// The defaults are about three times the busiest real 24 hours up to
	// 2026-12-11: code_review sent 104 mails, home 16 MB of art reviews.
	defaultDailySendLimit = 300
	defaultDailySendBytes = 48 * 1024 * 1024

	// quotaLockClass is the advisory lock class of the quota; class and
	// sender make the key. Keys follow <ticket number>001 (see
	// dream.runLockKey).
	quotaLockClass = 1306001
)

// quotaUsageSQL is a sender's mail of the last 24 hours: count and bytes.
// $2 is a mail to leave out (an edit counts its own mail separately), or
// NULL. Bytes are octet_length, the stored UTF-8 bytes, plus the decoded
// size of each attachment.
const quotaUsageSQL = `SELECT count(*),
            COALESCE(sum(octet_length(m.subject) + octet_length(m.body) + COALESCE(a.bytes, 0)), 0)
         FROM mail m
         LEFT JOIN LATERAL (SELECT sum(size_bytes) AS bytes FROM mail_attachment WHERE mail_id = m.id) a ON true
         WHERE m.from_actor_id = $1
           AND m.sent_at > now() - interval '24 hours'
           AND ($2::uuid IS NULL OR m.id <> $2::uuid)`

// quota is the two limits; 0 is no limit.
type quota struct {
	count, bytes int64
}

func (q quota) off() bool {
	return q.count <= 0 && q.bytes <= 0
}

var wholeNumber = regexp.MustCompile(`^-?[0-9]{1,15}$`)

// quotaLimits reads the two keys. 0 or less turns a limit off; a missing,
// blank or malformed value uses the default, so a typo never turns the
// quota off. A Service built without Config (tools, tests) uses the
// defaults.
func (s *Service) quotaLimits() quota {
	return quota{
		count: s.limitValue(DailySendLimitKey, defaultDailySendLimit),
		bytes: s.limitValue(DailySendBytesKey, defaultDailySendBytes),
	}
}

func (s *Service) limitValue(key string, fallback int64) int64 {
	if s.Config == nil {
		return fallback
	}
	raw, _ := s.Config.Lookup(key)
	text := strings.TrimSpace(raw)
	if !wholeNumber.MatchString(text) {
		return fallback
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

// mailBytes is what one message costs against the byte limit.
func mailBytes(subject, body string, attachments []Attachment) int64 {
	n := int64(len(subject) + len(body))
	for _, a := range attachments {
		n += int64(len(a.Data))
	}
	return n
}

// errCountLimit and errByteLimit are the refusals, 429 RATE_LIMITED.
func errCountLimit(limit int64) error {
	return apierr.New(http.StatusTooManyRequests, fmt.Sprintf("Daily mail limit reached: %d messages in 24 hours. Try again later.", limit))
}

func errByteLimit(limit int64) error {
	return apierr.New(http.StatusTooManyRequests, fmt.Sprintf("Daily mail limit reached: %s in 24 hours. Try again later.", sizeText(limit)))
}

// errEditOld refuses growing a mail sent more than 24 hours ago: its bytes
// are no longer in the window, so growing it would store bytes the quota
// never counts.
var errEditOld = apierr.New(http.StatusTooManyRequests, "Daily mail limit: a mail sent more than 24 hours ago cannot be made longer.")

// sizeText is a byte limit in MiB when it is whole MiB, else in bytes.
func sizeText(n int64) string {
	const mib = 1024 * 1024
	if n > 0 && n%mib == 0 {
		return fmt.Sprintf("%d MiB", n/mib)
	}
	return fmt.Sprintf("%d bytes", n)
}

// lockSender takes the sender's quota lock for the rest of the
// transaction, so two sends at once cannot both pass on the same usage.
func lockSender(ctx context.Context, tx pgx.Tx, fromID int) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", quotaLockClass, fromID)
	return err
}

// usage is the sender's count and bytes in the window, leaving out the mail
// except ("" = none).
func usage(ctx context.Context, tx pgx.Tx, fromID int, except string) (count, bytes int64, err error) {
	var exceptArg any
	if except != "" {
		exceptArg = except
	}
	err = tx.QueryRow(ctx, quotaUsageSQL, fromID, exceptArg).Scan(&count, &bytes)
	return count, bytes, err
}

// checkSend refuses a send of size bytes that would take the sender past
// either limit. The caller holds the sender's lock.
func checkSend(ctx context.Context, tx pgx.Tx, q quota, fromID int, size int64) error {
	count, used, err := usage(ctx, tx, fromID, "")
	if err != nil {
		return err
	}
	if q.count > 0 && count+1 > q.count {
		return errCountLimit(q.count)
	}
	if q.bytes > 0 && used+size > q.bytes {
		return errByteLimit(q.bytes)
	}
	return nil
}

// checkEdit refuses an edit that would grow the mail past the byte limit.
// A mail can be edited until it is read, so without this an agent could
// send small mails and then grow each to the 1 MiB body cap. Shrinking or
// keeping the size is always allowed. The caller holds the sender's lock;
// the mail row is locked here, so the size read is the size replaced.
// subject or body "" leaves that field as it is.
func checkEdit(ctx context.Context, tx pgx.Tx, q quota, fromID int, id, subject, body string) error {
	if q.bytes <= 0 {
		return nil
	}
	var oldSubject, oldBody, attached int64
	var recent bool
	err := tx.QueryRow(ctx, `SELECT octet_length(m.subject), octet_length(m.body),
            COALESCE((SELECT sum(size_bytes) FROM mail_attachment WHERE mail_id = m.id), 0),
            m.sent_at > now() - interval '24 hours'
         FROM mail m
         WHERE m.id = $1 AND m.from_actor_id = $2 AND m.acked_at IS NULL AND m.deleted_at IS NULL
         FOR UPDATE`, id, fromID).Scan(&oldSubject, &oldBody, &attached, &recent)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	newSubject, newBody := oldSubject, oldBody
	if subject != "" {
		newSubject = int64(len(subject))
	}
	if body != "" {
		newBody = int64(len(body))
	}
	if newSubject+newBody <= oldSubject+oldBody {
		return nil
	}
	if !recent {
		return errEditOld
	}
	_, used, err := usage(ctx, tx, fromID, id)
	if err != nil {
		return err
	}
	if used+newSubject+newBody+attached > q.bytes {
		return errByteLimit(q.bytes)
	}
	return nil
}
