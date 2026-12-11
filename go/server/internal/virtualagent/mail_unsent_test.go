package virtualagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
)

// mail_unsent_test.go — mail its sender unsends before the agent answers
// is not answered (LLM-1285). Each test replays a Node mail golden through
// the harness's recorder with the "mail-live" check (the mail is still
// addressed to the agent and not unsent) answered as the test says: a list
// of row lists answers one list per check.

// unsentScenario is the named mail golden with mail-live answered by live.
func unsentScenario(t *testing.T, name, live string) scenarioCase {
	t.Helper()
	for _, m := range loadMailGoldens(t).Mail {
		if m.Name != name {
			continue
		}
		c := scenarioCase{scenario: m.scenario, Agent: m.Agent, From: m.From, MailID: m.MailID}
		rows := map[string]json.RawMessage{}
		for k, v := range c.Rows {
			rows[k] = v
		}
		rows["mail-live"] = json.RawMessage(live)
		c.Rows = rows
		return c
	}
	t.Fatalf("no %q golden", name)
	return scenarioCase{}
}

// runUnsent handles the mail and returns, once the background work had time
// to run, the kinds of the queries made, the mail sent and the provider
// calls and notes.
func runUnsent(t *testing.T, c scenarioCase) (kinds []string, sent []string, calls int, notes int) {
	kinds, sent, calls, notes, _ = runUnsentLogged(t, c)
	return
}

// runUnsentLogged is runUnsent plus the call-log rows' parameters.
func runUnsentLogged(t *testing.T, c scenarioCase) (kinds []string, sent []string, calls int, notes int, callLogs [][]string) {
	t.Helper()
	old := localZone
	localZone = time.FixedZone("IST", 5*3600+1800)
	defer func() { localZone = old }()
	s, r := newService(t, &c.scenario)
	if err := s.HandleDirectMail(context.Background(), c.Agent, c.From, c.MailID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.queries {
		kinds = append(kinds, q.Kind)
		if q.Kind == "mail-send" {
			sent = append(sent, *q.Params[3])
		}
		if q.Kind == "call-insert" {
			var params []string
			for _, p := range q.Params {
				if p != nil {
					params = append(params, *p)
				}
			}
			callLogs = append(callLogs, params)
		}
	}
	return kinds, sent, len(r.calls), len(r.notes), callLogs
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// The happy path, as a control: the mail is live, so it is answered and
// acked, and learning extraction (a second call) and the transcript keep it.
func TestLiveMailIsAnswered(t *testing.T) {
	kinds, sent, calls, notes := runUnsent(t, unsentScenario(t, "happy path", `[{"live": true}]`))
	if calls != 2 || len(sent) != 1 || !has(kinds, "mail-ack") || notes != 2 {
		t.Errorf("calls %d, sent %q, kinds %v, notes %d: want the reply and learning calls, one reply, an ack, a learning and a transcript", calls, sent, kinds, notes)
	}
}

// Unsent before the first try: no model call, no reply, no ack, nothing
// kept.
func TestUnsentMailIsNotAnswered(t *testing.T) {
	kinds, sent, calls, notes := runUnsent(t, unsentScenario(t, "happy path", `[{"live": false}]`))
	if calls != 0 || len(sent) != 0 || has(kinds, "mail-ack") || notes != 0 {
		t.Errorf("calls %d, sent %q, kinds %v, notes %d: want no call, reply, ack or note", calls, sent, kinds, notes)
	}
}

// A mail that is gone altogether (no row) is not answered either.
func TestMissingMailIsNotAnswered(t *testing.T) {
	_, sent, calls, _ := runUnsent(t, unsentScenario(t, "happy path", `[]`))
	if calls != 0 || len(sent) != 0 {
		t.Errorf("calls %d, sent %q: want no call or reply", calls, sent)
	}
}

// Unsent while the model was answering: the ack finds no row (the harness's
// ack never reports one), the second check finds the mail unsent, and the
// reply, the transcript and the learnings are dropped. The call log keeps
// the call's usage but neither the mail nor the answer.
func TestMailUnsentDuringTheCallGetsNoReply(t *testing.T) {
	kinds, sent, calls, notes, callLogs := runUnsentLogged(t, unsentScenario(t, "happy path", `[[{"live": true}], [{"live": false}]]`))
	if len(callLogs) != 1 {
		t.Fatalf("%d call logs, want 1", len(callLogs))
	}
	logged := strings.Join(callLogs[0], "\n")
	if strings.Contains(logged, "How does the build pipeline ship a binary?") || strings.Contains(logged, "It builds in CI") {
		t.Errorf("the call log keeps the unsent mail or the answer: %q", logged)
	}
	if !strings.Contains(logged, unsentPlaceholder) {
		t.Errorf("the call log has no %q: %q", unsentPlaceholder, logged)
	}
	if calls != 1 {
		t.Errorf("calls %d, want 1 (the reply call, and no learning call)", calls)
	}
	if len(sent) != 0 || notes != 0 {
		t.Errorf("sent %q, notes %d: want no reply and no transcript", sent, notes)
	}
	if !has(kinds, "usage-insert") {
		t.Errorf("kinds %v: the call's usage should still be recorded", kinds)
	}
}

// Unsent while the first try was out, and that try fails: no [Retrying]
// notice, no second try.
func TestMailUnsentDuringAFailedTryGetsNoNotice(t *testing.T) {
	_, sent, calls, _ := runUnsent(t, unsentScenario(t, "retry then success", `[[{"live": true}], [{"live": false}]]`))
	if calls != 1 || len(sent) != 0 {
		t.Errorf("calls %d, sent %q: want the one failed try and no notice", calls, sent)
	}
}

// Every try fails, and the mail is unsent before the last failure: the
// sender gets the [Retrying] notice but no "Delivery failed".
func TestMailUnsentBeforeTheLastFailureGetsNoFailureNotice(t *testing.T) {
	var golden scenarioCase
	for _, m := range loadMailGoldens(t).Mail {
		if m.Name == "retry exhausted" {
			golden = scenarioCase{scenario: m.scenario}
		}
	}
	// One check per try, one before the notice, one before the failure
	// notice: all live but the last.
	tries := len(golden.Calls)
	live := strings.Repeat(`[{"live": true}], `, tries+1) + `[{"live": false}]`
	_, sent, calls, _ := runUnsent(t, unsentScenario(t, "retry exhausted", "["+live+"]"))
	if calls != tries {
		t.Errorf("calls %d, want %d", calls, tries)
	}
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "[Retrying]") {
		t.Errorf("sent %q, want only the [Retrying] notice", sent)
	}
}

// Unsent between retries: the first try fails, the sender is told it will be
// retried, the mail is unsent, and the retry makes no call and sends no
// reply or failure notice.
func TestMailUnsentBetweenRetriesStopsThem(t *testing.T) {
	_, sent, calls, notes := runUnsent(t, unsentScenario(t, "retry then success", `[[{"live": true}], [{"live": true}], [{"live": false}]]`))
	if calls != 1 {
		t.Errorf("calls %d, want 1 (the failed first try)", calls)
	}
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "[Retrying]") {
		t.Errorf("sent %q, want only the [Retrying] notice", sent)
	}
	if notes != 0 {
		t.Errorf("notes %d, want none", notes)
	}
}

// searchSpy records the search a recall makes.
type searchSpy struct{ in memory.SearchInput }

func (s *searchSpy) Search(ctx context.Context, in memory.SearchInput) (memory.SearchResults, error) {
	s.in = in
	return memory.SearchResults{}, nil
}

// Recall searches the agent's own namespace in the LLM-1285 scope: the
// learnings only of the correspondent being answered, and never the
// transcripts, the dreams or context/ (they hold several correspondents'
// words). memory's TestSearchRecallScope shows the search applies it.
func TestRecallIsScopedToTheCounterpart(t *testing.T) {
	s, _ := newService(t, &scenario{})
	spy := &searchSpy{}
	s.Memory = spy
	s.loadRAGContext(context.Background(), "va", actorCounterpart(8), "build question")
	in := spy.in
	if in.Namespace != "va" || in.Counterpart != "actor:8" {
		t.Errorf("namespace %q counterpart %q, want va / actor:8", in.Namespace, in.Counterpart)
	}
	if !has(in.CounterpartSlugPrefixes, "learnings/") {
		t.Errorf("learnings/ is not scoped to the counterpart (scoped: %v)", in.CounterpartSlugPrefixes)
	}
	for _, folder := range []string{"conversations/", "dreams/", "context/"} {
		if !has(in.ExcludeSlugPrefixes, folder) {
			t.Errorf("recall searches %s (excluded: %v)", folder, in.ExcludeSlugPrefixes)
		}
	}
}

// A mail's learning names the sender's actor id as its counterpart, so
// recall offers it only in replies to that actor; the transcript, never
// recalled, names none.
func TestMailNotesNameTheSender(t *testing.T) {
	old := localZone
	localZone = time.FixedZone("IST", 5*3600+1800)
	defer func() { localZone = old }()
	c := unsentScenario(t, "happy path", `[{"live": true}]`)
	s, r := newService(t, &c.scenario)
	if err := s.HandleDirectMail(context.Background(), c.Agent, c.From, c.MailID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.notes) != 2 {
		t.Fatalf("%d notes, want a learning and a transcript", len(r.notes))
	}
	for i, n := range r.notes {
		want := ""
		if strings.HasPrefix(n.Slug, "learnings/") {
			want = `{"counterpart":"actor:8"}`
		}
		if r.noteMeta[i] != want {
			t.Errorf("%s metadata %q, want %q", n.Slug, r.noteMeta[i], want)
		}
	}
}

// A discussion's notes name the discussion, not one participant.
func TestDiscussionCounterpart(t *testing.T) {
	if got := discussionCounterpart("12"); got != "discussion:12" {
		t.Errorf("got %q", got)
	}
	if actorCounterpart(8) != "actor:8" || actorCounterpart(0) != "" {
		t.Errorf("actorCounterpart: %q %q", actorCounterpart(8), actorCounterpart(0))
	}
	if counterpartMetadata("") != nil {
		t.Error("an empty counterpart should give no metadata")
	}
}
