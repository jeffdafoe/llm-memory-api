package enrichment

import (
	"errors"
	"testing"
	"time"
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
