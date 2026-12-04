package httpapi

import (
	"net/http"
	"time"
)

// sessionCookie holds a browser's web session token, where page scripts cannot
// read it (LLM-1136). The salem engine reads the same cookie on the village
// site. Browsers accept a __Host- name only for the one host that sets it, so
// neither site can set the other's.
const sessionCookie = "__Host-llm_session"

// sessionCookieAge is only an upper limit. The server decides when a session
// ends, and use extends it, so the cookie must outlive one session.
const sessionCookieAge = 365 * 24 * time.Hour

// SetSessionCookie gives the browser its session token. An empty token deletes
// the cookie.
func SetSessionCookie(w http.ResponseWriter, token string) {
	c := &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", MaxAge: int(sessionCookieAge.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	}
	if token == "" {
		c.MaxAge = -1 // a negative age deletes it now
	}
	http.SetCookie(w, c)
}

// SessionCookie is the session token in the request's cookie, or "" when the
// request does not come from a page of this same site. The browser attaches the
// cookie also to requests that a page on a sibling site makes (SameSite treats
// llm-memory.net and village.llm-memory.net as one site), so the Origin header
// decides. Browsers send it on every POST and WebSocket, and a page cannot set
// it.
func SessionCookie(r *http.Request) string {
	scheme := r.Header.Get("X-Forwarded-Proto") // from nginx, which ends the TLS
	if scheme == "" {
		scheme = "http"
	}
	if r.Header.Get("Origin") != scheme+"://"+r.Host {
		return ""
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}
