package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

var sentAt = time.Date(2026, 11, 5, 12, 0, 0, 123456000, time.UTC)

const sentAtJS = "2026-11-05T12:00:00.123Z"

// fakeAgents records direct-chat dispatches and returns a fixed reply.
type fakeAgents struct {
	mu     sync.Mutex
	calls  []DirectChat
	reply  json.RawMessage
	err    error
	called chan struct{}
	// keeps are the keep-cache calls, which answer kept.
	keeps  []DirectChat
	wanted func() bool
	kept   CacheKept
}

func (f *fakeAgents) KeepCache(ctx context.Context, in DirectChat, wanted func() bool) (CacheKept, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keeps, f.wanted = append(f.keeps, in), wanted
	return f.kept, f.err
}

func (f *fakeAgents) UnanswerableNotice(agentName, reason string, missing []string) string {
	return "[Error] no access to " + agentName
}

func (f *fakeAgents) HandleDirectChat(ctx context.Context, in DirectChat) (json.RawMessage, error) {
	f.mu.Lock()
	f.calls = append(f.calls, in)
	f.mu.Unlock()
	if f.called != nil {
		f.called <- struct{}{}
	}
	return f.reply, f.err
}

type recordedEvent struct {
	name string
	data any
}

type fakeEvents struct {
	mu     sync.Mutex
	events []recordedEvent
}

func (f *fakeEvents) Broadcast(event string, data any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, recordedEvent{event, data})
}

func newService(t *testing.T) (*Service, pgxmock.PgxPoolIface, *fakeAgents, *fakeEvents) {
	mock := testutil.NewMock(t)
	cache := actors.NewCache(mock)
	log := logger.New(mock, cache, "")
	agents := &fakeAgents{}
	ev := &fakeEvents{}
	handler := &system.Handler{Log: log}
	return &Service{
		DB: mock, Actors: cache, Log: log, Events: ev, Agents: agents,
		Notifier: &system.Notifier{DB: mock, Actors: cache, Handler: handler},
	}, mock, agents, ev
}

func expectActor(mock pgxmock.PgxPoolIface, name string, id int) {
	mock.ExpectQuery("SELECT id, name FROM actors WHERE name").WithArgs(name).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(id, name))
}

func expectActors(mock pgxmock.PgxPoolIface, names []string, ids []int) {
	rows := pgxmock.NewRows([]string{"id", "name"})
	// Only the first len(ids) names exist.
	for i, id := range ids {
		rows.AddRow(id, names[i])
	}
	mock.ExpectQuery("SELECT id, name FROM actors WHERE name = ANY").WithArgs(names).WillReturnRows(rows)
}

// expectText takes the first nine insert parameters; a nil in a *string
// position stands for a typed nil. The tenth, the quota's sent_at, is a
// typed nil: these sends do not go through SendFromClient, so no quota
// applies (quota_db_test.go covers the quota).
func expectText(mock pgxmock.PgxPoolIface, id int, args ...any) {
	for _, i := range []int{0, 3, 4, 5, 6, 8} {
		if args[i] == nil {
			args[i] = (*string)(nil)
		}
	}
	args = append(args, (*time.Time)(nil))
	mock.ExpectQuery("INSERT INTO chat_message_texts").WithArgs(args...).
		WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(id, sentAt))
}

func expectDelivery(mock pgxmock.PgxPoolIface, textID, toActorID int, ack bool, id int) {
	mock.ExpectQuery("INSERT INTO chat_messages").WithArgs(textID, toActorID, ack).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(id))
}

func expectVirtualSender(mock pgxmock.PgxPoolIface, actorID int, virtual bool) {
	mock.ExpectQuery("SELECT agc.virtual FROM agent_configuration agc WHERE agc.actor_id").WithArgs(actorID).
		WillReturnRows(pgxmock.NewRows([]string{"virtual"}).AddRow(virtual))
}

func expectVirtualRecipients(mock pgxmock.PgxPoolIface, ids []int, names ...string) {
	rows := pgxmock.NewRows([]string{"agent"})
	for _, n := range names {
		rows.AddRow(n)
	}
	mock.ExpectQuery("WHERE agc.actor_id = ANY").WithArgs(ids).WillReturnRows(rows)
}

func expectAccess(mock pgxmock.PgxPoolIface, actorID, vaID int, ok bool) {
	mock.ExpectQuery("SELECT EXISTS").WithArgs(actorID, vaID).
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(ok))
}

func status(err error) int {
	var e *apierr.Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func str(s string) *string { return &s }

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestResolveDiscussionID(t *testing.T) {
	cases := []struct {
		id, channel string
		want        int64
		err         bool
	}{
		{`5`, ``, 5, false},
		{`"7"`, ``, 7, false},
		{`" 8 "`, ``, 8, false},
		{`"0x10"`, ``, 16, false},
		{`"1e2"`, ``, 100, false},
		{`12.0`, ``, 12, false},
		{`4.5`, ``, 0, false},
		{`"4abc"`, ``, 0, false},
		{`"  "`, `"discussion-3"`, 0, false},
		{`0`, ``, 0, false},
		{`-3`, ``, 0, false},
		{`9007199254740992`, ``, 0, false},
		{`9007199254740991`, ``, 9007199254740991, false},
		{`false`, `"discussion-3"`, 0, false},
		{`{}`, ``, 0, false},
		{``, `"discussion-3"`, 3, false},
		{`null`, `"discussion-3"`, 3, false},
		{`""`, `"discussion-3"`, 3, false},
		{``, `"discussion-0"`, 0, false},
		{``, `"discussion-3\n"`, 0, false},
		{``, `"discussion-x"`, 0, false},
		{``, `"discussion-99999999999999999999"`, 0, false},
		{``, `""`, 0, false},
		{``, `0`, 0, false},
		{``, `5`, 0, true},
		{``, `["discussion-3"]`, 0, true},
		{`5`, `["x"]`, 5, false},
	}
	for _, c := range cases {
		var id, ch json.RawMessage
		if c.id != "" {
			id = json.RawMessage(c.id)
		}
		if c.channel != "" {
			ch = json.RawMessage(c.channel)
		}
		got, err := ResolveDiscussionID(id, ch)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("(%s, %s) = %d, %v; want %d, err %v", c.id, c.channel, got, err, c.want, c.err)
		}
	}
}

func TestSendRequiredFields(t *testing.T) {
	s, mock, _, _ := newService(t)
	msg := str("hi")
	cases := []struct {
		in   SendInput
		want string
	}{
		{SendInput{Message: msg, ToAgents: To("b")}, "Required field: from_agent"},
		{SendInput{FromAgent: "a", ToAgents: To("b")}, "Required field: message"},
		{SendInput{FromAgent: "a", Message: msg}, "Required: to_agents (array) or discussion_id"},
	}
	for _, c := range cases {
		_, _, err := s.Send(context.Background(), c.in)
		if status(err) != 400 || err.Error() != c.want {
			t.Errorf("%+v: %v", c.in, err)
		}
	}
	// A tool-results message needs no text.
	expectActor(mock, "a", 11)
	_, _, err := s.Send(context.Background(), SendInput{FromAgent: "a", ToolCallResults: []ToolCallResult{{"c1", "x"}}, ToAgents: ToAgents{Given: true}})
	if status(err) != 400 || err.Error() != "to_agents must be a non-empty array" {
		t.Errorf("not an array: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestSendRecipientErrors(t *testing.T) {
	s, mock, _, _ := newService(t)
	expectActor(mock, "a", 11)
	msg := str("hi")
	if _, _, err := s.Send(context.Background(), SendInput{FromAgent: "a", Message: msg, ToAgents: To()}); status(err) != 400 || err.Error() != "to_agents must be a non-empty array" {
		t.Errorf("empty: %v", err)
	}
	if _, _, err := s.Send(context.Background(), SendInput{FromAgent: "a", Message: msg, ToAgents: To("a", "a")}); status(err) != 400 || err.Error() != "No recipients resolved" {
		t.Errorf("only self: %v", err)
	}
	expectActors(mock, []string{"b", "ghost"}, []int{12})
	_, _, err := s.Send(context.Background(), SendInput{FromAgent: "a", Message: msg, ToAgents: To("b", "ghost", "b")})
	if status(err) != 404 || err.Error() != `Agent "ghost" is not registered` {
		t.Errorf("unknown: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A direct message to one agent that is not virtual: one text row, one
// delivery row, the live event and the virtual-agent check.
func TestSendDirect(t *testing.T) {
	s, mock, agents, ev := newService(t)
	expectActor(mock, "agent-a", 11)
	expectActors(mock, []string{"agent-b"}, []int{12})
	mock.ExpectBegin()
	expectText(mock, 100, str("Hello"), 11, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 12, false, 500)
	mock.ExpectCommit()
	expectVirtualSender(mock, 11, false)
	expectVirtualRecipients(mock, []int{12})

	sent, pending, err := s.Send(context.Background(), SendInput{FromAgent: "agent-a", ToAgents: To("agent-b"), Message: str("Hello")})
	if err != nil {
		t.Fatal(err)
	}
	if pending != nil {
		t.Error("pending set without a virtual recipient")
	}
	want := `{"from_agent":"agent-a","to_agents":[{"id":500,"agent":"agent-b","sent_at":"` + sentAtJS + `"}],"sent_at":"` + sentAtJS + `"}`
	if got := marshal(t, sent); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if len(ev.events) != 1 || ev.events[0].name != "chat_message" {
		t.Fatalf("events %+v", ev.events)
	}
	wantEvent := `{"id":500,"message_text_id":100,"from_agent":"agent-a","to_agents":["agent-b"],"message":"Hello","discussion_id":null,"scene_id":null,"conversation_id":null,"sent_at":"` + sentAtJS + `"}`
	if got := marshal(t, ev.events[0].data); got != wantEvent {
		t.Errorf("event %s\nwant %s", got, wantEvent)
	}
	if len(agents.calls) != 0 {
		t.Errorf("dispatched %+v", agents.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Tool results: one text row per result, tool_calls on the first only
// (tools_offered is not stored); one delivery row per text row and recipient. The answer
// names each recipient's last row; each event names the first recipient's
// row for its text.
func TestSendToolCallResults(t *testing.T) {
	s, mock, _, ev := newService(t)
	expectActor(mock, "salem-engine", 1)
	expectActors(mock, []string{"npc-1", "npc-2"}, []int{21, 22})
	mock.ExpectBegin()
	calls := `[{"id":"c1","b":2,"a":1}]`
	expectText(mock, 100, str("r1"), 1, nil, str(`[{"id":"c1","b":2,"a":1}]`), str("c1"), str("6d2a0c1e-0000-4000-8000-000000000001"), (*string)(nil), false, str("sc-1"))
	expectText(mock, 101, str("r2"), 1, nil, nil, str("c2"), str("6d2a0c1e-0000-4000-8000-000000000001"), (*string)(nil), false, str("sc-1"))
	expectDelivery(mock, 100, 21, true, 500)
	expectDelivery(mock, 101, 21, true, 501)
	expectDelivery(mock, 100, 22, true, 502)
	expectDelivery(mock, 101, 22, true, 503)
	mock.ExpectCommit()

	sent, _, err := s.Send(context.Background(), SendInput{
		FromAgent: "salem-engine", ToAgents: To("npc-1", "npc-2"),
		ToolCalls: json.RawMessage(calls), ToolsOffered: json.RawMessage(`["speak"]`),
		ToolCallResults: []ToolCallResult{{"c1", "r1"}, {"c2", "r2"}}, PersistOnly: true,
		SceneID: str("6d2a0c1e-0000-4000-8000-000000000001"), ConversationID: str("sc-1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"from_agent":"salem-engine","to_agents":[{"id":501,"agent":"npc-1","sent_at":"` + sentAtJS + `"},{"id":503,"agent":"npc-2","sent_at":"` + sentAtJS + `"}],"sent_at":"` + sentAtJS + `"}`
	if got := marshal(t, sent); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if len(ev.events) != 2 {
		t.Fatalf("events %+v", ev.events)
	}
	for i, wantID := range []int{500, 501} {
		if e := ev.events[i].data.(chatEvent); e.ID != wantID || e.MessageTextID != 100+i {
			t.Errorf("event %d: %+v", i, e)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestSendEveryone(t *testing.T) {
	s, mock, _, _ := newService(t)
	var checked int
	s.Superadmin = func(_ context.Context, actorID int) (bool, error) { checked = actorID; return true, nil }
	expectActor(mock, "agent-a", 11)
	mock.ExpectQuery("WHERE ac.name != ").WithArgs("agent-a").
		WillReturnRows(pgxmock.NewRows([]string{"agent"}).AddRow("system").AddRow("agent-b"))
	expectActors(mock, []string{"system", "agent-b"}, []int{1, 12})
	mock.ExpectBegin()
	expectText(mock, 100, str("all"), 11, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 1, false, 500)
	expectDelivery(mock, 100, 12, false, 501)
	mock.ExpectCommit()
	expectVirtualSender(mock, 11, false)
	expectVirtualRecipients(mock, []int{1, 12})

	sent, _, err := s.Send(context.Background(), SendInput{FromAgent: "agent-a", ToAgents: ToAgents{Given: true, Names: []string{"*"}}, Message: str("all")})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent.ToAgents) != 2 || sent.ToAgents[0].Agent != "system" || sent.ToAgents[1].ID != 501 {
		t.Errorf("%+v", sent.ToAgents)
	}
	if checked != 11 {
		t.Errorf("superadmin checked for actor %d", checked)
	}
	testutil.WaitMet(t, mock)
}

// "*" is refused, before any row is written, for a sender that is not a
// superadmin, when nobody is (no Superadmin check), and with tool results
// from anyone (LLM-1284).
func TestSendEveryoneRefused(t *testing.T) {
	everyone := ToAgents{Given: true, Names: []string{"*"}}
	for name, tc := range map[string]struct {
		superadmin func(context.Context, int) (bool, error)
		in         SendInput
		status     int
	}{
		"not superadmin": {func(context.Context, int) (bool, error) { return false, nil }, SendInput{Message: str("all")}, 403},
		"no check":       {nil, SendInput{Message: str("all")}, 403},
		"tool results": {func(context.Context, int) (bool, error) { return true, nil },
			SendInput{ToolCallResults: []ToolCallResult{{ID: "c1", Content: "x"}}}, 400},
	} {
		s, mock, _, _ := newService(t)
		s.Superadmin = tc.superadmin
		expectActor(mock, "agent-a", 11)
		tc.in.FromAgent, tc.in.ToAgents = "agent-a", everyone
		if _, _, err := s.Send(context.Background(), tc.in); status(err) != tc.status {
			t.Errorf("%s: %v", name, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidateClientSend(t *testing.T) {
	long := strings.Repeat("x", MaxMessageChars+1)
	results := func(n int, content string) []ToolCallResult {
		out := make([]ToolCallResult, n)
		for i := range out {
			out[i] = ToolCallResult{ID: "c", Content: content}
		}
		return out
	}
	for name, tc := range map[string]struct {
		in   SendInput
		want string
	}{
		"message at the cap":    {SendInput{Message: str(long[1:])}, ""},
		"message over":          {SendInput{Message: str(long)}, "message exceeds 65536 chars"},
		"results at the cap":    {SendInput{ToolCallResults: results(MaxToolCallResults, "x")}, ""},
		"too many results":      {SendInput{ToolCallResults: results(MaxToolCallResults+1, "x")}, "tool_call_results may hold at most 64 entries"},
		"result content over":   {SendInput{ToolCallResults: results(2, long)}, "tool_call_results[0].content exceeds 65536 chars"},
		"recipients at the cap": {SendInput{Message: str("m"), ToAgents: To(make([]string, MaxRecipients)...)}, ""},
		"too many recipients":   {SendInput{Message: str("m"), ToAgents: To(make([]string, MaxRecipients+1)...)}, "to_agents may name at most 16 agents"},
	} {
		err := ValidateClientSend(tc.in)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want || status(err) != 400) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A discussion message goes to the joined participants and triggers the
// discussion's virtual agents through a system-to-system message, written
// in the background; no direct-chat check runs.
// expectDiscussionPost expects agent-a's post to discussion 7 (one other
// participant), up to the commit.
func expectDiscussionPost(mock pgxmock.PgxPoolIface) {
	expectActor(mock, "agent-a", 11)
	mock.ExpectQuery("FROM discussion_participants dp").WithArgs(jsutil.Num(7), "joined").
		WillReturnRows(pgxmock.NewRows([]string{"agent"}).AddRow("agent-a").AddRow("agent-b"))
	expectActors(mock, []string{"agent-b"}, []int{12})
	mock.ExpectBegin()
	expectText(mock, 100, str("in the room"), 11, jsutil.Num(7), nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 12, false, 500)
	mock.ExpectCommit()
	expectActor(mock, "system", 1)
}

const discussionNotice = `{"type":"virtual-agent","discussionId":7,"triggerType":"message"}`

func expectNoticeText(mock pgxmock.PgxPoolIface) *pgxmock.ExpectedQuery {
	return mock.ExpectQuery(`INSERT INTO chat_message_texts \(message, from_actor_id, discussion_id, sent_at\)`).
		WithArgs(discussionNotice, 1, nil)
}

func expectNoticeDelivery(mock pgxmock.PgxPoolIface) {
	mock.ExpectQuery(`INSERT INTO chat_messages \(message_text_id, to_actor_id\)`).WithArgs(101, 1).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(501))
}

func sendDiscussionPost(ctx context.Context, s *Service) error {
	_, _, err := s.Send(ctx, SendInput{FromAgent: "agent-a", DiscussionID: 7, Message: str("in the room")})
	return err
}

// gatedDB holds the notifier's first QueryRow whose SQL contains match
// until release is closed, and signals started when it gets there. After
// the release a cancelled context fails the query, as a real database
// would.
type gatedDB struct {
	pgxmock.PgxPoolIface
	match            string
	started, release chan struct{}
	once             sync.Once
}

func newGatedDB(mock pgxmock.PgxPoolIface, match string) *gatedDB {
	return &gatedDB{PgxPoolIface: mock, match: match, started: make(chan struct{}), release: make(chan struct{})}
}

func (g *gatedDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, g.match) {
		held := false
		g.once.Do(func() { held = true })
		if held {
			close(g.started)
			<-g.release
			if err := ctx.Err(); err != nil {
				return errRow{err}
			}
		}
	}
	return g.PgxPoolIface.QueryRow(ctx, sql, args...)
}

// waitFor fails the test when ch is not closed within two seconds.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// sendInBackground runs the post and closes the returned channel when Send
// returns, with its error in *err.
func sendInBackground(ctx context.Context, s *Service, err *error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		*err = sendDiscussionPost(ctx, s)
		close(done)
	}()
	return done
}

// A discussion post notifies the system with a virtual-agent "message"
// payload. Send waits for both of the notification's rows, so they take
// their ids before the caller's next write: with the second insert held,
// Send has not returned.
func TestSendDiscussion(t *testing.T) {
	s, mock, _, _ := newService(t)
	gate := newGatedDB(mock, "INSERT INTO chat_messages (message_text_id, to_actor_id)")
	s.Notifier.DB = gate
	expectDiscussionPost(mock)
	expectNoticeText(mock).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(101, sentAt))
	expectNoticeDelivery(mock)

	var err error
	done := sendInBackground(context.Background(), s, &err)
	waitFor(t, gate.started, "the notice delivery insert")
	select {
	case <-done:
		t.Fatal("Send returned before the notice delivery was written")
	case <-time.After(50 * time.Millisecond):
	}
	close(gate.release)
	waitFor(t, done, "Send")
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A failed notification does not fail the committed send, as Node's
// .catch(() => {}) did.
func TestSendDiscussionNoticeFails(t *testing.T) {
	s, mock, _, _ := newService(t)
	expectDiscussionPost(mock)
	expectNoticeText(mock).WillReturnError(errors.New("connection reset"))

	if err := sendDiscussionPost(context.Background(), s); err != nil {
		t.Fatalf("send failed: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A client that hangs up while the notification is being written (after
// the send's commit) does not stop it: the request is cancelled while the
// notice insert is held, and both notice rows are still written.
func TestSendDiscussionNoticeSurvivesHangUp(t *testing.T) {
	s, mock, _, _ := newService(t)
	gate := newGatedDB(mock, "INSERT INTO chat_message_texts (message, from_actor_id, discussion_id, sent_at)")
	s.Notifier.DB = gate
	expectDiscussionPost(mock)
	expectNoticeText(mock).WillReturnRows(pgxmock.NewRows([]string{"id", "sent_at"}).AddRow(101, sentAt))
	expectNoticeDelivery(mock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var err error
	done := sendInBackground(ctx, s, &err)
	waitFor(t, gate.started, "the notice text insert")
	cancel()
	close(gate.release)
	waitFor(t, done, "Send")
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A sender without access to a virtual agent gets the notice back from it,
// for a non-wait message to that one agent only.
func TestSendVirtualAgentWithoutAccess(t *testing.T) {
	s, mock, agents, _ := newService(t)
	expectActor(mock, "agent-a", 11)
	expectActors(mock, []string{"helper-va"}, []int{30})
	mock.ExpectBegin()
	expectText(mock, 100, str("help?"), 11, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 30, false, 500)
	mock.ExpectCommit()
	expectVirtualSender(mock, 11, false)
	expectVirtualRecipients(mock, []int{30}, "helper-va")
	expectAccess(mock, 11, 30, false)
	// The notice, sent as the virtual agent (both actors are cached now); its
	// own check stops at the virtual sender.
	mock.ExpectBegin()
	expectText(mock, 101, str("[Error] no access to helper-va"), 30, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), true, (*string)(nil))
	expectDelivery(mock, 101, 11, false, 501)
	mock.ExpectCommit()
	expectVirtualSender(mock, 30, true)

	_, pending, err := s.Send(context.Background(), SendInput{FromAgent: "agent-a", ToAgents: To("helper-va"), Message: str("help?")})
	if err != nil {
		t.Fatal(err)
	}
	if pending != nil || len(agents.calls) != 0 {
		t.Errorf("pending %v calls %+v", pending != nil, agents.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// wait=true with one virtual recipient the sender may use: the reply is
// pending for the route, with the reply row acked on insert.
func TestSendWaitPending(t *testing.T) {
	s, mock, agents, _ := newService(t)
	agents.reply = json.RawMessage(`{"text":"hi"}`)
	expectActor(mock, "salem-engine", 1)
	expectActors(mock, []string{"npc"}, []int{21})
	mock.ExpectBegin()
	expectText(mock, 100, str("tick"), 1, nil, nil, str("c9"), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 21, false, 500)
	mock.ExpectCommit()
	expectVirtualSender(mock, 1, false)
	expectVirtualRecipients(mock, []int{21}, "npc")
	expectAccess(mock, 1, 21, true)

	_, pending, err := s.Send(context.Background(), SendInput{
		FromAgent: "salem-engine", ToAgents: To("npc"), Message: str("tick"), ToolCallID: str("c9"),
		ToolsOffered: json.RawMessage(`[]`), HistoryScope: str("scene"), Wait: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pending == nil {
		t.Fatal("no pending reply")
	}
	reply, err := pending(context.Background())
	if err != nil || string(reply) != `{"text":"hi"}` {
		t.Errorf("reply %s %v", reply, err)
	}
	if len(agents.calls) != 1 {
		t.Fatalf("calls %+v", agents.calls)
	}
	c := agents.calls[0]
	if c.VirtualAgent != "npc" || len(c.MessageIDs) != 1 || c.MessageIDs[0] != 500 || !c.IsToolResultCall || !c.AckReplyOnInsert || c.NotifyUnanswerable ||
		c.HistoryScope == nil || *c.HistoryScope != "scene" || string(c.ToolsOffered) != `[]` {
		t.Errorf("call %+v", c)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// nearby_people in the engine's request body reaches the NPC's turn, on a
// tool-result call too. The field name is a contract with the salem engine
// (nearby_people in its llm/memapi client); a rename on one side leaves every
// NPC without its Impressions and nothing else fails (LLM-1324).
func TestSendNearbyPeopleReachTheTurn(t *testing.T) {
	s, mock, agents, _ := newService(t)
	agents.reply = json.RawMessage(`{"text":""}`)
	expectActor(mock, "salem-engine", 1)
	expectActors(mock, []string{"npc"}, []int{21})
	mock.ExpectBegin()
	expectText(mock, 100, str("r1"), 1, nil, nil, str("c1"), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 21, false, 500)
	mock.ExpectCommit()
	expectVirtualSender(mock, 1, false)
	expectVirtualRecipients(mock, []int{21}, "npc")
	expectAccess(mock, 1, 21, true)

	rec := httptest.NewRecorder()
	body := `{"to_agents":["npc"],"tool_call_results":[{"id":"c1","content":"r1"}],"wait":true,"nearby_people":["Anne Hale"," Constable Gideon Marsh ","Anne Hale"]}`
	if err := (&Routes{Service: s}).send(rec, request(body, "salem-engine")); err != nil || rec.Code != 200 {
		t.Fatalf("%v, %d %s", err, rec.Code, rec.Body)
	}
	if len(agents.calls) != 1 {
		t.Fatalf("calls %+v", agents.calls)
	}
	if got := strings.Join(agents.calls[0].NearbyPeople, "|"); got != "Anne Hale|Constable Gideon Marsh" {
		t.Errorf("nearby people %q", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A tool-results send hands the virtual agent every delivery row of the
// send, so it acks them all, not only the last (LLM-948).
func TestSendToolCallResultsDispatchesEveryDelivery(t *testing.T) {
	s, mock, agents, _ := newService(t)
	agents.reply = json.RawMessage(`{"text":""}`)
	expectActor(mock, "salem-engine", 1)
	expectActors(mock, []string{"npc"}, []int{21})
	mock.ExpectBegin()
	expectText(mock, 100, str("r1"), 1, nil, nil, str("c1"), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectText(mock, 101, str("r2"), 1, nil, nil, str("c2"), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectText(mock, 102, str("r3"), 1, nil, nil, str("c3"), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 21, false, 500)
	expectDelivery(mock, 101, 21, false, 501)
	expectDelivery(mock, 102, 21, false, 502)
	mock.ExpectCommit()
	expectVirtualSender(mock, 1, false)
	expectVirtualRecipients(mock, []int{21}, "npc")
	expectAccess(mock, 1, 21, true)

	_, pending, err := s.Send(context.Background(), SendInput{
		FromAgent: "salem-engine", ToAgents: To("npc"), Wait: true,
		ToolCallResults: []ToolCallResult{{"c1", "r1"}, {"c2", "r2"}, {"c3", "r3"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pending == nil {
		t.Fatal("no pending reply")
	}
	if _, err := pending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(agents.calls) != 1 {
		t.Fatalf("calls %+v", agents.calls)
	}
	if got := fmt.Sprint(agents.calls[0].MessageIDs); got != "[500 501 502]" {
		t.Errorf("message ids %s, want [500 501 502]", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Without wait, a single dispatch runs in the background and notifies on
// failure; a failed eligibility check never fails the send.
func TestSendDispatchInBackground(t *testing.T) {
	s, mock, agents, _ := newService(t)
	agents.called = make(chan struct{}, 1)
	expectActor(mock, "agent-a", 11)
	expectActors(mock, []string{"helper-va"}, []int{30})
	mock.ExpectBegin()
	expectText(mock, 100, str("hi"), 11, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 30, false, 500)
	mock.ExpectCommit()
	expectVirtualSender(mock, 11, false)
	expectVirtualRecipients(mock, []int{30}, "helper-va")
	expectAccess(mock, 11, 30, true)

	_, pending, err := s.Send(context.Background(), SendInput{FromAgent: "agent-a", ToAgents: To("helper-va"), Message: str("hi")})
	if err != nil || pending != nil {
		t.Fatalf("%v %v", err, pending != nil)
	}
	select {
	case <-agents.called:
	case <-time.After(2 * time.Second):
		t.Fatal("no dispatch")
	}
	if c := agents.calls[0]; !c.NotifyUnanswerable || c.AckReplyOnInsert || c.IsToolResultCall {
		t.Errorf("call %+v", c)
	}

	s2, mock2, _, _ := newService(t)
	expectActor(mock2, "agent-a", 11)
	expectActors(mock2, []string{"agent-b"}, []int{12})
	mock2.ExpectBegin()
	expectText(mock2, 100, str("hi"), 11, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock2, 100, 12, false, 500)
	mock2.ExpectCommit()
	mock2.ExpectQuery("SELECT agc.virtual").WithArgs(11).WillReturnError(errors.New("boom"))
	if _, _, err := s2.Send(context.Background(), SendInput{FromAgent: "agent-a", ToAgents: To("agent-b"), Message: str("hi")}); err != nil {
		t.Errorf("eligibility error failed the send: %v", err)
	}
}

// cancelOnEvent cancels the request when the first live event goes out,
// which is right after the commit.
type cancelOnEvent struct{ cancel context.CancelFunc }

func (c cancelOnEvent) Broadcast(string, any) { c.cancel() }

// ctxDB fails a call whose context is done, as the real pool does.
type ctxDB struct{ db.DB }

func (d ctxDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return d.DB.Query(ctx, sql, args...)
}

func (d ctxDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return errRow{err}
	}
	return d.DB.QueryRow(ctx, sql, args...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// A client that hangs up after the commit still gets its message to the
// virtual agent: the check after the commit does not use the request's
// context.
func TestSendDispatchSurvivesHangUp(t *testing.T) {
	s, mock, agents, _ := newService(t)
	s.DB = ctxDB{mock}
	agents.called = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Events = cancelOnEvent{cancel}
	expectActor(mock, "agent-a", 11)
	expectActors(mock, []string{"helper-va"}, []int{30})
	mock.ExpectBegin()
	expectText(mock, 100, str("hi"), 11, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	expectDelivery(mock, 100, 30, false, 500)
	mock.ExpectCommit()
	expectVirtualSender(mock, 11, false)
	expectVirtualRecipients(mock, []int{30}, "helper-va")
	expectAccess(mock, 11, 30, true)

	if _, _, err := s.Send(ctx, SendInput{FromAgent: "agent-a", ToAgents: To("helper-va"), Message: str("hi")}); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the request was not cancelled")
	}
	select {
	case <-agents.called:
	case <-time.After(2 * time.Second):
		t.Fatal("no dispatch after the hang-up")
	}
	testutil.WaitMet(t, mock)
}

// A failed insert rolls the transaction back and fails the send.
func TestSendRollsBack(t *testing.T) {
	s, mock, _, ev := newService(t)
	expectActor(mock, "agent-a", 11)
	expectActors(mock, []string{"agent-b"}, []int{12})
	mock.ExpectBegin()
	expectText(mock, 100, str("x"), 11, nil, nil, (*string)(nil), (*string)(nil), (*string)(nil), false, (*string)(nil))
	mock.ExpectQuery("INSERT INTO chat_messages").WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).WillReturnError(errors.New("insert failed"))
	mock.ExpectRollback()
	if _, _, err := s.Send(context.Background(), SendInput{FromAgent: "agent-a", ToAgents: To("agent-b"), Message: str("x")}); err == nil || err.Error() != "insert failed" {
		t.Errorf("err %v", err)
	}
	if len(ev.events) != 0 {
		t.Errorf("events after a rollback: %+v", ev.events)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestSendLoneSurrogateInToolCalls(t *testing.T) {
	s, mock, _, _ := newService(t)
	expectActor(mock, "agent-a", 11)
	expectActors(mock, []string{"agent-b"}, []int{12})
	_, _, err := s.Send(context.Background(), SendInput{FromAgent: "agent-a", ToAgents: To("agent-b"), Message: str("x"), ToolCalls: json.RawMessage(`["\udc00"]`)})
	if err == nil || status(err) != 0 {
		t.Errorf("err %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// An inbox over ReceiveLimit gives the oldest ReceiveLimit messages and the
// full count in pending_count (LLM-1284).
func TestReceiveLimit(t *testing.T) {
	s, mock, _, _ := newService(t)
	expectActor(mock, "agent-a", 11)
	rows := pgxmock.NewRows([]string{"id", "from_agent", "to_agent", "message", "sent_at", "tool_calls", "tool_call_id"})
	for i := 1; i <= ReceiveLimit+1; i++ {
		rows.AddRow(i, "agent-b", "agent-a", "hi", sentAt, []byte(nil), (*string)(nil))
	}
	mock.ExpectQuery(`AND cmt.discussion_id IS NULL ORDER BY cm.id ASC LIMIT 201$`).WithArgs(11).WillReturnRows(rows)
	mock.ExpectQuery(`^SELECT COUNT\(\*\)\s+FROM chat_messages cm .* AND cmt.discussion_id IS NULL$`).WithArgs(11).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(571)))
	got, err := s.Receive(context.Background(), "agent-a", 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != ReceiveLimit || got.Messages[ReceiveLimit-1].ID != ReceiveLimit || got.PendingCount != 571 {
		t.Errorf("%d messages, last %d, pending %d", len(got.Messages), got.Messages[len(got.Messages)-1].ID, got.PendingCount)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A page stops at receiveByteBudget, but always holds one message, so one
// larger than the budget is still delivered. The count of a cut page is never
// below the page plus the row left out, even when acks in between made the
// count smaller.
func TestReceiveByteBudget(t *testing.T) {
	s, mock, _, _ := newService(t)
	expectActor(mock, "agent-a", 11)
	big := strings.Repeat("x", receiveByteBudget+1)
	mock.ExpectQuery(`LIMIT 201$`).WithArgs(11).WillReturnRows(
		pgxmock.NewRows([]string{"id", "from_agent", "to_agent", "message", "sent_at", "tool_calls", "tool_call_id"}).
			AddRow(1, "agent-b", "agent-a", big, sentAt, []byte(nil), (*string)(nil)).
			AddRow(2, "agent-b", "agent-a", "small", sentAt, []byte(nil), (*string)(nil)))
	mock.ExpectQuery(`^SELECT COUNT`).WithArgs(11).WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(0)))
	got, err := s.Receive(context.Background(), "agent-a", 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 1 || got.Messages[0].ID != 1 || got.PendingCount != 2 {
		t.Errorf("%d messages, pending %d", len(got.Messages), got.PendingCount)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestReceive(t *testing.T) {
	s, mock, _, _ := newService(t)
	expectActor(mock, "agent-a", 11)
	expectActor(mock, "agent-b", 12)
	after := 40.0
	mock.ExpectQuery(`WHERE cm.to_actor_id = \$1 AND cm.acked_at IS NULL AND cm.deleted_at IS NULL AND cmt.discussion_id = \$2 AND cmt.from_actor_id = \$3 AND cm.id > \$4 ORDER BY cm.id ASC`).
		WithArgs(11, jsutil.Num(7), 12, jsutil.Num(40)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "from_agent", "to_agent", "message", "sent_at", "tool_calls", "tool_call_id"}).
			AddRow(41, "agent-b", "agent-a", "hi", sentAt, []byte(`[{"b": 1, "a": 2}]`), str("c1")))
	got, err := s.Receive(context.Background(), "agent-a", 7, &after, "agent-b")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"messages":[{"id":41,"from_agent":"agent-b","to_agent":"agent-a","message":"hi","sent_at":"` + sentAtJS + `","tool_calls":[{"b":1,"a":2}],"tool_call_id":"c1"}],"pending_count":1}`
	if g := marshal(t, got); g != want {
		t.Errorf("got %s\nwant %s", g, want)
	}

	expectActor(mock, "agent-c", 13)
	mock.ExpectQuery(`AND cmt.discussion_id IS NULL ORDER BY cm.id ASC`).WithArgs(13).
		WillReturnRows(pgxmock.NewRows([]string{"id", "from_agent", "to_agent", "message", "sent_at", "tool_calls", "tool_call_id"}))
	got, err = s.Receive(context.Background(), "agent-c", 0, nil, "")
	if err != nil || marshal(t, got) != `{"messages":[],"pending_count":0}` {
		t.Errorf("%v %v", got, err)
	}
	if _, err := s.Receive(context.Background(), "", 0, nil, ""); status(err) != 400 || err.Error() != "Required field: agent" {
		t.Errorf("no agent: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestAck(t *testing.T) {
	s, mock, _, _ := newService(t)
	for _, ids := range []string{``, `[]`, `"5"`, `{}`} {
		var raw json.RawMessage
		if ids != "" {
			raw = json.RawMessage(ids)
		}
		if _, err := s.Ack(context.Background(), "agent-a", raw); status(err) != 400 || err.Error() != "Required fields: agent, message_ids (non-empty array)" {
			t.Errorf("%s: %v", ids, err)
		}
	}
	expectActor(mock, "agent-a", 11)
	mock.ExpectQuery("UPDATE chat_messages SET acked_at = NOW").WithArgs(`{"5","x",NULL}`, 11).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(5))
	got, err := s.Ack(context.Background(), "agent-a", json.RawMessage(`[5,"x",null]`))
	if err != nil || marshal(t, got) != `{"agent":"agent-a","acked":1,"acked_ids":[5]}` {
		t.Errorf("%v %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestStatus(t *testing.T) {
	s, mock, _, _ := newService(t)
	expectActor(mock, "agent-a", 11)
	mock.ExpectQuery(`SELECT COUNT\(\*\) as count .* AND cm.acked_at IS NULL AND cm.deleted_at IS NULL AND cmt.discussion_id = \$2`).WithArgs(11, jsutil.Num(7)).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(3)))
	mock.ExpectQuery(`SELECT MAX\(cm.id\) as max_id`).WithArgs(11, jsutil.Num(7)).
		WillReturnRows(pgxmock.NewRows([]string{"max_id"}).AddRow(42))
	mock.ExpectQuery(`SELECT MAX\(cmt.sent_at\) as last_sent`).WithArgs(11, jsutil.Num(7)).
		WillReturnRows(pgxmock.NewRows([]string{"last_sent"}).AddRow(sentAt))
	mock.ExpectQuery(`SELECT MAX\(cm.acked_at\) as last_acked`).WithArgs(11, jsutil.Num(7)).
		WillReturnRows(pgxmock.NewRows([]string{"last_acked"}).AddRow(nil))
	got, err := s.Status(context.Background(), "agent-a", 7)
	want := `{"agent":"agent-a","pending_count":3,"max_message_id":42,"last_message_at":"` + sentAtJS + `","last_ack_at":null}`
	if err != nil || marshal(t, got) != want {
		t.Errorf("%s %v", marshal(t, got), err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
