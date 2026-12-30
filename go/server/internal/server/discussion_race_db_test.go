package server

import (
	"context"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/cleanup"
)

// A waiting discussion opens or times out when somebody looks at it, and
// somebody else can open or close it at the same moment. The first one to
// commit decides; the other changes nothing and answers with the real status.

const (
	soon   = "now() + interval '1 hour'"
	passed = "now() - interval '1 minute'"
)

// newRaceFixture is the discussion fixture with the waiting discussion 60 of
// bob (3), who has joined it. norma (2) has the given role and status.
func newRaceFixture(t *testing.T, timeoutAt, role, status string) *accountFixture {
	t.Helper()
	fx := newDiscussionFixture(t)
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id, timeout_at) VALUES (60, 'race', 'waiting', 3, ` + timeoutAt + `)`)
	fx.exec(`SELECT setval('discussions_id_seq', 100)`)
	fx.setParticipant(60, 3, "joined")
	fx.exec(`INSERT INTO discussion_participants (discussion_id, actor_id, role, status) VALUES (60, 2, $1, $2)`, role, status)
	return fx
}

// during runs request while another transaction has changed discussion 60 to
// status and not committed. The request has then read "waiting", and its own
// UPDATE waits for the other transaction, which commits first.
func (fx *accountFixture) during(status string, request func()) {
	fx.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	other, err := fx.pool.Begin(ctx)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer other.Rollback(context.Background())
	if _, err := other.Exec(ctx, "UPDATE discussions SET status = $1 WHERE id = 60", status); err != nil {
		fx.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		request()
	}()
	fx.waitForLock("%discussions%")
	if err := other.Commit(ctx); err != nil {
		fx.t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		fx.t.Fatal("the request did not end")
	}
}

// wantRace checks discussion 60 and norma after a lost race, and that the
// loser told no virtual agent.
func (fx *accountFixture) wantRace(status, norma string) {
	fx.t.Helper()
	fx.wantCount("discussion "+status, 1, "SELECT count(*) FROM discussions WHERE id = 60 AND status = $1", status)
	if got := fx.participant(60, 2); got != norma {
		fx.t.Errorf("norma is %q, want %q", got, norma)
	}
	fx.wantTriggers(0)
}

// Everyone has joined, so a look opens the discussion, but a cancel or a
// timeout commits first: it stays closed.
func TestClosedDiscussionDoesNotOpenAgainDB(t *testing.T) {
	for _, status := range []string{"cancelled", "timed_out"} {
		t.Run(status, func(t *testing.T) {
			fx := newRaceFixture(t, soon, "required", "joined")
			fx.during(status, func() {
				fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"`+status+`"`)
			})
			fx.wantRace(status, "joined")
		})
	}
}

// The timeout opens a discussion without its optional members. When a cancel
// commits first, those are not marked as timed out.
func TestClosedDiscussionKeepsOptionalMembersDB(t *testing.T) {
	fx := newRaceFixture(t, passed, "optional", "invited")
	fx.during("cancelled", func() {
		fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"cancelled"`)
	})
	fx.wantRace("cancelled", "invited")
}

// The reverse: a look finds the timeout passed and a required member missing,
// but the discussion opens first. It stays open, and nobody is taken out.
func TestOpenedDiscussionDoesNotTimeOutDB(t *testing.T) {
	fx := newRaceFixture(t, passed, "required", "invited")
	fx.during("active", func() {
		fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"active"`)
	})
	fx.wantRace("active", "invited")
	if got := fx.participant(60, 3); got != "joined" {
		t.Errorf("bob is %q, want joined", got)
	}
	fx.wantCount("closing dates", 0, "SELECT count(*) FROM discussions WHERE id = 60 AND (concluded_at IS NOT NULL OR outcome IS NOT NULL)")
}

// A cancel commits before norma's join is written, or after it but before the
// join opens the discussion. Both times the answer names the real status, and
// norma, who is not in the discussion, cannot post.
func TestJoinOfDiscussionClosedMeanwhileDB(t *testing.T) {
	const refusal = "Discussion is cancelled and not accepting joins"
	for name, join := range map[string]func(fx *accountFixture){
		"rest": func(fx *accountFixture) {
			fx.want("norma-token", "/discussion/join", `{"discussion_id":60}`, 400, refusal)
		},
		"mcp": func(fx *accountFixture) {
			fx.wantTool("norma", "discussion_join", `{"discussion_id":60}`, refusal)
		},
	} {
		t.Run(name+" before", func(t *testing.T) {
			fx := newRaceFixture(t, soon, "required", "invited")
			fx.during("cancelled", func() { join(fx) })
			fx.wantRace("cancelled", "invited")
			fx.want("norma-token", "/chat/send", `{"discussion_id":60,"message":"m"}`, 403, "NOT_JOINED")
		})
		t.Run(name+" after", func(t *testing.T) {
			fx := newRaceFixture(t, soon, "required", "invited")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// Holds the join at its event, which it writes after the
			// participant and before the readiness check.
			events, err := fx.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer events.Rollback(context.Background())
			if _, err := events.Exec(ctx, "LOCK TABLE chat_message_texts IN SHARE MODE"); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				join(fx)
			}()
			fx.waitForLock("%chat_message_texts%")
			if got := fx.participant(60, 2); got != "joined" {
				t.Errorf("norma is %q before the cancel, want joined", got)
			}
			fx.want("bob-token", "/discussion/cancel", `{"discussion_id":60}`, 200, `"status":"cancelled"`)
			if err := events.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("the join did not end")
			}
			fx.wantRace("cancelled", "left")
			fx.want("norma-token", "/chat/send", `{"discussion_id":60,"message":"m"}`, 403, "NOT_JOINED")
		})
	}
}

// norma's join, the last one missing, was under way when the deadline passed. A
// look that read her as invited waits for the join and then does not time the
// discussion out; the next look (in a real join, its own) opens it.
func TestTimeoutWaitsForAJoinUnderWayDB(t *testing.T) {
	fx := newRaceFixture(t, passed, "required", "invited")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// What a join does in its transaction.
	join, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer join.Rollback(context.Background())
	for _, sql := range []string{
		"SELECT status FROM discussions WHERE id = 60 FOR SHARE",
		"UPDATE discussion_participants SET status = 'joined' WHERE discussion_id = 60 AND actor_id = 2",
	} {
		if _, err := join.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"waiting"`)
	}()
	fx.waitForLock("%discussions%")
	if err := join.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the status read did not end")
	}
	fx.wantRace("waiting", "joined")
	fx.wantCount("closing dates", 0, "SELECT count(*) FROM discussions WHERE id = 60 AND (concluded_at IS NOT NULL OR outcome IS NOT NULL)")

	fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"active"`)
	if got := fx.participant(60, 2); got != "joined" {
		t.Errorf("norma is %q, want joined", got)
	}
}

// A timeout that cannot take the participants out does not close the
// discussion either, so the next look tries again.
func TestTimeoutIsAllOrNothingDB(t *testing.T) {
	fx := newRaceFixture(t, passed, "required", "invited")
	fx.exec(`CREATE FUNCTION refuse_left() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	fx.exec(`CREATE TRIGGER refuse_left BEFORE UPDATE ON discussion_participants
	    FOR EACH ROW WHEN (NEW.status = 'left') EXECUTE FUNCTION refuse_left()`)
	fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 500)
	fx.wantRace("waiting", "invited")
	fx.wantCount("closing dates", 0, "SELECT count(*) FROM discussions WHERE id = 60 AND (concluded_at IS NOT NULL OR outcome IS NOT NULL)")

	fx.exec(`DROP TRIGGER refuse_left ON discussion_participants`)
	fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"timed_out"`)
	fx.wantRace("timed_out", "left")
}

// A create first looks at the waiting discussion its creator is still in. One
// that closes meanwhile is no conflict; one that opens is, as an active one.
func TestCreateBesideDiscussionChangedMeanwhileDB(t *testing.T) {
	const args = `"topic":"next","participants":["bob","norma"]`
	for name, create := range map[string]func(fx *accountFixture, free bool){
		"rest": func(fx *accountFixture, free bool) {
			if free {
				fx.want("bob-token", "/discussion/create", `{`+args+`}`, 200, `"topic":"next"`)
				return
			}
			fx.want("bob-token", "/discussion/create", `{`+args+`}`, 409, "discussion #60 (active)")
		},
		"mcp": func(fx *accountFixture, free bool) {
			if free {
				fx.wantTool("bob", "discussion_create", `{`+args+`}`, "created [realtime]")
				return
			}
			fx.wantTool("bob", "discussion_create", `{`+args+`}`, "discussion #60 (active)")
		},
	} {
		t.Run(name+" closed", func(t *testing.T) {
			fx := newRaceFixture(t, soon, "required", "joined")
			fx.during("cancelled", func() { create(fx, true) })
			fx.wantRace("cancelled", "joined")
		})
		t.Run(name+" opened", func(t *testing.T) {
			fx := newRaceFixture(t, passed, "required", "invited")
			fx.during("active", func() { create(fx, false) })
			fx.wantRace("active", "invited")
		})
	}
}

// A discussion that somebody opens long after its deadline times out today,
// so the nightly purge counts its days from today and not from the deadline.
func TestLateTimeoutIsPurgedFromTheDayItClosedDB(t *testing.T) {
	fx := newRaceFixture(t, "now() - interval '299 days'", "required", "invited")
	// An old row without concluded_at has only its deadline: the purge takes
	// it, which shows that the purge ran.
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id, timeout_at) VALUES (61, 'old', 'timed_out', 3, now() - interval '299 days')`)

	fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"timed_out"`, `"outcome":"abandoned"`, `!"concluded_at":null`)
	fx.wantRace("timed_out", "left")
	fx.wantCount("closed just now", 1, "SELECT count(*) FROM discussions WHERE id = 60 AND concluded_at > now() - interval '1 minute'")

	fx.s.Config.Set("discussion_retention_days", "90")
	job := &cleanup.Job{DB: fx.pool, Config: fx.s.Config, Log: fx.s.Log}
	if _, purged, err := job.PurgeDiscussions(t.Context()); err != nil || purged != 1 {
		t.Errorf("purged %d err %v, want 1", purged, err)
	}
	fx.wantCount("discussion 61", 0, "SELECT count(*) FROM discussions WHERE id = 61")
	fx.wantCount("discussion 60", 1, "SELECT count(*) FROM discussions WHERE id = 60")
}
