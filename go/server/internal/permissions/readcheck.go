package permissions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
)

// ReadItem is one namespace whose rows a read's answer holds, as
// ReadFence.Check checks it. ShareSlug is the note's slug when the route's
// access check also accepts a live note share of it (note_permissions) in
// place of a namespace grant, as read_note and the searches across
// namespaces do; nil when only a namespace grant counts.
type ReadItem struct {
	Namespace string
	ShareSlug *string
}

// readQuerier is the part of a pool that a ReadFence uses.
type readQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ReadFence holds a read to the accounts it read from. A route starts it
// right before its read (StartRead), with every namespace the read may read,
// and checks it after its last read and before its answer goes out
// (Check); when Check refuses, nothing that was read is returned.
//
// Why: the route's access check runs before the read, and in its own
// namespace a caller needs no grant, only its name (HasAccess). When the
// admin actor delete of the caller's account commits during the request, a
// new account can register the name (actors.ClaimNamespace) and save notes,
// and the read would return them. A grantee has the same window: its check
// can answer from a grant cached before the delete (the delete removes
// every non-wildcard grant and every share on the erased namespace, and
// clears the cache only after its commit).
//
// What Check checks, for every namespace given to StartRead whether or not
// the answer holds rows of it (so an empty answer is refused as a full one
// is), and for every item it is given:
//   - The reader's own namespace: the session's actor id still holds the
//     name, else 409 NAMESPACE_DELETED. Ids are never reused, so once this
//     fails it stays failed: a read that returned a new account's row ran
//     after the delete committed, and so does this check.
//   - Another namespace given to StartRead: the actor that held the name
//     right before the read (0 for none) still holds it at the check, else
//     409; and the reader has read access to it at the check (a grant on it
//     or on "/", or a live read share of each item's slug to the reader or
//     to everyone), else 403. Both are read in one statement, so they hold
//     at one point. The same holder before and after the read means the
//     rows are that account's; a grant or share found then was made while
//     it held the name (the delete removes them), so it is real access to
//     those rows. A namespace that changed hands during the read is refused
//     even when the new holder has since granted access.
//   - A namespace not given to StartRead: a read across every namespace by
//     a wildcard reader, or a search result that came through a note share
//     matched in the search's own statement. It has no holder to compare,
//     so only access that does not depend on the holder counts: a "/" grant
//     at the check (which may read any holder's rows, and which the delete
//     does not remove), or a live read share of the item's slug. A plain
//     namespace grant does not.
//
// Not covered: a name that no actor held before the read, was registered,
// written and deleted during the read, and is unheld again at the check
// looks unchanged (holder 0 both times). The rows of that short-lived
// account could then pass for a "/" reader, which may read them anyway, or
// on a grant made on the name after its delete. Closing it would need a
// per-name generation that outlives the delete.
//
// The guarantee holds at the check. Nothing keeps the access live until the
// answer is written: a revoke, or a delete, that commits after the check
// does not stop it, as with any access check before a write.
type ReadFence struct {
	q         readQuerier
	actorID   int
	actorName string
	// own is set when StartRead was given the reader's own namespace.
	own bool
	// holders is the id of the actor that held each other namespace right
	// before the read, 0 when none did.
	holders map[string]int
}

// StartRead begins a read fence for the reader (its session's actor id and
// name), reading the holder of each namespace the read may read, except
// the reader's own (held by the session's id): one small query, none when
// there is nothing else to read. actorID 0 (no request actor) gives a fence
// that checks nothing.
func StartRead(ctx context.Context, q readQuerier, actorID int, actorName string, namespaces ...string) (*ReadFence, error) {
	f := &ReadFence{q: q, actorID: actorID, actorName: actorName, holders: map[string]int{}}
	if actorID == 0 {
		return f, nil
	}
	var others []string
	for _, ns := range namespaces {
		if ns == actorName && actorName != "" {
			f.own = true
			continue
		}
		if _, seen := f.holders[ns]; seen {
			continue
		}
		f.holders[ns] = 0
		others = append(others, ns)
	}
	if len(others) == 0 {
		return f, nil
	}
	rows, err := q.Query(ctx, "SELECT name, id FROM actors WHERE name = ANY($1::text[])", others)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var id int
		if err := rows.Scan(&name, &id); err != nil {
			return nil, err
		}
		f.holders[name] = id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return f, nil
}

// Check runs the fence's checks (ReadFence says what they are) for every
// namespace StartRead was given and for the items the answer holds. nil:
// the answer may go out.
func (f *ReadFence) Check(ctx context.Context, items ...ReadItem) error {
	if f.actorID == 0 {
		return nil
	}
	own := f.own
	type key struct {
		ns   string
		slug string
		has  bool
	}
	seen := map[key]bool{}
	var keys []key
	add := func(k key) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	given := map[string]bool{}
	for _, it := range items {
		if f.actorName != "" && it.Namespace == f.actorName {
			own = true
			continue
		}
		k := key{ns: it.Namespace}
		if it.ShareSlug != nil {
			k.slug, k.has = *it.ShareSlug, true
		}
		add(k)
		given[it.Namespace] = true
	}
	// Every other namespace the read may have read, with no slug: a pinned
	// namespace is checked whether or not the answer holds its rows. One
	// that has items is checked through them (with their slugs, which a
	// share may cover).
	for ns := range f.holders {
		if !given[ns] {
			add(key{ns: ns})
		}
	}

	if own {
		var name string
		err := f.q.QueryRow(ctx, "SELECT name FROM actors WHERE id = $1", f.actorID).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return NamespaceDeletedOnReadError(f.actorName)
		}
		if err != nil {
			return err
		}
		if name != f.actorName {
			return NamespaceDeletedOnReadError(f.actorName)
		}
	}
	if len(keys) == 0 {
		return nil
	}

	// In name order, then slug order, so the answer does not depend on map
	// order: the first refusal in that order is the one returned.
	slices.SortFunc(keys, func(a, b key) int {
		return cmp.Or(cmp.Compare(a.ns, b.ns), cmp.Compare(a.slug, b.slug), boolOrder(a.has, b.has))
	})
	namespaces := make([]string, len(keys))
	slugs := make([]*string, len(keys))
	for i, k := range keys {
		namespaces[i] = k.ns
		if k.has {
			s := k.slug
			slugs[i] = &s
		}
	}

	// One statement, one snapshot: per item, the actor that holds the name
	// now (0 for none), whether the reader holds a read grant on the name,
	// whether it holds one on "/", and, for an item with a slug, whether a
	// live read share covers the slug for the reader or for everyone. WITH
	// ORDINALITY keeps the input order, so row i is item i.
	rows, err := f.q.Query(ctx, `SELECT COALESCE(a.id, 0),
            EXISTS (SELECT 1 FROM namespace_permissions p
                     WHERE p.actor_id = $1 AND p.can_read = true AND p.namespace = i.ns),
            EXISTS (SELECT 1 FROM namespace_permissions p
                     WHERE p.actor_id = $1 AND p.can_read = true AND p.namespace = '`+WildcardNamespace+`'),
            i.slug IS NOT NULL AND EXISTS (SELECT 1 FROM note_permissions np
                     WHERE np.owner_namespace = i.ns
                       AND `+ShareCovers("np.slug_pattern", "i.slug")+`
                       AND (np.grantee_actor_id = $1 OR np.grantee_actor_id IS NULL)
                       AND np.revoked_at IS NULL AND np.can_read = true)
         FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS i(ns, slug, n)
         LEFT JOIN actors a ON a.name = i.ns
         ORDER BY i.n`, f.actorID, namespaces, slugs)
	if err != nil {
		return err
	}
	type state struct {
		holder   int
		granted  bool
		wildcard bool
		shared   bool
	}
	states, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (state, error) {
		var s state
		err := row.Scan(&s.holder, &s.granted, &s.wildcard, &s.shared)
		return s, err
	})
	if err != nil {
		return err
	}
	if len(states) != len(keys) {
		return fmt.Errorf("read fence: %d rows for %d items", len(states), len(keys))
	}
	for i, k := range keys {
		s := states[i]
		before, pinned := f.holders[k.ns]
		if pinned && before != s.holder {
			return NamespaceDeletedOnReadError(k.ns)
		}
		// With no holder to compare, a grant on the name may have been made
		// by an account that took it during the read, so only access that
		// does not depend on the holder counts.
		access := s.wildcard || s.shared
		if pinned {
			access = access || s.granted
		}
		if !access {
			return ReadAccessGoneError(f.actorName, k.ns)
		}
	}
	return nil
}

// boolOrder orders false before true, for a sort.
func boolOrder(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return 1
	}
	return -1
}

// CheckNotFound is Check for a read that failed: a 404 (the note is not
// there) is a data-dependent answer too, so when the fence refuses, its
// refusal is returned instead, and a reader whose namespace changed hands
// gets the same answer whether or not the new account has the note. Any
// other error is returned as it is.
func (f *ReadFence) CheckNotFound(ctx context.Context, readErr error, items ...ReadItem) error {
	if status, _ := apierr.StatusAndCode(readErr); status != http.StatusNotFound {
		return readErr
	}
	if err := f.Check(ctx, items...); err != nil {
		return err
	}
	return readErr
}

// NamespaceDeletedOnReadError is the fence's refusal when the namespace's
// account is not the one that held it before the read: 409, as a write
// answers that lost to the actor delete (memory.NamespaceDeletedError), with
// the same code.
func NamespaceDeletedOnReadError(namespace string) error {
	return apierr.WithCode(http.StatusConflict, "NAMESPACE_DELETED",
		`Namespace "`+namespace+`" was deleted during this read; nothing was returned.`)
}

// ReadAccessGoneError is the fence's refusal when the reader no longer has
// read access: 403, the answer the route's own check gives the reader now.
func ReadAccessGoneError(actorName, namespace string) error {
	return apierr.New(http.StatusForbidden,
		fmt.Sprintf("Actor \"%s\" no longer has read access to namespace \"%s\"; nothing was returned.", actorName, namespace))
}
