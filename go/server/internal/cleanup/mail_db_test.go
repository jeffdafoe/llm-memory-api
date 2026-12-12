package cleanup

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The mail retention purge (LLM-1306) against a real Postgres: which rows
// each rule picks, the attachment cascade and the in_reply_to foreign key,
// which a mock cannot show. testutil.ScratchDB says when it runs.

// mailRow inserts a mail from a to b sent ago (an SQL interval) and returns
// its id. state is "read", "unsent" or "unread"; replyTo "" is none.
func mailRow(t *testing.T, pool *pgxpool.Pool, subject, ago, state, replyTo string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(), `INSERT INTO mail (subject, body, from_actor_id, to_actor_id, sent_at, acked_at, deleted_at, in_reply_to)
        SELECT $1, 'b', a.id, b.id, now() - $2::interval,
               CASE WHEN $3 = 'read' THEN now() END,
               CASE WHEN $3 = 'unsent' THEN now() END,
               NULLIF($4, '')::uuid
        FROM actors a, actors b WHERE a.name = 'a' AND b.name = 'b'
        RETURNING id`, subject, ago, state, replyTo).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mailKeys(read, unread string) map[string]string {
	return map[string]string{"mail_retention_days": read, "mail_unread_retention_days": unread}
}

func TestPurgeMailRules(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "INSERT INTO actors (name) VALUES ('a'), ('b')"); err != nil {
		t.Fatal(err)
	}
	oldRead := mailRow(t, pool, "read-old", "91 days", "read", "")
	mailRow(t, pool, "read-new", "89 days", "read", "")
	mailRow(t, pool, "unsent-old", "91 days", "unsent", "")
	mailRow(t, pool, "unread-91", "91 days", "unread", "")
	mailRow(t, pool, "unread-old", "181 days", "unread", "")
	mailRow(t, pool, "unread-179", "179 days", "unread", "")
	// A kept reply to a purged mail loses its link instead of blocking the
	// delete.
	mailRow(t, pool, "reply-new", "1 day", "read", oldRead)
	if _, err := pool.Exec(ctx, `INSERT INTO mail_attachment (mail_id, position, filename, media_type, size_bytes, data)
        VALUES ($1, 0, 'a.png', 'image/png', 3, '\x010203')`, oldRead); err != nil {
		t.Fatal(err)
	}
	// More old read mail than one batch, so the loop runs twice.
	if _, err := pool.Exec(ctx, `INSERT INTO mail (subject, body, from_actor_id, to_actor_id, sent_at, acked_at)
        SELECT 'bulk', 'b', a.id, b.id, now() - interval '100 days', now()
        FROM actors a, actors b, generate_series(1, $1) WHERE a.name = 'a' AND b.name = 'b'`, mailPurgeBatch); err != nil {
		t.Fatal(err)
	}

	// The unread rule off: only read and unsent mail goes.
	j := &Job{DB: pool, Config: storeOf(mailKeys("90", "0")), Log: &recorder{}}
	_, purged, err := j.PurgeMail(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if purged != int64(mailPurgeBatch)+2 {
		t.Errorf("purged %d, want %d", purged, mailPurgeBatch+2)
	}
	if got := remaining(t, pool, "SELECT subject FROM mail"); !sameSet(got, "read-new", "unread-91", "unread-old", "unread-179", "reply-new") {
		t.Errorf("left %v", got)
	}
	if got := remaining(t, pool, "SELECT filename FROM mail_attachment"); len(got) != 0 {
		t.Errorf("attachments left %v", got)
	}
	if got := remaining(t, pool, "SELECT subject FROM mail WHERE in_reply_to IS NOT NULL"); len(got) != 0 {
		t.Errorf("replies still linked: %v", got)
	}

	// Both rules on.
	j.Config = storeOf(mailKeys("90", "180"))
	result, purged, err := j.PurgeMail(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if purged != 1 {
		t.Errorf("second run purged %d, want 1 (%v)", purged, result)
	}
	if got := remaining(t, pool, "SELECT subject FROM mail"); !sameSet(got, "read-new", "unread-91", "unread-179", "reply-new") {
		t.Errorf("left %v", got)
	}

	// A malformed age is an error, never a shorter window, and the other
	// rule still runs.
	mailRow(t, pool, "unread-older", "200 days", "unread", "")
	j.Config = storeOf(mailKeys("9O", "180"))
	if _, purged, err := j.PurgeMail(ctx); err == nil || purged != 1 {
		t.Errorf("malformed mail_retention_days: err %v, purged %d; want an error and the unread rule's 1", err, purged)
	}
	if got := remaining(t, pool, "SELECT subject FROM mail"); !sameSet(got, "read-new", "unread-91", "unread-179", "reply-new") {
		t.Errorf("left %v", got)
	}
}

// A mail acked while the purge runs is judged as acked. With read
// retention off, an unread mail past the unread age that is being acked
// must stay: the purge may skip it or re-check it, never delete it on its
// old, unread state.
func TestPurgeMailSkipsAMailAckedMeanwhile(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "INSERT INTO actors (name) VALUES ('a'), ('b')"); err != nil {
		t.Fatal(err)
	}
	id := mailRow(t, pool, "acked-meanwhile", "200 days", "unread", "")

	ack, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ack.Rollback(ctx)
	if _, err := ack.Exec(ctx, "UPDATE mail SET acked_at = now() WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}

	j := &Job{DB: pool, Config: storeOf(mailKeys("0", "180")), Log: &recorder{}}
	done := make(chan error, 1)
	go func() {
		_, _, err := j.PurgeMail(ctx)
		done <- err
	}()
	// Let the purge either finish (it skipped the row) or block on the
	// ack's row lock, then commit the ack.
	finished := false
	deadline := time.After(20 * time.Second)
	for blocked := false; !blocked && !finished; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			finished = true
			continue
		case <-deadline:
			t.Fatal("the purge neither finished nor waited")
		case <-time.After(20 * time.Millisecond):
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
            WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'DELETE FROM mail%')`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
	}
	if err := ack.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !finished {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := remaining(t, pool, "SELECT subject FROM mail"); !sameSet(got, "acked-meanwhile") {
		t.Errorf("left %v, want the acked mail kept", got)
	}
}
