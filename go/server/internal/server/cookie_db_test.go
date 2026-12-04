package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// browser sends what a page's fetch sends: the page's origin and the cookie.
// The server is behind nginx, which names the scheme.
func (fx *accountFixture) browser(origin string, cookie *http.Cookie, path, body string) *http.Response {
	fx.t.Helper()
	req, err := http.NewRequest("POST", fx.srv.URL+"/v1"+path, strings.NewReader(body))
	if err != nil {
		fx.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() { res.Body.Close() })
	return res
}

// ownOrigin is the dashboard's own origin as a browser sends it.
func (fx *accountFixture) ownOrigin() string {
	return "https" + strings.TrimPrefix(fx.srv.URL, "http")
}

// cookieLogin logs norma in as the dashboard does.
func (fx *accountFixture) cookieLogin() *http.Cookie {
	fx.t.Helper()
	res := fx.browser(fx.ownOrigin(), nil, "/admin/login", `{"username":"norma","password":"`+oldPassword+`","cookie":true}`)
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || len(res.Cookies()) != 1 {
		fx.t.Fatalf("login: %d %s %v", res.StatusCode, body, res.Cookies())
	}
	if strings.Contains(string(body), "session_token") {
		fx.t.Errorf("a script can read the token in the answer: %s", body)
	}
	return res.Cookies()[0]
}

// The page's login is in a cookie that scripts cannot read, and other callers
// still get the token.
func TestLoginCookieDB(t *testing.T) {
	fx := newPasswordFixture(t)
	c := fx.cookieLogin()
	if c.Name != "__Host-llm_session" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode ||
		c.Path != "/" || c.Domain != "" || c.MaxAge < 24*60*60 {
		t.Errorf("cookie: %s", c)
	}
	res := fx.browser("", nil, "/admin/login", `{"username":"norma","password":"`+oldPassword+`"}`)
	if body, _ := io.ReadAll(res.Body); !strings.Contains(string(body), `"session_token":"`) || len(res.Cookies()) != 0 {
		t.Errorf("a script's login: %s %v", body, res.Cookies())
	}
}

// Only the dashboard's own pages can use the cookie. The village is the same
// site to SameSite, so the browser sends the cookie for a page there too.
func TestCookieOnlyFromOwnPagesDB(t *testing.T) {
	fx := newPasswordFixture(t)
	c := fx.cookieLogin()
	for _, origin := range []struct {
		name, value string
		status      int
	}{
		{"own page", fx.ownOrigin(), 200},
		{"another site", "https://evil.example", 401},
		{"a subdomain", "https://village." + strings.TrimPrefix(fx.srv.URL, "http://"), 401},
		{"own host without TLS", fx.srv.URL, 401},
		{"a sandboxed page", "null", 401},
		{"no origin", "", 401},
	} {
		if res := fx.browser(origin.value, c, "/mail/check", "{}"); res.StatusCode != origin.status {
			t.Errorf("%s: %d, want %d", origin.name, res.StatusCode, origin.status)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		header := http.Header{"X-Forwarded-Proto": {"https"}, "Cookie": {c.Name + "=" + c.Value}}
		if origin.value != "" {
			header.Set("Origin", origin.value)
		}
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(fx.srv.URL, "http")+"/admin/ws",
			&websocket.DialOptions{HTTPHeader: header})
		if err == nil {
			conn.CloseNow()
		}
		cancel()
		if (err == nil) != (origin.status == 200) {
			t.Errorf("live feed, %s: %v", origin.name, err)
		}
	}
}

// Logout and change-password know the cookie's session, as they know a Bearer
// token's.
func TestCookieSessionEndsDB(t *testing.T) {
	fx := newPasswordFixture(t)
	c := fx.cookieLogin()
	own := fx.ownOrigin()
	if res := fx.browser(own, c, "/admin/change-password",
		`{"current_password":"`+oldPassword+`","new_password":"a brand new password"}`); res.StatusCode != 200 {
		t.Fatalf("change-password: %d", res.StatusCode)
	}
	fx.sessions("norma-second", 403)
	if res := fx.browser(own, c, "/mail/check", "{}"); res.StatusCode != 200 {
		t.Errorf("the session that changed the password: %d", res.StatusCode)
	}

	res := fx.browser(own, c, "/admin/logout", "{}")
	if cookies := res.Cookies(); res.StatusCode != 200 || len(cookies) != 1 || cookies[0].Name != c.Name || cookies[0].MaxAge >= 0 {
		t.Errorf("logout: %d %v", res.StatusCode, cookies)
	}
	if res := fx.browser(own, c, "/mail/check", "{}"); res.StatusCode != 403 {
		t.Errorf("after logout: %d", res.StatusCode)
	}
}
