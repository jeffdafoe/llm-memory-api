package discuss

import (
	"strings"
	"testing"
)

// Validate refuses an api_url that would send the passphrase in clear text,
// whether it came from .agent.json or from --api-url (both end up in
// Config.APIURL), and accepts https and loopback http.
func TestValidateChecksAPIURL(t *testing.T) {
	cfg := func(url string) *Config {
		c := DefaultConfig()
		c.Agent, c.Passphrase, c.APIURL = "a", "p", url
		return c
	}
	for _, ok := range []string{
		"https://llm-memory.net/v1",
		"http://localhost:3100/v1",
		"http://127.0.0.1:41234",
	} {
		if err := cfg(ok).Validate(); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://llm-memory.net/v1",
		"http://192.168.1.10:3100/v1",
		"ftp://llm-memory.net/v1",
		"llm-memory.net/v1",
		"http://agent:hunter2@example.com/v1",
	} {
		err := cfg(bad).Validate()
		if err == nil {
			t.Errorf("%s: accepted", bad)
			continue
		}
		if !strings.Contains(err.Error(), "--api-url") {
			t.Errorf("%s: the error does not name --api-url: %v", bad, err)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error quotes the value: %v", bad, err)
		}
	}
}
