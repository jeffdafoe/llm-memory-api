package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// The real (not dry-run) MCP move_folder previews the move first when it
// has nothing to overwrite, and its 409 names the colliding slugs. That
// preview is a read, so it runs inside the caller's read fence like the dry
// run (LLM-1308). These run it after actor 5 ("victim") is deleted and a
// new account (11) registers the name and saves two notes that collide
// under the move: the answer must be the fence's refusal, not a 409 that
// lists the new account's slugs.

// moveFolderCollision is the new account's second note: the destination of
// newacct/s under the move below, so the preview finds a conflict.
const moveFolderCollision = `INSERT INTO documents (namespace, slug, title, content)
    VALUES ('victim', 'newacct-dest/s', 'newacct dest', 'newacct dest text')`

// moveFolderReal is a real folder move with no overwrite list.
const moveFolderReal = `{"namespace":"victim","from_prefix":"newacct/","to_prefix":"newacct-dest/"}`

// moveFolderAfterReuse deletes actor 5, registers "victim" again with the
// colliding notes, and runs the move as id, name through ns.
func moveFolderAfterReuse(t *testing.T, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
	t.Helper()
	if err := deleteToCommit(fx, "5"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	if err := registerAgainForRead(ctx, fx); err != nil {
		t.Fatal(err)
	}
	seed(t, fx.pool, moveFolderCollision)
	return mcpAnswerAs(ctx, fx, ns, id, name, "move_folder", moveFolderReal)
}

// wantMoveFolderRefused fails unless the answer is the fence refusal named
// by status, lists none of the new account's slugs, and moved nothing.
func wantMoveFolderRefused(t *testing.T, fx *fenceFixture, a routeAnswer, status int) {
	t.Helper()
	wantReadRefused(t, a, status)
	if strings.Contains(a.text, "Refusing to move") {
		t.Errorf("the answer is the conflict refusal, not the fence's: %s", a.text)
	}
	if n := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1 AND slug = 'newacct/s' AND deleted_at IS NULL`, "victim"); n != 1 {
		t.Errorf("the new account's note moved: %d left at the source", n)
	}
}

// A grantee whose full grant (the move needs write, read and delete) was
// cached before the delete: the re-check after the preview refuses (403).
func TestMoveFolderPreviewGranteeCachedGrantDB(t *testing.T) {
	fx := newReadFixture(t)
	scopeGrant(t, fx, "victim", true, true, true)
	ns := &permissions.Namespaces{DB: fx.pool}
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	if err := ns.RequireAll(ctx, granteeID, granteeName, "victim", permissions.MoveSourceOps...); err != nil {
		t.Fatalf("full grant on victim before the delete: %v", err)
	}
	wantMoveFolderRefused(t, fx, moveFolderAfterReuse(t, fx, ns, granteeID, granteeName), http.StatusForbidden)
}

// The deleted account's own request: its namespace is its own by name, so
// the access check passes; the fence finds actor 5 gone (409).
func TestMoveFolderPreviewOwnAfterNameReusedDB(t *testing.T) {
	fx := newReadFixture(t)
	wantMoveFolderRefused(t, fx, moveFolderAfterReuse(t, fx, &permissions.Namespaces{DB: fx.pool}, 5, "victim"), http.StatusConflict)
}

// With no delete the conflict refusal still names the colliding slug: the
// fence lets a live reader's preview through.
func TestMoveFolderPreviewLiveConflictDB(t *testing.T) {
	fx := newReadFixture(t)
	scopeGrant(t, fx, "victim", true, true, true)
	seed(t, fx.pool, newAccountRows...)
	seed(t, fx.pool, moveFolderCollision)
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	a := mcpAnswer(ctx, fx, &permissions.Namespaces{DB: fx.pool}, "move_folder", moveFolderReal)
	if !strings.Contains(a.text, "Refusing to move") || !strings.Contains(a.text, "newacct") {
		t.Fatalf("want the conflict refusal naming the slug, got %d %s", a.status, a.text)
	}
}
