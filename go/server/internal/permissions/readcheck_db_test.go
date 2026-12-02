package permissions

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// ReadFence on a real Postgres (LLM-1112). Actor 7 ("reader") reads the
// namespace "victim". Each case starts the fence with the database in one
// state (who holds "victim"), moves it to another (the actor delete and a
// new registration, as statements), and checks: the answer must be refused
// when "victim" changed hands between the start and the check, even when
// the new holder has granted the reader access since; and must stand when
// the same holder kept it and the reader has access.

func readFenceDB(t *testing.T, setup string) *pgxpool.Pool {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	if _, err := pool.Exec(context.Background(), `
INSERT INTO actors (id, name) VALUES (2, 'admin'), (7, 'reader');
`+setup); err != nil {
		t.Fatal(err)
	}
	return pool
}

func execAll(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if sql == "" {
		return
	}
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

func TestReadFenceDB(t *testing.T) {
	slug := "notes/a"
	cases := []struct {
		name string
		// before is the database when the fence starts; between is what
		// changes after the start, before the check (what the read sees).
		before, between string
		reader          int
		readerName      string
		item            ReadItem
		// unpinned: StartRead is given no namespace (a read across every
		// namespace by a wildcard reader); the item is checked anyway.
		unpinned bool
		// empty: the answer holds no rows (Check gets no item).
		empty bool
		want  int // 0: no refusal
	}{
		{
			name:   "same holder, grant",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true);`,
			reader: 7, readerName: "reader", item: ReadItem{Namespace: "victim"},
		},
		{
			name:    "same holder, grant revoked",
			before:  `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true);`,
			between: `DELETE FROM namespace_permissions WHERE actor_id = 7;`,
			reader:  7, readerName: "reader", item: ReadItem{Namespace: "victim"}, want: http.StatusForbidden,
		},
		{
			// The new holder granted the reader access after it took the
			// name: the rows read may be the new holder's or the old one's,
			// so the answer is refused anyway.
			name:   "changed hands, new holder granted",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true);`,
			between: `DELETE FROM namespace_permissions WHERE namespace = 'victim'; DELETE FROM actors WHERE id = 5;
			          INSERT INTO actors (id, name) VALUES (11, 'victim');
			          INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true);`,
			reader: 7, readerName: "reader", item: ReadItem{Namespace: "victim"}, want: http.StatusConflict,
		},
		{
			name:   "changed hands, new holder shared the note",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by) VALUES ('victim', 'notes/', 7, true, 5);`,
			between: `DELETE FROM note_permissions WHERE owner_namespace = 'victim'; DELETE FROM actors WHERE id = 5;
			          INSERT INTO actors (id, name) VALUES (11, 'victim');
			          INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by) VALUES ('victim', 'notes/', 7, true, 11);`,
			reader: 7, readerName: "reader", item: ReadItem{Namespace: "victim", ShareSlug: &slug}, want: http.StatusConflict,
		},
		{
			name:    "no holder, then registered",
			before:  `INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true);`,
			between: `INSERT INTO actors (id, name) VALUES (11, 'victim');`,
			reader:  7, readerName: "reader", item: ReadItem{Namespace: "victim"}, want: http.StatusConflict,
		},
		{
			// A wildcard grant survives the delete: it reads any holder's
			// rows, but a holder change during the read still refuses.
			name:    "wildcard, explicit namespace, changed hands",
			before:  `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (2, '/', true);`,
			between: `DELETE FROM actors WHERE id = 5; INSERT INTO actors (id, name) VALUES (11, 'victim');`,
			reader:  2, readerName: "admin", item: ReadItem{Namespace: "victim"}, want: http.StatusConflict,
		},
		{
			name:   "wildcard, explicit namespace, same holder",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (2, '/', true);`,
			reader: 2, readerName: "admin", item: ReadItem{Namespace: "victim"},
		},
		{
			// A read across every namespace pins none; its items pass on a
			// live "/" grant.
			name:   "unpinned, wildcard",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (2, '/', true);`,
			reader: 2, readerName: "admin", item: ReadItem{Namespace: "victim"}, unpinned: true,
		},
		{
			// The "/" grant was revoked, the name changed hands and the new
			// holder granted the reader read: a plain grant does not cover
			// an unpinned item.
			name:   "unpinned, wildcard revoked, new holder granted",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (2, '/', true);`,
			between: `DELETE FROM namespace_permissions WHERE actor_id = 2; DELETE FROM actors WHERE id = 5;
			          INSERT INTO actors (id, name) VALUES (11, 'victim');
			          INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (2, 'victim', true);`,
			reader: 2, readerName: "admin", item: ReadItem{Namespace: "victim"}, unpinned: true, want: http.StatusForbidden,
		},
		{
			// A search result that came through a share: unpinned, passes
			// on the share.
			name:   "unpinned, share",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by) VALUES ('victim', 'notes/', 7, true, 5);`,
			reader: 7, readerName: "reader", item: ReadItem{Namespace: "victim", ShareSlug: &slug}, unpinned: true,
		},
		{
			// An answer with no rows is refused as a full one is.
			name:   "empty answer, changed hands",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true);`,
			between: `DELETE FROM namespace_permissions WHERE namespace = 'victim'; DELETE FROM actors WHERE id = 5;
			          INSERT INTO actors (id, name) VALUES (11, 'victim');`,
			reader: 7, readerName: "reader", item: ReadItem{Namespace: "victim"}, empty: true, want: http.StatusConflict,
		},
		{
			name:    "empty answer, own namespace deleted",
			before:  `INSERT INTO actors (id, name) VALUES (5, 'victim');`,
			between: `DELETE FROM actors WHERE id = 5;`,
			reader:  5, readerName: "victim", item: ReadItem{Namespace: "victim"}, empty: true, want: http.StatusConflict,
		},
		{
			name:   "share only, same holder",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by) VALUES ('victim', 'notes/', 7, true, 5);`,
			reader: 7, readerName: "reader", item: ReadItem{Namespace: "victim", ShareSlug: &slug},
		},
		{
			// A share does not cover a read the route did not take a slug
			// for.
			name:   "share only, no slug",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim'); INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by) VALUES ('victim', 'notes/', 7, true, 5);`,
			reader: 7, readerName: "reader", item: ReadItem{Namespace: "victim"}, want: http.StatusForbidden,
		},
		{
			name:    "own namespace, deleted and registered again",
			before:  `INSERT INTO actors (id, name) VALUES (5, 'victim');`,
			between: `DELETE FROM actors WHERE id = 5; INSERT INTO actors (id, name) VALUES (11, 'victim');`,
			reader:  5, readerName: "victim", item: ReadItem{Namespace: "victim"}, want: http.StatusConflict,
		},
		{
			name:   "own namespace, live",
			before: `INSERT INTO actors (id, name) VALUES (5, 'victim');`,
			reader: 5, readerName: "victim", item: ReadItem{Namespace: "victim"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool := readFenceDB(t, c.before)
			ctx := context.Background()
			var pinned []string
			if !c.unpinned {
				pinned = []string{c.item.Namespace}
			}
			fence, err := StartRead(ctx, pool, c.reader, c.readerName, pinned...)
			if err != nil {
				t.Fatal(err)
			}
			execAll(t, pool, c.between)
			var items []ReadItem
			if !c.empty {
				items = []ReadItem{c.item}
			}
			err = fence.Check(ctx, items...)
			status, code := apierr.StatusAndCode(err)
			switch {
			case c.want == 0 && err != nil:
				t.Errorf("refused: %v", err)
			case c.want != 0 && status != c.want:
				t.Errorf("answer %d %v, want %d", status, err, c.want)
			case c.want == http.StatusConflict && code != "NAMESPACE_DELETED":
				t.Errorf("code %q, want NAMESPACE_DELETED", code)
			case c.want != 0 && !strings.Contains(err.Error(), "nothing was returned"):
				t.Errorf("message %q", err.Error())
			}
		})
	}
}

// A read that failed with 404 gets the fence's refusal instead when the
// fence refuses, so the answer does not tell whether the new holder has the
// note; any other error, and a 404 the fence lets stand, pass through.
func TestReadFenceCheckNotFoundDB(t *testing.T) {
	pool := readFenceDB(t, `INSERT INTO actors (id, name) VALUES (5, 'victim');`)
	ctx := context.Background()
	notFound := apierr.New(http.StatusNotFound, "Note not found: x")
	item := ReadItem{Namespace: "victim"}

	live, err := StartRead(ctx, pool, 5, "victim", "victim")
	if err != nil {
		t.Fatal(err)
	}
	if got := live.CheckNotFound(ctx, notFound, item); got != notFound {
		t.Errorf("live 404: %v", got)
	}

	execAll(t, pool, `DELETE FROM actors WHERE id = 5; INSERT INTO actors (id, name) VALUES (11, 'victim');`)
	if _, code := apierr.StatusAndCode(live.CheckNotFound(ctx, notFound, item)); code != "NAMESPACE_DELETED" {
		t.Errorf("404 after reuse: code %q, want NAMESPACE_DELETED", code)
	}
	other := apierr.New(http.StatusInternalServerError, "boom")
	if got := live.CheckNotFound(ctx, other, item); got != other {
		t.Errorf("500 after reuse: %v", got)
	}
}

// Actor id 0 (no request actor) checks nothing and reads nothing.
func TestReadFenceNoActor(t *testing.T) {
	fence, err := StartRead(context.Background(), nil, 0, "", "victim")
	if err != nil {
		t.Fatal(err)
	}
	if err := fence.Check(context.Background(), ReadItem{Namespace: "victim"}); err != nil {
		t.Error(err)
	}
}
