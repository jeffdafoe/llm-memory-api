package mcp

import (
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
)

func TestSearchTextKeywordNotice(t *testing.T) {
	heading := "Herons"
	similarity := memory.Float(0.25)
	hit := memory.SearchResult{SourceFile: "notes/pond", Heading: &heading, ChunkText: "The heron fished.",
		Namespace: "agent-a", Similarity: &similarity, ChunkCount: 1}
	cases := []struct {
		name string
		data memory.SearchResults
		want string
	}{
		{"vector hit", memory.SearchResults{Results: []memory.SearchResult{hit}, Mode: memory.SearchModeVector},
			"[agent-a] notes/pond — Herons (25.0%)\nThe heron fished."},
		{"vector miss", memory.SearchResults{Results: []memory.SearchResult{}, Mode: memory.SearchModeVector},
			"No results found."},
		{"keyword hit", memory.SearchResults{Results: []memory.SearchResult{hit}, Mode: memory.SearchModeKeyword},
			keywordModeNotice + "\n\n[agent-a] notes/pond — Herons (25.0%)\nThe heron fished."},
		{"keyword miss", memory.SearchResults{Results: []memory.SearchResult{}, Mode: memory.SearchModeKeyword},
			keywordModeNotice + "\n\nNo results found."},
	}
	for _, c := range cases {
		if got := searchText(c.data); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}
