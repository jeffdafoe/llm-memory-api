package notes

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
)

// PrefixConflict is a live note at a destination slug of a prefix move.
// id is that note and sourceID the note that would move onto it; neither is
// part of the response.
type PrefixConflict struct {
	Slug     string  `json:"slug"`
	Title    *string `json:"title"`
	id       int
	sourceID int
}

// PrefixPreview is a dry run of a prefix move.
type PrefixPreview struct {
	WouldMove int
	Conflicts []PrefixConflict
}

// PrefixMoved is the outcome of a prefix move.
type PrefixMoved struct {
	Moved, Skipped, Overwritten int
}

// MovePrefixInput is one prefix move. OverwriteSlugs are destination slugs
// to soft-delete first; any other conflict leaves its source note in place.
type MovePrefixInput struct {
	Namespace      string
	OldPrefix      string
	NewPrefix      string
	OverwriteSlugs []string
}

// prefixSources is the notes a prefix move takes: the id, stored slug and
// destination slug of each, index for index.
type prefixSources struct {
	ids                []int
	oldSlugs, newSlugs []string
}

// queryer is the one method of a pool or a transaction that the prefix-move
// reads use, so the dry run (on the pool) and the move (in its transaction)
// share them.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// PreviewMovePrefix is movePrefix with dryRun: how many notes are under the
// prefix (WouldMove counts them all, before conflicts skip or overwrite
// any) and which destination slugs already hold a live note. Nothing
// changes.
func (s *Service) PreviewMovePrefix(ctx context.Context, in MovePrefixInput) (PrefixPreview, error) {
	if err := s.checkPrefixMove(ctx, in); err != nil {
		return PrefixPreview{}, err
	}
	// The two reads run in one read-only REPEATABLE READ transaction, so
	// they see one snapshot. Each statement on its own would see the state
	// at its own start, and a rename between them could pair a source that
	// is gone with a conflict that came after it. No rows are locked.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return PrefixPreview{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return PrefixPreview{}, err
	}
	src, err := readPrefixSources(ctx, tx, in, false)
	if err != nil {
		return PrefixPreview{}, err
	}
	conflicts, err := readPrefixConflicts(ctx, tx, in.Namespace, src)
	if err != nil {
		return PrefixPreview{}, err
	}
	return PrefixPreview{WouldMove: len(src.ids), Conflicts: conflicts}, nil
}

// MovePrefix rewrites OldPrefix to NewPrefix on every live note under it in
// the namespace, with its chunks and sync mappings, in one transaction (the
// three must move together). The chunks and mappings take the note's exact
// new slug. A destination slug that already holds a live
// note is soft-deleted first when it is in OverwriteSlugs; otherwise the
// source note that collides with it stays where it is.
func (s *Service) MovePrefix(ctx context.Context, in MovePrefixInput) (PrefixMoved, error) {
	if err := s.checkPrefixMove(ctx, in); err != nil {
		return PrefixMoved{}, err
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return PrefixMoved{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	// Lock the notes that move before anything else, and plan the move from
	// the slugs read under the lock. FOR UPDATE waits for a concurrent rename
	// or delete of one of them to commit, then re-reads the row and re-checks
	// the WHERE, so the slugs are current, and they stay so until this
	// transaction ends. A plan made before the lock could pair a note with a
	// destination that a rename has since taken it away from, and then
	// overwrite a note that no longer collides with anything.
	src, err := readPrefixSources(ctx, tx, in, true)
	if err != nil {
		return PrefixMoved{}, err
	}

	// Lock the live notes that the caller named for overwrite and that sit
	// at a destination. FOR UPDATE re-checks this WHERE after a wait too: a
	// named note that was renamed or deleted meanwhile drops out. A locked
	// one stays live at its slug until this transaction ends, so the
	// conflict read below sees it as it is when it is soft-deleted.
	// Approval is by slug, as the caller gives it: a named note that a
	// rename took to another named destination is still approved there.
	locked := map[int]bool{}
	if len(in.OverwriteSlugs) > 0 && len(src.ids) > 0 {
		rows, err := tx.Query(ctx, `
            SELECT id FROM documents
            WHERE namespace = $1 AND deleted_at IS NULL
              AND LOWER(slug) IN (SELECT LOWER(t) FROM unnest($2::text[]) t)
              AND LOWER(slug) IN (SELECT LOWER(n) FROM unnest($3::text[]) n)
            FOR UPDATE
        `, in.Namespace, in.OverwriteSlugs, src.newSlugs)
		if err != nil {
			return PrefixMoved{}, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil {
			return PrefixMoved{}, err
		}
		for _, id := range ids {
			locked[id] = true
		}
	}

	// Unlocked conflicts are not re-checked: at worst a source stays put that
	// could have moved. That includes a named note that was renamed away
	// while this move waited, with another note created at its slug in the
	// same transaction: the new note was not locked, so it is a conflict the
	// caller did not approve, and its source stays.
	conflicts, err := readPrefixConflicts(ctx, tx, in.Namespace, src)
	if err != nil {
		return PrefixMoved{}, err
	}
	moving, overwrites, skipped := planPrefixMove(src.ids, conflicts, locked)
	overwriteIDs := make([]int, len(overwrites))
	overwriteSlugs := make([]string, len(overwrites))
	for i, c := range overwrites {
		overwriteIDs[i] = c.id
		overwriteSlugs[i] = c.Slug
	}

	ids, oldSlugs, newSlugs := []int{}, []string{}, []string{}
	for i, id := range src.ids {
		if moving[id] {
			ids = append(ids, id)
			oldSlugs = append(oldSlugs, src.oldSlugs[i])
			newSlugs = append(newSlugs, src.newSlugs[i])
		}
	}

	// The overwritten notes are soft-deleted by id, with their chunks (which
	// match a note's slug without case). The slugs are the ones read under
	// the lock.
	if len(overwriteIDs) > 0 {
		if _, err := tx.Exec(ctx, `
                UPDATE documents SET deleted_at = NOW()
                WHERE id = ANY($1)
            `, overwriteIDs); err != nil {
			return PrefixMoved{}, err
		}
		if _, err := tx.Exec(ctx, `
                DELETE FROM memory_chunks
                WHERE namespace = $1
                  AND LOWER(source_file) IN (SELECT LOWER(t) FROM unnest($2::text[]) t)
            `, in.Namespace, overwriteSlugs); err != nil {
			return PrefixMoved{}, err
		}
	}

	// The chunks move by id, with every destination computed in this one
	// statement, before any note's slug changes. A moved note's chunks
	// (matched without case) take its exact new slug; chunks under the old
	// prefix with no live note (raw ingests) move by the prefix. Decided
	// after the notes moved, a raw chunk could pass for a moved note's chunk
	// at that note's new slug, or the other way round. A skipped note's
	// chunks have their live note and stay. unnest of two arrays pairs them
	// up row by row: (old_slug, new_slug).
	if _, err := tx.Exec(ctx, `
            UPDATE memory_chunks mc
            SET source_file = x.dest
            FROM (
                SELECT c.id, m.new_slug AS dest
                FROM memory_chunks c
                JOIN unnest($5::text[], $6::text[]) AS m(old_slug, new_slug)
                  ON LOWER(c.source_file) = LOWER(m.old_slug)
                WHERE c.namespace = $1
                UNION ALL
                SELECT c.id, $3 || substring(c.source_file FROM cut.k + 1)
                FROM memory_chunks c
                `+prefixCut("c.source_file", "$2")+`
                WHERE c.namespace = $1 AND LOWER(c.source_file) LIKE LOWER($4) || '%'
                  AND NOT EXISTS (
                      SELECT 1 FROM documents d
                      WHERE d.namespace = c.namespace
                        AND LOWER(d.slug) = LOWER(c.source_file)
                        AND d.deleted_at IS NULL
                  )
            ) x
            WHERE mc.id = x.id
        `, in.Namespace, in.OldPrefix, in.NewPrefix, memory.EscapeLikePattern(in.OldPrefix), oldSlugs, newSlugs); err != nil {
		return PrefixMoved{}, err
	}

	// The notes move by id, to the destinations read under the lock.
	if _, err := tx.Exec(ctx, `
            UPDATE documents d
            SET slug = m.new_slug, updated_at = NOW()
            FROM unnest($1::int[], $2::text[]) AS m(id, new_slug)
            WHERE d.id = m.id
        `, ids, newSlugs); err != nil {
		return PrefixMoved{}, err
	}

	// Sync mappings follow the moved notes to their exact new slug.
	// note_synchronization is unique per actor, namespace and slug by exact
	// case, so per actor at most one mapping of a note moves: the one spelled
	// like the note, else the oldest (lowest id). The others, and a mapping
	// whose actor already maps the new slug, stay; the next sync drops the
	// old file.
	if _, err := tx.Exec(ctx, `
            UPDATE note_synchronization src
            SET slug = m.new_slug
            FROM unnest($2::text[], $3::text[]) AS m(old_slug, new_slug)
            WHERE src.namespace = $1 AND LOWER(src.slug) = LOWER(m.old_slug)
              AND NOT EXISTS (
                  SELECT 1 FROM note_synchronization twin
                  WHERE twin.actor_id = src.actor_id
                    AND twin.namespace = src.namespace
                    AND LOWER(twin.slug) = LOWER(src.slug)
                    AND twin.id <> src.id
                    AND (
                        (twin.slug = m.old_slug AND src.slug <> m.old_slug)
                        OR ((twin.slug = m.old_slug) = (src.slug = m.old_slug) AND twin.id < src.id)
                    )
              )
              AND NOT EXISTS (
                  SELECT 1 FROM note_synchronization dst
                  WHERE dst.actor_id = src.actor_id
                    AND dst.namespace = src.namespace
                    AND dst.slug = m.new_slug
              )
        `, in.Namespace, oldSlugs, newSlugs); err != nil {
		return PrefixMoved{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return PrefixMoved{}, err
	}
	return PrefixMoved{Moved: len(ids), Skipped: skipped, Overwritten: len(overwriteIDs)}, nil
}

// planPrefixMove decides which sources move and which conflicting notes are
// overwritten. locked holds the notes that the caller named for overwrite,
// locked by this move. A source moves when it is not itself overwritten
// and its destination is free or holds a locked note. A note is
// overwritten only when a source that moves lands on it. skipped counts
// the sources that stay where they are and stay live.
//
// The rules depend on each other, because a source can sit at another
// source's destination: a move of "a/" to the root takes "a/a/x" onto
// "a/x", and "a/x" onto "x". With "a/x" and "x" both named, "a/x" is
// overwritten, so it does not move, so "x" stays. Each note is at the
// destination of at most one source (destinations are unique without
// case), so the dependencies form chains, followed here from the source
// whose own slug is no source's destination.
func planPrefixMove(sourceIDs []int, conflicts []PrefixConflict, locked map[int]bool) (moving map[int]bool, overwrites []PrefixConflict, skipped int) {
	// conflictsOf: a source's conflicts (one, unless an ICU collation makes
	// two notes match one destination). landsOn: the sources whose
	// destination holds a note.
	conflictsOf := map[int][]PrefixConflict{}
	landsOn := map[int][]int{}
	for _, c := range conflicts {
		conflictsOf[c.sourceID] = append(conflictsOf[c.sourceID], c)
		landsOn[c.id] = append(landsOn[c.id], c.sourceID)
	}

	moving = map[int]bool{}
	decided := map[int]bool{}
	visiting := map[int]bool{}
	// moves decides one source, after the sources that land on it. A cycle
	// (not possible with a prefix rewrite, which a nested destination
	// cannot make) leaves its sources in place.
	var moves func(id int) bool
	moves = func(id int) bool {
		if decided[id] {
			return moving[id]
		}
		if visiting[id] {
			return false
		}
		visiting[id] = true
		result := true
		for _, other := range landsOn[id] {
			if moves(other) {
				// Another source lands here: this note is overwritten.
				result = false
			}
		}
		for _, c := range conflictsOf[id] {
			if !locked[c.id] {
				result = false
			}
		}
		visiting[id] = false
		decided[id] = true
		moving[id] = result
		return result
	}

	overwritten := map[int]bool{}
	for _, id := range sourceIDs {
		if !moves(id) {
			continue
		}
		for _, c := range conflictsOf[id] {
			if !overwritten[c.id] {
				overwritten[c.id] = true
				overwrites = append(overwrites, c)
			}
		}
	}
	for _, id := range sourceIDs {
		if !moving[id] && !overwritten[id] {
			skipped++
		}
	}
	return moving, overwrites, skipped
}

// checkPrefixMove validates the prefixes and refuses a destination nested
// under the source.
func (s *Service) checkPrefixMove(ctx context.Context, in MovePrefixInput) error {
	if err := ValidateSlug(in.OldPrefix, false, true); err != nil {
		return err
	}
	if in.NewPrefix == "" {
		return nil
	}
	if err := ValidateSlug(in.NewPrefix, false, true); err != nil {
		return err
	}
	// A move into itself or under itself would rewrite a moved note again
	// (it is still in the source range). A move to the root ("") never nests.
	// Prefixes compare without case, as slugs do; a rename that only changes
	// the prefix's case ("notes/" to "Notes/") is allowed. Postgres does the
	// lowercasing, so the guard follows the same collation as the queries
	// that pick the notes (Go's strings.ToLower can disagree, e.g. with a
	// Turkish collation).
	var sameIgnoringCase, nested bool
	if err := s.DB.QueryRow(ctx,
		"SELECT LOWER($1) = LOWER($2), starts_with(LOWER($2), LOWER($1))",
		in.OldPrefix, in.NewPrefix).Scan(&sameIgnoringCase, &nested); err != nil {
		return err
	}
	caseOnly := sameIgnoringCase && in.NewPrefix != in.OldPrefix
	if nested && !caseOnly {
		return apierr.New(http.StatusBadRequest,
			`Cannot move prefix "`+in.OldPrefix+`" to "`+in.NewPrefix+`": the destination is the same as, or nested under, the source.`)
	}
	return nil
}

// prefixCut is a LATERAL join, for a FROM list that has the slug column
// col, that gives cut.k: the length of col's own copy of the prefix in the
// parameter prefixParam, which is the fewest leading characters of col
// whose LOWER is LOWER(prefix). The rest of col starts at cut.k + 1.
//
// The length of the caller's prefix is not always that length. Under an ICU
// collation LOWER can change the number of characters: in "en-US", "İ"
// lowers to "i" and a combining dot (U+0307). The stored "İ/x" is then under
// the prefix "i̇/" (3 characters), but its own copy of the prefix is "İ/"
// (2 characters).
//
// A slug with no such k gets no row from the join and drops out. That can
// happen only when LOWER of a part of the slug differs from the start of
// LOWER of the whole slug (a Greek final sigma), and such a note then does
// not move.
func prefixCut(col, prefixParam string) string {
	return `CROSS JOIN LATERAL (
                    SELECT k FROM generate_series(1, length(` + col + `)) AS k
                    WHERE LOWER(left(` + col + `, k)) = LOWER(` + prefixParam + `)
                    ORDER BY k LIMIT 1
                ) AS cut`
}

// readPrefixSources reads the live notes under in.OldPrefix and the
// destination slug of each. With lock set, the notes are locked FOR UPDATE.
func readPrefixSources(ctx context.Context, q queryer, in MovePrefixInput, lock bool) (prefixSources, error) {
	sql := `
        SELECT id, slug FROM documents
        WHERE namespace = $1 AND LOWER(slug) LIKE LOWER($2) || '%' AND deleted_at IS NULL`
	if lock {
		sql += `
        FOR UPDATE`
	}
	rows, err := q.Query(ctx, sql, in.Namespace, memory.EscapeLikePattern(in.OldPrefix))
	if err != nil {
		return prefixSources{}, err
	}
	var ids []int
	var slugs []string
	for rows.Next() {
		var id int
		var slug string
		if err := rows.Scan(&id, &slug); err != nil {
			rows.Close()
			return prefixSources{}, err
		}
		ids = append(ids, id)
		slugs = append(slugs, slug)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return prefixSources{}, err
	}
	if len(ids) == 0 {
		return prefixSources{}, nil
	}

	// The destinations are worked out in a second statement, from the slugs
	// that the first one returned. Under FOR UPDATE those are the slugs as
	// locked, after any wait.
	rows, err = q.Query(ctx, `
        SELECT s.id, s.slug, $3 || substring(s.slug FROM cut.k + 1)
        FROM unnest($1::int[], $2::text[]) WITH ORDINALITY AS s(id, slug, ord)
        `+prefixCut("s.slug", "$4")+`
        ORDER BY s.ord
    `, ids, slugs, in.NewPrefix, in.OldPrefix)
	if err != nil {
		return prefixSources{}, err
	}
	defer rows.Close()
	src := prefixSources{}
	for rows.Next() {
		var id int
		var oldSlug, newSlug string
		if err := rows.Scan(&id, &oldSlug, &newSlug); err != nil {
			return prefixSources{}, err
		}
		src.ids = append(src.ids, id)
		src.oldSlugs = append(src.oldSlugs, oldSlug)
		src.newSlugs = append(src.newSlugs, newSlug)
	}
	return src, rows.Err()
}

// readPrefixConflicts lists the live notes at the destination slugs of src,
// matched without case. A note at its own destination (a rename that only
// changes case) is not a conflict.
func readPrefixConflicts(ctx context.Context, q queryer, namespace string, src prefixSources) ([]PrefixConflict, error) {
	conflicts := []PrefixConflict{}
	if len(src.ids) == 0 {
		return conflicts, nil
	}
	rows, err := q.Query(ctx, `
        SELECT d.id, d.slug, d.title, m.source_id
        FROM unnest($2::int[], $3::text[]) AS m(source_id, new_slug)
        JOIN documents d
          ON d.namespace = $1
          AND LOWER(d.slug) = LOWER(m.new_slug)
          AND d.deleted_at IS NULL
          AND d.id <> m.source_id
        ORDER BY d.slug
    `, namespace, src.ids, src.newSlugs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c PrefixConflict
		if err := rows.Scan(&c.id, &c.Slug, &c.Title, &c.sourceID); err != nil {
			return nil, err
		}
		conflicts = append(conflicts, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return conflicts, nil
}
