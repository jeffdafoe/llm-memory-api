package enrichment

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

type quotaConfig map[string]string

func (c quotaConfig) Get(key string) (string, error) {
	v, ok := c[key]
	if !ok {
		return "", errors.New("missing " + key)
	}
	return v, nil
}

// The per-namespace quota (LLM-1286) stops one namespace at its limit,
// leaves the others alone, and starts again on the next UTC day.
func TestTakeQuota(t *testing.T) {
	now := time.Date(2026, 12, 11, 23, 0, 0, 0, time.UTC)
	e := &Enricher{Config: quotaConfig{"note_enrichment_daily_quota": "2"}, Now: func() time.Time { return now }}
	if !e.takeQuota("a") || !e.takeQuota("a") {
		t.Fatal("first two calls refused")
	}
	if e.takeQuota("a") {
		t.Fatal("third call let through")
	}
	if !e.takeQuota("b") {
		t.Fatal("another namespace refused")
	}
	now = now.Add(2 * time.Hour)
	if !e.takeQuota("a") {
		t.Fatal("refused on the next day")
	}

	off := &Enricher{Config: quotaConfig{"note_enrichment_daily_quota": "0"}, Now: func() time.Time { return now }}
	for i := 0; i < 500; i++ {
		if !off.takeQuota("a") {
			t.Fatal("0 is no quota")
		}
	}
	missing := &Enricher{Config: quotaConfig{}, Now: func() time.Time { return now }}
	for i := 0; i < defaultDailyQuota; i++ {
		missing.takeQuota("a")
	}
	if missing.takeQuota("a") {
		t.Fatal("missing key: default quota not applied")
	}
}

// failingAgents is a configured enrichment agent whose every call fails.
type failingAgents struct{ err error }

func (failingAgents) LoadAgent(ctx context.Context, name string) (*virtualagent.Agent, error) {
	v := "x"
	return &virtualagent.Agent{Name: name, Virtual: true, Provider: &v, Model: &v, APIKey: &v}, nil
}

func (f failingAgents) Invoke(ctx context.Context, agentName string, opts virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	return nil, f.err
}

// A call that found the server busy was never made, so it does not use up
// the namespace's quota (LLM-1436). A call that failed does.
func TestBusyCallKeepsTheQuota(t *testing.T) {
	for _, c := range []struct {
		err  error
		used int
	}{{providers.ErrBusy, 0}, {errors.New("provider down"), 1}} {
		e := &Enricher{Config: quotaConfig{"note_enrichment_enabled": "true", "note_enrichment_daily_quota": "2"}, Agents: failingAgents{c.err}}
		if err := e.Enrich(context.Background(), 1, "ns", "notes/a", "t", "text", nil); err != nil {
			t.Fatal(err)
		}
		if n := e.quotaUsed["ns"]; n != c.used {
			t.Errorf("%v: %d calls used, want %d", c.err, n, c.used)
		}
	}
}
