package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

func newHandler(t *testing.T) (http.Handler, pgxmock.PgxPoolIface) {
	t.Helper()
	mock := testutil.NewMock(t)
	return Handler(NewServices(mock, config.NewStore(), "", Build{})), mock
}

// OpenRouter calls name this server's own address (LLM-1509).
func TestProvidersKnowTheServersAddress(t *testing.T) {
	t.Setenv("BASE_URL", "https://memory.example.com")
	s := NewServices(testutil.NewMock(t), config.NewStore(), "", Build{})
	if got := s.Providers.BaseURL; got != "https://memory.example.com" {
		t.Errorf("Providers.BaseURL = %q", got)
	}
}

func TestHealth(t *testing.T) {
	h, mock := newHandler(t)
	for _, method := range []string{"GET", "HEAD"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/health", nil))
		if rec.Code != 200 {
			t.Fatalf("%s /health = %d", method, rec.Code)
		}
		if method == "GET" && rec.Body.String() != `{"status":"ok"}` {
			t.Fatalf("body = %s", rec.Body.String())
		}
		if rec.Header().Get("Content-Length") != "15" {
			t.Fatalf("%s content-length = %q", method, rec.Header().Get("Content-Length"))
		}
	}
	// /health is excluded from request_log, so no insert is expected.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUnknownRouteIsExpress404AndLogged(t *testing.T) {
	h, mock := newHandler(t)
	mock.ExpectExec("INSERT INTO request_log").
		WithArgs("POST", "/nope", 404, pgxmock.AnyArg(), (*int)(nil), "192.0.2.1", (*int)(nil), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/nope?a=1", nil))
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "<pre>Cannot POST /nope</pre>") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	testutil.WaitMet(t, mock)
}

// /privacy is wired into the assembled handler: no auth, served from the
// privacy_policy config value, and logged like any other request.
func TestPrivacyPageIsPublic(t *testing.T) {
	mock := testutil.NewMock(t)
	store := config.NewStore()
	store.Set("privacy_policy", "# Operator policy\n\nKept {{request_log_retention_days}} days.")
	// Not the default 7, so a handler that ignored config would fail here.
	store.Set("request_log_retention_days", "14")
	h := Handler(NewServices(mock, store, "", Build{}))
	mock.ExpectExec("INSERT INTO request_log").WithArgs(
		"GET", "/privacy", 200, pgxmock.AnyArg(), (*int)(nil), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
	).WillReturnResult(pgxmock.NewResult("INSERT", 1))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/privacy", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<h1>Operator policy</h1>") || !strings.Contains(rec.Body.String(), "Kept 14 days.") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	testutil.WaitMet(t, mock)
}

// /release-keys is wired into the assembled handler: no auth, and logged
// like any other request.
func TestReleaseKeysPageIsPublic(t *testing.T) {
	h, mock := newHandler(t)
	mock.ExpectExec("INSERT INTO request_log").WithArgs(
		"GET", "/release-keys", 200, pgxmock.AnyArg(), (*int)(nil), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
	).WillReturnResult(pgxmock.NewResult("INSERT", 1))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/release-keys", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<h1>Release Keys</h1>") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	testutil.WaitMet(t, mock)
}

func TestV1RequiresAuth(t *testing.T) {
	h, mock := newHandler(t)
	mock.ExpectExec("INSERT INTO request_log").WithArgs(
		"POST", "/v1/mail/check", 401, pgxmock.AnyArg(), (*int)(nil), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
	).WillReturnResult(pgxmock.NewResult("INSERT", 1))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/mail/check", nil))
	if rec.Code != 401 || rec.Body.String() != `{"error":{"code":"UNAUTHORIZED","message":"Missing Authorization header"}}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	testutil.WaitMet(t, mock)
}

func TestBadJSONIsAnsweredAndNotLogged(t *testing.T) {
	h, mock := newHandler(t)
	body := "{bad"
	r := httptest.NewRequest("POST", "/v1/mail/check", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 400 || !strings.HasPrefix(rec.Body.String(), `{"error":{"code":"BAD_REQUEST"`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPanicOutsideRouteIsLoggedAs500(t *testing.T) {
	mock := testutil.NewMock(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/boom", func(w http.ResponseWriter, r *http.Request) { panic("boom") })
	requestLog := &httpapi.RequestLog{DB: mock}
	h := httpapi.Recover(httpapi.WithState(httpapi.ParseJSONBody(requestLog.Middleware(httpapi.Recover(mux)))))

	mock.ExpectExec("INSERT INTO request_log").WithArgs(
		"POST", "/boom", 500, pgxmock.AnyArg(), (*int)(nil), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
	).WillReturnResult(pgxmock.NewResult("INSERT", 1))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/boom", nil))
	if rec.Code != 500 || rec.Body.String() != `{"error":{"code":"INTERNAL_ERROR","message":"boom"}}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	testutil.WaitMet(t, mock)
}

// Express never cleans or redirects a path, and mounts /v1 for "/v1" too.
func TestPathsExpressDoesNotRedirect(t *testing.T) {
	cases := []struct {
		target string
		status int
		body   string
	}{
		{"//double//slash", 404, "<pre>Cannot GET //double//slash</pre>"},
		{"/./health", 404, "<pre>Cannot GET /./health</pre>"},
		{"/v1", 401, `{"error":{"code":"UNAUTHORIZED","message":"Missing Authorization header"}}`},
		{"/v1//x", 401, `{"error":{"code":"UNAUTHORIZED","message":"Missing Authorization header"}}`},
		{"/v1/../health", 401, `{"error":{"code":"UNAUTHORIZED","message":"Missing Authorization header"}}`},
		// The login exemption is on the raw path, as Express's req.path.
		{"/v1/agent%2Flogin", 401, `{"error":{"code":"UNAUTHORIZED","message":"Missing Authorization header"}}`},
		// The top level is decided on the raw path: these decode to /v1/...
		// and /health but are neither in Express.
		{"/%76%31/missing", 404, "<pre>Cannot GET /%76%31/missing</pre>"},
		{"/v%31/missing", 404, "<pre>Cannot GET /v%31/missing</pre>"},
		{"/v1%2Fmissing", 404, "<pre>Cannot GET /v1%2Fmissing</pre>"},
		{"/%68ealth", 404, "<pre>Cannot GET /%68ealth</pre>"},
		// ServeMux cleans the escaped path, so an encoded dot segment is not
		// a dot segment; it reaches the /v1 chain like any other path.
		{"/v1/%2e%2e/x", 401, `{"error":{"code":"UNAUTHORIZED","message":"Missing Authorization header"}}`},
	}
	for _, c := range cases {
		h, mock := newHandler(t)
		mock.ExpectExec("INSERT INTO request_log").WithArgs(
			"GET", c.target, c.status, pgxmock.AnyArg(), (*int)(nil), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
		).WillReturnResult(pgxmock.NewResult("INSERT", 1))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", c.target, nil))
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.body) {
			t.Errorf("%s: got %d %s", c.target, rec.Code, rec.Body.String())
		}
		testutil.WaitMet(t, mock)
	}
}

// OPTIONS on /health is Express's automatic router answer; /health is not
// request-logged, so no insert is expected.
func TestHealthOptions(t *testing.T) {
	h, mock := newHandler(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("OPTIONS", "/health", nil))
	if rec.Code != 200 || rec.Body.String() != "GET, HEAD" ||
		rec.Header().Get("Allow") != "GET, HEAD" || rec.Header().Get("Content-Type") != "text/plain" ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("got %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
