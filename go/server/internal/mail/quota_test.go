package mail

import (
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
)

// A typo in a limit must never turn the quota off: only a whole number 0 or
// less does. Missing, blank or malformed values use the default.
func TestQuotaLimitValues(t *testing.T) {
	cases := []struct {
		value string
		set   bool
		want  int64
	}{
		{"", false, defaultDailySendLimit},
		{"", true, defaultDailySendLimit},
		{"abc", true, defaultDailySendLimit},
		{"1e3", true, defaultDailySendLimit},
		{"12.5", true, defaultDailySendLimit},
		{"99999999999999999999", true, defaultDailySendLimit},
		{" 40 ", true, 40},
		{"0", true, 0},
		{"-1", true, -1},
	}
	for _, c := range cases {
		store := config.NewStore()
		if c.set {
			store.Set(DailySendLimitKey, c.value)
		}
		s := &Service{Config: store}
		if got := s.quotaLimits().count; got != c.want {
			t.Errorf("%q (set %v): %d, want %d", c.value, c.set, got, c.want)
		}
	}
	if q := (&Service{}).quotaLimits(); q.count != defaultDailySendLimit || q.bytes != defaultDailySendBytes {
		t.Errorf("no Config: %+v, want the defaults", q)
	}
	if !(quota{0, -1}).off() || (quota{0, 5}).off() || (quota{5, 0}).off() {
		t.Error("off() is wrong")
	}
}

func TestSizeText(t *testing.T) {
	for n, want := range map[int64]string{48 * 1024 * 1024: "48 MiB", 1000: "1000 bytes", 1024*1024 + 1: "1048577 bytes"} {
		if got := sizeText(n); got != want {
			t.Errorf("sizeText(%d) = %q, want %q", n, got, want)
		}
	}
}
