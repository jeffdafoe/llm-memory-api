package virtualagent

import (
	"context"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The virtual agent's ack and the sender's unsend, against a real Postgres
// (LLM-1285). Each is one conditional UPDATE, so whichever lands first wins
// and the other finds no row: an acked mail can no longer be unsent, and an
// unsent mail is not acked (mailLive then says so, and no reply goes out).
// testutil.ScratchDB says when this runs.
func TestAckAndUnsendCannotBothWin(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO actors (name) VALUES ('va'), ('sender')")
	var va int
	if err := pool.QueryRow(ctx, "SELECT id FROM actors WHERE name = 'va'").Scan(&va); err != nil {
		t.Fatal(err)
	}
	cache := actors.NewCache(pool)
	senders := &mail.Service{DB: pool, Actors: cache, Log: logger.New(pool, cache, "")}
	agent := &Service{DB: pool}
	newMail := func() string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO mail (subject, body, from_actor_id, to_actor_id)
            SELECT 's', 'b', s.id, $1 FROM actors s WHERE s.name = 'sender' RETURNING id`, va).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	live := func(id string) bool {
		t.Helper()
		ok, err := agent.mailLive(ctx, id, va)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	// The ack lands first: the unsend is refused and the mail stays live.
	first := newMail()
	tag, err := pool.Exec(ctx, ackMailSQL, first, va)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("ack: %v, %d rows", err, tag.RowsAffected())
	}
	if _, err := senders.Unsend(ctx, first, "sender"); err == nil {
		t.Error("an acked mail was unsent")
	}
	if !live(first) {
		t.Error("the acked mail reads as unsent")
	}

	// The unsend lands first: the ack finds no row and mailLive says unsent.
	second := newMail()
	if !live(second) {
		t.Fatal("a new mail reads as unsent")
	}
	if _, err := senders.Unsend(ctx, second, "sender"); err != nil {
		t.Fatal(err)
	}
	tag, err = pool.Exec(ctx, ackMailSQL, second, va)
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("ack after unsend: %v, %d rows", err, tag.RowsAffected())
	}
	if live(second) {
		t.Error("the unsent mail reads as live")
	}

	// A mail to another agent is not this agent's to answer.
	if ok, err := agent.mailLive(ctx, first, va+1000); err != nil || ok {
		t.Errorf("another agent's view: live %v, %v", ok, err)
	}
}
