package cleanup

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The decay retire and conversation retention credit a retired note's
// stored bytes, octet_length(content) (LLM-1084), the unit every notes
// writer charges. Each test keeps a live note in the namespace, so a credit
// that is too large shows as a wrong total instead of stopping at zero, and
// compares the counters with the live notes counted afresh.

// liveUsage is what namespace's live notes add up to, counted now.
func liveUsage(t *testing.T, pool *pgxpool.Pool, namespace string) [2]int64 {
	t.Helper()
	var u [2]int64
	err := pool.QueryRow(context.Background(), `
        SELECT COUNT(*), COALESCE(SUM(octet_length(content)), 0)
        FROM documents WHERE namespace = $1 AND deleted_at IS NULL`, namespace).Scan(&u[0], &u[1])
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func wantLiveUsage(t *testing.T, pool *pgxpool.Pool, namespace string, want [2]int64) {
	t.Helper()
	if got := liveUsage(t, pool, namespace); got != want {
		t.Errorf("live notes of %s add up to %v, want %v", namespace, got, want)
	}
	if got := usageOf(context.Background(), t, pool, namespace); got != want {
		t.Errorf("usage of %s %v, want %v", namespace, got, want)
	}
}

// A decayed note of multibyte text ("😀 old", 8 bytes, 5 characters) is
// credited by its bytes.
func TestDecayRetireCreditsBytes(t *testing.T) {
	pool := testutil.ScratchDB(t, retireSchema(t)...)
	exec(t, pool, `
        INSERT INTO documents (namespace, slug, content, created_at, updated_at)
        VALUES ('ns', 'notes/old', '😀 old', now() - interval '10 years', now() - interval '10 years');
        INSERT INTO documents (namespace, slug, content, kind) VALUES ('ns', 'tasks/keep', 'é', 'task');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 2, 10);`)
	j := &Job{DB: pool, Config: storeOf(decayNotesOnly), Log: &recorder{}}
	if _, err := j.RunDecayCleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantLiveUsage(t, pool, "ns", [2]int64{1, 2})
}

// Conversation retention credits each retired session's bytes.
func TestRetentionCreditsBytes(t *testing.T) {
	pool := testutil.ScratchDB(t, retireSchema(t)...)
	exec(t, pool, `
        INSERT INTO documents (namespace, slug, content, kind, created_at) VALUES
            ('ns', 'conversations/a', 'ça va 😀', 'conversation', now() - interval '10 years'),
            ('ns', 'conversations/b', 'ü', 'conversation', now() - interval '10 years');
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/keep', 'é');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 3, 15);`)
	j := &Job{DB: pool, Config: storeOf(map[string]string{"conversation_retention_days": "30"}), Log: &recorder{}}
	if _, err := j.RetireConversations(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantLiveUsage(t, pool, "ns", [2]int64{1, 2})
}
