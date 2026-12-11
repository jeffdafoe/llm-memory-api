package main

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// checkBaseURL validates BASE_URL, the server's public origin. The OAuth
// metadata, the MCP resource hint and the admin links are built from it.
// Without it those handlers fall back to http:// and the request's own Host
// header, which a client chooses, so the server refuses to start instead.
//
// It must be an https origin (scheme and host, no path). Plain http is
// allowed only for a loopback host, where a local or CI server has no TLS.
// The errors never quote the value, like apibase's: the message goes to the
// journal.
func checkBaseURL(raw string) error {
	if raw == "" {
		return errors.New("BASE_URL is not set: set it to the server's public origin, such as https://memory.example.com")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return errors.New("BASE_URL is not a valid URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return errors.New("BASE_URL must not have credentials, a query or a fragment")
	}
	// The handlers append their paths to it, so a trailing "/" or a path
	// would give a wrong URL.
	if u.Path != "" {
		return errors.New("BASE_URL must be an origin only, with no path or trailing /")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		// ParseIP is nil for a name, so only localhost and a literal
		// loopback address pass.
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
		return errors.New("BASE_URL must use https (plain http is allowed only for a loopback host)")
	default:
		return errors.New("BASE_URL must be an https URL")
	}
}
