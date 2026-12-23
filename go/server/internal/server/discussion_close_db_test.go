package server

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Two callers can close a discussion at the same moment: a conclude, a cancel,
// a conclude vote that passes, a timeout. The first to commit decides. The
// other changes nothing, tells nobody, and answers with the real state.

// newCloseFixture is the race fixture with discussion 60 in the given status:
// bob (3), its creator, norma (2) and root (1) have joined.
func newCloseFixture(t *testing.T, status string) *accountFixture {
	t.Helper()
	fx := newRaceFixture(t, soon, "required", "joined")
	fx.setParticipant(60, 1, "joined")
	fx.exec(`UPDATE discussions SET status = $1 WHERE id = 60`, status)
	return fx
}

// addPassingVote opens the conclude vote 70 in discussion 60, in which only
// bob's yes is missing.
func (fx *accountFixture) addPassingVote() {
	fx.t.Helper()
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, type, proposed_by_actor_id) VALUES (70, 60, 'q', 'open', 'conclude', 3)`)
	fx.exec(`INSERT INTO discussion_ballots (vote_id, actor_id, choice) VALUES (70, 2, 1), (70, 1, 1)`)
}

// wantUntouched checks that nobody but the test's own transaction closed
// discussion 60, which sets only the status: no date, no outcome, nobody
// taken out, no message.
func (fx *accountFixture) wantUntouched(status string) {
	fx.t.Helper()
	fx.wantCount("discussion "+status+" without a date and an outcome", 1,
		"SELECT count(*) FROM discussions WHERE id = 60 AND status = $1 AND concluded_at IS NULL AND outcome IS NULL", status)
	fx.wantCount("joined participants", 3, "SELECT count(*) FROM discussion_participants WHERE discussion_id = 60 AND status = 'joined'")
	fx.wantCloseMessages(0, 0)
}

// wantClosed checks that discussion 60 closed completely.
func (fx *accountFixture) wantClosed(status, outcome string) {
	fx.t.Helper()
	fx.wantCount("discussion "+status+" with a date", 1,
		"SELECT count(*) FROM discussions WHERE id = 60 AND status = $1 AND outcome = $2 AND concluded_at IS NOT NULL", status, outcome)
	fx.wantCount("participants not left", 0, "SELECT count(*) FROM discussion_participants WHERE discussion_id = 60 AND status <> 'left'")
}

// wantCloseMessages waits for the messages of a conclude or cancel, which are
// written after the answer, and checks that no more of them come: the event
// lines in the discussion, and the notices to the other participants.
func (fx *accountFixture) wantCloseMessages(events, deliveries int) {
	fx.t.Helper()
	const (
		eventSQL    = `SELECT count(*) FROM chat_message_texts WHERE discussion_id = 60 AND message LIKE 'Discussion c% by %'`
		deliverySQL = `SELECT count(*) FROM chat_messages d JOIN chat_message_texts m ON m.id = d.message_text_id WHERE m.message LIKE 'Discussion #60 %'`
	)
	deadline := time.Now().Add(5 * time.Second)
	for (fx.count(eventSQL) < events || fx.count(deliverySQL) < deliveries) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	fx.wantCount("events", events, eventSQL)
	fx.wantCount("notices", deliveries, deliverySQL)
}

func (fx *accountFixture) wantVote(status string) {
	fx.t.Helper()
	fx.wantCount("vote "+status, 1, "SELECT count(*) FROM discussion_votes WHERE id = 70 AND status = $1 AND (closed_at IS NOT NULL) = (status = 'closed')", status)
}

// closers are the ways to conclude or cancel. ok is the status the caller
// must be told, or "" when somebody else was first.
var closers = map[string]struct {
	status  string
	request func(fx *accountFixture, ok string)
}{
	"rest conclude":  {"concluded", restCloser("bob-token", "/discussion/conclude")},
	"rest cancel":    {"cancelled", restCloser("bob-token", "/discussion/cancel")},
	"admin conclude": {"concluded", restCloser("root-token", "/admin/discussions/conclude")},
	"mcp conclude":   {"concluded", toolCloser("discussion_conclude")},
	"mcp cancel":     {"cancelled", toolCloser("discussion_cancel")},
}

func restCloser(token, path string) func(fx *accountFixture, ok string) {
	return func(fx *accountFixture, ok string) {
		if ok == "" {
			fx.want(token, path, `{"discussion_id":60}`, 400, "Discussion is not active")
			return
		}
		fx.want(token, path, `{"discussion_id":60}`, 200, `"status":"`+ok+`"`)
	}
}

func toolCloser(tool string) func(fx *accountFixture, ok string) {
	return func(fx *accountFixture, ok string) {
		if ok == "" {
			fx.wantTool("bob", tool, `{"discussion_id":60}`, "Discussion is not active")
			return
		}
		fx.wantTool("bob", tool, `{"discussion_id":60}`, "Discussion #60 "+ok)
	}
}

func TestLosingCloseChangesNothingDB(t *testing.T) {
	for name, closer := range closers {
		t.Run(name, func(t *testing.T) {
			// Not the status this caller would write.
			winner := "cancelled"
			if closer.status == "cancelled" {
				winner = "concluded"
			}
			fx := newCloseFixture(t, "active")
			fx.during(winner, func() { closer.request(fx, "") })
			fx.wantUntouched(winner)
		})
	}
	// The creator cancels a waiting discussion that times out first.
	t.Run("waiting", func(t *testing.T) {
		fx := newCloseFixture(t, "waiting")
		fx.during("timed_out", func() { closers["rest cancel"].request(fx, "") })
		fx.wantUntouched("timed_out")
	})
	// The account of its creator goes, and the discussion with it.
	t.Run("deleted", func(t *testing.T) {
		fx := newCloseFixture(t, "active")
		fx.whileHeld([]string{
			"DELETE FROM discussion_participants WHERE discussion_id = 60",
			"DELETE FROM discussions WHERE id = 60",
		}, 1, func() {
			fx.want("bob-token", "/discussion/cancel", `{"discussion_id":60}`, 404, "Discussion not found")
		})
		fx.wantCloseMessages(0, 0)
	})
}

// A waiting discussion that opens while its creator closes it is closed as
// the active one it now is: a conclude concludes it, a cancel cancels it.
func TestCloseOfDiscussionOpenedMeanwhileDB(t *testing.T) {
	for name, outcome := range map[string]string{"rest conclude": "consensus", "rest cancel": "abandoned"} {
		t.Run(name, func(t *testing.T) {
			closer := closers[name]
			fx := newCloseFixture(t, "waiting")
			fx.during("active", func() { closer.request(fx, closer.status) })
			fx.wantClosed(closer.status, outcome)
			fx.wantCloseMessages(1, 2)
		})
	}
}

// whileHeld runs the statements in a transaction, then request, and commits
// when waiters queries wait for a lock.
func (fx *accountFixture) whileHeld(statements []string, waiters int, request func()) {
	fx.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	other, err := fx.pool.Begin(ctx)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer other.Rollback(context.Background())
	fx.execIn(other, statements...)
	done := make(chan struct{})
	go func() {
		defer close(done)
		request()
	}()
	fx.waitForLocks(waiters)
	if err := other.Commit(ctx); err != nil {
		fx.t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		fx.t.Fatal("the request did not end")
	}
}

func (fx *accountFixture) execIn(tx pgx.Tx, statements ...string) {
	fx.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, sql := range statements {
		if _, err := tx.Exec(ctx, sql); err != nil {
			fx.t.Fatalf("%s: %v", sql, err)
		}
	}
}

func (fx *accountFixture) waitForLocks(n int) {
	fx.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if fx.count("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	fx.t.Fatalf("%d queries did not wait for a lock", n)
}

// bob and norma cancel at the same moment. One of them did it and the other is
// told that it is closed, and the participants get one message, not two.
func TestTwoCancelsSendOneMessageDB(t *testing.T) {
	fx := newCloseFixture(t, "active")
	codes := make([]int, 2)
	fx.whileHeld([]string{"SELECT 1 FROM discussions WHERE id = 60 FOR UPDATE"}, 2, func() {
		var both sync.WaitGroup
		for i, token := range []string{"bob-token", "norma-token"} {
			both.Go(func() {
				codes[i], _ = fx.post(token, "/discussion/cancel", `{"discussion_id":60}`)
			})
		}
		both.Wait()
	})
	slices.Sort(codes)
	if !slices.Equal(codes, []int{200, 400}) {
		t.Errorf("answers %v, want one 200 and one 400", codes)
	}
	fx.wantClosed("cancelled", "abandoned")
	fx.wantCloseMessages(1, 2)
}

// refusals make a step of a close fail in the database: marking the
// participants, or the commit itself.
var refusals = map[string]string{
	"participants": `CREATE TRIGGER refuse BEFORE UPDATE ON discussion_participants
	    FOR EACH ROW WHEN (NEW.status = 'left') EXECUTE FUNCTION refuse()`,
	"commit": `CREATE CONSTRAINT TRIGGER refuse AFTER UPDATE ON discussions DEFERRABLE INITIALLY DEFERRED
	    FOR EACH ROW WHEN (NEW.status IN ('concluded', 'cancelled')) EXECUTE FUNCTION refuse()`,
}

func (fx *accountFixture) refuse(step string) (allow func()) {
	fx.t.Helper()
	fx.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	fx.exec(refusals[step])
	return func() { fx.exec(`DROP FUNCTION refuse() CASCADE`) }
}

// A close that fails halfway leaves the discussion open with everyone in it,
// and sends nothing. The same request then closes it.
func TestCloseIsAllOrNothingDB(t *testing.T) {
	for step := range refusals {
		for _, name := range []string{"rest conclude", "rest cancel"} {
			t.Run(step+" "+name, func(t *testing.T) {
				closer := closers[name]
				path := "/discussion/" + map[string]string{"concluded": "conclude", "cancelled": "cancel"}[closer.status]
				fx := newCloseFixture(t, "active")
				allow := fx.refuse(step)
				fx.want("bob-token", path, `{"discussion_id":60}`, 500)
				fx.wantUntouched("active")

				allow()
				closer.request(fx, closer.status)
				fx.wantCount("still joined", 0, "SELECT count(*) FROM discussion_participants WHERE discussion_id = 60 AND status = 'joined'")
				fx.wantCloseMessages(1, 2)
			})
		}
	}
}

// A passing conclude vote that cannot close the discussion stays open too, so
// the next look at it tries again.
func TestPassingVoteIsAllOrNothingDB(t *testing.T) {
	for step := range refusals {
		t.Run(step, func(t *testing.T) {
			fx := newCloseFixture(t, "active")
			fx.addPassingVote()
			allow := fx.refuse(step)
			fx.want("bob-token", "/discussion/vote/cast", `{"vote_id":70,"choice":1}`, 500)
			fx.wantUntouched("active")
			fx.wantVote("open")

			allow()
			fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"concluded"`)
			fx.wantClosed("concluded", "consensus")
			fx.wantVote("closed")
		})
	}
}

// voteLooks are the requests that evaluate vote 70 and find it passed. Each
// needs bob's ballot first, or bob out, except the cast.
var voteLooks = map[string]func(fx *accountFixture){
	"cast": func(fx *accountFixture) {
		fx.want("bob-token", "/discussion/vote/cast", `{"vote_id":70,"choice":1}`, 200, `"vote_status":"closed"`)
	},
	"mcp cast": func(fx *accountFixture) {
		fx.wantTool("bob", "discussion_vote_cast", `{"vote_id":70,"choice":1}`, "Vote cast")
	},
	"status": func(fx *accountFixture) {
		fx.want("norma-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"cancelled"`)
	},
	"vote status": func(fx *accountFixture) {
		fx.want("norma-token", "/discussion/vote/status", `{"vote_id":70}`, 200, `"status":"closed"`)
	},
	"scanner": func(fx *accountFixture) { fx.s.Discussions.ScanStaleVotes(fx.t.Context()) },
}

// A vote that passes while somebody else closes the discussion closes, and the
// discussion stays what the other one made it.
func TestPassingVoteLosesTheRaceDB(t *testing.T) {
	for name, look := range voteLooks {
		t.Run(name, func(t *testing.T) {
			fx := newCloseFixture(t, "active")
			fx.addPassingVote()
			if name != "cast" && name != "mcp cast" {
				fx.exec(`INSERT INTO discussion_ballots (vote_id, actor_id, choice) VALUES (70, 3, 1)`)
			}
			fx.s.Config.Set("discussion_stale_vote_timeout", "30")
			fx.exec(`UPDATE discussion_votes SET created_at = now() - interval '1 hour' WHERE id = 70`)
			fx.during("cancelled", func() { look(fx) })
			fx.wantUntouched("cancelled")
			fx.wantVote("closed")
		})
	}
}

// bob, whose ballot is the only one missing, leaves: the vote is then evaluated
// in the background, after the answer.
func TestLastVoterLeavingDB(t *testing.T) {
	leave := func(fx *accountFixture) {
		fx.wantTool("bob", "discussion_leave", `{"discussion_id":60}`, "left discussion #60")
	}
	waitClosed := func(fx *accountFixture) {
		deadline := time.Now().Add(10 * time.Second)
		for fx.count("SELECT count(*) FROM discussion_votes WHERE id = 70 AND status = 'closed'") == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		fx.wantVote("closed")
	}
	t.Run("wins", func(t *testing.T) {
		fx := newCloseFixture(t, "active")
		fx.addPassingVote()
		leave(fx)
		waitClosed(fx)
		fx.wantClosed("concluded", "consensus")
	})
	t.Run("loses", func(t *testing.T) {
		fx := newCloseFixture(t, "active")
		fx.addPassingVote()
		fx.during("cancelled", func() { leave(fx) })
		waitClosed(fx)
		fx.wantCount("untouched", 1, "SELECT count(*) FROM discussions WHERE id = 60 AND status = 'cancelled' AND concluded_at IS NULL AND outcome IS NULL")
		fx.wantCount("still joined", 2, "SELECT count(*) FROM discussion_participants WHERE discussion_id = 60 AND status = 'joined'")
	})
}

// A virtual agent's ballot passes the vote of a discussion that is cancelled
// at the same moment. The agent did not fail.
func TestVirtualAgentVoteLosesTheRaceDB(t *testing.T) {
	fx := voteFixture(t, "conclude")
	fx.exec(`INSERT INTO discussion_ballots (vote_id, actor_id, choice) VALUES (50, 3, 1)`)
	fx.whileHeld([]string{"UPDATE discussions SET status = 'cancelled' WHERE id = 50"}, 1, func() {
		fx.trigger(context.Background(), `"vote-proposed","voteId":50`)
	})
	fx.wantHelperVoted()
	fx.wantDiscussion("cancelled", "closed", "joined")
	fx.wantCount("closing dates", 0, "SELECT count(*) FROM discussions WHERE id = 50 AND (concluded_at IS NOT NULL OR outcome IS NOT NULL)")
}

// A vote can pass in a waiting discussion, and that one can open meanwhile.
// The vote still ends it.
func TestPassingVoteConcludesDiscussionOpenedMeanwhileDB(t *testing.T) {
	fx := newCloseFixture(t, "waiting")
	fx.addPassingVote()
	fx.during("active", func() { voteLooks["cast"](fx) })
	fx.wantClosed("concluded", "consensus")
	fx.wantVote("closed")
}

// No race: a discussion is cancelled with a conclude vote open. Nobody is
// joined any more and nobody voted, which is unanimous, so the next look
// passes the vote. The discussion stays cancelled.
func TestVoteLeftOpenDoesNotConcludeCancelledDiscussionDB(t *testing.T) {
	fx := newCloseFixture(t, "active")
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, type, proposed_by_actor_id) VALUES (70, 60, 'q', 'open', 'conclude', 3)`)
	fx.want("bob-token", "/discussion/cancel", `{"discussion_id":60}`, 200, `"status":"cancelled"`)
	fx.want("bob-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"cancelled"`, `"outcome":"abandoned"`)
	fx.wantClosed("cancelled", "abandoned")
	fx.wantVote("closed")
}

// Two looks at a passed vote: the second one keeps the first one's dates.
func TestTwoEvaluationsConcludeOnceDB(t *testing.T) {
	fx := newCloseFixture(t, "active")
	fx.addPassingVote()
	fx.exec(`INSERT INTO discussion_ballots (vote_id, actor_id, choice) VALUES (70, 3, 1)`)
	fx.whileHeld([]string{
		"UPDATE discussions SET status = 'concluded', outcome = 'consensus', concluded_at = '2026-01-01' WHERE id = 60",
		"UPDATE discussion_votes SET status = 'closed', closed_at = '2026-01-01' WHERE id = 70",
		"UPDATE discussion_participants SET status = 'left' WHERE discussion_id = 60",
	}, 1, func() {
		fx.want("norma-token", "/discussion/status", `{"discussion_id":60}`, 200, `"status":"concluded"`)
	})
	fx.wantCount("first dates", 1, `SELECT count(*) FROM discussions d JOIN discussion_votes v ON v.discussion_id = d.id
	    WHERE d.id = 60 AND d.concluded_at = '2026-01-01' AND v.closed_at = '2026-01-01'`)
}

// The other evaluation counted somebody who has joined since, and closed the
// vote as failed. The one that counted before that does not conclude the
// discussion on it.
func TestVoteClosedAsFailedDoesNotConcludeDB(t *testing.T) {
	fx := newCloseFixture(t, "active")
	fx.addPassingVote()
	fx.whileHeld([]string{"UPDATE discussion_votes SET status = 'closed', closed_at = '2026-01-01' WHERE id = 70"}, 1, func() {
		voteLooks["cast"](fx)
	})
	fx.wantUntouched("active")
	fx.wantCount("first date", 1, "SELECT count(*) FROM discussion_votes WHERE id = 70 AND closed_at = '2026-01-01'")
}

// A join holds the discussion's row and then writes its participant, while a
// delete of that participant's account waits for the row. The write must not
// wait for the account, which the delete holds: it updates a row that is
// there, so Postgres does not check its foreign keys.
func TestAccountDeleteDoesNotDeadlockWithAJoinDB(t *testing.T) {
	fx := newCloseFixture(t, "active")
	fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (5, 'helper', 3)`)
	fx.exec(`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, TRUE)`)
	fx.setParticipant(60, 5, "left")
	fx.exec(`UPDATE discussions SET created_by_actor_id = 2 WHERE id = 60`)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	join, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer join.Rollback(context.Background())
	// What markJoined does.
	fx.execIn(join, "SET LOCAL deadlock_timeout = '10ms'", "SELECT status FROM discussions WHERE id = 60 FOR SHARE")
	done := make(chan struct{})
	go func() {
		defer close(done)
		fx.want("root-token", "/admin/actors/delete", `{"actor_id":3}`, 200, "Actor deleted")
	}()
	fx.waitForLocks(1)
	if _, err := join.Exec(ctx, "UPDATE discussion_participants SET status = 'joined', joined_at = NOW() WHERE discussion_id = 60 AND actor_id = 5"); err != nil {
		t.Errorf("the join: %v", err)
	}
	if err := join.Commit(ctx); err != nil {
		t.Errorf("the join's commit: %v", err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the delete did not end")
	}
	fx.wantCount("rows of bob and helper", 0, "SELECT count(*) FROM discussion_participants WHERE actor_id IN (3, 5)")
	fx.wantCount("discussion", 1, "SELECT count(*) FROM discussions WHERE id = 60 AND status = 'active'")
}

// An account delete and a close lock the discussion before its participants.
// The transaction here does what a close does, in steps. A delete that took
// participants first would then wait for one that the close has, while the
// close waits for one that the delete has.
func TestAccountDeleteDoesNotDeadlockWithACloseDB(t *testing.T) {
	for name, c := range map[string]struct {
		creator  int
		survives int
	}{
		"creator":     {3, 0},
		"participant": {2, 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCloseFixture(t, "active")
			fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (5, 'helper', 3)`)
			fx.exec(`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, TRUE)`)
			fx.setParticipant(60, 5, "joined")
			fx.exec(`UPDATE discussions SET created_by_actor_id = $1 WHERE id = 60`, c.creator)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			closing, err := fx.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer closing.Rollback(context.Background())
			// The short timeout makes Postgres roll this side back in a
			// deadlock, and not the delete, which would run again unseen.
			fx.execIn(closing, "SET LOCAL deadlock_timeout = '10ms'",
				"UPDATE discussions SET status = 'cancelled' WHERE id = 60 AND status = 'active'",
				"UPDATE discussion_participants SET status = 'left' WHERE discussion_id = 60 AND actor_id = 5")
			done := make(chan struct{})
			go func() {
				defer close(done)
				fx.want("root-token", "/admin/actors/delete", `{"actor_id":3}`, 200, "Actor deleted")
			}()
			fx.waitForLocks(1)
			// Not helper again: a second update of a row in one transaction checks
			// its foreign keys, and the delete holds the accounts. A close updates
			// each row once.
			if _, err := closing.Exec(ctx, "UPDATE discussion_participants SET status = 'left' WHERE discussion_id = 60 AND actor_id <> 5"); err != nil {
				t.Errorf("the close: %v", err)
			}
			if err := closing.Commit(ctx); err != nil {
				t.Errorf("the close's commit: %v", err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("the delete did not end")
			}
			fx.wantCount("discussion", c.survives, "SELECT count(*) FROM discussions WHERE id = 60 AND status = 'cancelled'")
			fx.wantCount("rows of bob and helper", 0, "SELECT count(*) FROM discussion_participants WHERE actor_id IN (3, 5)")
		})
	}
}
