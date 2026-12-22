package cleanup

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// The discussion purge (LLM-1464) against a real Postgres: which discussions
// go, that every row goes with them, and what the row locks do. See
// chat_db_test.go for the helpers.

// closedDates are a discussion's dates, each an SQL interval before now, or
// "" for NULL.
type closedDates struct{ created, concluded, timeout string }

// discussionRow inserts a discussion by a, with b as a second participant,
// an open vote with a's ballot, and one message from a that b has not read.
// Its topic is also the vote's question and the message.
func discussionRow(t *testing.T, pool *pgxpool.Pool, topic, status string, dates closedDates) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	err := pool.QueryRow(ctx, `INSERT INTO discussions (topic, status, created_by_actor_id, created_at, concluded_at, timeout_at)
        SELECT $1, $2, id, now() - $3::interval, now() - NULLIF($4, '')::interval, now() - NULLIF($5, '')::interval
        FROM actors WHERE name = 'a' RETURNING id`, topic, status, dates.created, dates.concluded, dates.timeout).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, `INSERT INTO discussion_participants (discussion_id, actor_id, status)
        SELECT $1, id, 'left' FROM actors WHERE name IN ('a', 'b')`, id)
	mustExec(t, pool, `WITH vote AS (
            INSERT INTO discussion_votes (discussion_id, question, proposed_by_actor_id)
            SELECT $1, $2, id FROM actors WHERE name = 'b' RETURNING id)
        INSERT INTO discussion_ballots (vote_id, actor_id, choice)
        SELECT vote.id, a.id, 1 FROM vote, actors a WHERE a.name = 'a'`, id, topic)
	chatText(t, pool, topic, "a", dates.created, id, to{"b", "unread"})
	return id
}

func discussionKey(days string) map[string]string {
	return map[string]string{"discussion_retention_days": days}
}

// discussionTables are the queries that name, by topic, the discussions that
// still have a row in each table. Every table must agree.
var discussionTables = map[string]string{
	"discussions":  "SELECT topic FROM discussions",
	"participants": "SELECT DISTINCT d.topic FROM discussion_participants p JOIN discussions d ON d.id = p.discussion_id",
	"votes":        "SELECT question FROM discussion_votes",
	"ballots":      "SELECT v.question FROM discussion_ballots b JOIN discussion_votes v ON v.id = b.vote_id",
	"texts":        "SELECT message FROM chat_message_texts WHERE discussion_id IS NOT NULL",
	"deliveries": `SELECT t.message FROM chat_messages m JOIN chat_message_texts t ON t.id = m.message_text_id
        WHERE t.discussion_id IS NOT NULL`,
}

func checkDiscussions(t *testing.T, pool *pgxpool.Pool, step string, want ...string) {
	t.Helper()
	for table, sql := range discussionTables {
		if got := remaining(t, pool, sql); !sameSet(got, want...) {
			t.Errorf("%s: %s left for %v, want %v", step, table, got, want)
		}
	}
}

func TestPurgeDiscussionsRulesDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	discussionRow(t, pool, "concluded-91", "concluded", closedDates{"300 days", "91 days", "299 days"})
	discussionRow(t, pool, "concluded-89", "concluded", closedDates{"300 days", "89 days", "299 days"})
	discussionRow(t, pool, "cancelled-91", "cancelled", closedDates{"300 days", "91 days", "299 days"})
	discussionRow(t, pool, "cancelled-89", "cancelled", closedDates{"300 days", "89 days", "299 days"})
	// The timeout path leaves concluded_at empty: the deadline dates it.
	discussionRow(t, pool, "timed-out-91", "timed_out", closedDates{"300 days", "", "91 days"})
	discussionRow(t, pool, "timed-out-89", "timed_out", closedDates{"300 days", "", "89 days"})
	// With concluded_at that is the date, however old the deadline is.
	discussionRow(t, pool, "timed-out-today", "timed_out", closedDates{"300 days", "1 minute", "299 days"})
	// With no date it stays: created_at does not say when it closed.
	discussionRow(t, pool, "timed-out-no-date", "timed_out", closedDates{"300 days", "", ""})
	discussionRow(t, pool, "cancelled-old-row", "cancelled", closedDates{"300 days", "", "299 days"})
	// An open discussion stays however old it is, also with an old
	// concluded_at from before it opened again.
	discussionRow(t, pool, "waiting", "waiting", closedDates{"900 days", "", "899 days"})
	discussionRow(t, pool, "active", "active", closedDates{"900 days", "800 days", "899 days"})
	chatText(t, pool, "direct", "a", "900 days", 0, to{"b", "read"})

	all := []string{"concluded-91", "concluded-89", "cancelled-91", "cancelled-89", "timed-out-91", "timed-out-89",
		"timed-out-today", "timed-out-no-date", "cancelled-old-row", "waiting", "active"}
	for _, off := range []string{"0", "", "-1"} {
		j := &Job{DB: pool, Config: storeOf(discussionKey(off)), Log: &recorder{}}
		if _, purged, err := j.PurgeDiscussions(ctx); err != nil || purged != 0 {
			t.Errorf("key %q: purged %d err %v, want off", off, purged, err)
		}
	}
	j := &Job{DB: pool, Config: storeOf(discussionKey("9O")), Log: &recorder{}}
	if _, purged, err := j.PurgeDiscussions(ctx); err == nil || purged != 0 {
		t.Errorf("malformed key: purged %d err %v, want an error", purged, err)
	}
	checkDiscussions(t, pool, "off", all...)

	rec := &recorder{}
	j = &Job{DB: pool, Config: storeOf(discussionKey("90")), Log: rec}
	if _, purged, err := j.PurgeDiscussions(ctx); err != nil || purged != 4 {
		t.Errorf("purged %d err %v, want 4", purged, err)
	}
	checkDiscussions(t, pool, "90 days", "concluded-89", "cancelled-89", "timed-out-89",
		"timed-out-today", "timed-out-no-date", "waiting", "active")
	if got := remaining(t, pool, "SELECT message FROM chat_message_texts WHERE discussion_id IS NULL"); !sameSet(got, "direct") {
		t.Errorf("direct chat left %v", got)
	}
	want := `{"purged":4,"messages":4,"skipped":0,"failed":0,"retentionDays":90}`
	if len(rec.logs) != 1 || rec.logs[0][2] != want {
		t.Errorf("logs %v, want %s", rec.logs, want)
	}
}

// A discussion that opens again while the purge runs stays, and the purge
// does not wait for the change.
func TestPurgeDiscussionsReopenedMeanwhileDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	id := discussionRow(t, pool, "reopened", "timed_out", closedDates{"300 days", "", "299 days"})
	discussionRow(t, pool, "closed", "concluded", closedDates{"300 days", "299 days", ""})

	reopen, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reopen.Rollback(ctx)
	if _, err := reopen.Exec(ctx, "UPDATE discussions SET status = 'active' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	j := &Job{DB: pool, Config: storeOf(discussionKey("90")), Log: &recorder{}}
	purge := func(ctx context.Context) (int64, error) {
		_, purged, err := j.PurgeDiscussions(ctx)
		return purged, err
	}
	if purged := purgeInTime(t, purge); purged != 1 {
		t.Errorf("purged %d while it opens again, want 1", purged)
	}
	if err := reopen.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The list of an earlier read still names it: the lock checks it again.
	if _, deleted, err := j.purgeDiscussion(ctx, id, 90); err != nil || deleted {
		t.Errorf("the open discussion: deleted %v err %v", deleted, err)
	}
	checkDiscussions(t, pool, "reopened", "reopened")
}

// An account delete, or an ack, that holds any one row of the discussion
// makes the purge leave the whole discussion, without a wait: with a wait,
// the two could deadlock. The next run deletes it.
func TestPurgeDiscussionsSkipsABusyRowDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	id := discussionRow(t, pool, "busy", "concluded", closedDates{"300 days", "299 days", ""})
	j := &Job{DB: pool, Config: storeOf(discussionKey("90")), Log: &recorder{}}
	purge := func(ctx context.Context) (int64, error) {
		_, purged, err := j.PurgeDiscussions(ctx)
		return purged, err
	}
	holds := map[string]string{
		"discussion":   "UPDATE discussions SET topic = topic WHERE id = $1",
		"participants": "DELETE FROM discussion_participants WHERE discussion_id = $1",
		"votes":        "UPDATE discussion_votes SET closes_at = now() WHERE discussion_id = $1",
		"ballots":      "DELETE FROM discussion_ballots WHERE vote_id IN (SELECT id FROM discussion_votes WHERE discussion_id = $1)",
		"texts":        "UPDATE chat_message_texts SET is_error = is_error WHERE discussion_id = $1",
		"deliveries":   "UPDATE chat_messages SET acked_at = now() WHERE message_text_id IN (SELECT id FROM chat_message_texts WHERE discussion_id = $1)",
	}
	for table, sql := range holds {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, sql, id); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if purged := purgeInTime(t, purge); purged != 0 {
			t.Errorf("%s held: purged %d, want 0", table, purged)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		checkDiscussions(t, pool, table+" held", "busy")
	}
	if purged := purgeInTime(t, purge); purged != 1 {
		t.Errorf("nothing held: purged %d, want 1", purged)
	}
	checkDiscussions(t, pool, "nothing held")
}

// While the purge holds its locks, nothing can add a row that points at the
// discussion: each insert waits, so it cannot make a delete fail.
func TestPurgeDiscussionsKeepsLateRowsOutDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	id := discussionRow(t, pool, "locked", "concluded", closedDates{"300 days", "299 days", ""})

	purge, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer purge.Rollback(ctx)
	if err := purge.QueryRow(ctx, discussionLockSQL, jsutil.Num(90), id).Scan(new(int64)); err != nil {
		t.Fatal(err)
	}
	for _, sql := range discussionChildLocks {
		if _, err := purge.Exec(ctx, sql, id); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	late := map[string]string{
		"participant": "INSERT INTO discussion_participants (discussion_id, actor_id) SELECT $1, id FROM actors WHERE name = 'c'",
		"vote":        "INSERT INTO discussion_votes (discussion_id, question, proposed_by_actor_id) SELECT $1, 'q', id FROM actors WHERE name = 'c'",
		"ballot": `INSERT INTO discussion_ballots (vote_id, actor_id, choice)
            SELECT v.id, c.id, 1 FROM discussion_votes v, actors c WHERE v.discussion_id = $1 AND c.name = 'c'`,
		"message": "INSERT INTO chat_message_texts (message, from_actor_id, discussion_id) SELECT 'late', id, $1 FROM actors WHERE name = 'c'",
		"delivery": `INSERT INTO chat_messages (message_text_id, to_actor_id)
            SELECT t.id, c.id FROM chat_message_texts t, actors c WHERE t.discussion_id = $1 AND c.name = 'c'`,
	}
	for name, sql := range late {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '300ms'"); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, sql, id)
		var pgErr *pgconn.PgError
		// lock_timeout ends a wait with the same code as NOWAIT.
		if !errors.As(err, &pgErr) || pgErr.Code != lockNotAvailable {
			t.Errorf("a late %s: %v, want it to wait for the purge", name, err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// A discussion whose delete fails keeps all its rows and does not stop the
// ones after it. The trigger fails its last statement, after every other row
// is deleted.
func TestPurgeDiscussionsFailureKeepsItWholeDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	discussionRow(t, pool, "first", "concluded", closedDates{"300 days", "299 days", ""})
	discussionRow(t, pool, "poison", "concluded", closedDates{"300 days", "299 days", ""})
	discussionRow(t, pool, "last", "cancelled", closedDates{"300 days", "299 days", ""})
	mustExec(t, pool, `CREATE FUNCTION refuse_poison() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN
            IF OLD.topic = 'poison' THEN RAISE EXCEPTION 'poisoned'; END IF;
            RETURN OLD;
        END $$`)
	mustExec(t, pool, "CREATE TRIGGER refuse_poison BEFORE DELETE ON discussions FOR EACH ROW EXECUTE FUNCTION refuse_poison()")

	rec := &recorder{}
	j := &Job{DB: pool, Config: storeOf(discussionKey("90")), Log: rec}
	if _, purged, err := j.PurgeDiscussions(ctx); err == nil || purged != 2 {
		t.Errorf("purged %d err %v, want 2 and the error", purged, err)
	}
	checkDiscussions(t, pool, "one fails", "poison")

	mustExec(t, pool, "DROP TRIGGER refuse_poison ON discussions")
	if _, purged, err := j.PurgeDiscussions(ctx); err != nil || purged != 1 {
		t.Errorf("next run: purged %d err %v, want 1", purged, err)
	}
	checkDiscussions(t, pool, "next run")
}
