package chat

import (
	"context"
	"net/http"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
)

// The quota's config parsing and arithmetic, without a database. What needs
// Postgres (the usage SQL, the lock) is in quota_db_test.go.

func TestQuotaLimitsReadConfig(t *testing.T) {
	cases := map[string]int64{
		"":                  defaultDailySendLimit, // missing or blank: the default
		"  ":                defaultDailySendLimit,
		"abc":               defaultDailySendLimit, // a typo never turns the quota off
		"1.5":               defaultDailySendLimit,
		"1e3":               defaultDailySendLimit,
		"12345678901234567": defaultDailySendLimit, // past 15 digits
		"0":                 0,                     // off
		"-1":                -1,                    // off (0 or less)
		" 42 ":              42,
	}
	for raw, want := range cases {
		store := config.NewStore()
		if raw != "" {
			store.Set(DailySendLimitKey, raw)
		}
		s := &Service{Config: store}
		if got := s.quotaLimits().count; got != want {
			t.Errorf("%s = %q: limit %d, want %d", DailySendLimitKey, raw, got, want)
		}
	}

	// A Service without Config (tools, tests) uses both defaults.
	q := (&Service{}).quotaLimits()
	if q.count != defaultDailySendLimit || q.bytes != defaultDailySendBytes {
		t.Errorf("no Config: %+v", q)
	}
	if q.off() {
		t.Error("the default quota is off")
	}
	if !(quota{}).off() || !(quota{count: -1, bytes: 0}).off() {
		t.Error("a quota of 0 and less is not off")
	}
}

func TestSendBytes(t *testing.T) {
	text, id, calls := "é!", "c1", `[{"a":1}]`
	specs := []rowSpec{{&text, &id}, {&text, nil}, {nil, nil}}
	// "é" is two UTF-8 bytes, so each text is 3; tool_calls counts once.
	if got, want := sendBytes(specs, &calls), int64(3+2+3+len(calls)); got != want {
		t.Errorf("sendBytes = %d, want %d", got, want)
	}
	if got := sendBytes(nil, nil); got != 0 {
		t.Errorf("sendBytes of nothing = %d", got)
	}
}

func TestQuotaRefusalText(t *testing.T) {
	cases := map[error]string{
		errCountLimit(500):             "Daily chat limit reached: 500 messages in 24 hours. Try again later.",
		errByteLimit(16 * 1024 * 1024): "Daily chat limit reached: 16 MiB in 24 hours. Try again later.",
		errByteLimit(1000):             "Daily chat limit reached: 1000 bytes in 24 hours. Try again later.",
	}
	for err, want := range cases {
		if err.Error() != want {
			t.Errorf("refusal %q, want %q", err.Error(), want)
		}
		if status(err) != http.StatusTooManyRequests {
			t.Errorf("%q: status %d, want 429", want, status(err))
		}
	}
}

// SendFromClient checks the client limits before it touches the database:
// the Service here has none, so a send that got past the check would panic.
func TestSendFromClientValidatesFirst(t *testing.T) {
	names := make([]string, MaxRecipients+1)
	for i := range names {
		names[i] = "agent"
	}
	message := "hi"
	_, _, err := (&Service{}).SendFromClient(context.Background(), SendInput{FromAgent: "a", ToAgents: To(names...), Message: &message})
	if status(err) != http.StatusBadRequest {
		t.Errorf("send to %d agents: %v", len(names), err)
	}
}
