package server

import (
	"context"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The ranker's start-up read-back (LLM-1229) against the real schema: only
// successful OpenRouter calls of the model whose cost OpenRouter billed, from
// the last day and before the cut-off, are read. testutil.ScratchDB says when
// this runs.
func TestRankSeedReadsBilledRowsOnly(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()
	var actorID int
	if err := pool.QueryRow(ctx, "INSERT INTO actors (name) VALUES ('va') RETURNING id").Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	insert := func(model, status, servedBy, costSource string, cost float64, age time.Duration) {
		t.Helper()
		var sb, cs any
		if servedBy != "" {
			sb = servedBy
		}
		if costSource != "" {
			cs = costSource
		}
		if _, err := pool.Exec(ctx, `
            INSERT INTO virtual_agent_calls (actor_id, provider, model, status, input_tokens, cache_write_tokens, cache_read_tokens,
                                             output_tokens, cost, served_by, cost_source, created_at)
            VALUES ($1, 'openrouter', $2, $3, 700, 300, 500, 20, $4, $5, $6, NOW() - make_interval(secs => $7))`,
			actorID, model, status, cost, sb, cs, age.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	const model = "deepseek/test-flash"
	insert(model, "success", "DeepInfra", "billed", 0.0001, time.Hour)           // read
	insert(model, "success", "Sail Research", "billed", 0.00002, 2*time.Hour)    // read
	insert(model, "success", "DeepInfra", "catalog-estimate", 0.0009, time.Hour) // estimated: skipped
	insert(model, "success", "DeepInfra", "", 0.0009, time.Hour)                 // no source (older row): skipped
	insert(model, "error", "DeepInfra", "billed", 0.0009, time.Hour)             // failed call: skipped
	insert(model, "success", "", "billed", 0.0009, time.Hour)                    // no host: skipped
	insert(model, "success", "DeepInfra", "billed", 0.0009, 25*time.Hour)        // older than a day: skipped
	insert("other/model", "success", "DeepInfra", "billed", 0.0009, time.Hour)   // other model: skipped
	insert(model, "success", "DeepInfra", "billed", 0.0009, -10*time.Minute)     // after the cut-off: skipped

	samples, err := rankSeed(pool)(ctx, model, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 {
		t.Fatalf("samples: %+v", samples)
	}
	// Oldest first. The input counts the tokens written to the cache too.
	if s := samples[0]; s.ServedBy != "Sail Research" || s.Cost != 0.00002 || s.Input != 1000 || s.CacheRead != 500 || s.Output != 20 {
		t.Fatalf("first: %+v", s)
	}
	if s := samples[1]; s.ServedBy != "DeepInfra" || s.Cost != 0.0001 {
		t.Fatalf("second: %+v", s)
	}
}
