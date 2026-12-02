package cleanup

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// This runs a raw-file ingest (memory.Service.Ingest, no documents row) at
// a decaying note's key while the decay retire is between its UPDATE and
// its chunk DELETE, on a real Postgres (LLM-1080). Under the key-ownership
// rule the note still owns the key at that moment (the retire has not
// committed), so the ingest is refused with 409 and writes nothing; the
// retire then deletes the note's chunks as usual. Before the rule the
// ingest reported success and the retire's chunk DELETE removed what it
// wrote. testutil.ScratchDB says when it runs.

// beforeChunkDeleteDB runs before once, on the retire's goroutine, just
// before the first chunk DELETE inside a transaction: after the retire's
// UPDATE, before its chunk DELETE.
type beforeChunkDeleteDB struct {
	db.DB
	before func()
	once   sync.Once
}

func (b *beforeChunkDeleteDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return beforeChunkDeleteTx{Tx: tx, b: b}, nil
}

type beforeChunkDeleteTx struct {
	pgx.Tx
	b *beforeChunkDeleteDB
}

func (t beforeChunkDeleteTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "DELETE FROM memory_chunks") {
		t.b.once.Do(t.b.before)
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func TestRawIngestDuringTheDecayRetireIsRefused(t *testing.T) {
	pool := testutil.ScratchDB(t, rescueSchema(t)...)
	exec(t, pool, retireSeed+`
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 8);`)
	mem := &memory.Service{DB: pool, Config: memoryStore(), Embedder: noEmbeddings{}}

	var ingestRes memory.IngestResult
	var ingestErr error
	ran := false
	j := &Job{DB: &beforeChunkDeleteDB{DB: pool, before: func() {
		ran = true
		// The retire holds the note's row (its UPDATE is not committed);
		// the ingest's lookup reads the committed row, so it sees the live
		// note and does not wait for the retire. The deadline turns a
		// lookup that did wait (a row lock) into a failure, not a hang:
		// the retire waits for this hook to return.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ingestRes, ingestErr = mem.Ingest(ctx, "ns", "notes/old", "# Raw\n\nraw file text")
	}}, Config: storeOf(decayNotesOnly), Log: &recorder{}}

	if _, err := j.RunDecayCleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("the retire ran no chunk DELETE")
	}
	if status, code := apierr.StatusAndCode(ingestErr); ingestErr == nil || status != http.StatusConflict || code != "NOTE_OWNS_KEY" {
		t.Fatalf("raw ingest during the retire: %+v, %v; want 409 NOTE_OWNS_KEY", ingestRes, ingestErr)
	}
	if got := liveNotes(t, pool); got != nil {
		t.Errorf("live notes %v, want none (the note is retired)", got)
	}
	if got := chunksByFile(t, pool); len(got) != 0 {
		t.Errorf("chunks %v, want none", got)
	}

	// Once the retire has committed the key is free, and a raw ingest there
	// is written.
	res, err := mem.Ingest(context.Background(), "ns", "notes/old", "# Raw\n\nraw file text")
	if err != nil || res.ChunksCreated != 1 {
		t.Fatalf("raw ingest after the retire: %+v, %v; want 1 chunk written", res, err)
	}
	want := map[string][]string{"ns/notes/old": {"# Raw\n\nraw file text"}}
	if got := chunksByFile(t, pool); !reflect.DeepEqual(got, want) {
		t.Errorf("chunks %v, want %v", got, want)
	}
}
