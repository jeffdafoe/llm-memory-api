package cleanup

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// idRows is one integer column with the ids first to last.
func idRows(first, last int64) *pgxmock.Rows {
	rows := pgxmock.NewRows([]string{"id"})
	for id := first; id <= last; id++ {
		rows.AddRow(id)
	}
	return rows
}

func expectEngine(mock pgxmock.PgxPoolIface) {
	mock.ExpectQuery("SELECT id FROM actors").WithArgs(simEngineAgent).WillReturnRows(idRows(7, 7))
}

// expectChatBatch expects one batch of a rule: it picks the ids first to
// last after the id after, and deletes deleted of them.
func expectChatBatch(mock pgxmock.PgxPoolIface, where string, after, first, last, deleted int64) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(chatPickSQL(where))).
		WithArgs(after, pgxmock.AnyArg(), int64(7), chatPurgeBatch).WillReturnRows(idRows(first, last))
	mock.ExpectQuery(regexp.QuoteMeta(chatLockDeliveriesSQL)).WithArgs(pgxmock.AnyArg()).WillReturnRows(idRows(1, 1))
	mock.ExpectExec(regexp.QuoteMeta(chatDeleteSQL(where))).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(7), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("DELETE", deleted))
	mock.ExpectCommit()
}

// A batch that deletes nothing, because every text in it is busy, does not
// end the run and is not picked again: the next batch starts after its last
// id.
func TestPurgeChatGoesPastABusyBatch(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	j := &Job{DB: mock, Config: storeOf(chatKeys("90", "0")), Log: &recorder{}}
	read := chatRules[0].where

	expectEngine(mock)
	expectChatBatch(mock, read, 0, 1, chatPurgeBatch, 0)
	expectChatBatch(mock, read, chatPurgeBatch, 5001, 5003, 3)

	if _, purged, err := j.PurgeChat(context.Background()); err != nil || purged != 3 {
		t.Errorf("purged %d err %v, want 3", purged, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A batch that fails half way is rolled back. What earlier batches deleted
// stays deleted and is logged, and the other rule still runs.
func TestPurgeChatFailedBatch(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	rec := &recorder{}
	j := &Job{DB: mock, Config: storeOf(chatKeys("90", "180")), Log: rec}
	read, unread := chatRules[0].where, chatRules[1].where

	expectEngine(mock)
	expectChatBatch(mock, read, 0, 1, chatPurgeBatch, chatPurgeBatch)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(chatPickSQL(read))).
		WithArgs(int64(chatPurgeBatch), pgxmock.AnyArg(), int64(7), chatPurgeBatch).WillReturnRows(idRows(2001, 2002))
	mock.ExpectQuery(regexp.QuoteMeta(chatLockDeliveriesSQL)).WithArgs(pgxmock.AnyArg()).WillReturnRows(idRows(1, 1))
	mock.ExpectExec(regexp.QuoteMeta(chatDeleteSQL(read))).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(7), pgxmock.AnyArg()).
		WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()
	expectEngine(mock)
	expectChatBatch(mock, unread, 0, 9001, 9002, 2)

	if _, purged, err := j.PurgeChat(context.Background()); err == nil || purged != chatPurgeBatch+2 {
		t.Errorf("purged %d err %v, want %d and the error", purged, err, chatPurgeBatch+2)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	want := [][3]string{
		{"cleanup", "chat-partial", `{"read":1000,"failedRule":"chat_retention_days"}`},
		{"cleanup", "chat-purged", `{"unread":2,"chat_unread_retention_days":180}`},
	}
	compareLines(t, "failed batch", "log lines", rec.logs, want)
}

// A row that another transaction holds (55P03 from NOWAIT) leaves the
// discussion for the next run and is no error. Any other failure is logged
// with the discussion's id. Neither stops the discussions after it.
func TestPurgeDiscussionsBusyAndFailed(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	rec := &recorder{}
	j := &Job{DB: mock, Config: storeOf(discussionKey("90")), Log: rec}

	lock := func(id int64) {
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(discussionLockSQL)).WithArgs(pgxmock.AnyArg(), id).WillReturnRows(idRows(id, id))
	}
	mock.ExpectQuery(regexp.QuoteMeta(expiredDiscussionsSQL)).WithArgs(pgxmock.AnyArg()).WillReturnRows(idRows(1, 3))
	// 1: a vote is held.
	lock(1)
	mock.ExpectExec(regexp.QuoteMeta(discussionChildLocks[0])).WithArgs(int64(1)).
		WillReturnError(&pgconn.PgError{Code: lockNotAvailable, Message: "could not obtain lock on row"})
	mock.ExpectRollback()
	// 2: the second delete fails.
	lock(2)
	for _, sql := range discussionChildLocks {
		mock.ExpectExec(regexp.QuoteMeta(sql)).WithArgs(int64(2)).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	}
	mock.ExpectExec(regexp.QuoteMeta(discussionDeletes[0])).WithArgs(int64(2)).WillReturnResult(pgxmock.NewResult("DELETE", 1))
	mock.ExpectExec(regexp.QuoteMeta(discussionDeletes[1])).WithArgs(int64(2)).WillReturnError(errors.New("disk full"))
	mock.ExpectRollback()
	// 3: deleted.
	lock(3)
	for _, sql := range discussionChildLocks {
		mock.ExpectExec(regexp.QuoteMeta(sql)).WithArgs(int64(3)).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	}
	for _, sql := range discussionDeletes {
		mock.ExpectExec(regexp.QuoteMeta(sql)).WithArgs(int64(3)).WillReturnResult(pgxmock.NewResult("DELETE", 4))
	}
	mock.ExpectCommit()

	if _, purged, err := j.PurgeDiscussions(context.Background()); err == nil || purged != 1 {
		t.Errorf("purged %d err %v, want 1 and the error", purged, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	want := [][3]string{
		{"cleanup", "discussion-purge-error", `{"discussion_id":2,"error":"disk full"}`},
		{"cleanup", "discussions-purged", `{"purged":1,"messages":4,"skipped":1,"failed":1,"retentionDays":90}`},
	}
	compareLines(t, "busy and failed", "log lines", rec.logs, want)
}

// cancelDB cancels the run's context when a transaction begins.
type cancelDB struct {
	pgxmock.PgxPoolIface
	cancel context.CancelFunc
}

func (d cancelDB) Begin(ctx context.Context) (pgx.Tx, error) {
	d.cancel()
	return d.PgxPoolIface.Begin(ctx)
}

// Shutdown during the purge ends it at the discussion it is at.
func TestPurgeDiscussionsStopsOnCancel(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	rec := &recorder{}
	j := &Job{DB: mock, Config: storeOf(discussionKey("90")), Log: rec}
	ctx, cancel := context.WithCancel(context.Background())

	mock.ExpectQuery(regexp.QuoteMeta(expiredDiscussionsSQL)).WithArgs(pgxmock.AnyArg()).WillReturnRows(idRows(1, 3))
	mock.ExpectBegin().WillReturnError(context.Canceled)
	j.DB = cancelDB{PgxPoolIface: mock, cancel: cancel}

	if _, purged, err := j.PurgeDiscussions(ctx); !errors.Is(err, context.Canceled) || purged != 0 {
		t.Errorf("purged %d err %v, want the cancel", purged, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(rec.logs) != 0 {
		t.Errorf("logs %v, want none", rec.logs)
	}
}

// Pass runs both steps and reports each one's error on its own line: here
// both keys are malformed, and nothing else in the pass fails.
func TestPassReportsChatAndDiscussionErrors(t *testing.T) {
	g := loadGoldens(t)
	for _, sc := range g.Pass {
		if sc.Name != "full pass" {
			continue
		}
		values := map[string]string{}
		for k, v := range sc.Config {
			values[k] = v
		}
		values["chat_retention_days"] = "90 days"
		values["discussion_retention_days"] = "9O"
		rec := &recorder{}
		j := &Job{DB: &scriptDB{script: append([]scriptStep(nil), sc.Script...)}, Config: storeOf(values), Log: rec}
		j.Pass(context.Background(), "0 5 * * *")
		var got []string
		for _, e := range rec.errors[len(sc.Errors):] {
			got = append(got, e[1])
		}
		if !sameSet(got, "cron-chat-error", "cron-discussions-error") {
			t.Errorf("errors %v", got)
		}
		return
	}
	t.Fatal("no full pass scenario")
}
