package main

import "testing"

func TestCheckBaseURL(t *testing.T) {
	for _, ok := range []string{
		"https://llm-memory.net",
		"https://memory.example.com:8443",
		"http://127.0.0.1:3100",
		"http://localhost:3100",
		"http://[::1]:3100",
	} {
		if err := checkBaseURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"",
		"llm-memory.net",
		"http://llm-memory.net",
		"http://10.0.0.5:3100",
		"http://localhost.example.com",
		"ftp://llm-memory.net",
		"https://llm-memory.net/",
		"https://llm-memory.net/v1",
		"https://user:pass@llm-memory.net",
		"https://llm-memory.net?x=1",
		"https://llm-memory.net#top",
		"https://",
		"https://:443",
		"http://:3100",
	} {
		if err := checkBaseURL(bad); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}
