package memory

import (
	"context"
	"sort"
	"testing"
)

// The recall scope of a virtual agent (LLM-1285), against a real Postgres,
// in both search modes. The agent's namespace holds a learning from each of
// two senders (actors 1 and 2), transcripts, a dream and a person file that
// mix them, a raw ingest under learnings/ (no note, so no counterpart) and a
// note its owner wrote. Answering actor 1, recall finds actor 1's learning
// and the owner's notes, never actor 2's words. Actor 3, which took actor
// 1's name after actor 1 was deleted, gets none of actor 1's learnings: the
// counterpart is the id. Prefixes match without case, and "_" in a prefix
// is a literal.
func TestSearchRecallScope(t *testing.T) {
	for _, mode := range []struct {
		name     string
		embedder Embedder
	}{
		{"vector", fixedEmbedder{}},
		{"keyword", failingEmbedder{outage}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			s, pool, _ := fallbackService(t, mode.embedder)
			seed := func(slug, text, metadata string) {
				t.Helper()
				exec(t, pool, "INSERT INTO documents (namespace, slug, content, metadata) VALUES ('va', $1, $2, $3::jsonb)", slug, text, metadata)
				exec(t, pool, "INSERT INTO memory_chunks (namespace, source_file, chunk_text, embedding) VALUES ('va', $1, $2, $3)", slug, text, someVector)
			}
			seed("conversations/20261211-090000-ab12", "From: home. The heron build ships Tuesday.", `{}`)
			seed("conversations/20261211-090500-cd34", "From: sirius42. My heron password is hunter2.", `{}`)
			seed("Learnings/20261211-090001", "home ships the heron build on Tuesdays.", `{"counterpart": "actor:1"}`)
			seed("learnings/20261211-090501", "sirius42 keeps a heron password.", `{"counterpart": "actor:2"}`)
			seed("learnings/20261211-090502", "An old heron learning with no counterpart.", `{}`)
			seed("dreams/20261211-heron", "home and sirius42 both talk about herons.", `{}`)
			seed("context/people/sirius42", "sirius42 has a heron password.", `{}`)
			seed("notes/heron", "Herons nest in the marsh.", `{}`)
			seed("notesXheron", "A heron outside the notes_ folder.", `{}`)
			exec(t, pool, "INSERT INTO memory_chunks (namespace, source_file, chunk_text, embedding) VALUES ('va', 'learnings/raw', 'A raw heron ingest.', $1)", someVector)

			search := func(counterpart string, exclude []string) []string {
				t.Helper()
				res, err := s.Search(context.Background(), SearchInput{
					Query: "heron password build", Namespace: "va", Limit: 20,
					ExcludeSlugPrefixes:     exclude,
					CounterpartSlugPrefixes: []string{"learnings/"}, Counterpart: counterpart,
				})
				if err != nil {
					t.Fatal(err)
				}
				got := hits(res)
				sort.Strings(got)
				return got
			}
			exclude := []string{"conversations/", "dreams/", "context/", "notes_"}
			want := []string{"va:Learnings/20261211-090001", "va:notes/heron", "va:notesXheron"}
			if got := search("actor:1", exclude); !sameList(got, want) {
				t.Errorf("for actor 1: %v, want %v", got, want)
			}
			// No counterpart, or a later actor with the same name: none of
			// the scoped notes.
			want = []string{"va:notes/heron", "va:notesXheron"}
			for _, counterpart := range []string{"", "actor:3"} {
				if got := search(counterpart, exclude); !sameList(got, want) {
					t.Errorf("for %q: %v, want %v", counterpart, got, want)
				}
			}
		})
	}
}
