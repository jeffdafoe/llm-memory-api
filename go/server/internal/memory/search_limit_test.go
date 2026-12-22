package memory

import (
	"math"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// A search returns at most 100 notes whatever limit the caller sends
// (LLM-1437). The candidate pool still follows the limit asked for, so the
// maximum does not change which chunks are looked at: several of them may
// belong to one note.
func TestSearchCapsTheLimit(t *testing.T) {
	for _, c := range []struct {
		limit, multiplier float64
		wantPool, want    string
	}{
		{100, 3, "300", "100"},
		{101, 3, "303", "100"},
		{400, 3, "500", "100"},
		{math.Inf(1), 3, "500", "100"},
		{1e9, 10, "500", "100"},
		{0, 3, "15", "5"}, // null: Number(null) is 0, the default
		{math.NaN(), 3, "15", "5"},
	} {
		cfg := searchConfig{poolMultiplier: c.multiplier}
		in := SearchInput{Query: "heron", Namespace: "agent-a", Limit: c.limit}
		_, vector := buildSearch(in, cfg, "heron", "[1]")
		_, keyword := buildKeywordSearch(in, cfg, "heron")
		for name, params := range map[string][]any{"vector": vector, "keyword": keyword} {
			// $3 is the pool; the final limit is the last parameter.
			if params[2] != jsutil.Number(c.wantPool) || params[len(params)-1] != jsutil.Number(c.want) {
				t.Errorf("%s limit %v: pool %v, limit %v; want %s, %s", name, c.limit, params[2], params[len(params)-1], c.wantPool, c.want)
			}
		}
	}
}
