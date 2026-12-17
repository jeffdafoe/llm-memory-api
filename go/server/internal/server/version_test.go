package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The start time is in another zone than UTC on purpose: the response must
// give it in UTC.
var testBuild = Build{
	Version:   "0123abcd",
	StartedAt: time.Date(2026, 12, 17, 15, 4, 5, 678_000_000, time.FixedZone("EST", -5*60*60)),
}

// newBuildHandler is the whole server, as main assembles it, with testBuild.
func newBuildHandler(t *testing.T) (http.Handler, pgxmock.PgxPoolIface) {
	t.Helper()
	mock := testutil.NewMock(t)
	return Handler(NewServices(mock, config.NewStore(), "", testBuild)), mock
}

func postVersion(h http.Handler, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/v1/system/version", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func expectVersionLogged(mock pgxmock.PgxPoolIface, status int) {
	mock.ExpectExec("INSERT INTO request_log").WithArgs(
		"POST", "/v1/system/version", status, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
	).WillReturnResult(pgxmock.NewResult("INSERT", 1))
}

// sessionRows is the answer to a session lookup. With no token it is empty:
// no such session.
func sessionRows(t *testing.T, token string) *pgxmock.Rows {
	t.Helper()
	rows := pgxmock.NewRows([]string{"id", "actor_id", "token_hash", "token_salt", "expires_at", "name", "realms"})
	if token == "" {
		return rows
	}
	salt := auth.GenerateSalt()
	hash, err := auth.Hash(token, salt)
	if err != nil {
		t.Fatal(err)
	}
	return rows.AddRow("7", 3, hash, salt, time.Now().Add(24*time.Hour), "bob", []string{})
}

// expectLogin sets up the lookups of one login of bob (actor 3), and returns
// its token. A token is tried as an agent session, then as a web session,
// then as an API key; each kind before the right one misses.
func expectLogin(t *testing.T, mock pgxmock.PgxPoolIface, kind string) string {
	t.Helper()
	mock.ExpectExec("UPDATE actors SET last_seen").WithArgs(3).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	if kind == auth.SessionKindAPI {
		mock.ExpectQuery("FROM sessions").WithArgs(auth.SessionKindAPI, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, "bob-token"))
		return "bob-token"
	}
	mock.ExpectQuery("FROM sessions").WithArgs(auth.SessionKindAPI, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, ""))
	if kind == auth.SessionKindWeb {
		mock.ExpectQuery("FROM sessions").WithArgs(auth.SessionKindWeb, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, "bob-token"))
		return "bob-token"
	}
	mock.ExpectQuery("FROM sessions").WithArgs(auth.SessionKindWeb, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, ""))
	key, salt := auth.GenerateKey(), auth.GenerateSalt()
	hash, err := auth.Hash(key, salt)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM agent_api_keys").WithArgs(auth.TokenLookupHash(key)).WillReturnRows(
		pgxmock.NewRows([]string{"id", "actor_id", "key_hash", "key_salt", "agent"}).AddRow(5, 3, hash, salt, "bob"))
	mock.ExpectExec("UPDATE agent_api_keys SET last_used_at").WithArgs(5).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	return key
}

// Every kind of login reads the version when its account is a superadmin,
// and none does without that grant: not a new account (no grants), and not
// one with every right on the dashboard or the right to read everything.
func TestVersionIsForSuperadmins(t *testing.T) {
	type grant struct{ resource, action string }
	for _, kind := range []string{auth.SessionKindAPI, auth.SessionKindWeb, "api-key"} {
		for _, c := range []struct {
			name    string
			grants  []grant
			allowed bool
		}{
			{"superadmin", []grant{{"*", "*"}}, true},
			{"no grants", nil, false},
			{"other grants", []grant{{"dashboard", "*"}, {"*", "read"}}, false},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				h, mock := newBuildHandler(t)
				token := expectLogin(t, mock, kind)
				rows := pgxmock.NewRows([]string{"resource", "action"})
				for _, g := range c.grants {
					rows.AddRow(g.resource, g.action)
				}
				// Once: the session middleware asks for a web account's
				// grants first, and the route finds them in the cache.
				mock.ExpectQuery("FROM admin_permissions").WithArgs(3).WillReturnRows(rows)
				status, want := 200, `{"version":"0123abcd","started_at":"2026-12-17T20:04:05.678Z"}`
				if !c.allowed {
					status, want = 403, `{"error":{"code":"FORBIDDEN","message":"Insufficient permissions"}}`
				}
				expectVersionLogged(mock, status)

				rec := postVersion(h, token)
				if rec.Code != status || rec.Body.String() != want {
					t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body, status, want)
				}
				if !c.allowed {
					checkNoBuild(t, "the refusal", rec)
				}
				testutil.WaitMet(t, mock)
			})
		}
	}
}

// The refusals are the session middleware's, the same as on every other /v1
// route: 401 with no token, 403 for one that is not valid.
func TestVersionNeedsALogin(t *testing.T) {
	for _, c := range []struct {
		token  string
		status int
		body   string
	}{
		{"", 401, `{"error":{"code":"UNAUTHORIZED","message":"Missing Authorization header"}}`},
		{"not-a-session", 403, `{"error":{"code":"FORBIDDEN","message":"Invalid or expired session token"}}`},
	} {
		h, mock := newBuildHandler(t)
		if c.token != "" {
			mock.ExpectQuery("FROM sessions").WithArgs(auth.SessionKindAPI, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, ""))
			mock.ExpectQuery("FROM sessions").WithArgs(auth.SessionKindWeb, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, ""))
		}
		expectVersionLogged(mock, c.status)
		rec := postVersion(h, c.token)
		if rec.Code != c.status || rec.Body.String() != c.body {
			t.Errorf("token %q: got %d %s, want %d %s", c.token, rec.Code, rec.Body, c.status, c.body)
		}
		checkNoBuild(t, "the refusal", rec)
		testutil.WaitMet(t, mock)
	}
}

// checkNoBuild fails when an answer names the version or the start time, in
// the body or in a header.
func checkNoBuild(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	answer := rec.Body.String()
	for name, values := range rec.Header() {
		answer += "\n" + name + ": " + strings.Join(values, ", ")
	}
	if strings.Contains(answer, testBuild.Version) || strings.Contains(answer, "2026-12-17") {
		t.Errorf("%s gives the build away:\n%s", what, answer)
	}
}

// What anybody can read without a login names neither the version nor the
// start time.
func TestVersionIsNotPublic(t *testing.T) {
	for _, path := range []string{"/health", "/v1/system/version", "/nope"} {
		h, mock := newBuildHandler(t)
		if path != "/health" { // the only one the request log skips
			mock.ExpectExec("INSERT INTO request_log").WithArgs(
				"GET", path, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			).WillReturnResult(pgxmock.NewResult("INSERT", 1))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if path == "/health" && rec.Body.String() != `{"status":"ok"}` {
			t.Errorf("/health = %s", rec.Body)
		}
		checkNoBuild(t, "GET "+path, rec)
		testutil.WaitMet(t, mock)
	}
}
