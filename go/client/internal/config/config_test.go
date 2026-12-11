package config

import "testing"

func TestCheckAPIURL(t *testing.T) {
    for _, ok := range []string{
        "https://llm-memory.net/v1",
        "https://example.com:8443/v1",
        "http://localhost:3100/v1",
        "http://127.0.0.1:41234",
        "http://127.5.6.7/v1",
        "http://[::1]:3100/v1",
    } {
        if err := CheckAPIURL(ok); err != nil {
            t.Errorf("%s: %v", ok, err)
        }
    }
    for _, bad := range []string{
        "http://llm-memory.net/v1",
        "http://192.168.1.10:3100/v1",
        "http://localhost.example.com/v1",
        "http://127.0.0.1.nip.io/v1",
        "ftp://llm-memory.net/v1",
        "llm-memory.net/v1",
        "https:///v1",
        "",
    } {
        if err := CheckAPIURL(bad); err == nil {
            t.Errorf("%s: accepted", bad)
        }
    }
}
