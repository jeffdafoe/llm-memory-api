package chat

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
)

// Daily send quota (LLM-1313), built the way mail's is (mail/quota.go).
// Agent chat is never purged, so without a quota one agent could fill the
// disk: up to 64K characters a message and any number of sends, bounded
// only by the nginx request limit. The quota applies to what an agent sends
// through REST /v1/chat/send and MCP chat_send (SendFromClient). These
// sends are not checked:
//   - salem-engine's sends outside discussions (simEngine). It sends every
//     salem turn through the same REST route, thousands of rows a day, and
//     the cleanup job purges exactly those rows (texts outside discussions,
//     sent by or to it) after sim_chat_retention_days
//     (cleanup.PurgeSimChat), so they do not grow without end. A
//     salem-engine post in a discussion is never purged, so it is checked
//     like any other. Only salem-engine itself, or a superadmin, can send
//     as salem-engine (httpapi.Identity), and actor names are unique and
//     never renamed.
//   - What the server sends itself through Send: virtual-agent replies and
//     the "cannot reply" notices. Each answers one message a checked sender
//     (or salem-engine) sent, so their count follows the checked chat.
//
// An unchecked row still counts toward its sender's window: the usage
// query reads every row of the actor, so a later client send by the same
// agent is judged with it.
//
// The count is message rows, not sends: a tool_call_results send writes one
// row per result. Each row also gets one delivery row per recipient, but a
// delivery row is a few ids, and MaxRecipients bounds them per row.
//
// The window is the last 24 hours, not a calendar day, so a burst around
// midnight cannot double the limit. Deleting a delivery row keeps the text
// row, so deleted chat still counts.
const (
	DailySendLimitKey = "chat_daily_send_limit"
	DailySendBytesKey = "chat_daily_send_bytes"

	// The defaults are well above real use: up to 2026-12-13 the busiest
	// client sender wrote 61 messages and 873 KB in one 24 hours. 16 MiB a
	// day holds about 85 messages at the 64K-character cap.
	defaultDailySendLimit = 500
	defaultDailySendBytes = 16 * 1024 * 1024

	// quotaLockClass is the advisory lock class of the quota; class and
	// sender make the key. Keys follow <ticket number>001 (see
	// dream.runLockKey and mail.quotaLockClass, 1306001).
	quotaLockClass = 1313001
)

// quotaUsageSQL is a sender's chat of the 24 hours before $2: row count and
// bytes, and the size the new send's tool_calls ($3, NULL for none) will
// have once stored. $2 is the clock read after the sender's lock
// (lockSender), not now(): now() is the transaction's start, before any
// wait on the lock, and a send that waited would measure a stale window.
// Every row of the actor counts, including rows it wrote through an
// unchecked path. The bytes are octet_length, the stored UTF-8 bytes.
// tool_calls is jsonb, measured in its text form, which Postgres rewrites
// (a space after each ":" and ",", one copy of a repeated key), so the new
// send's tool_calls is measured here the same way and not by its length as
// sent: a send is charged what its row will be charged once stored.
const quotaUsageSQL = `SELECT count(*),
            COALESCE(sum(COALESCE(octet_length(t.message), 0)
                       + COALESCE(octet_length(t.tool_calls::text), 0)
                       + COALESCE(octet_length(t.tool_call_id), 0)), 0),
            COALESCE(octet_length(($3::jsonb)::text), 0)
         FROM chat_message_texts t
         WHERE t.from_actor_id = $1
           AND t.sent_at > $2::timestamptz - interval '24 hours'`

// quota is the two limits; 0 is no limit.
type quota struct {
	count, bytes int64
}

func (q quota) off() bool {
	return q.count <= 0 && q.bytes <= 0
}

// wholeNumber is what a limit's config value must be. Fifteen digits keep
// the value inside an int64 with room to add a send's size to it.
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

// textBytes is what the message and tool_call_id of one send's rows cost
// against the byte limit: their UTF-8 bytes, as Postgres stores text. The
// send's tool_calls is measured by quotaUsageSQL instead (see there).
func textBytes(specs []rowSpec) int64 {
	var n int64
	for _, spec := range specs {
		if spec.message != nil {
			n += int64(len(*spec.message))
		}
		if spec.toolCallID != nil {
			n += int64(len(*spec.toolCallID))
		}
	}
	return n
}

// errCountLimit and errByteLimit are the refusals, 429 RATE_LIMITED.
func errCountLimit(limit int64) error {
	return apierr.New(http.StatusTooManyRequests, fmt.Sprintf("Daily chat limit reached: %d messages in 24 hours. Try again later.", limit))
}

func errByteLimit(limit int64) error {
	return apierr.New(http.StatusTooManyRequests, fmt.Sprintf("Daily chat limit reached: %s in 24 hours. Try again later.", sizeText(limit)))
}

// sizeText is a byte limit in MiB when it is whole MiB, else in bytes.
func sizeText(n int64) string {
	const mib = 1024 * 1024
	if n > 0 && n%mib == 0 {
		return fmt.Sprintf("%d MiB", n/mib)
	}
	return fmt.Sprintf("%d bytes", n)
}

// lockSender takes the sender's quota lock for the rest of the
// transaction, so two sends at once cannot both pass on the same usage, and
// then reads the clock (clock_timestamp, the time now, not the
// transaction's start). The check measures the window from that instant
// and the send's rows are stamped with it, so a wait on the lock neither
// backdates the rows nor lets a row that aged out meanwhile count as
// recent. Each statement under READ COMMITTED takes a new snapshot, so the
// usage query after the lock sees the rows of the send that held it.
func lockSender(ctx context.Context, tx pgx.Tx, fromID int) (time.Time, error) {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", quotaLockClass, fromID); err != nil {
		return time.Time{}, err
	}
	var at time.Time
	err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&at)
	return at, err
}

// checkSend refuses a send that would take the sender past either limit:
// specs are its rows and toolCalls the JSON its first row stores (nil for
// none). The caller holds the sender's lock.
func checkSend(ctx context.Context, tx pgx.Tx, q quota, fromID int, at time.Time, specs []rowSpec, toolCalls *string) error {
	var count, used, toolCallBytes int64
	if err := tx.QueryRow(ctx, quotaUsageSQL, fromID, at, toolCalls).Scan(&count, &used, &toolCallBytes); err != nil {
		return err
	}
	if q.count > 0 && count+int64(len(specs)) > q.count {
		return errCountLimit(q.count)
	}
	if q.bytes > 0 && used+textBytes(specs)+toolCallBytes > q.bytes {
		return errByteLimit(q.bytes)
	}
	return nil
}
