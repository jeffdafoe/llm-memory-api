package discussion

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsonutil"
)

// The limits of the pending read (LLM-1466). The database is a mock here, so
// the ORDER BY is only compared as text; server/discussion_limits_db_test.go
// runs it on a real Postgres.

// pendingRows is what the mock database holds for agent-a, newest first.
type pendingRows struct {
	invited, deferred []string // a context for each
	votes             []string // a question for each
	named             string   // the discussion_id of the request, "" for none
}

func askPending(t *testing.T, way string, in pendingRows) (PendingResult, string) {
	t.Helper()
	s, mock := newService(t)
	expectActorByName(mock, "agent-a", 1)
	creator := "agent-b"
	for _, part := range []struct {
		status   string
		contexts []string
	}{{"invited", in.invited}, {"deferred", in.deferred}} {
		rows := pgxmock.NewRows([]string{"id", "topic", "status", "channel", "created_at", "concluded_at", "mode", "context", "timeout_at", "outcome", "created_by_actor_id", "created_by"})
		for i := range part.contexts {
			rows.AddRow(len(part.contexts)-i, "Topic", "waiting", nil, fixedNow, nil, "async", &part.contexts[i], nil, nil, 2, &creator)
		}
		mock.ExpectQuery(`DESC, d\.created_at DESC, d\.id DESC\s+LIMIT 501$`).WithArgs(1, part.status, "waiting", "active").WillReturnRows(rows)
	}
	votes := pgxmock.NewRows([]string{"id", "discussion_id", "question", "status", "type", "threshold", "closes_at", "created_at", "closed_at", "proposed_by_actor_id", "proposed_by", "discussion_topic", "discussion_mode"})
	for i, question := range in.votes {
		votes.AddRow(len(in.votes)-i, 7, question, "open", "general", "majority", nil, fixedNow, nil, 2, "agent-b", "Topic", "async")
	}
	order, args := `ORDER BY v\.created_at DESC, v\.id DESC\s+LIMIT 501$`, []any{1, "joined", "open"}
	if in.named != "" {
		order = `ORDER BY \(d\.id = \$4\) DESC, v\.created_at DESC, v\.id DESC\s+LIMIT 501$`
		args = append(args, num(in.named))
	}
	mock.ExpectQuery(order).WithArgs(args...).WillReturnRows(votes)

	if way == "service" {
		result, err := s.Pending(context.Background(), "agent-a", RawID(json.RawMessage(in.named)))
		if err != nil {
			t.Fatal(err)
		}
		body, err := jsonutil.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return *result, string(body)
	}
	for _, contexts := range [][]string{in.invited, in.deferred} {
		if len(contexts) > 0 {
			mock.ExpectQuery("FROM actors c, actors me").WithArgs("agent-a", pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows([]string{"id", "same"}).AddRow(2, true))
		}
	}
	body := `{}`
	if in.named != "" {
		body = `{"discussion_id":` + in.named + `}`
	}
	w := httptest.NewRecorder()
	if err := (&Routes{Service: s}).pending(w, asAgent(body)); err != nil {
		t.Fatal(err)
	}
	var result PendingResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result, w.Body.String()
}

func TestPendingLimits(t *testing.T) {
	for _, way := range []string{"rest", "service"} {
		check := func(what string, in pendingRows, invited, deferred, votes int, truncated bool) string {
			t.Helper()
			got, body := askPending(t, way, in)
			if len(got.Invited) != invited || len(got.Deferred) != deferred || len(got.Votes) != votes || got.Truncated != truncated {
				t.Errorf("%s, %s: %d, %d, %d rows, truncated %v, want %d, %d, %d, %v", way, what,
					len(got.Invited), len(got.Deferred), len(got.Votes), got.Truncated, invited, deferred, votes, truncated)
				return body
			}
			// The first rows are kept: the ids run down from the number of rows.
			for i, d := range got.Invited {
				if d.ID != len(in.invited)-i {
					t.Fatalf("%s, %s: invitation %d is #%d", way, what, i, d.ID)
				}
			}
			for i, d := range got.Deferred {
				if d.ID != len(in.deferred)-i {
					t.Fatalf("%s, %s: deferral %d is #%d", way, what, i, d.ID)
				}
			}
			for i, v := range got.Votes {
				if v.ID != len(in.votes)-i {
					t.Fatalf("%s, %s: vote %d is #%d", way, what, i, v.ID)
				}
			}
			return body
		}
		some := contextsOf(2, 1)
		full := contextsOf(500, 1)
		over := contextsOf(501, 1)
		body := check("exactly the maximum", pendingRows{invited: full, deferred: full, votes: full}, 500, 500, 500, false)
		if strings.Contains(body, "truncated") {
			t.Error("a full answer has a truncated key")
		}
		// Each list is cut by itself, and any cut one is reported.
		check("an invitation too many", pendingRows{invited: over, deferred: some, votes: some}, 500, 2, 2, true)
		check("a deferral too many", pendingRows{invited: some, deferred: over, votes: some}, 2, 500, 2, true)
		check("a vote too many", pendingRows{invited: some, deferred: some, votes: over}, 2, 2, 500, true)

		// 300 rows of 10,000 characters are over 2 MiB. The other lists keep
		// their own budget.
		large := contextsOf(300, contextLimit)
		for what, in := range map[string]pendingRows{
			"invited":  {invited: large, deferred: some, votes: some},
			"deferred": {invited: some, deferred: large, votes: some},
			"votes":    {invited: some, deferred: some, votes: large},
		} {
			got, body := askPending(t, way, in)
			sizes := map[string]int{"invited": len(got.Invited), "deferred": len(got.Deferred), "votes": len(got.Votes)}
			for list, n := range sizes {
				if (list == what) != (n > 200 && n < 300) || (list != what) != (n == 2) {
					t.Errorf("%s, large %s: %d %s", way, what, n, list)
				}
			}
			// 64 KiB is more than the small rows, the commas and the
			// created_by_same_account key that REST adds after the count.
			if !got.Truncated || len(body) > listByteBudget+64<<10 {
				t.Errorf("%s, large %s: %d bytes, truncated %v", way, what, len(body), got.Truncated)
			}
		}
		check("none", pendingRows{}, 0, 0, 0, false)
	}
}

// The statement returns the named discussion's votes first, for the cut; the
// answer is newest first all the same.
func TestPendingNamedDiscussionOrder(t *testing.T) {
	s, mock := newService(t)
	expectActorByName(mock, "agent-a", 1)
	for range 2 {
		mock.ExpectQuery("dp.status = ").WithArgs(1, pgxmock.AnyArg(), "waiting", "active").WillReturnRows(pgxmock.NewRows([]string{"id"}))
	}
	rows := pgxmock.NewRows([]string{"id", "discussion_id", "question", "status", "type", "threshold", "closes_at", "created_at", "closed_at", "proposed_by_actor_id", "proposed_by", "discussion_topic", "discussion_mode"})
	for _, v := range []struct{ id, discussion, minute int }{{4, 7, 4}, {1, 7, 1}, {6, 9, 5}, {5, 9, 5}, {2, 9, 2}} {
		rows.AddRow(v.id, v.discussion, "Q", "open", "general", "majority", nil, fixedNow.Add(time.Duration(v.minute)*time.Minute), nil, 2, "agent-b", "Topic", "async")
	}
	mock.ExpectQuery(`ORDER BY \(d\.id = \$4\) DESC, `).WithArgs(1, "joined", "open", num("7")).WillReturnRows(rows)
	got, err := s.Pending(context.Background(), "agent-a", IntID(7))
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, v := range got.Votes {
		ids = append(ids, v.ID)
	}
	if want := []int{6, 5, 4, 2, 1}; !slices.Equal(ids, want) {
		t.Errorf("votes %v, want %v", ids, want)
	}
}

// The keys and values of an answer that is not cut are, byte for byte, what
// the route returned before it had limits. (Several invitations had no order
// then.)
func TestPendingAnswerIsUnchanged(t *testing.T) {
	s, mock := newService(t)
	expectActorByName(mock, "agent-a", 1)
	creator, text := "agent-b", "Why <we> meet"
	columns := []string{"id", "topic", "status", "channel", "created_at", "concluded_at", "mode", "context", "timeout_at", "outcome", "created_by_actor_id", "created_by"}
	mock.ExpectQuery("FROM discussions d").WithArgs(1, "invited", "waiting", "active").WillReturnRows(
		pgxmock.NewRows(columns).AddRow(8, "Pond", "waiting", nil, fixedNow, nil, "async", &text, &fixedNow, nil, 2, &creator))
	mock.ExpectQuery("FROM discussions d").WithArgs(1, "deferred", "waiting", "active").WillReturnRows(pgxmock.NewRows(columns))
	mock.ExpectQuery("FROM discussion_votes v").WithArgs(1, "joined", "open").WillReturnRows(
		pgxmock.NewRows([]string{"id", "discussion_id", "question", "status", "type", "threshold", "closes_at", "created_at", "closed_at", "proposed_by_actor_id", "proposed_by", "discussion_topic", "discussion_mode"}).
			AddRow(5, 7, "Dig?", "open", "conclude", "unanimous", nil, fixedNow, nil, 2, "agent-b", "Well", "async"))
	mock.ExpectQuery("FROM actors c, actors me").WithArgs("agent-a", []int{2}).WillReturnRows(pgxmock.NewRows([]string{"id", "same"}).AddRow(2, true))
	w := httptest.NewRecorder()
	if err := (&Routes{Service: s}).pending(w, asAgent(`{}`)); err != nil {
		t.Fatal(err)
	}
	const want = `{"invited_discussions":[{"id":8,"topic":"Pond","status":"waiting","channel":null,"created_at":"2026-11-06T12:00:00.000Z","concluded_at":null,"mode":"async","context":"Why <we> meet","timeout_at":"2026-11-06T12:00:00.000Z","outcome":null,"created_by_actor_id":2,"created_by":"agent-b","created_by_same_account":true}],` +
		`"deferred_discussions":[],` +
		`"open_votes":[{"id":5,"discussion_id":7,"question":"Dig?","status":"open","type":"conclude","threshold":"unanimous","closes_at":null,"created_at":"2026-11-06T12:00:00.000Z","closed_at":null,"proposed_by_actor_id":2,"proposed_by":"agent-b","discussion_topic":"Well","discussion_mode":"async"}]}`
	if got := strings.TrimSpace(w.Body.String()); got != want {
		t.Errorf("answer:\n%s\nwant:\n%s", got, want)
	}
}
