package registration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// countingModerator approves every name and counts the calls, each of which
// is a model call in production.
type countingModerator struct{ calls int }

func (m *countingModerator) ModerateActorName(context.Context, string) (bool, string) {
	m.calls++
	return true, ""
}

// postFrom is rig.post as nginx passes a request on: it appends the address
// it saw to what the client sent in X-Forwarded-For.
func (rg *rig) postFrom(forwardedFor, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", forwardedFor)
	rec := httptest.NewRecorder()
	rg.h.ServeHTTP(rec, req)
	return rec
}

func TestRegisterDailyLimit(t *testing.T) {
	rg := newRig(t, true)
	rg.rt.Config.Set(limitKey, "1")
	moderator := &countingModerator{}
	rg.rt.Moderator = moderator

	// A name that is taken uses up nothing.
	rg.mock.ExpectQuery("SELECT id, name FROM actors WHERE name").WithArgs("taken").
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(3, "taken"))
	taken := strings.Replace(registerBody(""), "newcomer", "taken", 1)
	if rec := rg.postFrom("192.0.2.1", registerPath, taken); rec.Code != 409 {
		t.Fatalf("taken name: %d %s", rec.Code, rec.Body)
	}
	var realm, email any
	rg.expectPhase1("")
	rg.expectPhase3(0, false, false, &realm, &email, false)
	if rec := rg.postFrom("192.0.2.1", registerPath, registerBody("")); rec.Code != 200 {
		t.Fatalf("first signup: %d %s", rec.Code, rec.Body)
	}
	testutil.WaitMet(t, rg.mock)

	// The limit answers before the database (the mock expects nothing more)
	// and the moderation, also when the client claims another address.
	for _, forwardedFor := range []string{"192.0.2.1", "198.51.100.7, 192.0.2.1"} {
		rec := rg.postFrom(forwardedFor, registerPath, registerBody(""))
		wait, err := strconv.Atoi(rec.Header().Get("Retry-After"))
		if rec.Code != 429 || err != nil || wait < 23*3600 || wait > 24*3600 || !strings.Contains(rec.Body.String(), `{"error":"Too many signups`) {
			t.Fatalf("second signup from %s: %d %v %s", forwardedFor, rec.Code, rec.Header(), rec.Body)
		}
	}
	if moderator.calls != 1 {
		t.Errorf("%d moderation calls, want 1", moderator.calls)
	}

	// Somebody else still signs up, and a name check has no limit.
	rg.expectPhase1("")
	rg.expectPhase3(0, false, false, &realm, &email, false)
	if rec := rg.postFrom("192.0.2.2", registerPath, registerBody("")); rec.Code != 200 {
		t.Fatalf("another address: %d %s", rec.Code, rec.Body)
	}
	if rec := rg.postFrom("192.0.2.1", "/api/check-name", `{"name":"x"}`); rec.Code != 200 {
		t.Fatalf("name check: %d %s", rec.Code, rec.Body)
	}
	testutil.WaitMet(t, rg.mock)
}

func TestRegisterFailedTriesLimit(t *testing.T) {
	rg := newRig(t, true)
	rg.rt.Config.Set(limitKey, "1")
	for i := 0; i < triesPerSignup; i++ {
		if rec := rg.postFrom("192.0.2.1", registerPath, `{"name":"newcomer","password":"short"}`); rec.Code != 400 {
			t.Fatalf("try %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if rec := rg.postFrom("192.0.2.1", registerPath, registerBody("")); rec.Code != 429 {
		t.Fatalf("after the last try: %d %s", rec.Code, rec.Body)
	}
}

func TestAccessRequestDailyLimit(t *testing.T) {
	rg := newRig(t, false)
	rg.rt.Config.Set(limitKey, "2")
	const body = `{"email":"a@example.com","usage":"testing"}`
	for i := 0; i < 2; i++ {
		rg.mock.ExpectExec("INSERT INTO access_requests").WithArgs("a@example.com", "testing").WillReturnResult(pgxmock.NewResult("INSERT", 1))
		if rec := rg.postFrom("192.0.2.1", accessRequestPath, body); rec.Code != 200 {
			t.Fatalf("request %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if rec := rg.postFrom("192.0.2.1", accessRequestPath, body); rec.Code != 429 {
		t.Fatalf("third request: %d %s", rec.Code, rec.Body)
	}
	if err := rg.mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDailyLimitSetting(t *testing.T) {
	rg := newRig(t, true)
	if got := rg.rt.dailyLimit(); got != defaultLimit {
		t.Errorf("no setting: %d", got)
	}
	for value, want := range map[string]int{"12": 12, " 3 ": 3, "": 5, "0": 5, "-1": 5, "2.5": 5, "x": 5, "100000": 100000, "9223372036854775807": 5} {
		rg.rt.Config.Set(limitKey, value)
		if got := rg.rt.dailyLimit(); got != want {
			t.Errorf("%q: %d, want %d", value, got, want)
		}
	}
}

func TestLimitsWindow(t *testing.T) {
	now := time.Unix(1000000, 0)
	l := NewLimits(func() time.Time { return now })
	signUp := func(address string, done bool) time.Duration {
		wait := l.begin(registerPath, address, 2)
		if wait == 0 {
			l.finish(registerPath, address, done)
		}
		return wait
	}
	signUp("192.0.2.1", true)
	now = now.Add(time.Hour)
	signUp("192.0.2.1", true)
	if wait := signUp("192.0.2.1", true); wait != 23*time.Hour {
		t.Errorf("third signup waits %v, want until the first is a day old", wait)
	}
	if wait := l.begin(accessRequestPath, "192.0.2.1", 2); wait != 0 {
		t.Errorf("an access request waits %v for the signups", wait)
	}
	now = now.Add(23 * time.Hour)
	if wait := signUp("192.0.2.1", true); wait != 0 {
		t.Errorf("a day after the first signup: %v", wait)
	}
	if wait := signUp("192.0.2.1", true); wait != time.Hour {
		t.Errorf("after that one: %v", wait)
	}
}

// Parallel requests cannot all pass on the last place, and a failed one
// frees it.
func TestLimitsParallel(t *testing.T) {
	l := NewLimits(nil)
	for i := 0; i < 2; i++ {
		if wait := l.begin(registerPath, "192.0.2.1", 2); wait != 0 {
			t.Fatalf("request %d waits %v", i, wait)
		}
	}
	if wait := l.begin(registerPath, "192.0.2.1", 2); wait != busyWait {
		t.Fatalf("third request in progress: %v", wait)
	}
	l.finish(registerPath, "192.0.2.1", false)
	if wait := l.begin(registerPath, "192.0.2.1", 2); wait != 0 {
		t.Fatalf("after a failed one: %v", wait)
	}
}

func TestUseKey(t *testing.T) {
	for address, want := range map[string]string{
		"192.0.2.1":            "192.0.2.1",
		"::ffff:192.0.2.1":     "192.0.2.1",
		"2001:db8:1:2::1":      "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::9": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":      "2001:db8:1:3::/64",
		"fe80::1%eth0":         "fe80::/64",
		"unknown":              "unknown",
	} {
		if got := useKey("/p", address); got != "/p "+want {
			t.Errorf("%s: %s, want %s", address, got, want)
		}
	}
}

// A flood of addresses cannot grow the table or stop a new signup, and does
// not drop a request in progress.
func TestLimitsTableIsBounded(t *testing.T) {
	l := NewLimits(nil)
	l.begin(registerPath, "in progress", 1)
	for i := 0; i < maxUses+10; i++ {
		if wait := l.begin(registerPath, strconv.Itoa(i), 1); wait != 0 {
			t.Fatalf("address %d waits %v", i, wait)
		}
		l.finish(registerPath, strconv.Itoa(i), true)
	}
	if len(l.uses) > maxUses {
		t.Errorf("%d uses", len(l.uses))
	}
	l.finish(registerPath, "in progress", true)
	if wait := l.begin(registerPath, "in progress", 1); wait == 0 {
		t.Error("the request in progress was not counted")
	}
}

// After a restart the last day comes back from request_log.
func TestLimitsLoadDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO request_log (method, path, status, ip, timestamp)
		SELECT v.method, v.path, v.status, v.ip, now() - v.age::interval
		FROM (VALUES
			('POST', '/api/register', 200, '192.0.2.1', '2 hours'),
			('POST', '/api/register', 200, '192.0.2.1', '25 hours'),
			('POST', '/api/register', 409, '192.0.2.1', '1 hour'),
			('POST', '/api/register', 429, '192.0.2.1', '1 hour'),
			('OPTIONS', '/api/register', 200, '192.0.2.1', '1 hour'),
			('POST', '/api/check-name', 200, '192.0.2.1', '1 hour'),
			('POST', '/api/access-request', 200, '2001:db8::1', '1 hour'),
			('POST', '/api/access-request', 200, '2001:db8::2', '1 hour')
		) AS v (method, path, status, ip, age)`); err != nil {
		t.Fatal(err)
	}
	l := NewLimits(nil)
	if err := l.Load(ctx, pool); err != nil {
		t.Fatal(err)
	}
	u := l.uses[useKey(registerPath, "192.0.2.1")]
	if u == nil || len(u.done) != 1 || len(u.failed) != 1 {
		t.Errorf("signups: %+v, want 1 done and 1 failed", u)
	}
	u = l.uses[useKey(accessRequestPath, "2001:db8::")]
	if u == nil || len(u.done) != 2 || len(u.failed) != 0 {
		t.Errorf("access requests: %+v, want 2 done", u)
	}
	if len(l.uses) != 2 {
		t.Errorf("%d uses, want 2", len(l.uses))
	}
}
