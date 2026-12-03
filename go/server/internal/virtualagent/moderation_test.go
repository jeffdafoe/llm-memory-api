package virtualagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

func strp(s string) *string { return &s }

// reviewer is a moderation agent that answers text, or fails with err.
type reviewer struct {
	agent   *Agent
	loadErr error
	text    any
	err     error
	slow    bool // no answer until the caller gives up
	sent    []InvokeOptions
}

func (r *reviewer) LoadAgent(_ context.Context, name string) (*Agent, error) {
	if name != "actor-name-check" {
		return nil, errors.New("wrong agent " + name)
	}
	return r.agent, r.loadErr
}

func (r *reviewer) Invoke(ctx context.Context, _ string, opts InvokeOptions) (*InvokeResult, error) {
	r.sent = append(r.sent, opts)
	if r.slow {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if r.err != nil {
		return nil, r.err
	}
	return &InvokeResult{Text: r.text}, nil
}

func configured(instructions string) *Agent {
	return &Agent{ActorID: 7, Virtual: true, Provider: strp("anthropic"), Model: strp("m"), APIKey: strp("k"), StartupInstructions: strp(instructions)}
}

// moderator is r's Moderator. Its database says whether a superadmin created
// the agent. logged returns the activity log.
func moderator(t *testing.T, r *reviewer, trusted bool) (m Moderator, logged func() string) {
	mock := testutil.NewMock(t)
	mock.ExpectQuery("JOIN admin_permissions").WithArgs(7).
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(trusted)).Times(2)
	dir := t.TempDir()
	log := logger.New(mock, actors.NewCache(mock), dir)
	return Moderator{Agents: r, DB: mock, Log: log}, func() string {
		b, err := os.ReadFile(filepath.Join(dir, "activity.log"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func TestModerateActorName(t *testing.T) {
	notVirtual, noKey := configured("x"), configured("x")
	notVirtual.Virtual, noKey.APIKey = false, nil
	const noText = `moderation-error: {"name":"newcomer","error":"the model answered without text"}`
	cases := []struct {
		name      string
		r         reviewer
		untrusted bool
		approved  bool
		reason    string
		calls     int
		log       string // a part of the log; "" is an empty one
	}{
		{"approved", reviewer{agent: configured("x"), text: "APPROVED: a normal handle"}, false, true, "", 1, ""},
		{"refused", reviewer{agent: configured("x"), text: " rejected — impersonates a role\n"}, false, false, "impersonates a role", 1, ""},
		{"refused without a reason", reviewer{agent: configured("x"), text: "REJECTED"}, false, false, "Name not allowed.", 1, ""},
		{"unclear answer", reviewer{agent: configured("x"), text: "I think it is fine"}, false, true, "", 1, "moderation-ambiguous"},
		{"no text", reviewer{agent: configured("x")}, false, true, "", 1, noText},
		{"empty text", reviewer{agent: configured("x"), text: ""}, false, true, "", 1, noText},
		{"blank text", reviewer{agent: configured("x"), text: " \n"}, false, true, "", 1, noText},
		{"failed call", reviewer{agent: configured("x"), err: errors.New("overloaded")}, false, true, "", 1, "overloaded"},
		{"over the cost limit", reviewer{agent: configured("x"), err: &OverCostLimitError{Agent: "actor-name-check"}}, false, true, "", 1, "over cost limit"},
		{"failed lookup", reviewer{loadErr: errors.New("boom")}, false, true, "", 0, "boom"},
		{"not created by a superadmin", reviewer{agent: configured("x"), text: "REJECTED"}, true, true, "", 0, "was not created by a superadmin"},
		{"no agent", reviewer{}, false, true, "", 0, ""},
		{"not a virtual agent", reviewer{agent: notVirtual}, false, true, "", 0, ""},
		{"no API key", reviewer{agent: noKey}, false, true, "", 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, logged := moderator(t, &c.r, !c.untrusted)
			approved, reason := m.ModerateActorName(context.Background(), "newcomer")
			if approved != c.approved || reason != c.reason || len(c.r.sent) != c.calls {
				t.Errorf("%v %q after %d calls, want %v %q after %d", approved, reason, len(c.r.sent), c.approved, c.reason, c.calls)
			}
			if got := logged(); !strings.Contains(got, c.log) || (c.log == "") != (got == "") {
				t.Errorf("log %q, want %q", got, c.log)
			}
		})
	}
}

// A signup waits for the review, so a slow model approves the name in time.
func TestModerationIsBounded(t *testing.T) {
	r := &reviewer{agent: configured("x"), slow: true}
	m, logged := moderator(t, r, true)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		approved, _ := m.ModerateActorName(context.Background(), "newcomer")
		if took := time.Since(start); !approved || took != 15*time.Second {
			t.Errorf("%v after %v, want approved after 15 s", approved, took)
		}
	})
	if got := logged(); !strings.Contains(got, "deadline exceeded") {
		t.Errorf("log %q", got)
	}
}

func TestModerationRequest(t *testing.T) {
	r := &reviewer{agent: configured("Review the name."), text: "APPROVED"}
	m, _ := moderator(t, r, true)
	m.ModerateActorName(context.Background(), "newcomer")
	if len(r.sent) != 1 {
		t.Fatalf("%d calls", len(r.sent))
	}
	if got := r.sent[0]; got.UserMessage != "Proposed username: newcomer" || got.SystemPrompt != nil || got.SkipCostLimit {
		t.Errorf("with instructions: %+v", got)
	}
	r.agent = configured(" ")
	m.ModerateActorName(context.Background(), "newcomer")
	if len(r.sent) != 2 || r.sent[1].SystemPrompt == nil {
		t.Errorf("without instructions: %+v", r.sent)
	}
	// A name the database cannot hold is not sent.
	if approved, _ := m.ModerateActorName(context.Background(), strings.Repeat("x", 51)); !approved || len(r.sent) != 2 {
		t.Errorf("long name: %v after %d calls", approved, len(r.sent))
	}
}

// Who created the moderation agent decides whether it is asked.
func TestModerationAgentOwnerDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO actors (id, name) VALUES (12, 'root'), (13, 'account'), (14, 'limited-admin');
		INSERT INTO admin_permissions (actor_id, resource, action) VALUES (12, '*', '*'), (13, 'agents', 'write'), (14, 'config', 'write');
		INSERT INTO actors (id, name) VALUES (7, 'actor-name-check')`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		owner any
		calls int
	}{{12, 1}, {13, 0}, {14, 0}, {7, 0}, {nil, 0}} {
		if _, err := pool.Exec(ctx, "UPDATE actors SET created_by = $1 WHERE id = 7", c.owner); err != nil {
			t.Fatal(err)
		}
		r := &reviewer{agent: configured("x"), text: "REJECTED"}
		m := Moderator{Agents: r, DB: pool, Log: logger.New(pool, actors.NewCache(pool), "")}
		approved, _ := m.ModerateActorName(ctx, "newcomer")
		if len(r.sent) != c.calls || approved != (c.calls == 0) {
			t.Errorf("created by %v: approved %v after %d calls, want %d", c.owner, approved, len(r.sent), c.calls)
		}
	}
}
