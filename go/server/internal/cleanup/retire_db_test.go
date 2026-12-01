package cleanup

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run the decay cleanup against a real Postgres, with a rename or the
// notes service's own delete running between the candidate query and the
// retire. What they check is which chunks the retire deletes, which depends
// on where the note is when the retire runs. testutil.ScratchDB says when
// they run.

// retireSchema is the tables the decay cleanup and the notes service's
// move_note, move_folder and delete touch, cut to the columns they use,
// with production's one-live-note-per-slug index.
const retireSchema = `
CREATE TABLE documents (
	id serial PRIMARY KEY,
	namespace text NOT NULL,
	slug text NOT NULL,
	title text,
	content text NOT NULL,
	created_at timestamptz DEFAULT now(),
	updated_at timestamptz DEFAULT now(),
	deleted_at timestamptz,
	created_by_actor_id integer,
	kind text NOT NULL DEFAULT 'note',
	last_accessed timestamptz,
	metadata jsonb,
	extension text
);
CREATE UNIQUE INDEX documents_namespace_lower_slug_active_key ON documents (namespace, LOWER(slug)) WHERE deleted_at IS NULL;
CREATE TABLE namespace_usage (
	namespace text PRIMARY KEY,
	note_count integer NOT NULL DEFAULT 0,
	total_bytes bigint NOT NULL DEFAULT 0,
	updated_at timestamptz
);
CREATE TABLE memory_chunks (
	id serial PRIMARY KEY,
	namespace text NOT NULL,
	source_file text NOT NULL,
	heading text,
	chunk_text text NOT NULL,
	embedding text
);
CREATE TABLE note_synchronization (
	id serial PRIMARY KEY,
	actor_id integer NOT NULL,
	namespace text NOT NULL,
	slug text NOT NULL,
	local_path text,
	UNIQUE (actor_id, namespace, slug)
);`

// retireSeed is one decay candidate, ns/notes/old ("old text", 8 bytes,
// untouched for ten years), with two chunks.
const retireSeed = `
INSERT INTO documents (namespace, slug, content, created_at, updated_at)
VALUES ('ns', 'notes/old', 'old text', now() - interval '10 years', now() - interval '10 years');
INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/old', 'note one'), ('ns', 'notes/old', 'note two');`

// decayNotesOnly decays only kind "note", with a one-day half-life, so the
// seeded note is the one candidate.
var decayNotesOnly = map[string]string{
	"cleanup_enabled": "true", "cleanup_decay_threshold": "0.05",
	"search_decay_halflife_task": "0", "search_decay_halflife_learning": "0", "search_decay_halflife_note": "1",
	"search_decay_halflife_conversation": "0", "search_decay_halflife_dream": "0",
	"search_decay_halflife_episodic": "0", "search_decay_halflife_reflective": "0",
}

// hookDB runs between once, at the first Begin. RunDecayCleanup reads all
// its candidates before it begins the first retire, so between runs after
// the candidate query and before the retire, on its own connection.
type hookDB struct {
	db.DB
	between func()
	once    sync.Once
}

func (h *hookDB) Begin(ctx context.Context) (pgx.Tx, error) {
	h.once.Do(h.between)
	return h.DB.Begin(ctx)
}

// chunksByFile is every chunk's text under "namespace/source_file", texts
// sorted.
func chunksByFile(t *testing.T, pool *pgxpool.Pool) map[string][]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT namespace || '/' || source_file, chunk_text FROM memory_chunks")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var file, text string
		if err := rows.Scan(&file, &text); err != nil {
			t.Fatal(err)
		}
		out[file] = append(out[file], text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, texts := range out {
		sort.Strings(texts)
	}
	return out
}

// liveNotes is "namespace/slug" of every live note, sorted; nil when none.
func liveNotes(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT namespace || '/' || slug FROM documents WHERE deleted_at IS NULL")
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

// usageOf is a namespace's usage counters; a namespace with no row is 0, 0.
func usageOf(ctx context.Context, t *testing.T, pool *pgxpool.Pool, namespace string) [2]int64 {
	t.Helper()
	var u [2]int64
	err := pool.QueryRow(ctx,
		"SELECT note_count, total_bytes FROM namespace_usage WHERE namespace = $1", namespace).Scan(&u[0], &u[1])
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	return u
}

// waitUsage waits until a namespace's counters are want. The notes service
// moves them in its request's transaction, so they are in once the request
// returns; the wait also covers a write whose usage lands later, so the
// retire never starts before it. The context's deadline also bounds a
// query that hangs, which the loop alone would not.
func waitUsage(t *testing.T, pool *pgxpool.Pool, namespace string, want [2]int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for usageOf(ctx, t, pool, namespace) != want {
		if ctx.Err() != nil {
			t.Fatalf("usage of %s did not reach %v", namespace, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// movedChunks fails the test unless the note's two chunks, and only they,
// sit at the moved note's key. It runs before the retire, so the final
// chunk check cannot pass because a move dropped the chunks.
func movedChunks(t *testing.T, pool *pgxpool.Pool, key string) {
	t.Helper()
	want := map[string][]string{key: {"note one", "note two"}}
	if got := chunksByFile(t, pool); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the move, chunks %v, want %v", got, want)
	}
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

// decayDeleted is the namespace and slug of each decay-deleted log line.
func decayDeleted(t *testing.T, rec *recorder) []string {
	t.Helper()
	var out []string
	for _, l := range rec.logs {
		if l[1] != "decay-deleted" {
			continue
		}
		// The details start {"namespace":"…","slug":"…",…}.
		parts := strings.SplitN(l[2], `","kind"`, 2)
		out = append(out, parts[0]+`"}`)
	}
	return out
}

// A note whose key changed between the candidate query and the retire,
// while it still meets the decay condition, is retired at its new key: its
// chunks there are deleted, and whatever sits at its old key afterwards (a
// note saved there, a raw file) keeps its chunks. The credit goes to the
// namespace the note is in. Deleting at the candidate's key instead left
// the note's chunks at its new key with no live note, and deleted the
// chunks at the old key.
//
// move_note and move_folder set updated_at, so a note they move is rescued
// (TestDecayRescuesANoteTouchedSinceTheCandidateQuery). These rename the
// note in SQL and leave its age fields alone, so the retire still takes it
// and the key it uses is the one its UPDATE returns.
func TestDecayRetiresARenamedNoteAtItsNewKey(t *testing.T) {
	for _, c := range []struct {
		name string
		// rename changes the note's key, moves its chunks with it, and then
		// puts something at the old key.
		rename     string
		wantLog    string
		wantLive   []string // "namespace/slug" of the live notes after
		wantChunks map[string][]string
		wantUsage  map[string][2]int64
	}{
		{
			// The note saved at the old slug is written as a save leaves it
			// (row, chunks, usage), so the test can check that it stays live
			// and keeps its chunks and its usage.
			name: "renamed in the namespace, then a note saved at the old slug",
			rename: `UPDATE documents SET slug = 'notes/new' WHERE slug = 'notes/old';
                UPDATE memory_chunks SET source_file = 'notes/new' WHERE source_file = 'notes/old';
                INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/old', 'saved since');
                INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/old', 'saved since');
                UPDATE namespace_usage SET note_count = note_count + 1, total_bytes = total_bytes + 11 WHERE namespace = 'ns';`,
			wantLog:    `{"namespace":"ns","slug":"notes/new"}`,
			wantLive:   []string{"ns/notes/old"},
			wantChunks: map[string][]string{"ns/notes/old": {"saved since"}},
			wantUsage:  map[string][2]int64{"ns": {1, 11}},
		},
		{
			name: "moved to another namespace, then a raw file at the old slug",
			rename: `UPDATE documents SET namespace = 'other', slug = 'notes/new' WHERE slug = 'notes/old';
                UPDATE memory_chunks SET namespace = 'other', source_file = 'notes/new' WHERE source_file = 'notes/old';
                UPDATE namespace_usage SET note_count = 0, total_bytes = 0 WHERE namespace = 'ns';
                INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('other', 1, 8);
                INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/old', 'raw file');`,
			wantLog:    `{"namespace":"other","slug":"notes/new"}`,
			wantChunks: map[string][]string{"ns/notes/old": {"raw file"}},
			wantUsage:  map[string][2]int64{"ns": {0, 0}, "other": {0, 0}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, retireSchema)
			exec(t, pool, retireSeed+`
                INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 8);`)
			var id int
			if err := pool.QueryRow(context.Background(), "SELECT id FROM documents").Scan(&id); err != nil {
				t.Fatal(err)
			}
			rec := &recorder{}
			j := &Job{DB: &hookDB{DB: pool, between: func() { exec(t, pool, c.rename) }}, Config: storeOf(decayNotesOnly), Log: rec}

			if _, err := j.RunDecayCleanup(context.Background()); err != nil {
				t.Fatal(err)
			}

			if got := decayDeleted(t, rec); !reflect.DeepEqual(got, []string{c.wantLog}) {
				t.Errorf("decay-deleted %v, want %v", got, c.wantLog)
			}
			var deleted bool
			if err := pool.QueryRow(context.Background(), "SELECT deleted_at IS NOT NULL FROM documents WHERE id = $1", id).Scan(&deleted); err != nil {
				t.Fatal(err)
			}
			if !deleted {
				t.Error("the renamed note is still live")
			}
			if got := liveNotes(t, pool); !reflect.DeepEqual(got, c.wantLive) {
				t.Errorf("live notes %v, want %v", got, c.wantLive)
			}
			if got := chunksByFile(t, pool); !reflect.DeepEqual(got, c.wantChunks) {
				t.Errorf("chunks %v, want %v", got, c.wantChunks)
			}
			for namespace, want := range c.wantUsage {
				if got := usageOf(context.Background(), t, pool, namespace); got != want {
					t.Errorf("usage of %s %v, want %v", namespace, got, want)
				}
			}
		})
	}
}

// A note a request deleted between the candidate query and the retire has
// no current key: the retire credits nothing and deletes no chunks, so a raw
// file put at the note's old slug since keeps its chunks. The note still
// counts as retired, as in Node.
func TestDecayRetireOfANoteDeletedSinceTouchesNothing(t *testing.T) {
	pool := testutil.ScratchDB(t, retireSchema)
	// Two notes' worth of usage, so a second credit for the deleted note
	// would show.
	exec(t, pool, retireSeed+`
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 2, 108);`)
	s := &notes.Service{DB: pool}
	rec := &recorder{}
	j := &Job{DB: &hookDB{DB: pool, between: func() {
		if _, err := s.Delete(context.Background(), "ns", "notes/old", nil); err != nil {
			t.Fatal(err)
		}
		waitUsage(t, pool, "ns", [2]int64{1, 100})
		exec(t, pool, `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/old', 'raw file');`)
	}}, Config: storeOf(decayNotesOnly), Log: rec}

	result, err := j.RunDecayCleanup(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if got := result[0]; got.Key != "deleted" || got.Value != 1 {
		t.Errorf("result %v, want deleted 1", result)
	}
	if got := decayDeleted(t, rec); !reflect.DeepEqual(got, []string{`{"namespace":"ns","slug":"notes/old"}`}) {
		t.Errorf("decay-deleted %v", got)
	}
	want := map[string][]string{"ns/notes/old": {"raw file"}}
	if got := chunksByFile(t, pool); !reflect.DeepEqual(got, want) {
		t.Errorf("chunks %v, want %v", got, want)
	}
	if got := usageOf(context.Background(), t, pool, "ns"); got != [2]int64{1, 100} {
		t.Errorf("usage %v, want [1 100]", got)
	}
}

// A credit to a namespace with no usage row gives a row at 0, not a
// negative one: the INSERT branch of the upsert clamps too.
func TestCreditWithNoUsageRowGivesZero(t *testing.T) {
	pool := testutil.ScratchDB(t, retireSchema)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, usageSQL, "none", -1, -7); err != nil {
		t.Fatal(err)
	}
	var u [2]int64
	if err := pool.QueryRow(ctx, "SELECT note_count, total_bytes FROM namespace_usage WHERE namespace = 'none'").Scan(&u[0], &u[1]); err != nil {
		t.Fatal(err)
	}
	if u != [2]int64{0, 0} {
		t.Errorf("usage %v, want [0 0]", u)
	}

	// A retention credit past the int32 range: the casts keep $3 a bigint.
	if _, err := pool.Exec(ctx, "INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('big', 5000, 5000000000)"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, usageSQL, "big", int64(-4000), int64(-3000000000)); err != nil {
		t.Fatal(err)
	}
	if got := usageOf(ctx, t, pool, "big"); got != [2]int64{1000, 2000000000} {
		t.Errorf("usage of big %v, want [1000 2000000000]", got)
	}
}
