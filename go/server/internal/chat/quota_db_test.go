package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The daily send quota (LLM-1313) against a real Postgres: what these check
// is the usage SQL (the 24-hour window, the bytes), the exemptions and the
// sender lock, which a mock cannot show. testutil.ScratchDB says when they
// run.

// quotaService is a Service on a scratch database with the agents "sender",
// "rcpt" and "salem-engine" and the given limits ("" leaves a key unset:
// the default).
func quotaService(t *testing.T, count, bytes string) (*Service, *pgxpool.Pool) {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	if _, err := pool.Exec(context.Background(), "INSERT INTO actors (name) VALUES ('sender'), ('rcpt'), ('salem-engine')"); err != nil {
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

// clientSend is a client's text message from "from" to rcpt.
func clientSend(s *Service, from, message string) error {
	_, _, err := s.SendFromClient(context.Background(), SendInput{FromAgent: from, ToAgents: To("rcpt"), Message: &message})
	return err
}

func storedTexts(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM chat_message_texts").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func isLimit(err error, text string) bool {
	return status(err) == http.StatusTooManyRequests && err.Error() == text
}

func TestQuotaCountsMessagesInTheLast24Hours(t *testing.T) {
	s, pool := quotaService(t, "3", "0")
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := clientSend(s, "sender", "hi"); err != nil {
			t.Fatalf("send %d: %v", i+1, err)
		}
	}
	const refusal = "Daily chat limit reached: 3 messages in 24 hours. Try again later."
	if err := clientSend(s, "sender", "hi"); !isLimit(err, refusal) {
		t.Fatalf("fourth send: %v", err)
	}
	if n := storedTexts(t, pool); n != 3 {
		t.Errorf("%d messages stored after the refusal, want 3", n)
	}

	// A deleted delivery keeps its text row, so it still counts.
	if _, err := pool.Exec(ctx, "UPDATE chat_messages SET deleted_at = now()"); err != nil {
		t.Fatal(err)
	}
	if err := clientSend(s, "sender", "hi"); !isLimit(err, refusal) {
		t.Errorf("send after deleting the deliveries: %v", err)
	}

	// A message sent more than 24 hours ago no longer counts.
	if _, err := pool.Exec(ctx, `UPDATE chat_message_texts SET sent_at = now() - interval '25 hours'
        WHERE id = (SELECT min(id) FROM chat_message_texts)`); err != nil {
		t.Fatal(err)
	}
	if err := clientSend(s, "sender", "hi"); err != nil {
		t.Errorf("send after one aged out: %v", err)
	}

	// The limit is per sender.
	if _, err := pool.Exec(ctx, "INSERT INTO actors (name) VALUES ('other')"); err != nil {
		t.Fatal(err)
	}
	if err := clientSend(s, "other", "hi"); err != nil {
		t.Errorf("another sender: %v", err)
	}
}

// A tool_call_results send writes one row per result and counts that many.
func TestQuotaCountsEveryToolResult(t *testing.T) {
	s, pool := quotaService(t, "3", "0")
	ctx := context.Background()
	results := func(n int) SendInput {
		in := SendInput{FromAgent: "sender", ToAgents: To("rcpt")}
		for i := 0; i < n; i++ {
			in.ToolCallResults = append(in.ToolCallResults, ToolCallResult{ID: "c", Content: "r"})
		}
		return in
	}
	if _, _, err := s.SendFromClient(ctx, results(2)); err != nil {
		t.Fatalf("two results: %v", err)
	}
	if _, _, err := s.SendFromClient(ctx, results(2)); !isLimit(err, "Daily chat limit reached: 3 messages in 24 hours. Try again later.") {
		t.Fatalf("two more results past the limit: %v", err)
	}
	if _, _, err := s.SendFromClient(ctx, results(1)); err != nil {
		t.Errorf("one result to the limit: %v", err)
	}
	if n := storedTexts(t, pool); n != 3 {
		t.Errorf("%d rows stored, want 3", n)
	}
}

// The bytes are the stored UTF-8 bytes of message, tool_calls and
// tool_call_id.
func TestQuotaCountsBytes(t *testing.T) {
	s, pool := quotaService(t, "0", "20")
	ctx := context.Background()
	const refusal = "Daily chat limit reached: 20 bytes in 24 hours. Try again later."
	// "é" is 2 bytes: 10 in all.
	if err := clientSend(s, "sender", "éééé12"); err != nil {
		t.Fatal(err)
	}
	if err := clientSend(s, "sender", "12345678901"); !isLimit(err, refusal) {
		t.Fatalf("send to 21 bytes: %v", err)
	}
	// tool_call_id counts: 7 + 2 = 9, 19 in all.
	message, id := "1234567", "c1"
	if _, _, err := s.SendFromClient(ctx, SendInput{FromAgent: "sender", ToAgents: To("rcpt"), Message: &message, ToolCallID: &id}); err != nil {
		t.Fatalf("send to 19 bytes: %v", err)
	}
	if err := clientSend(s, "sender", "12"); !isLimit(err, refusal) {
		t.Fatalf("send to 21 bytes: %v", err)
	}
	if err := clientSend(s, "sender", "1"); err != nil {
		t.Errorf("send to the limit: %v", err)
	}
	if n := storedTexts(t, pool); n != 3 {
		t.Errorf("%d messages stored, want 3", n)
	}
}

// tool_calls is charged in the text form Postgres stores, both for the new
// send and in the usage, so a send that passes never leaves the sender
// past the limit.
func TestQuotaCountsToolCalls(t *testing.T) {
	ctx := context.Background()
	// Stored as jsonb, the 9-byte array reads back as `[{"a": 1}]`, 10
	// bytes, so this send costs 11 with its message: refused at a 10-byte
	// limit, though 1 + 9 bytes were sent.
	message := "x"
	withCalls := SendInput{FromAgent: "sender", ToAgents: To("rcpt"), Message: &message, ToolCalls: []byte(`[{"a":1}]`)}
	tight, pool := quotaService(t, "0", "10")
	if _, _, err := tight.SendFromClient(ctx, withCalls); !isLimit(err, "Daily chat limit reached: 10 bytes in 24 hours. Try again later.") {
		t.Fatalf("send of 11 stored bytes at a 10-byte limit: %v", err)
	}
	if n := storedTexts(t, pool); n != 0 {
		t.Fatalf("%d messages stored after the refusal, want 0", n)
	}
	exact, _ := quotaService(t, "0", "11")
	if _, _, err := exact.SendFromClient(ctx, withCalls); err != nil {
		t.Fatalf("send of 11 stored bytes at an 11-byte limit: %v", err)
	}

	s, _ := quotaService(t, "0", "40")
	if _, _, err := s.SendFromClient(ctx, withCalls); err != nil {
		t.Fatal(err)
	}
	// 11 bytes are used, so 29 more reach the limit and 30 pass it.
	if err := clientSend(s, "sender", strings.Repeat("x", 30)); !isLimit(err, "Daily chat limit reached: 40 bytes in 24 hours. Try again later.") {
		t.Fatalf("send past the limit: %v", err)
	}
	if err := clientSend(s, "sender", strings.Repeat("x", 29)); err != nil {
		t.Errorf("send to the limit: %v", err)
	}
}

func TestQuotaZeroIsOff(t *testing.T) {
	s, _ := quotaService(t, "0", "0")
	for i := 0; i < 5; i++ {
		if err := clientSend(s, "sender", "hi"); err != nil {
			t.Fatalf("send %d with the quota off: %v", i+1, err)
		}
	}
}

// salem-engine sends every salem turn through the client route; it is not
// counted. The server's own sends (Send) are not checked, but their rows
// count toward their sender's window.
func TestQuotaExemptions(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := clientSend(s, "salem-engine", "tick"); err != nil {
			t.Fatalf("salem-engine send %d: %v", i+1, err)
		}
	}
	message := "reply"
	for i := 0; i < 2; i++ {
		if _, _, err := s.Send(ctx, SendInput{FromAgent: "sender", ToAgents: To("rcpt"), Message: &message}); err != nil {
			t.Fatalf("server send %d: %v", i+1, err)
		}
	}
	if err := clientSend(s, "sender", "hi"); !isLimit(err, "Daily chat limit reached: 1 messages in 24 hours. Try again later.") {
		t.Errorf("client send after two server sends: %v", err)
	}
	if n := storedTexts(t, pool); n != 5 {
		t.Errorf("%d messages stored, want 5", n)
	}
}

// salem-engine's posts in a discussion are checked: PurgeSimChat never
// purges discussion chat.
func TestQuotaChecksSalemEngineInDiscussions(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO discussions (id, topic, created_by_actor_id) SELECT 7, 'town', id FROM actors WHERE name = 'sender';
        INSERT INTO discussion_participants (discussion_id, actor_id, status)
        SELECT 7, id, 'joined' FROM actors WHERE name IN ('salem-engine', 'rcpt')`); err != nil {
		t.Fatal(err)
	}
	post := func() error {
		message := "in the square"
		_, _, err := s.SendFromClient(ctx, SendInput{FromAgent: "salem-engine", DiscussionID: 7, Message: &message, NoTrigger: true})
		return err
	}
	if err := post(); err != nil {
		t.Fatalf("first discussion post: %v", err)
	}
	if err := post(); !isLimit(err, "Daily chat limit reached: 1 messages in 24 hours. Try again later.") {
		t.Errorf("second discussion post: %v", err)
	}
	// Outside the discussion salem-engine is still not checked.
	if err := clientSend(s, "salem-engine", "tick"); err != nil {
		t.Errorf("salem-engine send outside the discussion: %v", err)
	}
}

// The REST route is a client send: the quota applies, and salem-engine
// still passes.
func TestRESTSendIsLimited(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	rt := &Routes{Service: s}
	send := func(agent string) error {
		return rt.send(httptest.NewRecorder(), request(`{"to_agents":["rcpt"],"message":"hi"}`, agent))
	}
	if err := send("sender"); err != nil {
		t.Fatalf("first REST send: %v", err)
	}
	if err := send("sender"); !isLimit(err, "Daily chat limit reached: 1 messages in 24 hours. Try again later.") {
		t.Errorf("REST send past the limit: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := send("salem-engine"); err != nil {
			t.Errorf("salem-engine REST send %d: %v", i+1, err)
		}
	}
	if n := storedTexts(t, pool); n != 3 {
		t.Errorf("%d messages stored, want 3", n)
	}
}

// holdSenderLock takes the sender's quota lock in its own transaction and
// runs inLock in it, runs op in a goroutine and waits until Postgres shows
// op blocked on the lock. It then calls whileWaiting with the start of op's
// transaction (what now() returns inside it), commits the holder and
// returns op's error. An op that finishes without waiting fails the test.
func holdSenderLock(t *testing.T, pool *pgxpool.Pool, inLock string, op func() error, whileWaiting func(opStart time.Time)) error {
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
	if inLock != "" {
		if _, err := holder.Exec(ctx, inLock); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- op() }()
	deadline := time.After(20 * time.Second)
	var opStart *time.Time
	for opStart == nil {
		select {
		case err := <-done:
			t.Fatalf("the send did not wait for the lock: %v", err)
		case <-deadline:
			t.Fatal("the send neither finished nor waited on the lock")
		case <-time.After(20 * time.Millisecond):
		}
		err := pool.QueryRow(ctx, `SELECT max(xact_start) FROM pg_stat_activity
            WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&opStart)
		if err != nil {
			t.Fatal(err)
		}
	}
	if whileWaiting != nil {
		whileWaiting(*opStart)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// insertRecent is a message from sender to nobody, sent an hour ago.
const insertRecent = `INSERT INTO chat_message_texts (message, from_actor_id, sent_at)
    SELECT 'hi', id, now() - interval '1 hour' FROM actors WHERE name = 'sender'`

// A send waits for a send in flight and sees its rows: two sends at once
// cannot both pass on the same usage.
func TestQuotaSendWaitsForASendInFlight(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	err := holdSenderLock(t, pool, insertRecent, func() error {
		return clientSend(s, "sender", "hi")
	}, nil)
	if !isLimit(err, "Daily chat limit reached: 1 messages in 24 hours. Try again later.") {
		t.Errorf("send after the one in flight: %v", err)
	}
	if n := storedTexts(t, pool); n != 1 {
		t.Errorf("%d messages stored, want 1", n)
	}
}

// The window is measured from when the sender's lock is taken, not from the
// transaction's start: a message that ages out of the 24 hours while a send
// waits on the lock no longer counts, and the new message is stamped after
// the wait, not backdated to before it.
func TestQuotaWindowStartsAfterTheLockWait(t *testing.T) {
	s, pool := quotaService(t, "1", "0")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, insertRecent); err != nil {
		t.Fatal(err)
	}
	var cutoff time.Time
	err := holdSenderLock(t, pool, "", func() error {
		return clientSend(s, "sender", "new")
	}, func(opStart time.Time) {
		// Inside the 24 hours seen from the waiting transaction's now(),
		// outside them once the database clock is 400 ms past it. The
		// boundary comes from the waiting transaction's own start, so it
		// holds on a runner of any speed.
		if _, err := pool.Exec(ctx, "UPDATE chat_message_texts SET sent_at = $1::timestamptz - interval '24 hours' + interval '300 milliseconds'", opStart); err != nil {
			t.Fatal(err)
		}
		cutoff = opStart.Add(300 * time.Millisecond)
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
	})
	if err != nil {
		t.Fatalf("send after the old message aged out: %v", err)
	}
	var stamped time.Time
	if err := pool.QueryRow(ctx, "SELECT sent_at FROM chat_message_texts WHERE message = 'new'").Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if !stamped.After(cutoff) {
		t.Errorf("new message stamped %v, before the old one left the window at %v", stamped, cutoff)
	}
}
