package discussion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

var fixedNow = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

func newService(t *testing.T) (*Service, pgxmock.PgxPoolIface) {
	t.Helper()
	mock := testutil.NewMock(t)
	cache := actors.NewCache(mock)
	log := logger.New(mock, cache, "")
	handler := &system.Handler{Log: log}
	store := config.NewStore()
	store.Set("discussion_stale_vote_timeout", "30")
	return &Service{
		DB: mock, Config: store, Actors: cache, Log: log,
		Notifier: &system.Notifier{DB: mock, Actors: cache, Handler: handler},
		Now:      func() time.Time { return fixedNow },
	}, mock
}

func q(sql string) string { return regexp.QuoteMeta(sql) }

// num is a number id as pgbind binds it.
func num(s string) jsutil.Number { return jsutil.Number(s) }

const (
	readinessHead     = "SELECT status, timeout_at FROM discussions WHERE id = $1"
	readinessMembers  = "SELECT ac.name AS agent, dp.status, dp.role"
	voteHead          = "SELECT v.status, v.discussion_id, v.closes_at, v.type, v.threshold FROM discussion_votes v JOIN discussions d"
	joinedMembers     = "SELECT actor_id FROM discussion_participants WHERE discussion_id = $1 AND status = $2"
	choiceCounts      = "SELECT choice, COUNT(*) as count FROM discussion_ballots WHERE vote_id = $1 GROUP BY choice"
	closedGeneral     = "SELECT v.id, v.threshold FROM discussion_votes v WHERE v.discussion_id = $1 AND v.type = 'general' AND v.status = 'closed'"
	leaveAllSQL       = "UPDATE discussion_participants SET status = 'left'"
	actorByName       = "SELECT id, name FROM actors WHERE name = $1"
	insertTextSQL     = "INSERT INTO chat_message_texts"
	insertDeliverySQL = "INSERT INTO chat_messages"
)

func counts(pairs ...int64) *pgxmock.Rows {
	rows := pgxmock.NewRows([]string{"choice", "count"})
	for i := 0; i < len(pairs); i += 2 {
		rows.AddRow(int(pairs[i]), pairs[i+1])
	}
	return rows
}

func TestEvaluateThreshold(t *testing.T) {
	cases := []struct {
		counts    []choiceCount
		n         int
		threshold string
		want      bool
	}{
		{[]choiceCount{{1, 2}}, 2, "unanimous", true},
		{[]choiceCount{{2, 1}, {1, 1}}, 2, "unanimous", false},
		{nil, 0, "unanimous", true},
		{[]choiceCount{{1, 2}, {2, 1}}, 3, "majority", true},
		{[]choiceCount{{1, 1}, {2, 1}}, 2, "majority", false},
		{[]choiceCount{{1, 5}}, 5, "plurality", false},
	}
	for _, c := range cases {
		if got := evaluateThreshold(c.counts, c.n, c.threshold); got != c.want {
			t.Errorf("%v of %d %s: %v", c.counts, c.n, c.threshold, got)
		}
	}
}

func TestComputeOutcome(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"cancelled", "timed_out"} {
		s, _ := newService(t)
		if got, err := s.computeOutcome(ctx, 1, status); got != "abandoned" || err != nil {
			t.Errorf("%s: %q %v", status, got, err)
		}
	}
	cases := []struct {
		name  string
		votes [][2]any
		tally map[int]*pgxmock.Rows
		want  string
	}{
		{"no votes", nil, nil, "consensus"},
		{"all passed", [][2]any{{1, "unanimous"}}, map[int]*pgxmock.Rows{1: counts(1, 2)}, "consensus"},
		{"none passed", [][2]any{{1, "unanimous"}, {2, "majority"}}, map[int]*pgxmock.Rows{1: counts(1, 1, 2, 1), 2: counts(2, 2)}, "deadlock"},
		{"some passed", [][2]any{{1, "majority"}, {2, "unanimous"}}, map[int]*pgxmock.Rows{1: counts(1, 2, 2, 1), 2: counts(1, 1, 2, 1)}, "partial"},
	}
	for _, c := range cases {
		s, mock := newService(t)
		rows := pgxmock.NewRows([]string{"id", "threshold"})
		for _, v := range c.votes {
			rows.AddRow(v[0], v[1])
		}
		mock.ExpectQuery(q(closedGeneral)).WithArgs(7).WillReturnRows(rows)
		for id, tally := range c.tally {
			mock.ExpectQuery(q(choiceCounts)).WithArgs(id).WillReturnRows(tally)
		}
		got, err := s.computeOutcome(ctx, 7, "concluded")
		if got != c.want || err != nil {
			t.Errorf("%s: %q %v", c.name, got, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// expectCreatorLookup is a join's check of the agent against the discussion's
// creator; the agent is not a virtual one.
func expectCreatorLookup(mock pgxmock.PgxPoolIface, discussionID, actorID int) {
	mock.ExpectQuery(q("SELECT d.created_by_actor_id, EXISTS(")).WithArgs(num(strconv.Itoa(discussionID)), actorID).
		WillReturnRows(pgxmock.NewRows([]string{"created_by_actor_id", "virtual"}).AddRow(1, false))
}

func members(rows ...[3]string) *pgxmock.Rows {
	r := pgxmock.NewRows([]string{"agent", "status", "role"})
	for _, row := range rows {
		r.AddRow(row[0], row[1], row[2])
	}
	return r
}

// expectNotify is the virtual-agent notification: a system-to-system text
// with the payload, then its delivery. The handler finds no type handler
// and only logs.
func expectNotify(mock pgxmock.PgxPoolIface, payload string) {
	mock.ExpectQuery(q(actorByName)).WithArgs("system").
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(1, "system"))
	mock.ExpectQuery(q(insertTextSQL)).WithArgs(payload, 1, nil).
		WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(50, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(50, 1).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(60))
}

const (
	openSQL    = "UPDATE discussions SET status = $1 WHERE id = $2 AND status = 'waiting'"
	timeOutSQL = "UPDATE discussions SET status = $1, concluded_at = NOW(), outcome = $2 WHERE id = $3 AND status = 'waiting'"
	// A vote that passes concludes a discussion that is waiting or active;
	// Conclude changes it only from the status it read.
	voteConcludeSQL = "UPDATE discussions SET status = $1, concluded_at = NOW(), outcome = $2 WHERE id = $3 AND status IN ('waiting', 'active')"
	concludeSQL     = "UPDATE discussions SET status = $1, concluded_at = NOW(), outcome = $2 WHERE id = $3 AND status = $4"
	closeVoteSQL    = "UPDATE discussion_votes SET status = $1, closed_at = NOW() WHERE id = $2 AND status = 'open'"
	absentSQL       = "UPDATE discussion_participants SET status = $1 WHERE discussion_id = $2 AND actor_id = $3 AND status != 'joined'"
)

// expectOpen is the transaction that opens a waiting discussion and marks the
// absent participants as timed out. With rows 0 the discussion was not
// waiting any more, and the transaction ends without a change.
func expectOpen(mock pgxmock.PgxPoolIface, id any, rows int64, absent ...int) {
	mock.ExpectBegin()
	mock.ExpectExec(q(openSQL)).WithArgs("active", id).WillReturnResult(pgxmock.NewResult("UPDATE", rows))
	if rows == 0 {
		mock.ExpectRollback()
		return
	}
	for _, actorID := range absent {
		mock.ExpectExec(q(absentSQL)).WithArgs("timed_out", id, actorID).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	}
	mock.ExpectCommit()
	mock.ExpectRollback()
}

// expectTimeOut is the transaction that times out discussion 7 and takes
// everyone out of it; rows as in expectOpen.
func expectTimeOut(mock pgxmock.PgxPoolIface, rows int64) {
	mock.ExpectBegin()
	mock.ExpectExec(q(timeOutSQL)).WithArgs("timed_out", "abandoned", num("7")).WillReturnResult(pgxmock.NewResult("UPDATE", rows))
	if rows > 0 {
		mock.ExpectQuery("SELECT EXISTS .*discussion_participants").WithArgs(num("7")).
			WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))
		mock.ExpectExec(q(leaveAllSQL)).WithArgs(num("7")).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
		mock.ExpectCommit()
	}
	mock.ExpectRollback()
}

// expectMarkJoined is a join's own transaction on discussion 7.
func expectMarkJoined(mock pgxmock.PgxPoolIface, actorID int) {
	mock.ExpectBegin()
	mock.ExpectQuery(q("SELECT status FROM discussions WHERE id = $1 FOR SHARE")).WithArgs(num("7")).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("waiting"))
	mock.ExpectExec(q("UPDATE discussion_participants SET status = $1, joined_at = NOW() WHERE discussion_id = $2 AND actor_id = $3")).
		WithArgs("joined", num("7"), actorID).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()
	mock.ExpectRollback()
}

func TestEvaluateReadiness(t *testing.T) {
	ctx := context.Background()
	past := fixedNow.Add(-time.Minute)
	future := fixedNow.Add(time.Minute)

	t.Run("not found or not waiting", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(readinessHead)).WithArgs("9").WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}))
		mock.ExpectQuery(q(readinessHead)).WithArgs("8").WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("active", &past))
		if err := s.EvaluateReadiness(ctx, RawID(json.RawMessage(`"9"`))); err != nil {
			t.Fatal(err)
		}
		if err := s.EvaluateReadiness(ctx, RawID(json.RawMessage(`"8"`))); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("all joined", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(readinessHead)).WithArgs("7").WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &future))
		mock.ExpectQuery(q(readinessMembers)).WithArgs("7").WillReturnRows(members(
			[3]string{"agent-a", "joined", "required"}, [3]string{"agent-b", "joined", "optional"}))
		expectOpen(mock, "7", 1)
		// The id goes into the payload as the caller sent it: a string here.
		expectNotify(mock, `{"type":"virtual-agent","discussionId":"7","triggerType":"discussion-active"}`)
		if err := s.EvaluateReadiness(ctx, RawID(json.RawMessage(`"7"`))); err != nil {
			t.Fatal(err)
		}
		testutil.WaitMet(t, mock)
	})

	t.Run("before the timeout", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &future))
		mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members([3]string{"agent-b", "invited", "required"}))
		if err := s.EvaluateReadiness(ctx, IntID(7)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("timeout with the optional members out", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &past))
		mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members(
			[3]string{"agent-a", "joined", "required"}, [3]string{"helper", "invited", "optional"}, [3]string{"agent-c", "joined", "optional"}))
		mock.ExpectQuery(q(actorByName)).WithArgs("helper").WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(4, "helper"))
		expectOpen(mock, num("7"), 1, 4)
		expectNotify(mock, `{"type":"virtual-agent","discussionId":7,"triggerType":"discussion-active"}`)
		if err := s.EvaluateReadiness(ctx, IntID(7)); err != nil {
			t.Fatal(err)
		}
		testutil.WaitMet(t, mock)
	})

	t.Run("timeout with a required member out", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &fixedNow))
		mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members(
			[3]string{"agent-a", "joined", "required"}, [3]string{"agent-b", "invited", "required"}))
		expectTimeOut(mock, 1)
		if err := s.EvaluateReadiness(ctx, IntID(7)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func voteRow(status string, discussionID int, closesAt *time.Time, typ, threshold string) *pgxmock.Rows {
	return pgxmock.NewRows([]string{"status", "discussion_id", "closes_at", "type", "threshold"}).
		AddRow(status, discussionID, closesAt, typ, threshold)
}

func joined(n int) *pgxmock.Rows {
	rows := pgxmock.NewRows([]string{"actor_id"})
	for i := 0; i < n; i++ {
		rows.AddRow(i + 1)
	}
	return rows
}

func TestEvaluateVote(t *testing.T) {
	ctx := context.Background()
	past := fixedNow.Add(-time.Second)
	closeSQL := closeVoteSQL

	t.Run("not open", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("closed", 7, nil, "general", "unanimous"))
		mock.ExpectQuery(q(voteHead)).WithArgs(num("4")).WillReturnRows(pgxmock.NewRows([]string{"status"}))
		if err := s.EvaluateVote(ctx, IntID(3)); err != nil {
			t.Fatal(err)
		}
		if err := s.EvaluateVote(ctx, IntID(4)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("still open", func(t *testing.T) {
		s, mock := newService(t)
		future := fixedNow.Add(time.Second)
		mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("open", 7, &future, "general", "unanimous"))
		mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(3))
		mock.ExpectQuery(q(choiceCounts)).WithArgs(num("3")).WillReturnRows(counts(1, 2))
		if err := s.EvaluateVote(ctx, IntID(3)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("expired general vote closes", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("open", 7, &past, "general", "unanimous"))
		mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(3))
		mock.ExpectQuery(q(choiceCounts)).WithArgs(num("3")).WillReturnRows(counts())
		mock.ExpectExec(q(closeSQL)).WithArgs("closed", num("3")).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		if err := s.EvaluateVote(ctx, IntID(3)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("conclude vote that fails closes only", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("open", 7, nil, "conclude", "majority"))
		mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
		mock.ExpectQuery(q(choiceCounts)).WithArgs(num("3")).WillReturnRows(counts(1, 1, 2, 1))
		mock.ExpectExec(q(closeSQL)).WithArgs("closed", num("3")).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		if err := s.EvaluateVote(ctx, IntID(3)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("conclude vote that passes concludes", func(t *testing.T) {
		s, mock := newService(t)
		mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("open", 7, nil, "conclude", "majority"))
		mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
		mock.ExpectQuery(q(choiceCounts)).WithArgs(num("3")).WillReturnRows(counts(1, 2))
		mock.ExpectQuery(q(closedGeneral)).WithArgs(7).WillReturnRows(pgxmock.NewRows([]string{"id", "threshold"}))
		mock.ExpectBegin()
		mock.ExpectExec(q(voteConcludeSQL)).WithArgs("concluded", "consensus", 7).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		mock.ExpectExec(q(closeSQL)).WithArgs("closed", num("3")).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		mock.ExpectExec(q(leaveAllSQL)).WithArgs(7).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
		mock.ExpectCommit()
		mock.ExpectRollback()
		if err := s.EvaluateVote(ctx, IntID(3)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func status(err error) int {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return 0
}

func TestVoteCastValidation(t *testing.T) {
	ctx := context.Background()
	s, mock := newService(t)
	vote := RawID(json.RawMessage(`5`))
	cases := []struct {
		id             ID
		agent          string
		choice, reason string
		want           string
	}{
		{RawID(nil), "agent-a", `1`, "", "Required fields: vote_id, agent, choice"},
		{vote, "", `1`, "", "Required fields: vote_id, agent, choice"},
		{vote, "agent-a", ``, "", "Required fields: vote_id, agent, choice"},
		{vote, "agent-a", `null`, "", "Required fields: vote_id, agent, choice"},
		{vote, "agent-a", `"1"`, "", "Choice must be an integer"},
		{vote, "agent-a", `1.5`, "", "Choice must be an integer"},
		{vote, "agent-a", `1e400`, "", "Choice must be an integer"},
		{vote, "agent-a", `true`, "", "Choice must be an integer"},
		{vote, "agent-a", `[1]`, "", "Choice must be an integer"},
		{vote, "agent-a", `1`, `5`, "reason must be a string"},
	}
	for _, c := range cases {
		var reason json.RawMessage
		if c.reason != "" {
			reason = json.RawMessage(c.reason)
		}
		_, err := s.VoteCast(ctx, c.id, c.agent, json.RawMessage(c.choice), reason)
		if err == nil || err.Error() != c.want || status(err) != 400 {
			t.Errorf("%s %q %s: %v", c.id, c.agent, c.choice, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestVoteCast(t *testing.T) {
	ctx := context.Background()
	s, mock := newService(t)
	mock.ExpectQuery(q("SELECT status, discussion_id, type FROM discussion_votes WHERE id = $1")).WithArgs("5").
		WillReturnRows(pgxmock.NewRows([]string{"status", "discussion_id", "type"}).AddRow("open", 7, "general"))
	mock.ExpectQuery(q(actorByName)).WithArgs("agent-a").WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(2, "agent-a"))
	mock.ExpectQuery(q("SELECT status FROM discussion_participants WHERE discussion_id = $1 AND actor_id = $2")).WithArgs(7, 2).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("joined"))
	mock.ExpectQuery(q("SELECT 1 FROM discussion_ballots WHERE vote_id = $1 AND actor_id = $2")).WithArgs("5", 2).
		WillReturnRows(pgxmock.NewRows([]string{"?column?"}))
	mock.ExpectExec(q("INSERT INTO discussion_ballots (vote_id, actor_id, choice, reason) VALUES ($1, $2, $3, $4)")).
		WithArgs("5", 2, pgxmock.AnyArg(), pgxmock.AnyArg()).WillReturnResult(pgxmock.NewResult("INSERT", 1))
	// EvaluateVote: one of two joined voted, nothing to close.
	mock.ExpectQuery(q(voteHead)).WithArgs("5").WillReturnRows(voteRow("open", 7, nil, "general", "unanimous"))
	mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
	mock.ExpectQuery(q(choiceCounts)).WithArgs("5").WillReturnRows(counts(0, 1))
	mock.ExpectQuery(q("SELECT status FROM discussion_votes WHERE id = $1")).WithArgs("5").
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("open"))
	// The event, after the answer.
	mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
	mock.ExpectQuery(q("SELECT COUNT(*) as count FROM discussion_ballots WHERE vote_id = $1")).WithArgs("5").
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(q(actorByName)).WithArgs("system").WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(1, "system"))
	mock.ExpectQuery(q(insertTextSQL)).WithArgs("agent-a voted 0 on general vote #5. 1/2 votes cast.", 1, 7).
		WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(50, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(50, 1).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(60))

	res, err := s.VoteCast(ctx, RawID(json.RawMessage(`"5"`)), "agent-a", json.RawMessage(`-0`), json.RawMessage(`"Fine."`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(res)
	if string(body) != `{"vote_id":"5","agent":"agent-a","choice":0,"reason":"Fine.","vote_status":"open"}` {
		t.Errorf("answer %s", body)
	}
	testutil.WaitMet(t, mock)
}

func TestIDValues(t *testing.T) {
	cases := []struct {
		raw          string
		truthy       bool
		param        any
		text, encode string
	}{
		{`101`, true, nil, "101", `101`},
		{`101.0`, true, nil, "101", `101`},
		{`"101"`, true, "101", "101", `"101"`},
		{`0`, false, nil, "0", `0`},
		{`""`, false, "", "", `""`},
		{`[1,2]`, true, "{\"1\",\"2\"}", "1,2", `[1,2]`},
		{`{"a":1}`, true, `{"a":1}`, "[object Object]", `{"a":1}`},
		{`true`, true, "true", "true", `true`},
	}
	for _, c := range cases {
		id := RawID(json.RawMessage(c.raw))
		if id.Truthy() != c.truthy || id.String() != c.text {
			t.Errorf("%s: truthy %v, text %q", c.raw, id.Truthy(), id.String())
		}
		if c.param != nil && id.Param() != c.param {
			t.Errorf("%s: param %#v", c.raw, id.Param())
		}
		if b, err := id.MarshalJSON(); err != nil || string(b) != c.encode {
			t.Errorf("%s: json %s %v", c.raw, b, err)
		}
	}
	if b, _ := RawID(nil).MarshalJSON(); string(b) != "null" || RawID(nil).Truthy() {
		t.Errorf("absent id: %s", b)
	}
	if IntID(7).String() != "7" {
		t.Error("IntID")
	}
}

func TestMinutesFromNow(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 123456789, time.UTC)
	got, param, ok := minutesFromNow(now, "5")
	if !ok || !got.Equal(time.Date(2026, 11, 6, 12, 5, 0, 123000000, time.UTC)) || param != got {
		t.Errorf("5 minutes: %v %v", got, ok)
	}
	// parseInt reads the leading digits.
	if got, _, ok := minutesFromNow(now, " 2.9 min"); !ok || got.Sub(time.UnixMilli(now.UnixMilli())) != 2*time.Minute {
		t.Errorf("parseInt prefix: %v", got)
	}
	for _, bad := range []string{"", "soon", "99999999999999"} {
		if _, param, ok := minutesFromNow(now, bad); ok || param != invalidDateParam {
			t.Errorf("%q: %v %v", bad, param, ok)
		}
	}
}

func TestTruncateUTF16Replacing(t *testing.T) {
	if got := truncateUTF16Replacing("abc", 2); got != "ab" {
		t.Errorf("ascii: %q", got)
	}
	// "a😀" is 3 units; a cut at 2 splits the pair, which reached Postgres
	// as U+FFFD.
	if got := truncateUTF16Replacing("a😀b", 2); got != "a�" {
		t.Errorf("split pair: %q", got)
	}
	if got := truncateUTF16Replacing("a😀b", 3); got != "a😀" {
		t.Errorf("whole pair: %q", got)
	}
	if got := truncateUTF16Replacing(strings.Repeat("x", 5), 10); got != "xxxxx" {
		t.Errorf("short: %q", got)
	}
}

func TestScanStaleVotes(t *testing.T) {
	ctx := context.Background()
	s, mock := newService(t)
	s.Config.Set("discussion_stale_vote_timeout", "0")
	mock.ExpectQuery(q("SELECT id, discussion_id FROM discussion_votes")).WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id", "discussion_id"}).AddRow(3, 7))
	mock.ExpectExec(q("UPDATE discussion_votes SET closes_at = NOW() WHERE id = $1 AND status = $2")).WithArgs(3, "open").
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("open", 7, &fixedNow, "general", "unanimous"))
	mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
	mock.ExpectQuery(q(choiceCounts)).WithArgs(num("3")).WillReturnRows(counts())
	mock.ExpectExec(q(closeVoteSQL)).WithArgs("closed", num("3")).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	s.ScanStaleVotes(ctx)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	// A missing config key is logged and ends the scan.
	s2, mock2 := newService(t)
	s2.Config = config.NewStore()
	s2.ScanStaleVotes(ctx)
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Node compared Dates: the deadline and the clock in the same millisecond
// count as reached, whatever their microseconds.
func TestDeadlinesInMilliseconds(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 12, 0, 0, 123500000, time.UTC)
	deadline := time.Date(2026, 11, 6, 12, 0, 0, 123900000, time.UTC)
	nextMS := time.Date(2026, 11, 6, 12, 0, 0, 124000000, time.UTC)
	if dateMS(deadline) != now.UnixMilli() || dateMS(nextMS) != now.UnixMilli()+1 {
		t.Fatalf("dateMS %d %d, now %d", dateMS(deadline), dateMS(nextMS), now.UnixMilli())
	}

	s, mock := newService(t)
	s.Now = func() time.Time { return now }
	mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("open", 7, &deadline, "general", "unanimous"))
	mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
	mock.ExpectQuery(q(choiceCounts)).WithArgs(num("3")).WillReturnRows(counts())
	mock.ExpectExec(q(closeVoteSQL)).WithArgs("closed", num("3")).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	if err := s.EvaluateVote(ctx, IntID(3)); err != nil {
		t.Fatal(err)
	}
	// One millisecond later is still open.
	mock.ExpectQuery(q(voteHead)).WithArgs(num("4")).WillReturnRows(voteRow("open", 7, &nextMS, "general", "unanimous"))
	mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
	mock.ExpectQuery(q(choiceCounts)).WithArgs(num("4")).WillReturnRows(counts())
	if err := s.EvaluateVote(ctx, IntID(4)); err != nil {
		t.Fatal(err)
	}
	// The readiness timeout the same way.
	mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &deadline))
	mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members([3]string{"b", "invited", "required"}))
	expectTimeOut(mock, 1)
	if err := s.EvaluateReadiness(ctx, IntID(7)); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Somebody else opened or closed the discussion between the read and the
// UPDATE: no trigger, no log line, nobody marked. The mock fails on any
// statement it does not expect.
func TestEvaluateReadinessLosesTheRace(t *testing.T) {
	past, future := fixedNow.Add(-time.Minute), fixedNow.Add(time.Minute)
	joinedA := [3]string{"agent-a", "joined", "required"}
	for _, c := range []struct {
		name    string
		timeout time.Time
		other   [3]string
		expect  func(mock pgxmock.PgxPoolIface)
	}{
		{"all joined", future, [3]string{"agent-b", "joined", "required"}, func(mock pgxmock.PgxPoolIface) {
			expectOpen(mock, num("7"), 0)
		}},
		{"timeout with an optional member out", past, [3]string{"agent-b", "invited", "optional"}, func(mock pgxmock.PgxPoolIface) {
			expectActorByName(mock, "agent-b", 2)
			expectOpen(mock, num("7"), 0)
		}},
		{"timeout with a required member out", past, [3]string{"agent-b", "invited", "required"}, func(mock pgxmock.PgxPoolIface) {
			expectTimeOut(mock, 0)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, mock := newService(t)
			dir := t.TempDir()
			s.Log = logger.New(mock, s.Actors, dir)
			mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &c.timeout))
			mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members(joinedA, c.other))
			c.expect(mock)
			if err := s.EvaluateReadiness(context.Background(), IntID(7)); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			logged, err := os.ReadFile(filepath.Join(dir, "activity.log"))
			if err != nil {
				t.Fatal(err)
			}
			if len(logged) > 0 {
				t.Errorf("logged %s", logged)
			}
		})
	}
}

// A job under InOrder starts after the one before it ends, with a deadline
// of its own: queued behind a job held for 300 ms, its deadline is that much
// later than the first job's.
func TestLaterOrderAndDeadline(t *testing.T) {
	ctx := InOrder(context.Background())
	var got []string
	var mu sync.Mutex
	add := func(s string) {
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
	}
	firstDeadline := make(chan time.Time, 1)
	release := make(chan struct{})
	secondDeadline := make(chan time.Time, 1)
	finished := make(chan struct{})
	later(ctx, func(ctx context.Context) {
		d, _ := ctx.Deadline()
		firstDeadline <- d
		<-release
		add("first")
	})
	later(ctx, func(ctx context.Context) {
		add("second")
		d, _ := ctx.Deadline()
		secondDeadline <- d
	})
	later(ctx, func(ctx context.Context) {
		add("third")
		close(finished)
	})
	d1 := <-firstDeadline
	time.Sleep(300 * time.Millisecond)
	close(release)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("jobs did not finish")
	}
	if strings.Join(got, ",") != "first,second,third" {
		t.Errorf("order %v", got)
	}
	if gap := (<-secondDeadline).Sub(d1); gap < 250*time.Millisecond {
		t.Errorf("second job's deadline only %v after the first's: it started with the first", gap)
	}
}

// blockingDB holds the queries whose first argument is block until release
// is closed, and reports every other query's SQL on seen.
type blockingDB struct {
	db.DB
	block   any
	release chan struct{}
	seen    chan string
}

func (b *blockingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if len(args) > 0 && args[0] == b.block {
		<-b.release
	} else {
		select {
		case b.seen <- sql:
		default:
		}
	}
	return b.DB.QueryRow(ctx, sql, args...)
}

func (b *blockingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	select {
	case b.seen <- sql:
	default:
	}
	return b.DB.Exec(ctx, sql, args...)
}

// waitSeen waits for a query whose SQL starts with prefix; it releases the
// held query and fails the test after two seconds.
func (b *blockingDB) waitSeen(t *testing.T, prefix, what string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case sql := <-b.seen:
			if strings.HasPrefix(sql, prefix) {
				return
			}
		case <-deadline:
			close(b.release)
			t.Fatal(what + " waited for the held event")
		}
	}
}

// Conclude's participant messages do not wait on the event: with the event
// insert held, the participant's delivery is still written.
func TestConcludeChainsAreIndependent(t *testing.T) {
	ctx := InOrder(context.Background())
	s, mock := newService(t)
	expectActor := func(name string, id int) {
		mock.ExpectQuery(q(actorByName)).WithArgs(name).WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(id, name))
	}
	// Warm the cache, so the two jobs do not race to look the system actor up.
	expectActor("system", 1)
	expectActor("agent-b", 3)
	for _, name := range []string{"system", "agent-b"} {
		if _, _, err := s.Actors.ResolveByName(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	expectActor("agent-a", 2)
	mock.ExpectQuery(q("SELECT status FROM discussion_participants WHERE discussion_id = $1 AND actor_id = $2")).WithArgs(num("7"), 2).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("joined"))
	mock.ExpectQuery(q("SELECT status, created_by_actor_id, topic FROM discussions WHERE id = $1")).WithArgs(num("7")).
		WillReturnRows(pgxmock.NewRows([]string{"status", "created_by_actor_id", "topic"}).AddRow("active", 2, "Plan"))
	mock.ExpectQuery(q(closedGeneral)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"id", "threshold"}))
	mock.ExpectBegin()
	mock.ExpectExec(q(concludeSQL)).WithArgs("concluded", "consensus", num("7"), "active").WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec(q(leaveAllSQL)).WithArgs(num("7")).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
	mock.ExpectQuery(q("SELECT ac.name AS agent FROM discussion_participants dp")).WithArgs(num("7"), 2).
		WillReturnRows(pgxmock.NewRows([]string{"agent"}).AddRow("agent-b"))
	mock.ExpectCommit()
	mock.ExpectRollback()
	mock.ExpectQuery(q(insertTextSQL)).WithArgs("Discussion concluded by agent-a", 1, num("7")).WillReturnError(errors.New("event failed"))
	held := &blockingDB{DB: mock, block: "Discussion concluded by agent-a", release: make(chan struct{}), seen: make(chan string, 64)}
	s.Notifier.DB = held
	mock.ExpectQuery(q(insertTextSQL)).WithArgs(`Discussion #7 ("Plan") was concluded by agent-a`, 1, nil).
		WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(50, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(50, 3).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(60))

	res, err := s.Conclude(ctx, IntID(7), "agent-a", false)
	if err != nil || res.Status != "concluded" || res.Outcome != "consensus" {
		t.Fatalf("%+v %v", res, err)
	}
	deadline := time.After(2 * time.Second)
	for delivered := false; !delivered; {
		select {
		case sql := <-held.seen:
			delivered = strings.HasPrefix(sql, insertDeliverySQL)
		case <-deadline:
			close(held.release)
			t.Fatal("the participant delivery waited for the held event")
		}
	}
	close(held.release)
	testutil.WaitMet(t, mock)
}

// heldDB records, in order, the first argument of each chat text insert and
// "activate" for a discussion's move to active. When hold matches a
// QueryRow, the row's Scan completes and then waits for release, so the
// write has landed but the caller cannot go on. A QueryRow whose context
// has ended fails, as a real database would.
type heldDB struct {
	db.DB
	hold    func(sql string, args []any) bool
	reached chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	order   []string
}

func newHeldDB(t *testing.T, inner db.DB, hold func(sql string, args []any) bool) *heldDB {
	h := &heldDB{DB: inner, hold: hold, reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(h.Release)
	return h
}

// Release lets the held row go; safe to call more than once.
func (h *heldDB) Release() { h.once.Do(func() { close(h.release) }) }

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

type heldRow struct {
	pgx.Row
	ctx context.Context
	h   *heldDB
}

func (r heldRow) Scan(dest ...any) error {
	if err := r.Row.Scan(dest...); err != nil {
		return err
	}
	close(r.h.reached)
	select {
	case <-r.h.release:
		return nil
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
}

func (h *heldDB) note(entry string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.order = append(h.order, entry)
}

func (h *heldDB) seen() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.order, " | ")
}

func (h *heldDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return errRow{err}
	}
	// A deadline that has passed fails the query even before the context's
	// own timer has fired, as pgx does.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return errRow{context.DeadlineExceeded}
	}
	if strings.HasPrefix(sql, insertTextSQL) {
		h.note(args[0].(string))
	}
	row := h.DB.QueryRow(ctx, sql, args...)
	if h.hold != nil && h.hold(sql, args) {
		return heldRow{Row: row, ctx: ctx, h: h}
	}
	return row
}

func (h *heldDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := h.DB.Begin(ctx)
	return heldTx{tx, h}, err
}

// heldTx notes the activation. The embedded pgx.Tx does everything else.
type heldTx struct {
	pgx.Tx
	h *heldDB
}

func (tx heldTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "UPDATE discussions SET status") {
		tx.h.note("activate")
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

// A join that makes the discussion active writes its event, delivery
// included, before readiness runs, so the event's chat rows always come
// before the discussion-active trigger's. The context has no InOrder, as on
// the MCP path.
func TestJoinWritesEventBeforeReadiness(t *testing.T) {
	ctx := context.Background()
	s, mock := newService(t)
	// Warm the cache, so the event and the trigger do not look the system
	// actor up.
	expectActorByName(mock, "system", 10)
	if _, _, err := s.Actors.ResolveByName(ctx, "system"); err != nil {
		t.Fatal(err)
	}
	future := fixedNow.Add(time.Minute)
	statusOf := q("SELECT status FROM discussions WHERE id = $1")
	waiting := func() *pgxmock.Rows {
		return pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &future)
	}
	const event = "b joined the discussion"
	const trigger = `{"type":"virtual-agent","discussionId":7,"triggerType":"discussion-active"}`

	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("waiting"))
	mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(waiting())
	mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members(
		[3]string{"a", "joined", "required"}, [3]string{"b", "invited", "required"}))
	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("waiting"))
	expectActorByName(mock, "b", 2)
	mock.ExpectQuery(q("SELECT status FROM discussion_participants WHERE discussion_id = $1 AND actor_id = $2")).WithArgs(num("7"), 2).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("invited"))
	expectCreatorLookup(mock, 7, 2)
	expectMarkJoined(mock, 2)
	mock.ExpectQuery(q(insertTextSQL)).WithArgs(event, 10, num("7")).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(50, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(50, 10).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(60))
	mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(waiting())
	mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members(
		[3]string{"a", "joined", "required"}, [3]string{"b", "joined", "required"}))
	expectOpen(mock, num("7"), 1)
	mock.ExpectQuery(q(insertTextSQL)).WithArgs(trigger, 10, nil).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(51, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(51, 10).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(61))
	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("active"))

	// Hold the event's delivery once its insert has returned its id: the
	// last write of the event.
	held := newHeldDB(t, mock, func(sql string, args []any) bool {
		return strings.HasPrefix(sql, insertDeliverySQL) && args[0] == 50
	})
	s.DB, s.Notifier.DB = held, held

	type outcome struct {
		res *JoinResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := s.Join(ctx, IntID(7), "b")
		done <- outcome{res, err}
	}()
	select {
	case <-held.reached:
	case <-time.After(2 * time.Second):
		t.Fatal("the join event's delivery was never written")
	}
	// While the event's delivery is held, the join must not go on to
	// readiness, nor answer.
	select {
	case <-done:
		t.Fatal("Join returned before its event was written")
	case <-time.After(100 * time.Millisecond):
	}
	if got := held.seen(); got != event {
		t.Fatalf("with the event's delivery held, got %q, want only the event", got)
	}
	held.Release()
	var out outcome
	select {
	case out = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Join did not return after the event was released")
	}
	if out.err != nil || out.res.DiscussionStatus != "active" {
		t.Fatalf("%+v %v", out.res, out.err)
	}
	testutil.WaitMet(t, mock)
	if got, want := held.seen(), event+" | activate | "+trigger; got != want {
		t.Errorf("order\n got %s\nwant %s", got, want)
	}
}

// The awaited event is written on a detached context: a client that has
// already hung up does not stop it.
func TestSendEventNowSurvivesHangUp(t *testing.T) {
	s, mock := newService(t)
	expectActorByName(mock, "system", 10)
	if _, _, err := s.Actors.ResolveByName(context.Background(), "system"); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(q(insertTextSQL)).WithArgs("b joined the discussion", 10, num("7")).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(50, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(50, 10).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(60))
	s.Notifier.DB = newHeldDB(t, mock, nil)

	ctx, hangUp := context.WithCancel(context.Background())
	hangUp()
	s.sendEventNow(ctx, IntID(7), "b joined the discussion", "Failed to send join event")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// When the readiness check before the participant write activates the
// discussion (timeout passed, every required member joined), the trigger's
// rows are written before activate returns, so they come before the join's
// event. The joining optional member was timed out by that check and joins
// again.
func TestJoinAfterFirstCheckActivatesWritesTriggerFirst(t *testing.T) {
	ctx := context.Background()
	s, mock := newService(t)
	expectActorByName(mock, "system", 10)
	if _, _, err := s.Actors.ResolveByName(ctx, "system"); err != nil {
		t.Fatal(err)
	}
	past := fixedNow.Add(-time.Minute)
	statusOf := q("SELECT status FROM discussions WHERE id = $1")
	const event = "b joined the discussion"
	const trigger = `{"type":"virtual-agent","discussionId":7,"triggerType":"discussion-active"}`

	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("waiting"))
	mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &past))
	mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members(
		[3]string{"a", "joined", "required"}, [3]string{"b", "invited", "optional"}))
	expectActorByName(mock, "b", 2)
	expectOpen(mock, num("7"), 1, 2)
	mock.ExpectQuery(q(insertTextSQL)).WithArgs(trigger, 10, nil).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(50, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(50, 10).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(60))
	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("active"))
	mock.ExpectQuery(q("SELECT status FROM discussion_participants WHERE discussion_id = $1 AND actor_id = $2")).WithArgs(num("7"), 2).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("timed_out"))
	expectCreatorLookup(mock, 7, 2)
	expectMarkJoined(mock, 2)
	mock.ExpectQuery(q(insertTextSQL)).WithArgs(event, 10, num("7")).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(51, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(51, 10).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(61))
	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("active"))

	// Hold the trigger's delivery once its insert has returned its id.
	held := newHeldDB(t, mock, func(sql string, args []any) bool {
		return strings.HasPrefix(sql, insertDeliverySQL) && args[0] == 50
	})
	s.DB, s.Notifier.DB = held, held

	done := make(chan error, 1)
	go func() {
		_, err := s.Join(ctx, IntID(7), "b")
		done <- err
	}()
	select {
	case <-held.reached:
	case <-time.After(2 * time.Second):
		t.Fatal("the trigger's delivery was never written")
	}
	// While the trigger's delivery is held, the join must not write its event.
	select {
	case <-done:
		t.Fatal("Join returned before the trigger was written")
	case <-time.After(100 * time.Millisecond):
	}
	if got, want := held.seen(), "activate | "+trigger; got != want {
		t.Fatalf("with the trigger's delivery held\n got %s\nwant %s", got, want)
	}
	held.Release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Join did not return after the trigger was released")
	}
	testutil.WaitMet(t, mock)
	if got, want := held.seen(), "activate | "+trigger+" | "+event; got != want {
		t.Errorf("order\n got %s\nwant %s", got, want)
	}
}

// The inline event write shares the request's deadline. With the event's
// delivery held past that deadline, Join gives up when the request's budget
// runs out: the participant stays joined, readiness does not run, and the
// discussion stays waiting until the next readiness check (a status read or
// another join).
func TestJoinSharesTheRequestDeadline(t *testing.T) {
	s, mock := newService(t)
	expectActorByName(mock, "system", 10)
	if _, _, err := s.Actors.ResolveByName(context.Background(), "system"); err != nil {
		t.Fatal(err)
	}
	future := fixedNow.Add(time.Minute)
	statusOf := q("SELECT status FROM discussions WHERE id = $1")
	const event = "b joined the discussion"

	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("waiting"))
	mock.ExpectQuery(q(readinessHead)).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status", "timeout_at"}).AddRow("waiting", &future))
	mock.ExpectQuery(q(readinessMembers)).WithArgs(num("7")).WillReturnRows(members(
		[3]string{"a", "joined", "required"}, [3]string{"b", "invited", "required"}))
	mock.ExpectQuery(statusOf).WithArgs(num("7")).WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("waiting"))
	expectActorByName(mock, "b", 2)
	mock.ExpectQuery(q("SELECT status FROM discussion_participants WHERE discussion_id = $1 AND actor_id = $2")).WithArgs(num("7"), 2).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("invited"))
	expectCreatorLookup(mock, 7, 2)
	expectMarkJoined(mock, 2)
	mock.ExpectQuery(q(insertTextSQL)).WithArgs(event, 10, num("7")).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(50, fixedNow))
	mock.ExpectQuery(q(insertDeliverySQL)).WithArgs(50, 10).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(60))

	held := newHeldDB(t, mock, func(sql string, args []any) bool {
		return strings.HasPrefix(sql, insertDeliverySQL) && args[0] == 50
	})
	s.DB, s.Notifier.DB = held, held

	// The request's context as the callers build it: no client
	// cancellation, a deadline of its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 150*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.Join(ctx, IntID(7), "b")
		done <- err
	}()
	// The delivery is never released by hand: only the deadline ends it.
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Join after the deadline: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Join outlived the request's deadline")
	}
	if got := held.seen(); got != event {
		t.Errorf("after the deadline, got %q, want only the event (no activation)", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestKeepDeadline(t *testing.T) {
	parent, cancelParent := context.WithTimeout(context.Background(), time.Hour)
	want, _ := parent.Deadline()
	ctx, cancel := keepDeadline(parent)
	defer cancel()
	cancelParent()
	if got, ok := ctx.Deadline(); !ok || !got.Equal(want) {
		t.Errorf("deadline %v %v, want the parent's %v", got, ok, want)
	}
	if ctx.Err() != nil {
		t.Errorf("a cancelled parent ended the write: %v", ctx.Err())
	}

	ctx2, cancel2 := keepDeadline(context.Background())
	defer cancel2()
	if got, ok := ctx2.Deadline(); !ok || time.Until(got) > eventTimeout || time.Until(got) < eventTimeout-time.Minute {
		t.Errorf("no parent deadline: got %v %v, want about %v from now", got, ok, eventTimeout)
	}
}

// Somebody else closed the discussion between the read and the UPDATE. A vote
// that passed still closes, and Conclude reads the status again and refuses.
// Neither writes a log line, and neither starts a message: the mock fails on
// any statement it does not expect.
func TestCloseLosesTheRace(t *testing.T) {
	ctx := context.Background()
	head := func(mock pgxmock.PgxPoolIface, status string) {
		mock.ExpectQuery(q("SELECT status, created_by_actor_id, topic FROM discussions WHERE id = $1")).WithArgs(num("7")).
			WillReturnRows(pgxmock.NewRows([]string{"status", "created_by_actor_id", "topic"}).AddRow(status, 2, "Plan"))
	}
	for _, c := range []struct {
		name string
		run  func(s *Service, mock pgxmock.PgxPoolIface) error
		want string
	}{
		{"vote", func(s *Service, mock pgxmock.PgxPoolIface) error {
			mock.ExpectQuery(q(voteHead)).WithArgs(num("3")).WillReturnRows(voteRow("open", 7, nil, "conclude", "majority"))
			mock.ExpectQuery(q(joinedMembers)).WithArgs(7, "joined").WillReturnRows(joined(2))
			mock.ExpectQuery(q(choiceCounts)).WithArgs(num("3")).WillReturnRows(counts(1, 2))
			mock.ExpectQuery(q(closedGeneral)).WithArgs(7).WillReturnRows(pgxmock.NewRows([]string{"id", "threshold"}))
			mock.ExpectBegin()
			mock.ExpectExec(q(voteConcludeSQL)).WithArgs("concluded", "consensus", 7).WillReturnResult(pgxmock.NewResult("UPDATE", 0))
			mock.ExpectRollback()
			mock.ExpectExec(q(closeVoteSQL)).WithArgs("closed", num("3")).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
			return s.EvaluateVote(ctx, IntID(3))
		}, ""},
		{"cancel", func(s *Service, mock pgxmock.PgxPoolIface) error {
			expectActorByName(mock, "agent-a", 2)
			mock.ExpectQuery(q("SELECT status FROM discussion_participants WHERE discussion_id = $1 AND actor_id = $2")).WithArgs(num("7"), 2).
				WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow("joined"))
			head(mock, "active")
			mock.ExpectBegin()
			mock.ExpectExec(q(concludeSQL)).WithArgs("cancelled", "abandoned", num("7"), "active").WillReturnResult(pgxmock.NewResult("UPDATE", 0))
			mock.ExpectRollback()
			head(mock, "concluded")
			_, err := s.Conclude(ctx, IntID(7), "agent-a", true)
			return err
		}, "Discussion is not active"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, mock := newService(t)
			dir := t.TempDir()
			s.Log = logger.New(mock, s.Actors, dir)
			got := ""
			if err := c.run(s, mock); err != nil {
				got = err.Error()
			}
			if got != c.want {
				t.Errorf("error %q, want %q", got, c.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			logged, err := os.ReadFile(filepath.Join(dir, "activity.log"))
			if err != nil {
				t.Fatal(err)
			}
			if len(logged) > 0 {
				t.Errorf("logged %s", logged)
			}
		})
	}
}
