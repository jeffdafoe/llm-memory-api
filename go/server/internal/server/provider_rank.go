package server

import (
	"context"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// rankSeed reads back the OpenRouter calls of the last day for one model, up
// to before, so the ranker keeps its measured cost per host across a restart.
//
// Only rows whose cost OpenRouter billed (cost_source 'billed') are read, the
// same rule the live path uses; an estimate from the catalog never counts.
// Rows from before LLM-1229 have no cost_source and are skipped.
func rankSeed(conn db.DB) func(ctx context.Context, model string, before time.Time) ([]providers.RankSample, error) {
	return func(ctx context.Context, model string, before time.Time) ([]providers.RankSample, error) {
		rows, err := conn.Query(ctx, `
            SELECT created_at, served_by, COALESCE(input_tokens, 0) + COALESCE(cache_write_tokens, 0), COALESCE(cache_read_tokens, 0),
                   COALESCE(output_tokens, 0), cost
              FROM virtual_agent_calls
             WHERE provider = 'openrouter' AND model = $1
               AND status = 'success' AND served_by IS NOT NULL AND cost IS NOT NULL
               AND cost_source = 'billed'
               AND created_at > NOW() - INTERVAL '1 day' AND created_at < $2
             ORDER BY created_at`, model, before)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []providers.RankSample
		for rows.Next() {
			var s providers.RankSample
			var at time.Time
			var input, cacheRead, output int64
			if err := rows.Scan(&at, &s.ServedBy, &input, &cacheRead, &output, &s.Cost); err != nil {
				return nil, err
			}
			s.At = at
			s.Input, s.CacheRead, s.Output = float64(input), float64(cacheRead), float64(output)
			out = append(out, s)
		}
		return out, rows.Err()
	}
}
