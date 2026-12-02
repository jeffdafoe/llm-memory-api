package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// Each route that moves a note (REST documents/move, MCP move_note, the
// admin note move) goes through notes.Service.Move, which refuses a landing
// on a raw chunk file (LLM-1104). This checks the answer each route gives
// for that 409, on a real Postgres with the namespace-fence fixture: the
// grantee moves "shared/notes/m-victim" to "victim/notes/m", where a raw
// file sits. REST and admin answer HTTP 409; MCP answers a tool error
// inside a 200 (status 0 here). Nothing moves.
func TestMoveRoutesRefuseALandingOnARawFileDB(t *testing.T) {
	const message = "Target slug holds a raw chunk file: victim/notes/m"
	for _, route := range delegatedRoutes {
		if !strings.Contains(route.name, "move") {
			continue
		}
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			grantTo(t, fx, route.grants)
			seed(t, fx.pool, `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('victim', 'notes/m', 'raw')`)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			a := route.run(ctx, fx, &permissions.Namespaces{DB: fx.pool})
			wantStatus := http.StatusConflict
			if strings.HasPrefix(route.name, "MCP") {
				wantStatus = 0
			}
			if a.status != wantStatus || !strings.Contains(a.text, message) {
				t.Fatalf("answer %d %s, want %d with %q", a.status, a.text, wantStatus, message)
			}
			var docs, chunks, sourceChunks int
			if err := fx.pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE namespace = 'victim'`).Scan(&docs); err != nil {
				t.Fatal(err)
			}
			if err := fx.pool.QueryRow(ctx, `SELECT count(*) FROM memory_chunks WHERE namespace = 'victim'`).Scan(&chunks); err != nil {
				t.Fatal(err)
			}
			if err := fx.pool.QueryRow(ctx,
				`SELECT count(*) FROM memory_chunks c JOIN documents d ON d.namespace = c.namespace AND d.slug = c.source_file
                 WHERE c.namespace = 'shared' AND c.source_file = 'notes/m-victim' AND d.deleted_at IS NULL`).Scan(&sourceChunks); err != nil {
				t.Fatal(err)
			}
			if docs != 0 || chunks != 1 || sourceChunks != 1 {
				t.Errorf("victim has %d notes and %d chunks, the source note %d chunks; want 0, 1 (the raw file), 1", docs, chunks, sourceChunks)
			}
		})
	}
}
