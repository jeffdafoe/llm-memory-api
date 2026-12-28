package simapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/cleanup"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/dream"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// These run the walk tables of LLM-1548 on a real Postgres with the production
// schema, from the engine's push to the notes of the night: Distill, the notes
// service, the dream job and the retention are the real ones, and only the
// models are stand-ins. testutil.ScratchDB says when they run.

// walkAgents stand in for the writers. Each call is recorded with the village
// it is about, and fail may refuse it. The dream's title counts up, so a night
// that is written twice shows as two notes.
type walkAgents struct {
	calls []string
	texts []string
	total int // of all runs
	fail  func(call string) error
}

func (a *walkAgents) Invoke(_ context.Context, _ string, o virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	village := "home"
	for _, v := range []string{"Beverly", "Ipswich"} {
		if strings.Contains(o.UserMessage, v+", another village") {
			village = v
		}
	}
	call := o.Context + " " + village
	a.calls = append(a.calls, call)
	a.texts = append(a.texts, o.UserMessage)
	a.total++
	if a.fail != nil {
		if err := a.fail(call); err != nil {
			return nil, err
		}
	}
	return &virtualagent.InvokeResult{Text: fmt.Sprintf("# Night %d\n\n- [2026-12-24] A quiet day.", a.total), FinishReason: "stop"}, nil
}

type walkTrust struct{}

func (walkTrust) IsTrustedCreator(context.Context, int) (bool, error) { return true, nil }

type walkEmbedder struct{}

func (walkEmbedder) Embed(context.Context, []string) ([][]float64, error) {
	return nil, errors.New("embeddings are off in this test")
}

// walk is one villager in a fresh database.
type walk struct {
	t       *testing.T
	pool    *pgxpool.Pool
	service *Service
	job     *dream.Job
	agents  *walkAgents
	log     *stream
	agent   string
	prefix  string // "" for an agent of his own
	name    string
}

func newWalk(t *testing.T, shared bool) *walk {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	store := config.NewStore()
	for k, v := range map[string]string{
		"note_maximum_size": "512000", "embedding_timeout_seconds": "1", "dream_processing_enabled": "true",
		"dream_interagent_delay": "0", "dream_interchunk_delay": "0", "conversation_retention_days": "14",
		"conversation_chunk_window": "10", "conversation_chunk_overlap": "2", "conversation_chunk_max_chars": "4000",
	} {
		store.Set(k, v)
	}
	w := &walk{t: t, pool: pool, agent: "zbbs-lewis-walker", name: "Lewis Walker", agents: &walkAgents{}}
	mode := "sim"
	if shared {
		w.agent, w.prefix, mode = "salem-vendor", "lewis-walker/", "sim-shared"
	}
	w.exec("INSERT INTO actors (id, name) VALUES (900001, $1)", w.agent)
	w.exec("INSERT INTO agent_configuration (actor_id, virtual, dream_mode) VALUES (900001, true, $1)", mode)
	for i, tag := range []string{"dream-sim", "dream-sim-soul", "dream-sim-people", "dream-sim-learnings"} {
		w.exec("INSERT INTO actors (id, name, created_by, expertise) VALUES ($1, $2, 900001, jsonb_build_array($3::text))", 900010+i, tag, tag)
		w.exec("INSERT INTO agent_configuration (actor_id, virtual, provider, model, api_key) VALUES ($1, true, 'openrouter', 'm', 'k')", 900010+i)
	}
	s := &stream{}
	saved := &notes.Service{DB: pool, Config: store, Actors: actors.NewCache(pool),
		Memory: &memory.Service{DB: pool, Config: store, Embedder: walkEmbedder{}}}
	w.log = s
	w.service = &Service{DB: pool, Log: fakeLog{s}, Notes: saved}
	w.job = &dream.Job{DB: pool, Conns: dream.Pool{Pool: pool}, Config: store, Log: fakeLog{s}, Notes: saved, Agents: w.agents, Trust: walkTrust{}}
	return w
}

func (w *walk) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

// push sends one day, at home for village "". said is a line of speech with a
// word that the prefilter looks for.
func (w *walk) push(day, village, said string) {
	w.t.Helper()
	hannah := "Hannah Boggs"
	if village != "" {
		hannah += " of " + village
	}
	in := DistillInput{
		Agent: w.agent, AgentIsString: true, Day: day, Timezone: jsutil.Undefined, SlugPrefix: w.prefix, Actor: w.name, Village: jsutil.Undefined,
		Events: parse(w.t, []byte(`[{"at":"`+day+`T16:00:00Z","kind":"spoke","speaker":"`+hannah+`","payload":{"text":"`+said+`"}}]`)),
	}
	if village != "" {
		in.Village = village
	}
	if _, err := w.service.Distill(context.Background(), in); err != nil {
		w.t.Fatal(err)
	}
}

// night runs the job and returns the calls it made, one word for the writer
// and one for the village.
func (w *walk) night() string {
	w.t.Helper()
	w.agents.calls, w.agents.texts = nil, nil
	if _, err := w.job.Run(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	return strings.Join(w.agents.calls, ", ")
}

// written is the live notes other than logs, without their numbered titles.
func (w *walk) written() string {
	w.t.Helper()
	rows, err := w.pool.Query(context.Background(), `SELECT regexp_replace(slug, '-night-[0-9]+$', '') FROM documents
        WHERE namespace = $1 AND deleted_at IS NULL AND slug NOT LIKE '%conversations/%' ORDER BY 1`, w.agent)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, strings.TrimPrefix(slug, w.prefix))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func (w *walk) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *walk) marks() int {
	return w.count("SELECT count(*) FROM documents WHERE deleted_at IS NULL AND metadata->>'dreamed_at' IS NOT NULL")
}

// setCursor makes the next run a later one, not the villager's first.
func (w *walk) setCursor() {
	w.exec("UPDATE agent_configuration SET last_dream_at = now() - interval '1 minute' WHERE actor_id = 900001")
	w.exec("UPDATE sim_shared_actor SET last_dream_at = now() - interval '1 minute'")
}

// reset makes a new villager for the next case of a test: no notes, never
// dreamed and, when shared, not on the roster. A new database for each case
// would take a second or more.
func (w *walk) reset() {
	w.t.Helper()
	w.exec("DELETE FROM documents")
	w.exec("DELETE FROM sim_shared_actor")
	w.exec("UPDATE agent_configuration SET last_dream_at = NULL")
	w.agents.fail = nil
}

// eachKind runs a test for a villager with an agent of his own and for one of
// a shared agent, at the same time and beside the other walk tests, each in a
// database of its own.
func eachKind(t *testing.T, run func(t *testing.T, w *walk, shared bool)) {
	t.Parallel()
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "own agent", true: "shared agent"}[shared], func(t *testing.T) {
			t.Parallel()
			run(t, newWalk(t, shared), shared)
		})
	}
}

// nightCalls is what one night of each village calls, in order.
func nightCalls(shared bool, villages ...string) string {
	var out []string
	for _, v := range villages {
		switch {
		case shared:
			out = append(out, "dream "+v, "learnings "+v)
		case v == "home":
			out = append(out, "dream home", "soul home", "people home", "learnings home")
		default:
			out = append(out, "dream "+v, "people "+v, "learnings "+v)
		}
	}
	return strings.Join(out, ", ")
}

const said = "I want a bowl, Lewis."

// Which logs a day has (L1 to L5), on a first and on a later run.
func TestWalkLogsOfADay(t *testing.T) {
	cases := []struct {
		name     string
		villages []string
	}{
		{"L1 home only", []string{"home"}},
		{"L2 visit only", []string{"Beverly"}},
		{"L3 both", []string{"home", "Beverly"}},
		{"L4 home and two villages", []string{"home", "Beverly", "Ipswich"}},
		{"L5 none", nil},
	}
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		for _, c := range cases {
			for _, later := range []bool{false, true} {
				w.reset()
				if later {
					// Enrolls a shared villager, as an earlier day did.
					w.push("2026-12-20", "", said)
					w.night()
					w.exec("DELETE FROM documents")
					w.setCursor()
				}
				for _, v := range c.villages {
					w.push("2026-12-24", strings.TrimPrefix(v, "home"), said)
				}
				if got, want := w.night(), nightCalls(shared, c.villages...); got != want {
					t.Errorf("%s, later run %v: called %q, want %q", c.name, later, got, want)
				}
				if got := w.night(); got != "" {
					t.Errorf("%s, later run %v: the next run called %q again", c.name, later, got)
				}
			}
		}
	})
}

// L6: a visit in which nothing was said or done that is worth a dream costs no
// call, and is not read again.
func TestWalkVisitWithoutSignal(t *testing.T) {
	eachKind(t, func(t *testing.T, w *walk, _ bool) {
		w.push("2026-12-24", "Beverly", "Good day.")
		if got := w.night(); got != "" || w.marks() != 1 {
			t.Errorf("called %q, %d marks; want no call and the mark", got, w.marks())
		}
	})
}

// The notes of a visit: their folder, date, kind and title.
func TestWalkNotesOfAVisit(t *testing.T) {
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		w.push("2026-12-24", "Beverly", said)
		w.night()
		want := "context/people/hannah-boggs-of-beverly villages/beverly/dreams/2026-12-25 villages/beverly/learnings/2026-12-25-sim-day"
		kinds := "conversation dream learning"
		if shared {
			want, kinds = strings.TrimPrefix(want, "context/people/hannah-boggs-of-beverly "), "conversation note note"
		}
		if got := w.written(); got != want {
			t.Errorf("wrote %q, want %q", got, want)
		}
		var got string
		if err := w.pool.QueryRow(context.Background(), `SELECT string_agg(kind, ' ' ORDER BY slug) FROM documents WHERE slug LIKE '%villages/beverly/%'`).Scan(&got); err != nil || got != kinds {
			t.Errorf("kinds %q, %v; want %q", got, err, kinds)
		}
		if n := w.count("SELECT count(*) FROM documents WHERE slug LIKE '%villages/beverly/%' AND title LIKE '%Beverly%'"); n != 3 {
			t.Errorf("%d titles have the village, want 3", n)
		}
	})
}

// D1 to D3, D8 and B3: what fails is tried again alone.
func TestWalkFailedNights(t *testing.T) {
	cases := []struct {
		name, fails string
		again       []string
	}{
		{"D1 the dream of home", "dream home", []string{"home"}},
		{"D2 and D3 the first of two visits", "dream Beverly", []string{"Beverly"}},
		{"D3 the second visit", "dream Ipswich", []string{"Ipswich"}},
		{"D8 the learnings of a visit", "learnings Beverly", nil},
		{"D8 the people of a visit", "people Beverly", nil},
		{"D8 the learnings of home", "learnings home", nil},
		{"D8 the soul", "soul home", nil},
		{"D8 the people of home", "people home", nil},
	}
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		for _, c := range cases {
			if shared && (strings.HasPrefix(c.fails, "people") || strings.HasPrefix(c.fails, "soul")) {
				continue // a shared villager has neither
			}
			w.reset()
			for _, v := range []string{"", "Beverly", "Ipswich"} {
				w.push("2026-12-24", v, said)
			}
			w.agents.fail = func(call string) error {
				if call == c.fails {
					return errors.New("the provider is down")
				}
				return nil
			}
			first := w.night()
			if !strings.Contains(first, c.fails) {
				t.Errorf("%s: not tried: %s", c.name, first)
			}
			for _, v := range []string{"home", "Beverly", "Ipswich"} {
				if !strings.Contains(first, "dream "+v) {
					t.Errorf("%s: %s was not tried: %s", c.name, v, first)
				}
			}
			w.agents.fail = nil
			if got, want := w.night(), nightCalls(shared, c.again...); got != want {
				t.Errorf("%s: the next run called %q, want %q", c.name, got, want)
			}
			if got := w.night(); got != "" {
				t.Errorf("%s: the run after it called %q", c.name, got)
			}
			if n := w.count("SELECT count(*) FROM documents WHERE slug LIKE '%dreams/%'"); n != 3 {
				t.Errorf("%s: %d dreams, want one for each village", c.name, n)
			}
		}
	})
}

// D4 to D6: the server dies at one place, which is a run whose context ends
// there. What it left is checked first, then the next run.
func TestWalkServerDies(t *testing.T) {
	cases := []struct {
		name, at              string // the call, or "pause" for the one before a visit
		homeDreams, visitDone int    // the dreams that are saved
		cursor                bool
		again                 []string
	}{
		{"D5 inside home", "learnings home", 1, 0, false, []string{"home", "Beverly"}},
		{"D4 between home and the visit", "pause", 1, 0, true, []string{"Beverly"}},
		{"in the visit's dream", "dream Beverly", 1, 0, true, []string{"Beverly"}},
		{"D6 inside the visit", "learnings Beverly", 1, 1, true, []string{"Beverly"}},
	}
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		w.job.Config.(*config.Store).Set("dream_interchunk_delay", "1")
		for _, c := range cases {
			w.reset()
			w.push("2026-12-24", "", said)
			w.push("2026-12-24", "Beverly", said)
			w.setCursor() // one day at home, so that the only pause is before the visit
			ctx, cancel := context.WithCancel(context.Background())
			w.agents.fail = func(call string) error {
				if call == c.at {
					cancel()
					return context.Canceled
				}
				return nil
			}
			w.job.Sleep = func(ctx context.Context, _ float64) error {
				if c.at == "pause" {
					cancel()
				}
				return ctx.Err()
			}
			before := time.Now()
			if _, err := w.job.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: run error %v", c.name, err)
			}
			cancel()
			home := w.count("SELECT count(*) FROM documents WHERE slug LIKE '%dreams/%' AND slug NOT LIKE '%villages/%'")
			visit := w.count("SELECT count(*) FROM documents WHERE slug LIKE '%villages/%dreams/%'")
			moved := w.count(`SELECT count(*) FROM (SELECT last_dream_at FROM agent_configuration UNION ALL SELECT last_dream_at FROM sim_shared_actor) c
                WHERE last_dream_at > $1`, before.Add(-10*time.Second)) == 1
			if home != c.homeDreams || visit != c.visitDone || moved != c.cursor || w.marks() != 0 {
				t.Errorf("%s: left %d home dreams, %d visit dreams, cursor moved %v, %d marks", c.name, home, visit, moved, w.marks())
			}
			w.agents.fail, w.job.Sleep = nil, func(context.Context, float64) error { return nil }
			if got, want := w.night(), nightCalls(shared, c.again...); got != want {
				t.Errorf("%s: the next run called %q, want %q", c.name, got, want)
			}
			if got := w.night(); got != "" {
				t.Errorf("%s: the run after it called %q", c.name, got)
			}
		}
	})
}

// D7: the night is written and its mark is not. The next run dreams that visit
// again and nothing else.
func TestWalkMarkFails(t *testing.T) {
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		w.exec(`CREATE FUNCTION refuse_mark() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no mark today'; END $$`)
		w.exec(`CREATE TRIGGER refuse_mark BEFORE UPDATE OF metadata ON documents FOR EACH ROW EXECUTE FUNCTION refuse_mark()`)
		w.push("2026-12-24", "", said)
		w.push("2026-12-24", "Beverly", said)
		if got, want := w.night(), nightCalls(shared, "home", "Beverly"); got != want || w.marks() != 0 {
			t.Errorf("called %q, %d marks; want %q and none", got, w.marks(), want)
		}
		if !strings.Contains(w.written(), "villages/beverly/dreams/") {
			t.Errorf("the dream is not saved: %s", w.written())
		}
		if logged := fmt.Sprint(w.log.events); !strings.Contains(logged, "visit-error") || !strings.Contains(logged, "no mark today") {
			t.Error("the failed mark is not in the error log")
		}
		w.exec("DROP TRIGGER refuse_mark ON documents")
		if got, want := w.night(), nightCalls(shared, "Beverly"); got != want || w.marks() != 1 {
			t.Errorf("the next run called %q, %d marks; want %q and one", got, w.marks(), want)
		}
	})
}

// B2 and B3: a visit that the dream budget stopped is dreamed by the next run,
// and the day at home is not dreamed again.
func TestWalkBudget(t *testing.T) {
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		for _, refused := range []string{"learnings home", "dream Beverly"} {
			w.reset()
			for _, v := range []string{"", "Beverly", "Ipswich"} {
				w.push("2026-12-24", v, said)
			}
			w.agents.fail = func(call string) error {
				if call == refused {
					return &virtualagent.OverCostLimitError{Agent: "dream-sim", Reason: "Daily dream_daily_budget exceeded"}
				}
				return nil
			}
			if got := w.night(); !strings.HasSuffix(got, refused) {
				t.Errorf("after the refusal of %s: called %q", refused, got)
			}
			w.agents.fail = nil
			if got, want := w.night(), nightCalls(shared, "Beverly", "Ipswich"); got != want {
				t.Errorf("after the refusal of %s the next run called %q, want %q", refused, got, want)
			}
		}
	})
}

// Two villagers of one agent visited the same village on the same day. Each
// dreams his own log.
func TestWalkTwoSharedVillagers(t *testing.T) {
	t.Parallel()
	w := newWalk(t, true)
	w.push("2026-12-24", "Beverly", said)
	other := *w
	other.prefix, other.name = "silence-walker/", "Silence Walker"
	other.push("2026-12-24", "Beverly", "I want a needle, Silence.")
	if got, want := w.night(), nightCalls(true, "Beverly", "Beverly"); got != want {
		t.Fatalf("called %q, want %q", got, want)
	}
	for i, want := range []string{said, "a needle", "a needle"} {
		if at := []int{0, 2, 3}[i]; !strings.Contains(w.agents.texts[at], want) {
			t.Errorf("call %d is not about %q: %s", at, want, w.agents.texts[at])
		}
	}
	if w.marks() != 2 {
		t.Errorf("%d marks, want 2", w.marks())
	}
}

// P1 to P5: a visit's day that is pushed twice, late or with other text.
func TestWalkPushes(t *testing.T) {
	const changed = "I want two bowls, Lewis."
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		visit := nightCalls(shared, "Beverly")
		w.push("2026-12-24", "", said)
		if got, want := w.night(), nightCalls(shared, "home"); got != want {
			t.Fatalf("home night called %q, want %q", got, want)
		}

		// P3 with P1: late, after the home day was dreamed, and twice.
		w.push("2026-12-24", "Beverly", said)
		w.push("2026-12-24", "Beverly", changed)
		if got := w.night(); got != visit || !strings.Contains(w.agents.texts[0], changed) || strings.Contains(w.agents.texts[0], said) {
			t.Errorf("P1, P3: called %q with %q", got, w.agents.texts)
		}
		if n := w.count("SELECT count(*) FROM documents WHERE slug LIKE '%villages/beverly/conversations/%'"); n != 1 {
			t.Errorf("P1: %d logs, want 1", n)
		}
		if !strings.Contains(w.agents.texts[0], " on 2026-12-24, in Beverly") || !strings.Contains(w.written(), "villages/beverly/dreams/2026-12-25") {
			t.Errorf("P3: the late visit has the wrong date: %s, %s", w.agents.texts[0], w.written())
		}

		// P2: again after its night, first the same text and then another.
		for _, text := range []string{changed, said} {
			w.push("2026-12-24", "Beverly", text)
			if got := w.night(); got != "" {
				t.Errorf("P2: called %q", got)
			}
		}

		// P4: several late days, sent in the wrong order.
		w.push("2026-12-23", "Ipswich", said)
		w.push("2026-12-22", "Beverly", said)
		w.push("2026-12-21", "Ipswich", said)
		if got, want := w.night(), nightCalls(shared, "Ipswich", "Beverly", "Ipswich"); got != want {
			t.Errorf("P4: called %q, want %q", got, want)
		}
		var order []string
		for i, call := range w.agents.calls {
			if strings.HasPrefix(call, "dream ") {
				_, rest, _ := strings.Cut(w.agents.texts[i], `" on `)
				order = append(order, rest[:len("2026-12-21")])
			}
		}
		if got := strings.Join(order, " "); got != "2026-12-21 2026-12-22 2026-12-23" {
			t.Errorf("P4: dreamed in the order %s", got)
		}
		for _, slug := range []string{"villages/ipswich/dreams/2026-12-22", "villages/beverly/dreams/2026-12-23", "villages/ipswich/dreams/2026-12-24"} {
			if !strings.Contains(w.written(), slug) {
				t.Errorf("P4: no %s in %s", slug, w.written())
			}
		}

		// P5: another text arrives while the night runs.
		w.push("2026-12-26", "Beverly", said)
		w.agents.fail = func(call string) error {
			if call == "dream Beverly" {
				w.push("2026-12-26", "Beverly", changed)
			}
			return nil
		}
		if got := w.night(); got != visit || !strings.Contains(w.agents.texts[0], said) {
			t.Errorf("P5: called %q with %q", got, w.agents.texts)
		}
		if n := w.count(`SELECT count(*) FROM documents WHERE slug LIKE '%villages/beverly/conversations/2026-12-26%'
            AND content LIKE $1 AND metadata->>'dreamed_at' IS NOT NULL`, "%"+changed+"%"); n != 1 {
			t.Errorf("P5: %d logs with the new text and the mark, want 1", n)
		}
		w.agents.fail = nil
		if got := w.night(); got != "" {
			t.Errorf("P5: called %q again", got)
		}
	})
}

// The retention deletes a visit's log like one of home, and only logs. P6: the
// same day pushed after that is a new log. P7: a visit whose nights failed for
// all that time is deleted undreamed, as a day at home is.
func TestWalkRetention(t *testing.T) {
	eachKind(t, func(t *testing.T, w *walk, shared bool) {
		w.push("2026-12-24", "", said)
		w.push("2026-12-24", "Beverly", said)
		w.night()
		w.push("2026-12-24", "Ipswich", said) // P7: never dreamed
		for _, slug := range []string{"villages/beverly/conversations/kickoff", "projects/acme/conversations/2026-12-24-sim-day"} {
			if _, err := w.service.Notes.Save(context.Background(), notes.SaveInput{Namespace: w.agent, Title: "x", Content: "x", Slug: w.prefix + slug}); err != nil {
				t.Fatal(err)
			}
		}
		w.exec("UPDATE documents SET created_at = now() - interval '30 days'")
		store := config.NewStore()
		store.Set("conversation_retention_days", "14")
		if _, err := (&cleanup.Job{DB: w.pool, Config: store, Log: fakeLog{&stream{}}}).RetireConversations(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := w.count("SELECT count(*) FROM documents WHERE slug LIKE '%-sim-day' AND slug LIKE '%conversations/%' AND deleted_at IS NOT NULL"); n != 3 {
			t.Errorf("%d logs deleted, want home and both visits", n)
		}
		if n := w.count("SELECT count(*) FROM documents WHERE deleted_at IS NOT NULL"); n != 3 {
			t.Errorf("%d notes deleted, want the three logs only", n)
		}
		w.push("2026-12-24", "Beverly", said)
		if got, want := w.night(), nightCalls(shared, "Beverly"); got != want {
			t.Errorf("P6: called %q, want %q", got, want)
		}
	})
}

// A soul that is made anew from the last dreams does not read a visit's.
func TestWalkSoulRebuildReadsHomeDreamsOnly(t *testing.T) {
	t.Parallel()
	w := newWalk(t, false)
	w.push("2026-12-23", "Beverly", said)
	w.push("2026-12-23", "", said)
	store := w.job.Config.(*config.Store)
	store.Set("dream_backload_count", "20")
	w.night()
	w.exec("DELETE FROM documents WHERE slug = 'context/soul'")
	w.setCursor()
	w.push("2026-12-24", "", said)
	w.night()
	for i, call := range w.agents.calls {
		if call == "soul home" {
			if text := w.agents.texts[i]; !strings.Contains(text, "### dreams/") || strings.Contains(text, "villages/") {
				t.Errorf("the soul is made from %s", text)
			}
			return
		}
	}
	t.Errorf("no soul written: %v", w.agents.calls)
}
