package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// read_instructions starts with the notice until the account saved a note of
// its own (LLM-1657).
func TestReadInstructionsSaysWhenNothingIsSavedDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()
	store := config.NewStore()
	store.Set("global_bootstrap", "")
	store.Set("dream_bootstrap", "")
	s := &Server{DB: pool, Config: store, Notes: &notes.Service{DB: pool}}
	if _, err := pool.Exec(ctx, `INSERT INTO actors (id, name) VALUES (5, 'solo'), (6, 'other');
        INSERT INTO agent_configuration (actor_id, startup_instructions) VALUES (5, 'the instructions');
        INSERT INTO documents (namespace, slug, content) VALUES ('other', 'notes/a', 'x')`); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name, sql string
		notice    bool
	}{
		{"no notes", `SELECT 1`, true},
		{"the signup notes", `INSERT INTO documents (namespace, slug, content) VALUES ('solo', 'instructions/getting-started', 'x'), ('solo', 'instructions/reference', 'x')`, true},
		{"a conversation log", `INSERT INTO documents (namespace, slug, content, kind) VALUES ('solo', 'conversations/one', 'x', 'conversation')`, true},
		{"a deleted note", `INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('solo', 'notes/gone', 'x', now())`, true},
		{"a synced memory file", `INSERT INTO documents (namespace, slug, content) VALUES ('solo', 'instructions/memory/user', 'x')`, false},
		{"only a note", `DELETE FROM documents WHERE slug = 'instructions/memory/user'; INSERT INTO documents (namespace, slug, content) VALUES ('solo', 'notes/user-profile', 'x')`, false},
	}
	for _, step := range steps {
		if _, err := pool.Exec(ctx, step.sql); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		out, err := s.readInstructions(ctx, argsOf(t, `{}`), caller{agent: "solo", actorID: 5, namespace: "solo"})
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		want := "the instructions"
		if step.notice {
			want = noSavedNotesNotice + "\n\nthe instructions"
		}
		if !strings.HasPrefix(out, want) {
			t.Errorf("%s: answer starts %.80q", step.name, out)
		}
	}
}
