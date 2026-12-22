package virtualagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The override cache behind the limiter and POST /agent/rate-limit
// (LLM-1435).

const configurationsSQL = `SELECT a\.name, ac\.configuration FROM agent_configuration`

var configurationColumns = []string{"name", "configuration"}

func text(s string) *string { return &s }

// overrideService is a Service on a mock database that answers only the
// queries a test expects. The recorder keeps the log lines and the clock.
func overrideService(t *testing.T) (*Service, *recorder, pgxmock.PgxPoolIface) {
	t.Helper()
	s, r := newService(t, &scenario{})
	mock := testutil.NewMock(t)
	s.DB = mock
	return s, r, mock
}

func effective(t *testing.T, s *Service, names ...string) map[string]RateLimit {
	t.Helper()
	got, err := s.EffectiveRateLimits(context.Background(), names)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(names) {
		t.Fatalf("%d limits for %d names", len(got), len(names))
	}
	return got
}

// defaults is baseConfig's limits.
var defaults = RateLimit{Limit: 10, WindowMs: 60000, CooldownMs: 300000}

// Names with no agent get the defaults, cost one query a request, and leave
// nothing in the cache.
func TestUnknownNamesAreNotCached(t *testing.T) {
	s, _, mock := overrideService(t)
	for batch := 0; batch < 20; batch++ {
		names := make([]string, 200)
		for i := range names {
			names[i] = fmt.Sprintf("nobody-%d-%d", batch, i)
		}
		mock.ExpectQuery(configurationsSQL).WithArgs(names).WillReturnRows(pgxmock.NewRows(configurationColumns))
		for name, rl := range effective(t, s, names...) {
			if rl != defaults {
				t.Fatalf("%s: %+v", name, rl)
			}
		}
	}
	// The one-name read keeps the same rule.
	mock.ExpectQuery(`SELECT ac\.configuration FROM agent_configuration`).WithArgs("nobody").WillReturnError(pgx.ErrNoRows)
	if rl, err := s.EffectiveRateLimit(context.Background(), "nobody"); err != nil || rl != defaults {
		t.Errorf("one name: %+v, %v", rl, err)
	}
	if n := s.overrides().Len(); n != 0 {
		t.Errorf("%d entries cached for names with no agent, want 0", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Expired entries leave the cache, those of a failed read too.
func TestExpiredOverridesAreRemoved(t *testing.T) {
	s, r, mock := overrideService(t)
	names := make([]string, 50)
	rows := pgxmock.NewRows(configurationColumns)
	for i := range names {
		names[i] = fmt.Sprintf("va-%d", i)
		rows.AddRow(names[i], text(`{"rate_limit":3}`))
	}
	mock.ExpectQuery(configurationsSQL).WithArgs(names).WillReturnRows(rows)
	effective(t, s, names...)
	mock.ExpectQuery(`SELECT ac\.configuration FROM agent_configuration`).WithArgs("va-down").WillReturnError(errors.New("db down"))
	if rl, err := s.EffectiveRateLimit(context.Background(), "va-down"); err != nil || rl != defaults {
		t.Errorf("failed read: %+v, %v", rl, err)
	}
	if n := s.overrides().Len(); n != 51 {
		t.Fatalf("%d entries, want 51", n)
	}

	r.advance(float64(overrideCacheTTL / time.Millisecond))
	mock.ExpectQuery(configurationsSQL).WithArgs([]string{"va-0"}).
		WillReturnRows(pgxmock.NewRows(configurationColumns).AddRow("va-0", text(`{"rate_limit":4}`)))
	if rl := effective(t, s, "va-0")["va-0"]; rl.Limit != 4 {
		t.Errorf("an expired entry was used: %+v", rl)
	}
	if n := s.overrides().Len(); n != 1 {
		t.Errorf("%d entries after the others expired, want 1", n)
	}
}

// One batch gives each name what EffectiveRateLimit gives it, and asks the
// database only for the names it does not have.
func TestEffectiveRateLimitsBatch(t *testing.T) {
	s, r, mock := overrideService(t)
	mock.ExpectQuery(configurationsSQL).WithArgs([]string{"own", "none", "empty", "broken", "nobody"}).
		WillReturnRows(pgxmock.NewRows(configurationColumns).
			AddRow("broken", text(`{"rate_limit":`)).
			AddRow("empty", (*string)(nil)).
			AddRow("none", text(`{"temperature":1}`)).
			AddRow("own", text(`{"rate_limit":"25","cooldown_seconds":7}`)))
	want := map[string]RateLimit{
		"own":  {Limit: 25, WindowMs: 60000, CooldownMs: 7000},
		"none": defaults, "empty": defaults, "broken": defaults, "nobody": defaults,
		"nul\x00byte": defaults, "bad\xffutf8": defaults,
	}
	// The names Postgres cannot hold are not sent: they would fail the
	// query, and "own" would lose its overrides.
	got := effective(t, s, "own", "none", "nul\x00byte", "empty", "broken", "bad\xffutf8", "nobody")
	for name, rl := range want {
		if got[name] != rl {
			t.Errorf("%q: got %+v, want %+v", name, got[name], rl)
		}
	}
	// The configuration that does not parse is logged for its agent, and is
	// cached: the row exists.
	if len(r.logs) != 1 || r.logs[0].Action != "rate-limit-override-read-failed" || !strings.Contains(r.logs[0].Details, `"agent":"broken"`) {
		t.Errorf("logs: %+v", r.logs)
	}
	if n := s.overrides().Len(); n != 4 {
		t.Errorf("%d entries, want the 4 agents", n)
	}

	mock.ExpectQuery(configurationsSQL).WithArgs([]string{"nobody"}).WillReturnRows(pgxmock.NewRows(configurationColumns))
	effective(t, s, "own", "none", "empty", "broken", "nobody")
	// The limiter reads the same entries: no query is expected here.
	if rl, err := s.EffectiveRateLimit(context.Background(), "own"); err != nil || rl != want["own"] {
		t.Errorf("one name: %+v, %v", rl, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A failed batch read is logged once, gives every name it asked for the
// defaults, keeps the cached names, and is not cached.
func TestEffectiveRateLimitsReadFails(t *testing.T) {
	s, r, mock := overrideService(t)
	own := func() *pgxmock.Rows {
		return pgxmock.NewRows(configurationColumns).AddRow("own", text(`{"rate_limit":25}`))
	}
	mock.ExpectQuery(configurationsSQL).WithArgs([]string{"own"}).WillReturnRows(own())
	effective(t, s, "own")

	mock.ExpectQuery(configurationsSQL).WithArgs([]string{"a", "b"}).WillReturnError(errors.New("db down"))
	got := effective(t, s, "own", "a", "b")
	if got["own"].Limit != 25 || got["a"] != defaults || got["b"] != defaults {
		t.Errorf("query error: %+v", got)
	}
	// A connection that fails part way through the rows.
	mock.ExpectQuery(configurationsSQL).WithArgs([]string{"a", "b"}).
		WillReturnRows(pgxmock.NewRows(configurationColumns).AddRow("a", text(`{"rate_limit":3}`)).CloseError(errors.New("db gone")))
	got = effective(t, s, "a", "b")
	if got["a"] != defaults || got["b"] != defaults {
		t.Errorf("error after a row: %+v", got)
	}

	var actions []string
	for _, l := range r.logs {
		actions = append(actions, l.Action+" "+l.Details)
	}
	if want := []string{
		`rate-limit-override-read-failed {"agents":2,"error":"db down"}`,
		`rate-limit-override-read-failed {"agents":2,"error":"db gone"}`,
	}; !slices.Equal(actions, want) {
		t.Errorf("logs: %q", actions)
	}
	if n := s.overrides().Len(); n != 1 {
		t.Errorf("%d entries, want only the one read before", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// slowRead is a database whose one-row reads run during first, for what
// another goroutine does while the read is under way.
type slowRead struct {
	db.DB
	during func()
}

func (d slowRead) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	d.during()
	return d.DB.QueryRow(ctx, sql, args...)
}

// A one-agent read that fails after a batch cached the agent's overrides
// uses them, and does not replace them with "no overrides" for a minute.
func TestFailedReadKeepsNewerOverrides(t *testing.T) {
	s, _, mock := overrideService(t)
	mock.ExpectQuery(configurationsSQL).WithArgs([]string{"own"}).
		WillReturnRows(pgxmock.NewRows(configurationColumns).AddRow("own", text(`{"rate_limit":25}`)))
	mock.ExpectQuery(`SELECT ac\.configuration FROM agent_configuration`).WithArgs("own").WillReturnError(errors.New("db down"))
	s.DB = slowRead{DB: mock, during: func() { effective(t, s, "own") }}
	// The second call expects no query: it reads the cache.
	for i := 1; i <= 2; i++ {
		if rl, err := s.EffectiveRateLimit(context.Background(), "own"); err != nil || rl.Limit != 25 {
			t.Errorf("call %d: %+v, %v", i, rl, err)
		}
	}
}

// The batch query against a real Postgres: a mock does not check the SQL or
// the array parameter. testutil.ScratchDB says when this runs.
func TestEffectiveRateLimitsRealPostgres(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	for _, sql := range []string{
		"INSERT INTO actors (name) VALUES ('own'), ('empty'), ('no-row')",
		`INSERT INTO agent_configuration (actor_id, configuration)
            SELECT id, '{"rate_limit":25}' FROM actors WHERE name = 'own'`,
		"INSERT INTO agent_configuration (actor_id) SELECT id FROM actors WHERE name = 'empty'",
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	s, r := newService(t, &scenario{})
	s.DB = pool
	got := effective(t, s, "own", "empty", "no-row", "nobody", "nul\x00byte", "bad\xffutf8")
	for name, rl := range got {
		want := defaults
		if name == "own" {
			want.Limit = 25
		}
		if rl != want {
			t.Errorf("%q: got %+v, want %+v", name, rl, want)
		}
	}
	if len(r.logs) != 0 {
		t.Errorf("logs: %+v", r.logs)
	}
	if n := s.overrides().Len(); n != 2 {
		t.Errorf("%d entries, want 2 (own, empty)", n)
	}
}
