package cleanup

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The direct chat purge (LLM-1464) against a real Postgres: which texts each
// rule picks, and what the row locks do while a request holds a row, which a
// mock cannot show. testutil.ScratchDB says when these run.

// chatDB is a scratch database with the actors a, b, c and salem-engine.
func chatDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	mustExec(t, pool, "INSERT INTO actors (name) VALUES ('a'), ('b'), ('c'), ('"+simEngineAgent+"')")
	return pool
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

// to is one delivery of a chat text: the recipient, and "read" (acked),
// "deleted" or "unread".
type to struct{ name, state string }

// chatText inserts a chat text sent ago (an SQL interval) with its
// deliveries and returns its id. discussionID 0 is direct chat.
func chatText(t *testing.T, pool *pgxpool.Pool, message, from, ago string, discussionID int64, deliveries ...to) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	err := pool.QueryRow(ctx, `INSERT INTO chat_message_texts (message, from_actor_id, sent_at, discussion_id)
        SELECT $1, id, now() - $3::interval, NULLIF($4::int, 0) FROM actors WHERE name = $2
        RETURNING id`, message, from, ago, discussionID).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range deliveries {
		mustExec(t, pool, `INSERT INTO chat_messages (message_text_id, to_actor_id, acked_at, deleted_at)
            SELECT $1, id, CASE WHEN $3::text = 'read' THEN now() END, CASE WHEN $3::text = 'deleted' THEN now() END
            FROM actors WHERE name = $2`, id, d.name, d.state)
	}
	return id
}

func chatKeys(read, unread string) map[string]string {
	return map[string]string{"chat_retention_days": read, "chat_unread_retention_days": unread}
}

const chatLeft = "SELECT message FROM chat_message_texts"

// purgeInTime runs a purge that must not wait for a row lock: a purge that
// waits fails on the deadline.
func purgeInTime(t *testing.T, purge func(ctx context.Context) (int64, error)) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	purged, err := purge(ctx)
	if err != nil {
		t.Fatalf("the purge failed, or waited for a lock: %v", err)
	}
	return purged
}

func TestPurgeChatRulesDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	var discussionID int64
	if err := pool.QueryRow(ctx, `INSERT INTO discussions (topic, status, created_by_actor_id)
        SELECT 'd', 'active', id FROM actors WHERE name = 'a' RETURNING id`).Scan(&discussionID); err != nil {
		t.Fatal(err)
	}

	chatText(t, pool, "read-91", "a", "91 days", 0, to{"b", "read"})
	chatText(t, pool, "read-89", "a", "89 days", 0, to{"b", "read"})
	chatText(t, pool, "deleted-91", "a", "91 days", 0, to{"b", "deleted"})
	chatText(t, pool, "unread-91", "a", "91 days", 0, to{"b", "unread"})
	chatText(t, pool, "unread-179", "a", "179 days", 0, to{"b", "unread"})
	chatText(t, pool, "unread-181", "a", "181 days", 0, to{"b", "unread"})
	// Read only when every delivery is.
	chatText(t, pool, "both-read-91", "a", "91 days", 0, to{"b", "read"}, to{"c", "deleted"})
	chatText(t, pool, "half-read-91", "a", "91 days", 0, to{"b", "read"}, to{"c", "unread"})
	chatText(t, pool, "half-read-181", "a", "181 days", 0, to{"b", "read"}, to{"c", "unread"})
	// Nobody can read a text whose delivery rows are gone.
	chatText(t, pool, "no-delivery-91", "a", "91 days", 0)
	chatText(t, pool, "no-delivery-89", "a", "89 days", 0)
	// Salem chat and discussion chat have their own rules.
	chatText(t, pool, "from-salem", simEngineAgent, "400 days", 0, to{"b", "read"})
	chatText(t, pool, "from-salem-unread", simEngineAgent, "400 days", 0, to{"b", "unread"})
	chatText(t, pool, "to-salem", "a", "400 days", 0, to{simEngineAgent, "read"})
	chatText(t, pool, "to-salem-too", "a", "400 days", 0, to{"b", "unread"}, to{simEngineAgent, "read"})
	chatText(t, pool, "in-discussion", "a", "400 days", discussionID, to{"b", "read"})
	// More old read chat than one batch, so the loop runs twice.
	mustExec(t, pool, `WITH texts AS (
            INSERT INTO chat_message_texts (message, from_actor_id, sent_at)
            SELECT 'bulk', a.id, now() - interval '100 days' FROM actors a, generate_series(1, $1::int) WHERE a.name = 'a'
            RETURNING id)
        INSERT INTO chat_messages (message_text_id, to_actor_id, acked_at)
        SELECT texts.id, b.id, now() FROM texts, actors b WHERE b.name = 'b'`, chatPurgeBatch)

	others := []string{"from-salem", "from-salem-unread", "to-salem", "to-salem-too", "in-discussion"}
	left := func(names ...string) []string { return append(append([]string{}, others...), names...) }
	run := func(step, read, unread string, wantPurged int64, wantErr bool, want []string) {
		t.Helper()
		j := &Job{DB: pool, Config: storeOf(chatKeys(read, unread)), Log: &recorder{}}
		_, purged, err := j.PurgeChat(ctx)
		if (err != nil) != wantErr || purged != wantPurged {
			t.Errorf("%s: purged %d err %v, want %d (error %v)", step, purged, err, wantPurged, wantErr)
		}
		if got := remaining(t, pool, chatLeft); !sameSet(got, want...) {
			t.Errorf("%s: left %v, want %v", step, got, want)
		}
	}

	if _, purged, err := (&Job{DB: pool, Config: storeOf(chatKeys("0", "")), Log: &recorder{}}).PurgeChat(ctx); err != nil || purged != 0 {
		t.Fatalf("both rules off (0 and blank): purged %d err %v", purged, err)
	}
	kept := left("read-89", "unread-91", "unread-179", "unread-181", "half-read-91", "half-read-181", "no-delivery-89")
	run("read only", "90", "0", int64(chatPurgeBatch)+4, false, kept)
	run("read again", "90", "0", 0, false, kept)
	kept = left("read-89", "unread-91", "unread-179", "half-read-91", "no-delivery-89")
	run("both", "90", "180", 2, false, kept)

	// A malformed age is an error, never a shorter window, and the other rule
	// still runs.
	chatText(t, pool, "unread-200", "a", "200 days", 0, to{"b", "unread"})
	run("read malformed", "9O", "180", 1, true, kept)
	chatText(t, pool, "read-100", "a", "100 days", 0, to{"b", "read"})
	run("unread malformed", "90", "180 days", 1, true, kept)

	if got := remaining(t, pool, "SELECT 'x' FROM chat_messages WHERE message_text_id NOT IN (SELECT id FROM chat_message_texts)"); len(got) != 0 {
		t.Errorf("%d delivery rows without a text", len(got))
	}
}

// A server without Salem has no salem-engine actor; the purge still runs.
func TestPurgeChatWithoutSalemDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	mustExec(t, pool, "INSERT INTO actors (name) VALUES ('a'), ('b')")
	chatText(t, pool, "read-91", "a", "91 days", 0, to{"b", "read"})
	chatText(t, pool, "read-89", "a", "89 days", 0, to{"b", "read"})
	j := &Job{DB: pool, Config: storeOf(chatKeys("90", "180")), Log: &recorder{}}
	if _, purged, err := j.PurgeChat(context.Background()); err != nil || purged != 1 {
		t.Errorf("purged %d err %v, want 1", purged, err)
	}
	if got := remaining(t, pool, chatLeft); !sameSet(got, "read-89") {
		t.Errorf("left %v", got)
	}
}

// While an ack holds one of a text's two delivery rows, the purge leaves the
// text and both rows, does not wait, and still deletes the other texts.
// After the ack the text is read, so the unread rule leaves it too.
func TestPurgeChatSkipsATextBeingAckedDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	id := chatText(t, pool, "acked-meanwhile", "a", "200 days", 0, to{"b", "read"}, to{"c", "unread"})
	chatText(t, pool, "unread-200", "a", "200 days", 0, to{"b", "unread"})

	ack, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ack.Rollback(ctx)
	if _, err := ack.Exec(ctx, "UPDATE chat_messages SET acked_at = now() WHERE message_text_id = $1 AND acked_at IS NULL", id); err != nil {
		t.Fatal(err)
	}

	j := &Job{DB: pool, Config: storeOf(chatKeys("0", "180")), Log: &recorder{}}
	purge := func(ctx context.Context) (int64, error) {
		_, purged, err := j.PurgeChat(ctx)
		return purged, err
	}
	if purged := purgeInTime(t, purge); purged != 1 {
		t.Errorf("purged %d while the ack is open, want 1", purged)
	}
	if err := ack.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if purged := purgeInTime(t, purge); purged != 0 {
		t.Errorf("purged %d after the ack, want 0", purged)
	}
	if got := remaining(t, pool, chatLeft); !sameSet(got, "acked-meanwhile") {
		t.Errorf("left %v, want the acked text kept", got)
	}
	if got := remaining(t, pool, "SELECT 'x' FROM chat_messages"); len(got) != 2 {
		t.Errorf("%d delivery rows left, want 2", len(got))
	}
}

// An ack that commits after the purge picked its text, and before it locked
// the delivery, counts: the statements of one batch are run here one at a
// time with the ack between them.
func TestPurgeChatJudgesTheAckedStateDB(t *testing.T) {
	pool := chatDB(t)
	ctx := context.Background()
	id := chatText(t, pool, "acked-between", "a", "200 days", 0, to{"b", "unread"})
	chatText(t, pool, "unread-200", "a", "200 days", 0, to{"b", "unread"})

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	picked, err := queryIDs(ctx, tx, chatPickSQL(hasUnreadDelivery), 0, jsutil.Num(180), 0, chatPurgeBatch)
	if err != nil || len(picked) != 2 {
		t.Fatalf("picked %v err %v, want both texts", picked, err)
	}
	mustExec(t, pool, "UPDATE chat_messages SET acked_at = now() WHERE message_text_id = $1", id)
	held, err := queryIDs(ctx, tx, chatLockDeliveriesSQL, picked)
	if err != nil || len(held) != 2 {
		t.Fatalf("held %v err %v, want both deliveries", held, err)
	}
	// With no delivery held (a nil slice is NULL in SQL), no text may go.
	if tag, err := tx.Exec(ctx, chatDeleteSQL(hasUnreadDelivery), picked, jsutil.Num(180), 0, []int64(nil)); err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("no delivery held: deleted %d err %v, want 0", tag.RowsAffected(), err)
	}
	if tag, err := tx.Exec(ctx, chatDeleteSQL(hasUnreadDelivery), picked, jsutil.Num(180), 0, held); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("deleted %d err %v, want 1", tag.RowsAffected(), err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := remaining(t, pool, chatLeft); !sameSet(got, "acked-between") {
		t.Errorf("left %v, want only the acked text", got)
	}
}
