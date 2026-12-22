package discussion

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsonutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// The maximums and list limits of LLM-1454. The database is a mock here;
// server/discussion_limits_db_test.go writes and lists on a real Postgres.

// errPastCheck is what the first query answers in these tests: a text that
// gets it has passed the length check.
var errPastCheck = errors.New("past the check")

// asAgent is a request of agent-a with a JSON body.
func asAgent(body string) *http.Request {
	r := httptest.NewRequest("POST", "/v1/discussion/x", nil)
	return httpapi.WithStateValue(r, &httpapi.State{AuthenticatedAgent: "agent-a", Body: json.RawMessage(body)})
}

// textCase is one of the three texts, written over REST and by the service
// (which MCP, the admin route and REST vote/cast call).
type textCase struct {
	name string
	max  int
	// firstQuery is what each way reads first once the text is accepted.
	restQuery, serviceQuery string
	rest                    func(rt *Routes, text string) error
	service                 func(s *Service, text string) error
}

var textCases = []textCase{
	{
		name: "topic", max: 1000,
		restQuery: actorByName, serviceQuery: "SELECT id, name FROM actors WHERE name = ANY($1)",
		rest: func(rt *Routes, text string) error {
			return rt.create(httptest.NewRecorder(), asAgent(`{"topic":`+jsutil.Marshal(text)+`,"participants":["agent-a","b"]}`))
		},
		service: func(s *Service, text string) error {
			_, err := s.Create(context.Background(), CreateInput{Topic: text, CreatedBy: "agent-a", Participants: []string{"agent-a", "b"}})
			return err
		},
	},
	{
		name: "question", max: 4000,
		restQuery: actorByName, serviceQuery: actorByName,
		rest: func(rt *Routes, text string) error {
			return rt.voteProposeRoute(httptest.NewRecorder(), asAgent(`{"discussion_id":7,"question":`+jsutil.Marshal(text)+`}`))
		},
		service: func(s *Service, text string) error {
			_, err := s.Propose(context.Background(), ProposeInput{DiscussionID: IntID(7), ProposedBy: "agent-a", Question: text})
			return err
		},
	},
	{
		name: "reason", max: 2000,
		restQuery: "FROM discussion_votes WHERE id = $1", serviceQuery: "FROM discussion_votes WHERE id = $1",
		rest: func(rt *Routes, text string) error {
			return rt.voteCast(httptest.NewRecorder(), asAgent(`{"vote_id":5,"choice":1,"reason":`+jsutil.Marshal(text)+`}`))
		},
		service: func(s *Service, text string) error {
			_, err := s.VoteCast(context.Background(), IntID(5), "agent-a", json.RawMessage(`1`), json.RawMessage(jsutil.Marshal(text)))
			return err
		},
	},
}

// Each text is refused one character over its maximum, before anything is
// read or written, and accepted at the maximum. Characters are counted, not
// bytes, and an emoji is two.
func TestTextMaximums(t *testing.T) {
	for _, c := range textCases {
		want := c.name + " exceeds " + jsutil.NumberString(float64(c.max)) + " chars"
		over := map[string]string{
			"ascii": strings.Repeat("x", c.max+1),
			"wide":  strings.Repeat("é", c.max+1),
			"emoji": strings.Repeat("😀", c.max/2) + "x",
		}
		atMax := map[string]string{
			"ascii": strings.Repeat("x", c.max),
			"wide":  strings.Repeat("é", c.max),
			"emoji": strings.Repeat("😀", c.max/2),
		}
		for _, way := range []string{"rest", "service"} {
			write := func(text, firstQuery string) error {
				s, mock := newService(t)
				if firstQuery != "" {
					mock.ExpectQuery(q(firstQuery)).WithArgs(pgxmock.AnyArg()).WillReturnError(errPastCheck)
				}
				if way == "rest" {
					return c.rest(&Routes{Service: s}, text)
				}
				return c.service(s, text)
			}
			for kind, text := range over {
				if err := write(text, ""); err == nil || err.Error() != want || status(err) != 400 {
					t.Errorf("%s %s over (%s): %v", way, c.name, kind, err)
				}
			}
			firstQuery := c.serviceQuery
			if way == "rest" {
				firstQuery = c.restQuery
			}
			for kind, text := range atMax {
				if err := write(text, firstQuery); !errors.Is(err, errPastCheck) {
					t.Errorf("%s %s at the maximum (%s): %v", way, c.name, kind, err)
				}
			}
		}
		// What is counted is the text that is stored: REST strips the
		// zero-width characters first.
		s, mock := newService(t)
		mock.ExpectQuery(q(c.restQuery)).WithArgs(pgxmock.AnyArg()).WillReturnError(errPastCheck)
		if err := c.rest(&Routes{Service: s}, strings.Repeat("x\u200b", c.max)); !errors.Is(err, errPastCheck) {
			t.Errorf("%s with stripped characters: %v", c.name, err)
		}
	}
}

func TestCutReason(t *testing.T) {
	for _, reason := range []string{"", "Fine.", strings.Repeat("x", 2000), strings.Repeat("😀", 1000)} {
		if got := CutReason(reason); got != reason {
			t.Errorf("a reason of %d was changed to %d", jsutil.UTF16Len(reason), jsutil.UTF16Len(got))
		}
	}
	if got := CutReason(strings.Repeat("x", 2001)); got != strings.Repeat("x", 1999)+"…" {
		t.Errorf("cut to %d: %q", jsutil.UTF16Len(got), got[len(got)-10:])
	}
	// The cut falls inside an emoji, which is dropped whole.
	if got := CutReason(strings.Repeat("😀", 1001)); got != strings.Repeat("😀", 999)+"…" {
		t.Errorf("emoji cut to %d", jsutil.UTF16Len(got))
	}
}

// askList runs a list over a database that answers with one discussion per
// context, newest first, whatever the statement's LIMIT says.
func askList(t *testing.T, way string, contexts []string) (DiscussionList, string) {
	t.Helper()
	s, mock := newService(t)
	expectActorByName(mock, "agent-a", 1)
	rows := pgxmock.NewRows([]string{"id", "topic", "status", "channel", "created_at", "concluded_at", "mode", "context", "timeout_at", "outcome", "created_by_actor_id", "created_by"})
	creator := "agent-a"
	for i := range contexts {
		rows.AddRow(len(contexts)-i, "Topic", "active", nil, fixedNow, nil, "realtime", &contexts[i], nil, nil, 1, &creator)
	}
	mock.ExpectQuery(` ORDER BY d\.created_at DESC, d\.id DESC LIMIT 501$`).WithArgs(1, "active").WillReturnRows(rows)

	if way == "service" {
		list, err := s.List(context.Background(), RawID(json.RawMessage(`"active"`)), "agent-a")
		if err != nil {
			t.Fatal(err)
		}
		body, err := jsonutil.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		return list, string(body)
	}
	w := httptest.NewRecorder()
	if err := (&Routes{Service: s}).list(w, asAgent(`{"status":"active"}`)); err != nil {
		t.Fatal(err)
	}
	var list DiscussionList
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	return list, w.Body.String()
}

// UnmarshalJSON reads what MarshalJSON writes; only these tests need it.
func (t *Timestamp) UnmarshalJSON(b []byte) error {
	return json.Unmarshal(b, &t.Time)
}

func contextsOf(n, length int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = strings.Repeat("c", length)
	}
	return out
}

func TestDiscussionListLimits(t *testing.T) {
	for _, way := range []string{"rest", "service"} {
		check := func(what string, contexts []string, rows int, truncated bool) string {
			t.Helper()
			list, body := askList(t, way, contexts)
			if len(list.Discussions) != rows || list.Truncated != truncated {
				t.Errorf("%s, %s: %d rows, truncated %v, want %d, %v", way, what, len(list.Discussions), list.Truncated, rows, truncated)
				return body
			}
			// The newest are kept: their ids run down from the number of rows.
			for i, d := range list.Discussions {
				if d.ID != len(contexts)-i {
					t.Errorf("%s, %s: row %d is #%d", way, what, i, d.ID)
					break
				}
				if d.CreatedBy == nil || *d.CreatedBy != "agent-a" {
					t.Errorf("%s, %s: row %d has no creator", way, what, i)
					break
				}
			}
			return body
		}
		check("one row too many", contextsOf(501, 1), 500, true)
		body := check("exactly the maximum", contextsOf(500, 1), 500, false)
		if strings.Contains(body, "truncated") {
			t.Error("a full answer has a truncated key")
		}
		// What counts is the row's JSON, whether its characters are wide or
		// escaped: the answer is at most the budget and the commas between
		// its rows, and one more row would not have fit.
		for _, char := range []string{"c", "語", "\"", "\n"} {
			contexts := contextsOf(300, 0)
			for i := range contexts {
				contexts[i] = strings.Repeat(char, contextLimit)
			}
			list, body := askList(t, way, contexts)
			row := len(body) / len(list.Discussions)
			if !list.Truncated || len(body) > 2<<20+1024 || len(body)+row < 2<<20 {
				t.Errorf("%s: %d bytes in %d rows of %q, truncated %v", way, len(body), len(list.Discussions), char, list.Truncated)
			}
		}
		// A first row over the whole budget is still returned.
		check("an old large row alone", contextsOf(1, 3<<20), 1, false)
		check("an old large row with one behind it", []string{strings.Repeat("c", 3<<20), "c"}, 1, true)
		check("none", nil, 0, false)
	}
}
