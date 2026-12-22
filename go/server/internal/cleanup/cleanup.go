// Package cleanup is the nightly maintenance job (Node's services/cleanup.js):
//
//  1. Decay cleanup soft-deletes notes whose search decay factor,
//     0.5 ^ (age_days / half_life), has fallen below cleanup_decay_threshold.
//     Age counts from the latest of created_at, updated_at and
//     last_accessed.
//  2. The virtual_agent_calls purge hard-deletes call-log rows older than
//     va_call_log_retention_days.
//  3. Conversation retention soft-deletes conversation notes older than
//     conversation_retention_days, then turns them into tombstones (content
//     emptied, metadata.purged_at set) a retention window later.
//  4. Sim chat retention hard-deletes salem chat older than
//     sim_chat_retention_days.
//  5. Access request retention hard-deletes the access requests and unused
//     invites of people who never registered (LLM-1024, GDPR storage
//     limitation): access_request_retention_days after an invite expired
//     unused or a request was decided, pending_access_request_retention_days
//     after a request nobody reviewed.
//  6. Error log retention hard-deletes error_log and system_errors rows
//     older than error_log_retention_days.
//  7. Mail retention hard-deletes read and unsent mail older than
//     mail_retention_days and unread mail older than
//     mail_unread_retention_days, with their attachments (LLM-1306, mail.go).
//  8. Direct chat retention hard-deletes read chat between agents older than
//     chat_retention_days and unread chat older than
//     chat_unread_retention_days (LLM-1464, chat.go).
//  9. Discussion retention hard-deletes closed discussions, with their chat
//     and votes, discussion_retention_days after they closed (LLM-1464,
//     discussions.go).
//
// The nine run in that order on cleanup_cron_schedule, each on its own, so
// one failing does not stop the others.
package cleanup

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/cron"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// Logger is the part of *logger.Logger the job uses.
type Logger interface {
	Log(subsystem, action string, details logger.Fields)
	LogError(subsystem, action string, opts logger.ErrorOpts)
	Errorf(format string, args ...any)
}

// Job runs the cleanup tasks.
type Job struct {
	DB     db.DB
	Config *config.Store
	Log    Logger
}

func (j *Job) log(action string, details logger.Fields) {
	j.Log.Log("cleanup", action, details)
}

// jsNumber is a float64 in a log line as JSON.stringify writes a number:
// JavaScript's text, and null for NaN and the infinities.
type jsNumber float64

func (n jsNumber) MarshalJSON() ([]byte, error) {
	x := float64(n)
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return []byte("null"), nil
	}
	return []byte(jsutil.NumberString(x)), nil
}

// message is the text Node logged for err: a Postgres error's own message,
// as node-postgres puts it in err.message, else Go's text.
func message(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Message
	}
	return err.Error()
}

// usageSQL is notes.usageSQL. Here it runs inside the transaction that
// retires the notes, after their chunk deletes, as the last row lock, so
// the counters cannot miss a retirement. A namespace with no row gets one
// at zero, not a negative one. The casts keep a byte credit past 2^31 - 1
// (a large retention stage) a bigint (see notes.usageSQL).
const usageSQL = `
        INSERT INTO namespace_usage (namespace, note_count, total_bytes, updated_at)
        VALUES ($1, GREATEST(0, $2::integer), GREATEST(0, $3::bigint), NOW())
        ON CONFLICT (namespace) DO UPDATE SET
            note_count = GREATEST(0, namespace_usage.note_count + $2),
            total_bytes = GREATEST(0, namespace_usage.total_bytes + $3),
            updated_at = NOW()
    `

const chunksSQL = `DELETE FROM memory_chunks WHERE namespace = $1 AND LOWER(source_file) = LOWER($2)`

// decayHalfLife reads one half-life the way Node's cleanup did: a negative
// value disables the rule; otherwise config.ParseNonNegativeFinite (blank
// and unparseable give the fallback, 0 stays 0). Search ranking reads a
// negative as the fallback; this path deletes, so it reads it as off.
func (j *Job) decayHalfLife(key string, fallback float64) (float64, error) {
	raw, err := j.Config.Get(key)
	if err != nil {
		return 0, err
	}
	if jsutil.StringToNumber(raw) < 0 {
		return 0, nil
	}
	return config.ParseNonNegativeFinite(raw, true, fallback), nil
}

const ageExpr = `EXTRACT(EPOCH FROM (NOW() - GREATEST(d.created_at, COALESCE(d.updated_at, d.created_at), COALESCE(d.last_accessed, d.created_at)))) / 86400.0`

var (
	decayKinds     = []string{"task", "learning", "note", "conversation", "dream"}
	cognitiveTypes = []struct {
		name     string
		fallback float64
	}{{"episodic", 90}, {"reflective", 180}}
)

// BuildDecayConditions is Node's buildDecayConditions: one condition per
// kind and cognitive type with a positive half-life, and the parameters,
// $1 being the threshold. A cognitive type with its own half-life overrides
// the note's kind. Numbers are bound as node-postgres sent them.
func (j *Job) BuildDecayConditions(threshold float64) ([]string, []any, error) {
	var conditions []string
	params := []any{jsutil.Num(threshold)}
	for _, kind := range decayKinds {
		halfLife, err := j.decayHalfLife("search_decay_halflife_"+kind, 0)
		if err != nil {
			return nil, nil, err
		}
		if halfLife <= 0 {
			continue
		}
		params = append(params, jsutil.Num(halfLife))
		conditions = append(conditions, fmt.Sprintf(
			`(d.kind = '%s' AND (d.metadata->>'cognitive_type' IS NULL OR LOWER(TRIM(d.metadata->>'cognitive_type')) NOT IN ('episodic', 'reflective')) AND POWER(0.5, %s / $%d::numeric) < $1)`,
			kind, ageExpr, len(params)))
	}
	for _, ct := range cognitiveTypes {
		halfLife, err := j.decayHalfLife("search_decay_halflife_"+ct.name, ct.fallback)
		if err != nil {
			return nil, nil, err
		}
		if halfLife <= 0 {
			continue
		}
		params = append(params, jsutil.Num(halfLife))
		conditions = append(conditions, fmt.Sprintf(
			`(LOWER(TRIM(d.metadata->>'cognitive_type')) = '%s' AND POWER(0.5, %s / $%d::numeric) < $1)`,
			ct.name, ageExpr, len(params)))
	}
	return conditions, params, nil
}

// isoOrNil is a nullable timestamptz as JSON.stringify wrote node-postgres's
// Date, or null.
func isoOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return jsutil.DateISO(*t)
}

type decayRow struct {
	id                             int64
	namespace, slug, kind          string
	cognitiveType                  *string
	createdAt, updatedAt, accessed *time.Time
}

// decayRule is the decay condition of one run: the OR of the
// BuildDecayConditions conditions, over the documents alias d, and its
// parameters. The candidate query and every retire use this one value, so
// the retire re-checks exactly the condition that chose the candidate.
type decayRule struct {
	where  string
	params []any
}

// retireOutcome is what retireNote did with one candidate.
type retireOutcome int

const (
	// retired: the note was soft-deleted, credited and its chunks deleted.
	retired retireOutcome = iota
	// gone: a request deleted the note after the candidate query.
	gone
	// rescued: the note is live but no longer meets the decay condition,
	// because a request changed it after the candidate query (see
	// retireNote).
	rescued
)

// RunDecayCleanup soft-deletes the notes below the decay threshold and
// hard-deletes their chunks. The result is the object Node returned.
func (j *Job) RunDecayCleanup(ctx context.Context) (logger.Fields, error) {
	enabled, err := j.Config.Get("cleanup_enabled")
	if err != nil {
		return nil, err
	}
	if enabled != "true" {
		j.log("decay-skip", logger.Fields{{Key: "reason", Value: "cleanup_enabled is false"}})
		return logger.Fields{{Key: "skipped", Value: true}, {Key: "reason", Value: "disabled"}}, nil
	}

	rawThreshold, err := j.Config.Get("cleanup_decay_threshold")
	if err != nil {
		return nil, err
	}
	// parseFloat(x) || 0.05: NaN and zero take the default.
	threshold, ok := jsutil.ParseFloat(rawThreshold)
	if !ok || threshold == 0 {
		threshold = 0.05
	}
	conditions, params, err := j.BuildDecayConditions(threshold)
	if err != nil {
		return nil, err
	}
	if len(conditions) == 0 {
		j.log("decay-skip", logger.Fields{{Key: "reason", Value: "No decaying note types configured"}})
		return logger.Fields{{Key: "skipped", Value: true}, {Key: "reason", Value: "No decaying note types"}}, nil
	}

	rule := decayRule{where: strings.Join(conditions, " OR "), params: params}
	candidates, err := j.decayCandidates(ctx, rule)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		j.log("decay-complete", logger.Fields{{Key: "deleted", Value: 0}, {Key: "threshold", Value: jsNumber(threshold)}})
		return logger.Fields{{Key: "deleted", Value: 0}, {Key: "threshold", Value: jsNumber(threshold)}}, nil
	}
	j.log("decay-found", logger.Fields{{Key: "count", Value: len(candidates)}, {Key: "threshold", Value: jsNumber(threshold)}})

	deleted := 0
	for _, row := range candidates {
		// Shutdown cancelled the pass: stop here, as one error, rather
		// than log a failure for every note left.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		namespace, slug, outcome, err := j.retireNote(ctx, rule, row)
		if err != nil {
			j.log("decay-delete-error", logger.Fields{
				{Key: "namespace", Value: row.namespace},
				{Key: "slug", Value: row.slug},
				{Key: "error", Value: message(err)},
			})
			continue
		}
		if outcome == rescued {
			// Not retired and not counted. The next run checks it again.
			j.log("decay-rescued", logger.Fields{
				{Key: "namespace", Value: namespace},
				{Key: "slug", Value: slug},
			})
			continue
		}
		// The key the note was retired at, which a move since the
		// candidate query can have changed. When a request deleted the
		// note first, this run retired nothing, and the line names the
		// candidate's key (kept as in Node, with the count).
		j.log("decay-deleted", logger.Fields{
			{Key: "namespace", Value: namespace},
			{Key: "slug", Value: slug},
			{Key: "kind", Value: row.kind},
			{Key: "cognitiveType", Value: row.cognitiveType},
			{Key: "created", Value: isoOrNil(row.createdAt)},
			{Key: "lastAccessed", Value: isoOrNil(row.accessed)},
		})
		deleted++
	}
	j.log("decay-complete", logger.Fields{
		{Key: "deleted", Value: deleted},
		{Key: "total", Value: len(candidates)},
		{Key: "threshold", Value: jsNumber(threshold)},
	})
	return logger.Fields{{Key: "deleted", Value: deleted}, {Key: "threshold", Value: jsNumber(threshold)}}, nil
}

func (j *Job) decayCandidates(ctx context.Context, rule decayRule) ([]decayRow, error) {
	rows, err := j.DB.Query(ctx, `SELECT id, namespace, slug, kind,
                d.metadata->>'cognitive_type' AS cognitive_type,
                d.created_at, d.updated_at, d.last_accessed
         FROM documents d
         WHERE d.deleted_at IS NULL AND (`+rule.where+`)`, rule.params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []decayRow
	for rows.Next() {
		var r decayRow
		if err := rows.Scan(&r.id, &r.namespace, &r.slug, &r.kind, &r.cognitiveType, &r.createdAt, &r.updatedAt, &r.accessed); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// retireNote soft-deletes one note, credits its size back to the namespace
// usage, and deletes its chunks, in one transaction. Node ran the three on
// their own, so a crash between them left a deleted note whose chunks still
// came up in search, or a usage counter never credited.
//
// It first locks the note's row by id (FOR UPDATE, with no other filter).
// When a request holds the row, Postgres (READ COMMITTED) makes the lock
// wait for it and then reads the row as that request left it. From then
// until the commit no request can change the row, so the outcome comes from
// that one state:
//
//   - gone: no live row. A request deleted the note after the candidate
//     query, and its delete removed the note's chunks in its own
//     transaction. The deleted row still has a key, but something else may
//     own that key now. So nothing is credited or deleted. The note is
//     still logged and counted as retired, as in Node.
//   - retired: the row is live and the UPDATE, whose WHERE carries the
//     run's decay condition (rule), still finds it eligible.
//   - rescued: the row is live but no longer meets the condition. A request
//     after the candidate query set one of its age fields (an edit sets
//     updated_at, a read or search sets last_accessed, a move sets
//     updated_at), or changed what decides its half-life (an enrichment
//     that sets cognitive_type). Nothing is credited or deleted; its chunks
//     and its usage stay. That is what the next run would decide, and it
//     checks the note again.
//
// NOW() is this transaction's start, not earlier than the candidate query's,
// so a note nobody touched still meets the condition.
//
// The credit and the chunk delete use the namespace and slug the UPDATE
// returns, not the candidate's. A note whose key changed after the
// candidate query has its chunks at the new key, so the candidate's key can
// be stale. Deleting chunks there would leave the note's own chunks at its
// new key with no live note (a raw file that search still returns), and
// would delete whatever now sits at the old key: a raw file a folder move
// put there, or the chunks of a note saved there since. The row lock keeps
// the note at the returned key until the commit.
//
// It returns the key the note had when it was retired or rescued, or the
// candidate's key when a request deleted it first.
func (j *Job) retireNote(ctx context.Context, rule decayRule, row decayRow) (namespace, slug string, outcome retireOutcome, err error) {
	tx, err := j.DB.Begin(ctx)
	if err != nil {
		return "", "", 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	var live bool
	err = tx.QueryRow(ctx,
		`SELECT namespace, slug, deleted_at IS NULL FROM documents WHERE id = $1 FOR UPDATE`,
		row.id).Scan(&namespace, &slug, &live)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		// Nothing was written; the deferred Rollback ends the transaction
		// and releases the lock.
		return row.namespace, row.slug, gone, nil
	}
	if err != nil {
		return "", "", 0, err
	}

	// The id is the parameter after the rule's own. A new slice, so the
	// append cannot write into the backing array of rule.params, which
	// every retire of the run shares.
	args := make([]any, 0, len(rule.params)+1)
	args = append(args, rule.params...)
	args = append(args, row.id)
	var length *int64
	err = tx.QueryRow(ctx,
		`UPDATE documents d SET deleted_at = NOW()
         WHERE d.id = $`+strconv.Itoa(len(args))+` AND d.deleted_at IS NULL AND (`+rule.where+`)
         RETURNING d.namespace, d.slug, octet_length(d.content) AS content_length`,
		args...).Scan(&namespace, &slug, &length)
	if errors.Is(err, pgx.ErrNoRows) {
		// The key the lock read, which the lock still holds.
		return namespace, slug, rescued, nil
	}
	if err != nil {
		return "", "", 0, err
	}
	var bytes int64
	if length != nil {
		bytes = *length
	}
	if _, err := tx.Exec(ctx, chunksSQL, namespace, slug); err != nil {
		return "", "", 0, err
	}
	// The usage row last, as the notes writes and retention take theirs
	// (notes.moveFolderLockClass has the order).
	if _, err := tx.Exec(ctx, usageSQL, namespace, -1, -bytes); err != nil {
		return "", "", 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", 0, err
	}
	return namespace, slug, retired, nil
}

// PurgeCallLogs hard-deletes virtual_agent_calls rows past
// va_call_log_retention_days (parseInt, 0 or less is off). It returns the
// result object and the number of rows deleted.
func (j *Job) PurgeCallLogs(ctx context.Context) (logger.Fields, int64, error) {
	raw, err := j.Config.Get("va_call_log_retention_days")
	if err != nil {
		return nil, 0, err
	}
	days, ok := jsutil.ParseInt(raw)
	if !ok || days <= 0 {
		return logger.Fields{{Key: "purged", Value: 0}}, 0, nil
	}
	tag, err := j.DB.Exec(ctx, `DELETE FROM virtual_agent_calls
         WHERE created_at < NOW() - INTERVAL '1 day' * $1
         RETURNING id`, jsutil.Num(days))
	if err != nil {
		return nil, 0, err
	}
	purged := tag.RowsAffected()
	result := logger.Fields{{Key: "purged", Value: purged}, {Key: "retentionDays", Value: jsNumber(days)}}
	if purged > 0 {
		j.log("call-logs-purged", result)
	}
	return result, purged, nil
}

// simEngineAgent is the service account all salem traffic flows through: the
// chat route accepts the sim fields only from it, so every sim chat text was
// sent by it or delivered to it.
const simEngineAgent = "salem-engine"

// simChatPurgeBatch is the texts one purge statement deletes.
const simChatPurgeBatch = 5000

// PurgeSimChat hard-deletes sim chat past sim_chat_retention_days (parseInt,
// 0 or less is off). Discussion chat and agent-to-agent chat are never
// touched. It deletes in batches, each one statement that removes a batch of
// texts and their delivery rows together (the chat_messages foreign key is NO
// ACTION, checked at the end of the statement). It returns the result object
// and the number of texts deleted.
func (j *Job) PurgeSimChat(ctx context.Context) (logger.Fields, int64, error) {
	raw, err := j.Config.Get("sim_chat_retention_days")
	if err != nil {
		return nil, 0, err
	}
	days, ok := jsutil.ParseInt(raw)
	if !ok || days <= 0 {
		return logger.Fields{{Key: "purged", Value: 0}}, 0, nil
	}
	retention := logger.Fields{{Key: "purged", Value: 0}, {Key: "retentionDays", Value: jsNumber(days)}}

	var engineID int64
	err = j.DB.QueryRow(ctx, `SELECT id FROM actors WHERE name = $1`, simEngineAgent).Scan(&engineID)
	if errors.Is(err, pgx.ErrNoRows) {
		return retention, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}

	var purged int64
	for {
		tag, err := j.DB.Exec(ctx, `WITH doomed AS (
                 SELECT t.id FROM chat_message_texts t
                 WHERE t.discussion_id IS NULL
                   AND t.sent_at < NOW() - INTERVAL '1 day' * $1
                   AND (t.from_actor_id = $2
                        OR EXISTS (SELECT 1 FROM chat_messages cm
                                   WHERE cm.message_text_id = t.id AND cm.to_actor_id = $2))
                 LIMIT $3
             ), deliveries AS (
                 DELETE FROM chat_messages WHERE message_text_id IN (SELECT id FROM doomed)
             )
             DELETE FROM chat_message_texts WHERE id IN (SELECT id FROM doomed)`,
			jsutil.Num(days), engineID, simChatPurgeBatch)
		if err != nil {
			return nil, 0, err
		}
		purged += tag.RowsAffected()
		if tag.RowsAffected() < simChatPurgeBatch {
			break
		}
	}

	result := logger.Fields{{Key: "purged", Value: purged}, {Key: "retentionDays", Value: jsNumber(days)}}
	if purged > 0 {
		j.log("sim-chat-purged", result)
	}
	return result, purged, nil
}

// wholeDays matches a whole number of days, optionally negative.
var wholeDays = regexp.MustCompile(`^-?[0-9]{1,6}$`)

// retentionDays reads one of the LLM-1024 retention keys. These keys drive
// hard deletes, so unlike the older keys (which keep Node's parseInt, where
// "1e3" reads as 1) the whole trimmed value must be a whole number: a typo
// is an error, logged by Pass, and never a shorter window. A blank value or
// 0 or less turns the rule off (on == false). A missing key is an error, as
// everywhere in config.
func (j *Job) retentionDays(key string) (days float64, on bool, err error) {
	raw, err := j.Config.Get(key)
	if err != nil {
		return 0, false, err
	}
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, false, nil
	}
	if !wholeDays.MatchString(text) {
		return 0, false, fmt.Errorf("%s must be a whole number of days, got %q", key, raw)
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, false, err
	}
	if n <= 0 {
		return 0, false, nil
	}
	return float64(n), true, nil
}

// expiredInvitesSQL deletes the invites made for an access request that
// expired unused more than $1 days ago, and returns the requests they were
// made for. An invite with used_by or used_at set belongs to a registered
// account and is never touched; one with no expires_at never expires, so it
// never matches. Invites made by an admin with no access request behind them
// hold no personal data and stay.
const expiredInvitesSQL = `DELETE FROM invite_codes
         WHERE access_request_id IS NOT NULL
           AND used_by IS NULL AND used_at IS NULL
           AND expires_at < NOW() - INTERVAL '1 day' * $1
         RETURNING access_request_id`

// invitedRequestsSQL deletes the requests whose expired invites
// expiredInvitesSQL just deleted, so a request goes with its invite on the
// invite's clock. A request another invite still points at stays (and the
// foreign key would refuse it anyway).
const invitedRequestsSQL = `DELETE FROM access_requests a
         WHERE a.id = ANY($1::int[])
           AND NOT EXISTS (SELECT 1 FROM invite_codes i WHERE i.access_request_id = a.id)`

// decidedRequestsSQL deletes access requests that were approved or rejected
// more than $1 days ago and that no invite points at. The NOT EXISTS is what
// keeps a registered account's request (its used invite still points at it)
// and a request whose invite has not expired yet; deleting either would also
// break the invite_codes foreign key.
const decidedRequestsSQL = `DELETE FROM access_requests a
         WHERE a.status IN ('approved', 'rejected')
           AND a.reviewed_at < NOW() - INTERVAL '1 day' * $1
           AND NOT EXISTS (SELECT 1 FROM invite_codes i WHERE i.access_request_id = a.id)`

// pendingRequestsSQL deletes access requests still pending $1 days after
// they were made. status is what defines "not reviewed": the app sets
// reviewed_at only together with a new status, so a pending row with
// reviewed_at set can only come from a hand edit, and it goes too rather
// than stay forever. Same NOT EXISTS guard as decidedRequestsSQL.
const pendingRequestsSQL = `DELETE FROM access_requests a
         WHERE a.status = 'pending'
           AND a.created_at < NOW() - INTERVAL '1 day' * $1
           AND NOT EXISTS (SELECT 1 FROM invite_codes i WHERE i.access_request_id = a.id)`

// PurgeAccessRequests hard-deletes the signup records (email, usage text,
// invite) of people who never registered: an invite that expired unused more
// than access_request_retention_days ago together with its request, a decided
// request with no invite access_request_retention_days after its review, and
// an unreviewed request after pending_access_request_retention_days. Either
// key at 0 or less turns its rules off. All of it is one transaction, and the
// invites go first: a later statement in a transaction sees the earlier one's
// deletes, so the request of a just-deleted invite is free to go. It returns
// the result object and the total rows deleted.
func (j *Job) PurgeAccessRequests(ctx context.Context) (logger.Fields, int64, error) {
	decidedDays, decidedOn, err := j.retentionDays("access_request_retention_days")
	if err != nil {
		return nil, 0, err
	}
	pendingDays, pendingOn, err := j.retentionDays("pending_access_request_retention_days")
	if err != nil {
		return nil, 0, err
	}
	if !decidedOn && !pendingOn {
		return logger.Fields{{Key: "invitesPurged", Value: 0}, {Key: "requestsPurged", Value: 0}}, 0, nil
	}

	tx, err := j.DB.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	// Rollback after Commit is a no-op; WithoutCancel lets the rollback run
	// even when shutdown cancelled ctx, as retireStage does.
	defer tx.Rollback(context.WithoutCancel(ctx))

	var invites, requests int64
	if decidedOn {
		rows, err := tx.Query(ctx, expiredInvitesSQL, jsutil.Num(decidedDays))
		if err != nil {
			return nil, 0, err
		}
		var requestIDs []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, 0, err
			}
			requestIDs = append(requestIDs, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		invites = int64(len(requestIDs))
		if len(requestIDs) > 0 {
			tag, err := tx.Exec(ctx, invitedRequestsSQL, requestIDs)
			if err != nil {
				return nil, 0, err
			}
			requests += tag.RowsAffected()
		}
		tag, err := tx.Exec(ctx, decidedRequestsSQL, jsutil.Num(decidedDays))
		if err != nil {
			return nil, 0, err
		}
		requests += tag.RowsAffected()
	}
	if pendingOn {
		tag, err := tx.Exec(ctx, pendingRequestsSQL, jsutil.Num(pendingDays))
		if err != nil {
			return nil, 0, err
		}
		requests += tag.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, err
	}

	result := logger.Fields{{Key: "invitesPurged", Value: invites}, {Key: "requestsPurged", Value: requests}}
	if decidedOn {
		result = append(result, logger.Field{Key: "retentionDays", Value: jsNumber(decidedDays)})
	}
	if pendingOn {
		result = append(result, logger.Field{Key: "pendingRetentionDays", Value: jsNumber(pendingDays)})
	}
	if invites > 0 || requests > 0 {
		j.log("access-requests-purged", result)
	}
	return result, invites + requests, nil
}

// errorLogPurgeBatch is the rows one error log purge statement deletes, so
// the first run on a table that was never purged does not hold one huge
// delete open.
const errorLogPurgeBatch = 5000

// errorLogTables are the two error tables and the column each one dates its
// rows by.
var errorLogTables = []struct{ table, column string }{
	{"error_log", "created_at"},
	{"system_errors", "reported_at"},
}

// PurgeErrorLogs hard-deletes error_log and system_errors rows older than
// error_log_retention_days (0 or less is off), in batches. Each batch is its
// own statement, so a failure keeps what earlier batches deleted; the next
// run deletes the rest. Nothing reads system_errors back (the server only
// inserts into it), so its unresolved rows go too. It returns the result
// object and the total rows deleted.
func (j *Job) PurgeErrorLogs(ctx context.Context) (logger.Fields, int64, error) {
	days, on, err := j.retentionDays("error_log_retention_days")
	if err != nil {
		return nil, 0, err
	}
	if !on {
		return logger.Fields{{Key: "purged", Value: 0}}, 0, nil
	}

	result := logger.Fields{}
	var total int64
	for _, t := range errorLogTables {
		// The table and column names are the constants above, never input,
		// so building the statement with Sprintf is safe.
		sql := fmt.Sprintf(`DELETE FROM %[1]s WHERE id IN (
                 SELECT id FROM %[1]s
                 WHERE %[2]s < NOW() - INTERVAL '1 day' * $1
                 LIMIT $2)`, t.table, t.column)
		var purged int64
		for {
			tag, err := j.DB.Exec(ctx, sql, jsutil.Num(days), errorLogPurgeBatch)
			if err != nil {
				// Earlier batches are already committed. Pass logs only the
				// error, so say here what was deleted before it.
				partial := append(result, logger.Field{Key: t.table, Value: purged})
				j.log("error-logs-partial", append(partial, logger.Field{Key: "failedTable", Value: t.table}))
				return nil, 0, err
			}
			purged += tag.RowsAffected()
			if tag.RowsAffected() < errorLogPurgeBatch {
				break
			}
		}
		result = append(result, logger.Field{Key: t.table, Value: purged})
		total += purged
	}
	result = append(result, logger.Field{Key: "retentionDays", Value: jsNumber(days)})
	if total > 0 {
		j.log("error-logs-purged", result)
	}
	return result, total, nil
}

// Windows are the two conversation retention windows, in days: from a
// session's date to its soft delete, and from the soft delete to the
// tombstone.
type Windows struct {
	RetentionDays, SoftAfterDays, PurgeAfterDays float64
}

// ConversationRetentionWindows reads conversation_retention_days as Node
// did. Blank, unparseable, fractional and negative values turn retention
// off (nil), since this path deletes. Retention N soft-deletes at N + 1
// days, so a session held on day D stays through all of day D + N.
func ConversationRetentionWindows(raw string) *Windows {
	if jsutil.Trim(raw) == "" {
		return nil
	}
	days := jsutil.StringToNumber(raw)
	if math.IsNaN(days) || math.IsInf(days, 0) || days != math.Trunc(days) || days < 0 {
		return nil
	}
	return &Windows{RetentionDays: days, SoftAfterDays: days + 1, PurgeAfterDays: days + 1}
}

type retiredRow struct {
	namespace, slug string
	length          *int64
}

// RetireConversations runs the two retention stages. Stage 1 is one
// transaction: the soft deletes, their chunk deletes and the usage credit
// land together. Stage 2 is one statement and deletes no chunks. A failed
// statement rolls its stage back, and the next run tries again; Node counted
// a failed chunk delete in chunkErrors and kept the rest, so chunkErrors is
// always 0 here.
func (j *Job) RetireConversations(ctx context.Context) (logger.Fields, error) {
	raw, err := j.Config.Get("conversation_retention_days")
	if err != nil {
		return nil, err
	}
	windows := ConversationRetentionWindows(raw)
	if windows == nil {
		j.log("conversation-skip", logger.Fields{{Key: "reason", Value: "conversation_retention_days is unset or invalid"}})
		return logger.Fields{{Key: "skipped", Value: true}, {Key: "reason", Value: "no retention window"}}, nil
	}

	// Age is the session's own date (metadata.session_date, written by the
	// memory-sync client) or created_at, whichever is earlier. The client
	// sends session_date and nothing checks it, so a future date must not
	// keep a note from retiring (LLM-1285): LEAST lets it only make the note
	// older. LEAST skips NULL, so a missing or malformed date falls back to
	// created_at. pg_input_is_valid keeps a malformed date from failing the
	// statement; CASE casts only on the branch it takes.
	softDeleted, err := j.retireStage(ctx, `UPDATE documents
         SET deleted_at = NOW()
         WHERE kind = 'conversation' AND deleted_at IS NULL
           AND LEAST(
                   CASE WHEN pg_input_is_valid(metadata->>'session_date', 'date')
                        THEN (metadata->>'session_date')::date END,
                   created_at::date
               ) < (NOW() - INTERVAL '1 day' * $1)::date
         RETURNING namespace, slug, octet_length(content) AS content_length`, windows.SoftAfterDays)
	if err != nil {
		return nil, err
	}

	// A tombstone stays deleted and gains purged_at; the row is kept, so the
	// memory-sync diff never offers the session back as missing. The
	// purged_at guard stops the same rows being rewritten each night.
	//
	// Stage 2 deletes no chunks. Every soft delete (stage 1, the decay
	// retire, a request's delete, a folder move's overwrite) deletes the
	// note's chunks in the transaction that deletes it. Until that commits
	// the note is live, so no other live note can share its key (the
	// case-folded unique index, LLM-1035) and a raw ingest at the key is
	// refused (LLM-1080). memory.Service.IngestDocument writes chunks only
	// for a live note, so a deleted note gets no new ones. Once the note is
	// deleted its key is free: by stage 2, a retention window later, a new
	// note may be saved there or a raw file ingested there, and the chunks
	// at the key are theirs. Chunks that an older delete failed to remove
	// cannot be told apart from a new raw file's, so they stay too.
	tag, err := j.DB.Exec(ctx, `UPDATE documents
         SET content = '',
             metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object('purged_at', NOW())
         WHERE kind = 'conversation' AND deleted_at IS NOT NULL
           AND metadata->>'purged_at' IS NULL
           AND deleted_at < NOW() - INTERVAL '1 day' * $1`, jsutil.Num(windows.PurgeAfterDays))
	if err != nil {
		return nil, err
	}
	purged := int(tag.RowsAffected())

	summary := logger.Fields{
		{Key: "softDeleted", Value: softDeleted},
		{Key: "purged", Value: purged},
		{Key: "chunkErrors", Value: 0},
		{Key: "retentionDays", Value: jsNumber(windows.RetentionDays)},
	}
	if softDeleted > 0 || purged > 0 {
		j.log("conversations-retired", summary)
	}
	return summary, nil
}

// retireStage runs the stage 1 UPDATE and deletes the chunks of the rows it
// returns, in one transaction, at the keys it returns. Until the commit
// each note is still live and so the only owner of its key (see stage 2 in
// RetireConversations). The rows' sizes are
// credited back to their namespaces, one usage update per namespace, in
// namespace order.
//
// The order is the one a note Move to another namespace uses for its two
// usage rows (notes.moveUsage), and the usage rows come last here as there
// (notes.moveFolderLockClass has the order). In the order the UPDATE
// returned its rows, a Move a → b could hold a's row and wait for b's while
// this stage held b's and waited for a's, and Postgres would end one of the
// two with a deadlock error.
func (j *Job) retireStage(ctx context.Context, sql string, days float64) (int, error) {
	tx, err := j.DB.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	rows, err := tx.Query(ctx, sql, jsutil.Num(days))
	if err != nil {
		return 0, err
	}
	var retired []retiredRow
	for rows.Next() {
		var r retiredRow
		if err := rows.Scan(&r.namespace, &r.slug, &r.length); err != nil {
			rows.Close()
			return 0, err
		}
		retired = append(retired, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	type usage struct {
		namespace     string
		count, nbytes int64
	}
	var credits []*usage
	byNamespace := map[string]*usage{}
	for _, r := range retired {
		u := byNamespace[r.namespace]
		if u == nil {
			u = &usage{namespace: r.namespace}
			byNamespace[r.namespace] = u
			credits = append(credits, u)
		}
		u.count++
		if r.length != nil {
			u.nbytes += *r.length
		}
		if _, err := tx.Exec(ctx, chunksSQL, r.namespace, r.slug); err != nil {
			j.log("conversation-chunk-error", logger.Fields{
				{Key: "namespace", Value: r.namespace},
				{Key: "slug", Value: r.slug},
				{Key: "error", Value: message(err)},
			})
			return 0, err
		}
	}
	// Go string order (bytes), as moveUsage compares, not the database
	// collation.
	slices.SortFunc(credits, func(a, b *usage) int { return strings.Compare(a.namespace, b.namespace) })
	for _, u := range credits {
		if _, err := tx.Exec(ctx, usageSQL, u.namespace, -u.count, -u.nbytes); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(retired), nil
}

// Pass is one scheduled run: the nine tasks in order, each failure logged
// (and recorded in error_log) without stopping the others. A task that
// shutdown cancelled ends the pass; the tasks after it do not start.
func (j *Job) Pass(ctx context.Context, schedule string) {
	j.log("cron-trigger", logger.Fields{{Key: "schedule", Value: schedule}})

	if result, err := j.RunDecayCleanup(ctx); err != nil {
		j.fail("cron-decay-error", err)
	} else {
		j.log("cron-decay-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, purged, err := j.PurgeCallLogs(ctx); err != nil {
		j.fail("cron-purge-error", err)
	} else if purged > 0 {
		j.log("cron-purge-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, err := j.RetireConversations(ctx); err != nil {
		j.fail("cron-conversations-error", err)
	} else {
		j.log("cron-conversations-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, purged, err := j.PurgeSimChat(ctx); err != nil {
		j.fail("cron-sim-chat-error", err)
	} else if purged > 0 {
		j.log("cron-sim-chat-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, purged, err := j.PurgeAccessRequests(ctx); err != nil {
		j.fail("cron-access-requests-error", err)
	} else if purged > 0 {
		j.log("cron-access-requests-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, purged, err := j.PurgeErrorLogs(ctx); err != nil {
		j.fail("cron-error-logs-error", err)
	} else if purged > 0 {
		j.log("cron-error-logs-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, purged, err := j.PurgeMail(ctx); err != nil {
		j.fail("cron-mail-error", err)
	} else if purged > 0 {
		j.log("cron-mail-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, purged, err := j.PurgeChat(ctx); err != nil {
		j.fail("cron-chat-error", err)
	} else if purged > 0 {
		j.log("cron-chat-complete", logger.Fields{{Key: "result", Value: result}})
	}
	if ctx.Err() != nil {
		return
	}

	if result, purged, err := j.PurgeDiscussions(ctx); err != nil {
		j.fail("cron-discussions-error", err)
	} else if purged > 0 {
		j.log("cron-discussions-complete", logger.Fields{{Key: "result", Value: result}})
	}
}

func (j *Job) fail(action string, err error) {
	msg := message(err)
	j.log(action, logger.Fields{{Key: "error", Value: msg}})
	j.Log.LogError("cleanup", action, logger.ErrorOpts{Message: msg, Detail: fmt.Sprintf("%+v", err)})
}

// Start schedules the job on cleanup_cron_schedule, as Node's
// startCleanupScheduler did. An empty schedule or one node-cron refuses
// leaves it off (nil task) with a log line. The error is what stopped the
// Node server from starting: a missing config key, or a schedule with no
// time to run in the next hundred years.
func (j *Job) Start() (*cron.Task, error) {
	schedule, err := j.Config.Get("cleanup_cron_schedule")
	if err != nil {
		return nil, err
	}
	if schedule == "" {
		j.log("scheduler", logger.Fields{{Key: "message", Value: "No cleanup_cron_schedule configured, scheduler disabled"}})
		return nil, nil
	}
	sched, err := cron.Parse(schedule)
	if err != nil {
		j.log("scheduler-error", logger.Fields{{Key: "message", Value: "Invalid cron expression: " + schedule}})
		return nil, nil
	}
	task, err := cron.Start(sched, func(ctx context.Context) { j.Pass(ctx, schedule) }, cron.Options{
		Missed: func(slot time.Time) {
			j.Log.Errorf("cron: missed execution at %s! Possible blocking IO or high CPU use in the server process.", slot.UTC().Format(time.RFC3339))
		},
		Failed: func(err error) {
			j.Log.Errorf("cron: cleanup scheduler stopped: %s", err)
		},
	})
	if err != nil {
		return nil, err
	}
	j.log("scheduler", logger.Fields{{Key: "message", Value: "Cleanup scheduler started"}, {Key: "schedule", Value: schedule}})
	return task, nil
}
