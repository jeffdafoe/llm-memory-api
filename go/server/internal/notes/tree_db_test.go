package notes

import (
	"context"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// Tree on a real Postgres. testutil.ScratchDB says when this runs.
func TestTreeDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	// 600 notes is past ListMaxLimit. n1 is the newest.
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, title, content, updated_at)
        SELECT 'big', 'log/n' || i, 't', 'c', NOW() - i * INTERVAL '1 minute' FROM generate_series(1, 600) i;
        INSERT INTO documents (namespace, slug, title, content, deleted_at) VALUES ('big', 'log/gone', 't', 'c', NOW());
        INSERT INTO documents (namespace, slug, title, content) VALUES
            ('other', 'log/n1', 't', 'c'),
            ('f', 'a_b/1', 't', 'c'), ('f', 'a_b/c/2', 't', 'c'), ('f', 'a_b', 't', 'c'), ('f', 'axb/3', 't', 'c'),
            ('f', 'A_B/4', 't', 'c'), ('f', 'a%/5', 't', 'c'), ('f', 'x/a_b/6', 't', 'c')`); err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: pool}
	for _, c := range []struct {
		name, namespace, folder string
		limit                   int
		want                    int
		more                    bool
	}{
		{"whole namespace", "big", "", 20000, 600, false},
		{"exactly the limit", "big", "", 600, 600, false},
		{"one past the limit", "big", "", 599, 599, true},
		{"no room", "big", "", 0, 0, true},
		{"no room, no notes", "none", "", 0, 0, false},
	} {
		got, more, err := s.Tree(ctx, c.namespace, c.folder, c.limit)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(got) != c.want || more != c.more {
			t.Errorf("%s: %d notes, more %v", c.name, len(got), more)
		}
		if len(got) > 0 && (got[0].Slug != "log/n1" || got[0].UpdatedAt == nil) {
			t.Errorf("%s: first is %+v", c.name, got[0])
		}
	}
	// A folder is exact text: no LIKE wildcards, and case counts.
	for folder, want := range map[string]string{"a_b/": "a_b/1 a_b/c/2", "a%/": "a%/5", "A_B/": "A_B/4", "nope/": ""} {
		got, _, err := s.Tree(ctx, "f", folder, 100)
		if err != nil {
			t.Fatal(err)
		}
		slugs := make([]string, len(got))
		for i, n := range got {
			slugs[i] = n.Slug
		}
		if strings.Join(slugs, " ") != want {
			t.Errorf("folder %q: %q, want %q", folder, slugs, want)
		}
	}
}
