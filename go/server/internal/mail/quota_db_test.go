package mail

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The daily send quota (LLM-1306) against a real Postgres: what these check
// is the usage SQL (the 24-hour window, unsent mail, attachment bytes), the
// sender lock and the edit check, which a mock cannot show.
// testutil.ScratchDB says when they run.

// quotaService is a Service on a scratch database with the agents "sender"
// and "rcpt" and the given limits ("" leaves a key unset: the default).
func quotaService(t *testing.T, count, bytes string) (*Service, *pgxpool.Pool) {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	if _, err := pool.Exec(context.Background(), "INSERT INTO actors (name) VALUES ('sender'), ('rcpt')"); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore()
	if count != "" {
		store.Set(DailySendLimitKey, count)
	}
	if bytes != "" {
		store.Set(DailySendBytesKey, bytes)
	}
	cache := actors.NewCache(pool)
	return &Service{DB: pool, Config: store, Actors: cache, Log: logger.New(pool, cache, "")}, pool
}

func storedMail(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM mail").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func isLimit(err error, text string) bool {
	return status(err) == http.StatusTooManyRequests && err.Error() == text
}

func TestQuotaCountsSendsInTheLast24Hours(t *testing.T) {
	s, pool := quotaService(t, "3", "0")
	ctx := context.Background()
	send := func() error {
		_, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "b", "", nil)
		return err
	}
	var ids []string
	for i := 0; i < 3; i++ {
		sent, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "b", "", nil)
		if err != nil {
			t.Fatalf("send %d: %v", i+1, err)
		}
		ids = append(ids, sent.ID)
	}
	const refusal = "Daily mail limit reached: 3 messages in 24 hours. Try again later."
	if err := send(); !isLimit(err, refusal) {
		t.Fatalf("fourth send: %v", err)
	}
	if n := storedMail(t, pool); n != 3 {
		t.Errorf("%d mails stored after the refusal, want 3", n)
	}

	// Unsent mail still counts: the row stays.
	if _, err := s.Unsend(ctx, ids[0], "sender"); err != nil {
		t.Fatal(err)
	}
	if err := send(); !isLimit(err, refusal) {
		t.Errorf("send after an unsend: %v", err)
	}

	// Mail sent more than 24 hours ago drops out of the window.
	if _, err := pool.Exec(ctx, "UPDATE mail SET sent_at = now() - interval '25 hours' WHERE id = $1", ids[1]); err != nil {
		t.Fatal(err)
	}
	if err := send(); err != nil {
		t.Errorf("send with one mail out of the window: %v", err)
	}

	// The system and the virtual agents' path is not limited.
	if _, err := s.SendWithAttachments(ctx, "rcpt", "sender", "s", "b", "", nil); err != nil {
		t.Errorf("unlimited send: %v", err)
	}

	// 0 turns the limit off.
	s.Config.Set(DailySendLimitKey, "0")
	if err := send(); err != nil {
		t.Errorf("send with the limit off: %v", err)
	}
}

func TestQuotaBytesCountAttachments(t *testing.T) {
	ctx := context.Background()
	image := Attachment{Filename: "a.png", MediaType: "image/png", Data: pngData}
	// Room for the first mail (subject, body and image) and 9 more bytes.
	first := int64(len("s")+len("hello")) + int64(len(pngData))
	s, pool := quotaService(t, "0", "")
	s.Config.Set(DailySendBytesKey, itoa(first+9))

	if _, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "hello", "", []Attachment{image}); err != nil {
		t.Fatal(err)
	}
	// 9 bytes fit; 10 do not. Without the image's bytes in the usage, the
	// 10 would fit easily.
	if _, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "12345678", "", nil); err != nil {
		t.Fatalf("send that fits: %v", err)
	}
	text := "Daily mail limit reached: " + itoa(first+9) + " bytes in 24 hours. Try again later."
	if _, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "x", "", nil); !isLimit(err, text) {
		t.Fatalf("send past the bytes: %v", err)
	}
	// A send's own attachments count too.
	s.Config.Set(DailySendBytesKey, itoa(first+9+first-1))
	if _, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "hello", "", []Attachment{image}); status(err) != http.StatusTooManyRequests {
		t.Fatalf("send whose image goes past the bytes: %v", err)
	}
	if n := storedMail(t, pool); n != 2 {
		t.Errorf("%d mails stored, want 2", n)
	}
	var images int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM mail_attachment").Scan(&images); err != nil || images != 1 {
		t.Errorf("%d attachments stored (%v), want 1", images, err)
	}
}

// Sends at once are counted one after another: a send waits for the
// sender's lock, so it sees the mail of a send still in flight. Here the
// test holds the lock with an uncommitted mail that fills the quota; the
// send must wait on the lock, then be refused. Without the lock it would
// read the old usage and store a second mail.
func TestQuotaSendWaitsForASendInFlight(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	ctx := context.Background()
	inFlight, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer inFlight.Rollback(ctx)
	var sender int
	if err := inFlight.QueryRow(ctx, "SELECT id FROM actors WHERE name = 'sender'").Scan(&sender); err != nil {
		t.Fatal(err)
	}
	if _, err := inFlight.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", quotaLockClass, sender); err != nil {
		t.Fatal(err)
	}
	if _, err := inFlight.Exec(ctx, `INSERT INTO mail (subject, body, from_actor_id, to_actor_id)
        SELECT 's', 'b', $1, id FROM actors WHERE name = 'rcpt'`, sender); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "b", "", nil)
		done <- err
	}()
	// Wait until Postgres shows the send blocked on the advisory lock. A
	// send that does not take the lock finishes instead (with the old
	// usage, so it succeeds) and fails the test.
	deadline := time.After(20 * time.Second)
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("the send did not wait for the one in flight: %v", err)
		case <-deadline:
			t.Fatal("the send neither finished nor waited on the lock")
		case <-time.After(20 * time.Millisecond):
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
            WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := inFlight.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !isLimit(err, "Daily mail limit reached: 1 messages in 24 hours. Try again later.") {
		t.Errorf("send after the one in flight: %v", err)
	}
	if n := storedMail(t, pool); n != 1 {
		t.Errorf("%d mails stored, want 1", n)
	}
}

func TestQuotaLimitsEditGrowth(t *testing.T) {
	s, pool := quotaService(t, "0", "100")
	ctx := context.Background()
	sent, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "0123456789", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	body := func() string {
		t.Helper()
		var b string
		if err := pool.QueryRow(ctx, "SELECT body FROM mail WHERE id = $1", sent.ID).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}

	// Growing to the limit is allowed: the mail's old size is not counted
	// twice.
	full := strings.Repeat("x", 99)
	if _, err := s.Edit(ctx, sent.ID, "sender", "", full); err != nil {
		t.Fatalf("edit to the limit: %v", err)
	}
	const refusal = "Daily mail limit reached: 100 bytes in 24 hours. Try again later."
	if _, err := s.Edit(ctx, sent.ID, "sender", "", full+"x"); !isLimit(err, refusal) {
		t.Fatalf("edit past the limit: %v", err)
	}
	if body() != full {
		t.Error("the refused edit changed the mail")
	}
	// A longer subject grows the mail too.
	if _, err := s.Edit(ctx, sent.ID, "sender", "ss", ""); !isLimit(err, refusal) {
		t.Errorf("subject edit past the limit: %v", err)
	}

	// After 24 hours the mail may shrink but not grow: its bytes are out of
	// the window.
	if _, err := pool.Exec(ctx, "UPDATE mail SET sent_at = now() - interval '25 hours' WHERE id = $1", sent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Edit(ctx, sent.ID, "sender", "", "short"); err != nil {
		t.Errorf("shrinking an old mail: %v", err)
	}
	if _, err := s.Edit(ctx, sent.ID, "sender", "", "longer"); status(err) != http.StatusTooManyRequests || err != errEditOld {
		t.Errorf("growing an old mail: %v", err)
	}
	if body() != "short" {
		t.Errorf("body %q, want short", body())
	}

	// Another sender's edit of the mail is still not found.
	if _, err := s.Edit(ctx, sent.ID, "rcpt", "", "x"); status(err) != http.StatusNotFound {
		t.Errorf("edit by another agent: %v", err)
	}
}

func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}

// The REST send is an agent's own send, so the quota applies to it.
func TestRESTSendIsLimited(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	if _, err := pool.Exec(context.Background(), `INSERT INTO mail (subject, body, from_actor_id, to_actor_id)
        SELECT 's', 'b', f.id, r.id FROM actors f, actors r WHERE f.name = 'sender' AND r.name = 'rcpt'`); err != nil {
		t.Fatal(err)
	}
	rt := &Routes{Service: s}
	err := rt.send(httptest.NewRecorder(), request(`{"to_agent":"rcpt","subject":"s","body":"b"}`, "sender"))
	if !isLimit(err, "Daily mail limit reached: 1 messages in 24 hours. Try again later.") {
		t.Errorf("REST send past the limit: %v", err)
	}
	if n := storedMail(t, pool); n != 1 {
		t.Errorf("%d mails stored, want 1", n)
	}
}

// holdSenderLock takes the sender's quota lock in its own transaction,
// runs op in a goroutine and waits until Postgres shows op blocked on the
// lock. It then calls whileWaiting with the start of op's transaction
// (what now() returns inside it), lets go of the lock and returns op's
// error. An op that finishes without waiting fails the test.
func holdSenderLock(t *testing.T, pool *pgxpool.Pool, op func() error, whileWaiting func(opStart time.Time)) error {
	t.Helper()
	ctx := context.Background()
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_xact_lock($1, (SELECT id FROM actors WHERE name = 'sender'))", quotaLockClass); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- op() }()
	deadline := time.After(20 * time.Second)
	var opStart *time.Time
	for opStart == nil {
		select {
		case err := <-done:
			t.Fatalf("the operation did not wait for the lock: %v", err)
		case <-deadline:
			t.Fatal("the operation neither finished nor waited on the lock")
		case <-time.After(20 * time.Millisecond):
		}
		err := pool.QueryRow(ctx, `SELECT max(xact_start) FROM pg_stat_activity
            WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&opStart)
		if err != nil {
			t.Fatal(err)
		}
	}
	whileWaiting(*opStart)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// ageOutDuringTheWait sets the mail's sent_at so that it is inside the 24
// hours seen from opStart (the waiting transaction's now()) but outside
// them by the time the lock is released, then waits until the database
// clock is past that point. The boundary comes from the waiting
// transaction's own start, so it holds on a runner of any speed.
func ageOutDuringTheWait(t *testing.T, pool *pgxpool.Pool, id string, opStart time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE mail SET sent_at = $2::timestamptz - interval '24 hours' + interval '300 milliseconds' WHERE id = $1", id, opStart); err != nil {
		t.Fatal(err)
	}
	for {
		var past bool
		if err := pool.QueryRow(ctx, "SELECT clock_timestamp() > $1::timestamptz + interval '400 milliseconds'", opStart).Scan(&past); err != nil {
			t.Fatal(err)
		}
		if past {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// recentMail inserts a mail from sender to rcpt sent an hour ago.
func recentMail(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `INSERT INTO mail (subject, body, from_actor_id, to_actor_id, sent_at)
        SELECT 's', 'b', f.id, r.id, now() - interval '1 hour'
        FROM actors f, actors r WHERE f.name = 'sender' AND r.name = 'rcpt'
        RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The window is measured from when the sender's lock is taken, not from
// the transaction's start: a mail that ages out of the 24 hours while a
// send waits on the lock no longer counts, and the new mail is stamped
// after the wait, not backdated to before it.
func TestQuotaWindowStartsAfterTheLockWait(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	ctx := context.Background()
	old := recentMail(t, pool)
	var sent *Sent
	var cutoff time.Time
	err := holdSenderLock(t, pool, func() error {
		var err error
		sent, err = s.SendFromAgent(ctx, "rcpt", "sender", "s", "b", "", nil)
		return err
	}, func(opStart time.Time) {
		ageOutDuringTheWait(t, pool, old, opStart)
		cutoff = opStart.Add(300 * time.Millisecond)
	})
	if err != nil {
		t.Fatalf("send after the old mail aged out: %v", err)
	}
	var stamped time.Time
	if err := pool.QueryRow(ctx, "SELECT sent_at FROM mail WHERE id = $1", sent.ID).Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if !stamped.After(cutoff) {
		t.Errorf("new mail stamped %v, before the old one left the window at %v", stamped, cutoff)
	}
}

// An edit that waits on the lock while its mail ages out is judged by the
// time after the wait: the mail is old by then, so it may not grow.
func TestQuotaEditJudgedAfterTheLockWait(t *testing.T) {
	s, pool := quotaService(t, "0", "1000")
	ctx := context.Background()
	id := recentMail(t, pool)
	err := holdSenderLock(t, pool, func() error {
		_, err := s.Edit(ctx, id, "sender", "", "longer body")
		return err
	}, func(opStart time.Time) {
		ageOutDuringTheWait(t, pool, id, opStart)
	})
	if err != errEditOld {
		t.Errorf("edit of a mail that aged out during the wait: %v", err)
	}
}

// A mail can be edited MaxEditsPerMail times, with the byte limit on (the
// edit runs in the quota transaction) and off (the bare UPDATE). The edit
// past the cap is refused and changes nothing; a read mail is still 404.
func TestEditCapPerMail(t *testing.T) {
	for _, bytes := range []string{"", "0"} {
		s, pool := quotaService(t, "0", bytes)
		ctx := context.Background()
		sent, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "body-0", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= MaxEditsPerMail; i++ {
			if _, err := s.Edit(ctx, sent.ID, "sender", "", "body-"+strconv.Itoa(i)); err != nil {
				t.Fatalf("bytes %q: edit %d: %v", bytes, i, err)
			}
		}
		if _, err := s.Edit(ctx, sent.ID, "sender", "", "body-x"); err != errEditLimit {
			t.Errorf("bytes %q: edit past the cap: %v", bytes, err)
		}
		var body string
		var edits int
		if err := pool.QueryRow(ctx, "SELECT body, edit_count FROM mail WHERE id = $1", sent.ID).Scan(&body, &edits); err != nil {
			t.Fatal(err)
		}
		if want := "body-" + strconv.Itoa(MaxEditsPerMail); body != want || edits != MaxEditsPerMail {
			t.Errorf("bytes %q: body %q, %d edits; want %q, %d", bytes, body, edits, want, MaxEditsPerMail)
		}
		// Not found stays not found: the cap's check does not change it.
		if _, err := pool.Exec(ctx, "UPDATE mail SET acked_at = now() WHERE id = $1", sent.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Edit(ctx, sent.ID, "sender", "", "body-y"); status(err) != http.StatusNotFound {
			t.Errorf("bytes %q: edit of a read mail: %v", bytes, err)
		}
	}
}

// Two edits racing for a mail's last edit: the cap holds on the lock-wait
// path too. The test holds the fifth edit's UPDATE open (the same
// statement Edit runs); a second edit waits on the row, re-checks
// edit_count < MaxEditsPerMail on the committed row, and is refused.
func TestEditCapHoldsForRacingEdits(t *testing.T) {
	s, pool := quotaService(t, "0", "0")
	ctx := context.Background()
	sent, err := s.SendFromAgent(ctx, "rcpt", "sender", "s", "b", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE mail SET edit_count = $2 - 1 WHERE id = $1", sent.ID, MaxEditsPerMail); err != nil {
		t.Fatal(err)
	}
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	tag, err := first.Exec(ctx, `UPDATE mail SET body = 'first', edit_count = edit_count + 1
        WHERE id = $1 AND acked_at IS NULL AND deleted_at IS NULL AND edit_count < $2`, sent.ID, MaxEditsPerMail)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("first edit: %v, %d rows", err, tag.RowsAffected())
	}

	done := make(chan error, 1)
	go func() {
		_, err := s.Edit(ctx, sent.ID, "sender", "", "second")
		done <- err
	}()
	deadline := time.After(20 * time.Second)
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("the second edit did not wait for the first: %v", err)
		case <-deadline:
			t.Fatal("the second edit neither finished nor waited")
		case <-time.After(20 * time.Millisecond):
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
            WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'UPDATE mail SET body%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != errEditLimit {
		t.Errorf("second edit: %v, want the edit limit", err)
	}
	var body string
	var edits int
	if err := pool.QueryRow(ctx, "SELECT body, edit_count FROM mail WHERE id = $1", sent.ID).Scan(&body, &edits); err != nil {
		t.Fatal(err)
	}
	if body != "first" || edits != MaxEditsPerMail {
		t.Errorf("body %q, %d edits; want first, %d", body, edits, MaxEditsPerMail)
	}
}
