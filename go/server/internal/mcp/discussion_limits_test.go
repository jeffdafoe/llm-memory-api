package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/discussion"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

func discussionServer(t *testing.T) (*Server, pgxmock.PgxPoolIface) {
	mock := testutil.NewMock(t)
	cache := actors.NewCache(mock)
	return &Server{DB: mock, Discussions: &discussion.Service{DB: mock, Actors: cache, Log: logger.New(mock, cache, "")}}, mock
}

var agentA = caller{agent: "agent-a", namespace: "agent-a"}

// The tools refuse each text over its maximum (LLM-1454), and the text is
// counted after it is sanitized, as it is stored.
func TestDiscussionToolsRefuseLongTexts(t *testing.T) {
	past := errors.New("past the check")
	for _, c := range []struct {
		field, args string
		max         int
		firstQuery  string
		tool        func(*Server, context.Context, *jsutil.Object, caller) (string, error)
	}{
		{"topic", `"participants":["agent-a","b"]`, 1000, "FROM actors", (*Server).discussionCreate},
		{"question", `"discussion_id":7`, 4000, "FROM actors", (*Server).voteProposeTool},
		{"reason", `"vote_id":5,"choice":1`, 2000, "FROM discussion_votes", (*Server).voteCastTool},
	} {
		call := func(text string, accepted bool) error {
			s, mock := discussionServer(t)
			if accepted {
				mock.ExpectQuery(c.firstQuery).WithArgs(pgxmock.AnyArg()).WillReturnError(past)
			}
			_, err := c.tool(s, context.Background(), argsOf(t, `{"`+c.field+`":`+jsutil.Marshal(text)+`,`+c.args+`}`), agentA)
			return err
		}
		err := call(strings.Repeat("é", c.max+1), false)
		if st, _ := apierr.StatusAndCode(err); err == nil || st != 400 || err.Error() != c.field+" exceeds "+jsutil.NumberString(float64(c.max))+" chars" {
			t.Errorf("%s over the maximum: %v", c.field, err)
		}
		if err := call(strings.Repeat("é\u200b", c.max), true); !errors.Is(err, past) {
			t.Errorf("%s at the maximum: %v", c.field, err)
		}
	}
}

// The tool descriptions name the maximums the service checks.
func TestDiscussionToolsNameTheMaximums(t *testing.T) {
	for _, c := range []struct {
		tool, field string
		max         int
	}{
		{"discussion_create", "topic", discussion.MaxTopicChars},
		{"discussion_vote_propose", "question", discussion.MaxQuestionChars},
		{"discussion_vote_cast", "reason", discussion.MaxReasonChars},
	} {
		found := false
		for _, d := range toolDefs {
			if d.def.Value("name") != c.tool {
				continue
			}
			found = true
			properties := d.def.Value("inputSchema").(*jsutil.Object).Value("properties").(*jsutil.Object)
			text, _ := properties.Value(c.field).(*jsutil.Object).Value("description").(string)
			if !strings.Contains(text, "max "+jsutil.NumberString(float64(c.max))+" chars") {
				t.Errorf("%s %s: %q", c.tool, c.field, text)
			}
		}
		if !found {
			t.Errorf("no tool %s", c.tool)
		}
	}
}

// discussion_list says first when it left out discussions; a full answer
// reads as it always did.
func TestDiscussionListToolSaysWhenItIsCut(t *testing.T) {
	list := func(n int) string {
		t.Helper()
		s, mock := discussionServer(t)
		mock.ExpectQuery("FROM actors").WithArgs("agent-a").WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(1, "agent-a"))
		rows := pgxmock.NewRows([]string{"id", "topic", "status", "channel", "created_at", "concluded_at", "mode", "context", "timeout_at", "outcome", "created_by_actor_id", "created_by"})
		for i := n; i > 0; i-- {
			rows.AddRow(i, "Pond", "active", nil, time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC), nil, "async", nil, nil, nil, 1, nil)
		}
		mock.ExpectQuery("FROM discussions").WithArgs(1).WillReturnRows(rows)
		out, err := s.discussionList(context.Background(), argsOf(t, `{}`), agentA)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	full := list(500)
	if !strings.HasPrefix(full, `#500 [active] [async] "Pond" (created `) || strings.Count(full, "\n") != 499 {
		t.Errorf("full answer: %.200q", full)
	}
	cut := list(501)
	notice, rest, _ := strings.Cut(cut, "\n\n")
	if !strings.HasPrefix(notice, "INCOMPLETE: ") || !strings.HasPrefix(rest, "#501 ") || strings.Count(rest, "\n") != 499 {
		t.Errorf("cut answer: %.400q", cut)
	}
	if got := list(0); got != "No discussions found." {
		t.Errorf("empty answer: %q", got)
	}
}

// discussion_pending says first when it left out rows, whichever of its lists
// was cut; a full answer reads as it always did.
func TestDiscussionPendingToolSaysWhenItIsCut(t *testing.T) {
	pending := func(invited, deferred, votes int) string {
		t.Helper()
		s, mock := discussionServer(t)
		mock.ExpectQuery("FROM actors").WithArgs("agent-a").WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(1, "agent-a"))
		created := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		for _, part := range []struct {
			status string
			n      int
		}{{"invited", invited}, {"deferred", deferred}} {
			rows := pgxmock.NewRows([]string{"id", "topic", "status", "channel", "created_at", "concluded_at", "mode", "context", "timeout_at", "outcome", "created_by_actor_id", "created_by"})
			for i := part.n; i > 0; i-- {
				rows.AddRow(i, "Pond", "waiting", nil, created, nil, "async", nil, nil, nil, 2, nil)
			}
			mock.ExpectQuery("FROM discussions d").WithArgs(1, part.status, "waiting", "active").WillReturnRows(rows)
		}
		rows := pgxmock.NewRows([]string{"id", "discussion_id", "question", "status", "type", "threshold", "closes_at", "created_at", "closed_at", "proposed_by_actor_id", "proposed_by", "discussion_topic", "discussion_mode"})
		for i := votes; i > 0; i-- {
			rows.AddRow(i, 7, "Dig?", "open", "general", "majority", nil, created, nil, 2, "agent-b", "Well", "async")
		}
		mock.ExpectQuery("FROM discussion_votes v").WithArgs(1, "joined", "open").WillReturnRows(rows)
		out, err := s.discussionPending(context.Background(), argsOf(t, `{}`), agentA)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const want = "Pending invitations:\n  #1 [async] \"Pond\"\n\n" +
		"Deferred discussions (join when ready):\n  #1 [async] \"Pond\"\n\n" +
		"Open votes awaiting your ballot:\n  Vote #1 [async] in \"Well\": Dig?"
	if got := pending(1, 1, 1); got != want {
		t.Errorf("full answer: %q", got)
	}
	if got := pending(500, 500, 500); !strings.HasPrefix(got, "Pending invitations:\n  #500 ") || strings.Contains(got, "INCOMPLETE") {
		t.Errorf("answer at the maximum: %.200q", got)
	}
	if got := pending(0, 0, 0); got != "Nothing pending." {
		t.Errorf("empty answer: %q", got)
	}
	for what, got := range map[string]string{
		"invitations": pending(501, 1, 1),
		"deferrals":   pending(1, 501, 1),
		"votes":       pending(1, 1, 501),
	} {
		notice, rest, _ := strings.Cut(got, "\n\n")
		// 502 rows, three headings and two empty lines between the parts.
		if !strings.HasPrefix(notice, "INCOMPLETE: ") || !strings.HasPrefix(rest, "Pending invitations:\n") ||
			strings.Count(rest, "\n") != 506 || !strings.Contains(rest, "#501 ") || strings.Contains(rest, "Vote #1 ") == (what == "votes") {
			t.Errorf("%s cut: %.300q", what, got)
		}
	}
}
