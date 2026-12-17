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

// An agent's session and a web session both read the version, with no
// permission of any kind.
func TestVersionForAnyLogin(t *testing.T) {
	for _, kind := range []string{auth.SessionKindAPI, auth.SessionKindWeb} {
		t.Run(kind, func(t *testing.T) {
			h, mock := newBuildHandler(t)
			if kind == auth.SessionKindWeb {
				// A token is tried as an agent session first.
				mock.ExpectQuery("FROM sessions").WithArgs(auth.SessionKindAPI, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, ""))
				// The session middleware asks whether a web account is a
				// superadmin. This one has no permissions.
				mock.ExpectQuery("admin_permissions").WithArgs(3).WillReturnRows(pgxmock.NewRows([]string{"resource", "action"}))
			}
			mock.ExpectQuery("FROM sessions").WithArgs(kind, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, "bob-token"))
			mock.ExpectExec("UPDATE actors SET last_seen").WithArgs(3).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
			expectVersionLogged(mock, 200)

			rec := postVersion(h, "bob-token")
			want := `{"version":"0123abcd","started_at":"2026-12-17T20:04:05.678Z"}`
			if rec.Code != 200 || rec.Body.String() != want {
				t.Fatalf("got %d %s, want 200 %s", rec.Code, rec.Body, want)
			}
			testutil.WaitMet(t, mock)
		})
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

// An API key is the third kind of login; the salem engine uses one.
func TestVersionForAnAPIKey(t *testing.T) {
	h, mock := newBuildHandler(t)
	key, salt := auth.GenerateKey(), auth.GenerateSalt()
	hash, err := auth.Hash(key, salt)
	if err != nil {
		t.Fatal(err)
	}
	// Both session lookups miss before the key is tried.
	for _, kind := range []string{auth.SessionKindAPI, auth.SessionKindWeb} {
		mock.ExpectQuery("FROM sessions").WithArgs(kind, pgxmock.AnyArg()).WillReturnRows(sessionRows(t, ""))
	}
	mock.ExpectQuery("FROM agent_api_keys").WithArgs(auth.TokenLookupHash(key)).WillReturnRows(
		pgxmock.NewRows([]string{"id", "actor_id", "key_hash", "key_salt", "agent"}).AddRow(5, 3, hash, salt, "bob"))
	mock.ExpectExec("UPDATE agent_api_keys SET last_used_at").WithArgs(5).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec("UPDATE actors SET last_seen").WithArgs(3).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	expectVersionLogged(mock, 200)

	rec := postVersion(h, key)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"version":"0123abcd"`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	testutil.WaitMet(t, mock)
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
