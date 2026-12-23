package notes

import (
	"context"
	"errors"
	"net/http"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// moveFolderLockClass is the first key of the two-key advisory lock of a
// namespace's folder moves (the second key is hashtext of the namespace).
// Keys follow <ticket number>001 and are never reused. The value lives in
// the memory package, which the ingest needs it in and which cannot import
// this one.
//
// The rule. MovePrefix holds the lock exclusive, so one folder move runs at
// a time per namespace. Every write that can make a note live at a slug, or
// put chunks at a source file, holds it shared until it commits
// (memory.LockNamespacesShared): Save, Restore, Move (both namespaces) and
// the ingest (memory ingestOnce, which Ingest and IngestDocument run). A
// folder move checks where its raw chunk files land and then moves them;
// with the lock, no such write can land between the two. The admin actor
// delete holds it exclusive (memory.LockNamespacesExclusive) for each
// namespace it empties, so it runs alone in them: it deletes chunks before
// documents, the reverse of a folder move and of the ingest, and with the
// lock shared it could deadlock with an ingest of a note there. Delete,
// Edit and the memory chunk delete and cleanup (memory.DeleteFor,
// CleanupFor) hold it shared too, for the owner fence below, though they
// change no slug or chunk key. The other writes that only remove notes or
// chunks (the retention jobs, the admin reindex's delete) and writes that
// change no slug, liveness or chunk key (last_accessed, enrichment
// metadata, the re-embed) do not take it, and have no owner fence: they
// write for no caller in a namespace. The retention jobs, last_accessed and
// the re-embed write rows by id; the admin reindex rebuilds the index of
// every namespace (or a slug prefix in all of them) from the live notes,
// by id. The enrichment's metadata write runs in the background after a
// save and finds the note by namespace and slug; a note that a new account
// saved at that slug in the meantime gets the cognitive_type tag worked out
// from the earlier text, a derived tag only (accepted, LLM-1103).
//
// The erasure fence. The admin actor delete removes every row keyed by the
// names of the namespaces it empties (GDPR Art. 17): their documents and
// chunks, the grants on them (namespace_permissions), the shares out of
// them (note_permissions), the sync mappings (note_synchronization), the
// usage rows (namespace_usage), and the issuer's name on invites
// (invite_codes.created_by). A row one of these writes put there after the
// delete's commit would survive it, and would attach to a later account
// that signs up with the name. So every write that can create or recreate
// such a row holds the namespace's lock shared and, under it, checks that
// the actor that held the name when the write read it (before its
// transaction) still holds it, by id (memory.CheckNamespaceOwners); if not,
// it writes nothing and answers 409 NAMESPACE_DELETED. These writes are
// Save and Move (the target; their usage row comes with the note), the
// plain memory Ingest, the namespace-permission save (each namespace it
// names), the note-share create, the sync-mapping save, the invite
// approval and generation (the issuer's own name, by its session id), and
// the auto-approved access request (its invite's issuer, the "system"
// actor).
// Save takes the id from its caller when the caller gives one
// (SaveInput.NamespaceActorID) and reads it itself only when not. Callers
// that decide to write long before they save give the id they read then:
// the dream and the people consolidation (the agent row, before the model
// calls), a virtual agent's transcript and learnings (the agent row it
// loaded before its model call), the sim distill (the agent row read before
// it narrates the day), the memory sync and an agent's REST or MCP save
// into its own namespace (the session's actor), and the welcome note after
// registration or an admin create (the new actor). Without that, a save
// that reads after the delete's commit sees a name no actor holds and
// writes; with it, the save is held to the read its caller made.
// A route that writes into a namespace for its caller reads the
// namespace's actor before its access check (memory.ReadTargetActor) and
// passes it on: the REST and MCP note save and move, the admin note save
// and move, the plain memory ingest route (SaveInput.NamespaceActorID,
// MoveInput.TargetActorID, memory.IngestFence), and the note-share create.
// In the caller's own namespace each of these routes passes the caller's
// session actor id instead of a read by name (the session gives the id and
// the name together), so a self-write is held to the caller's own account.
//
// The owner fence. A write on a note that already exists needs the same
// check for another reason: after the delete's commit a new account can
// register the name and write notes at the same slugs, and a request
// checked before the commit would then act on them. So the routes that
// delete, edit, restore, move or folder-move a note read the namespace's
// actor the same way (the session's id in the caller's own namespace) and
// pass it with the caller (Fence; MoveInput.SourceActorID for a move's
// source). DeleteFor, Edit, RestoreFor and MovePrefix check it under the
// lock, then the caller's access (below); Move checks the source's actor
// with the target's. Refused: 409 NAMESPACE_DELETED or 403, nothing
// changed. The REST, MCP and admin note routes and the memory sync's
// prune pass it (a prune refused this way stops the sync), and the REST
// memory delete and cleanup routes pass the same two values to
// memory.DeleteFor and CleanupFor (memory.IngestFence).
//
// The grant re-check. Such a route's access check reads the caller's
// grants before the write's transaction, with no lock, and the delete
// removes the grants on the namespace and the shares out of it. A grantee
// whose check saw the grant before the commit but whose owner read came
// after it (a check answered from grants cached before the commit, which
// the delete clears only after it) would write. So the same writes, when they
// write for a caller (SaveInput.Writer, MoveInput.Writer, the IngestFence
// writer, the share create), check the caller's access again against the
// database under the lock, right after the owner check
// (permissions.RecheckAccess): a grant on the namespace or a wildcard
// grant with the operation's flag, or, for the admin and MCP note save,
// delete and edit, a live share of the slug; a Move checks its target and
// its source. The fenced writes on existing notes (Fence) re-check the
// same way, delete with the delete flag. Nothing
// left: 403, nothing written. This holds against the actor delete, which
// holds the lock exclusive; a plain grant revoke takes no lock the write
// holds, so one that commits after the re-check does not stop the write. A write into
// the caller's own namespace is not checked again, and a wildcard grant,
// which the delete does not remove, still passes; for those the owner check
// is the fence.
//
// Under the shared lock the delete has either not started, and then waits
// for the write and removes its row, or has committed, and the check
// refuses. A name no actor held at the read is not checked: such a
// namespace ("shared", a new name) is not one the delete erases, and the
// database cannot tell an erased name from an unused one. The guarantee is
// therefore for a write whose read saw the erased actor (before the
// delete's commit); one that reads after it writes as to a name never used,
// or for the actor that registered the name since. The other usage
// writes need no check: Edit, Delete, the decay retire and retention
// charge usage only after they changed a documents row of that namespace
// in the same transaction, and the delete removes those rows first.
// Restore and the note re-index (IngestDocument) likewise act only on a
// documents row they find under the lock.
//
// The lock order, in each transaction:
//  1. the folder-move lock (several namespaces in the order of their keys);
//     nothing comes before it. The erasure fence's check of the actors
//     and the re-check of the writer's grant come right after it; they
//     are plain reads and take no row lock;
//  2. the actor delete's actors rows (FOR UPDATE). A save waits for them
//     while it holds the lock shared: the foreign-key check of
//     created_by_actor_id waits for a locked actors row;
//  3. documents rows (UPDATE, FOR UPDATE) and, in the ingest, the agent's
//     agent_configuration row (FOR SHARE);
//  4. the ingest's per-file lock (memory ingestLockClass), which the ingest
//     takes for its one key and a note Move for its source and target keys
//     (memory.LockIngestKeys, in the order of their hashed keys);
//  5. memory_chunks rows;
//  6. namespace_usage rows, last. Every usage write happens inside the
//     transaction that changes the documents, after its document and chunk
//     writes, as the last row lock: Save, Delete, Restore and Edit
//     (addUsage, chargeUsage), a Move to another namespace (moveUsage), a
//     folder move that overwrites notes (MovePrefix), the decay retire
//     (cleanup.Job.retireNote) and conversation retention
//     (cleanup.Job.retireStage). The usage recount (RecountUsage) takes the
//     folder-move lock shared and then one usage row, and no documents row
//     lock. A write with two or more usage rows takes
//     them in namespace order (Go string order, strings.Compare): Move's two
//     rows, and retention's one row per namespace it retired notes in. The
//     other usage writes take one row. After its first usage row a write
//     waits for nothing but a later usage row in that order, and then
//     commits; so among these writes the usage rows add no cycle. This is
//     not a global order: the actor delete takes its usage rows before
//     other locks (below), and older cycles over documents and chunks rows
//     remain, which the actor delete retries. The
//     waits are not short in every case: writes in one namespace queue on
//     its row, each until the one ahead commits, and the one ahead can be
//     a Move or retention waiting for its next usage row, or the actor
//     delete (below). A waiting write keeps its earlier locks while it
//     waits.
//
// The actor delete then deletes its namespaces' chunks before their
// documents, against 3 and 5; it can, because its exclusive lock keeps out
// every write that takes the folder-move lock. It deletes the usage rows of
// its namespaces in the order it reads them, not namespace order, each
// after that namespace's documents, so it holds a usage row while it goes
// on to the next namespace. The exclusive lock keeps out every Save,
// Restore, Move, Delete and Edit that touches those namespaces. Retention takes no folder-move lock,
// but it holds the documents rows it retires in a namespace before it
// takes that namespace's usage row, so the delete waits at that
// namespace's documents and never holds a usage row retention holds or
// waits for. The two can still deadlock over documents and chunks rows,
// even in one namespace: retention holds a note's row and waits for its
// chunks, which the delete holds while it waits for the row. Postgres then
// rolls one back, and the delete runs again (below) or retention runs
// again at its next pass. It reads the namespaces before
// the lock without a row lock, and starts again when the actor's virtual
// agents changed before it locked their rows.
//
// No transaction takes the folder-move lock after any other lock, and no
// caller holds a transaction open while it calls one of these writes
// (Save's re-index runs after its commit), so an exclusive holder and a
// write cannot deadlock over the rows of a locked namespace: whichever gets
// the namespace lock first runs to its commit. A write that found its row
// before the lock checks it again under the lock: the ingest re-reads the
// note's namespace and starts again when it changed, Save's upsert and
// Restore write only a row still at their namespace and slug.
//
// The order does not cover the actor delete's other rows. It also clears
// created_by_actor_id on documents in namespaces whose locks it does not
// take, and removes the actor's rows in many other tables (chat, mail,
// discussions, permissions, logs), which other writers lock in their own
// orders: another actor delete, a document creation or a write that names
// the actor, a purge job over many actors. Such a pair can deadlock. The
// delete orders itself only against the transactions that open or close a
// discussion (admin.lockActorDiscussions). For the others it runs again
// (admin.actorsDelete): an attempt that fails with "deadlock detected", or
// with a foreign-key error from a row another actor added during the
// attempt, is rolled back whole and run again, up to three attempts in all.
const moveFolderLockClass = memory.MoveFolderLockClass

// PrefixConflict is a live note at a destination slug of a prefix move.
// id is that note and sourceID the note that would move onto it; neither is
// part of the response. With incoming set, the note at id is another source
// whose own destination has the same LOWER key as sourceID's, and Slug is
// that destination: the two would collide on the unique index, so neither
// can move. An overwrite cannot clear it.
type PrefixConflict struct {
	Slug     string  `json:"slug"`
	Title    *string `json:"title"`
	id       int
	sourceID int
	incoming bool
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
	// Fence is who the move is for: the move changes nothing when its actor
	// no longer holds the namespace or its writer no longer holds write,
	// read and delete there (permissions.MoveSourceOps). The zero Fence
	// checks nothing. The dry run ignores it: its routes require read and
	// run a read fence around it instead.
	Fence Fence
}

// prefixSources is the notes a prefix move takes: the id, stored slug and
// destination slug of each, index for index.
type prefixSources struct {
	ids                []int
	oldSlugs, newSlugs []string
}

// rawChunkMoves is the raw chunk files a prefix move takes (chunks under
// the prefix with no live note): each file name as stored, and its
// destination, index for index.
type rawChunkMoves struct {
	oldFiles, newFiles []string
}

// queryer is the one method of a pool or a transaction that the prefix-move
// reads use, so the dry run (on the pool) and the move (in its transaction)
// share them.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// PreviewMovePrefix is movePrefix with dryRun: how many notes are under the
// prefix (WouldMove counts them all, before conflicts skip or overwrite
// any) and which destination slugs already hold a live note. A destination
// that is not a valid slug fails the preview with the same 400 as the move,
// and a raw chunk that would land on a live note, or a raw chunk or a note
// that would land on a raw file that does not move, with the move's 409.
// Nothing changes.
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
	raw, err := readRawChunkMoves(ctx, tx, in)
	if err != nil {
		return PrefixPreview{}, err
	}
	if err := checkPrefixDestinations(in, src, raw); err != nil {
		return PrefixPreview{}, err
	}
	conflicts, err := readPrefixConflicts(ctx, tx, in.Namespace, src)
	if err != nil {
		return PrefixPreview{}, err
	}
	// The preview does not know which notes the caller will overwrite, so
	// it checks the raw chunks against every note any overwrite list could
	// leave, and every note any overwrite list could land on a raw file
	// that does not move. A slug counts as free only when its note moves with no
	// overwrite list: with any list that note still moves, or is
	// overwritten by a source that lands on its slug, which the landing
	// slugs below cover. And a note can land at the new slug
	// of any source that an incoming conflict does not hold in place (an
	// overwrite can clear any other conflict). Planned with no overwrite
	// alone, an overwrite could put a note on a key that plan frees (under
	// ICU, where one key has two spellings), and the preview would miss a
	// collision the move refuses.
	moving, _, _ := planPrefixMove(src.ids, conflicts, map[int]bool{})
	held := map[int]bool{}
	for _, c := range conflicts {
		if c.incoming {
			held[c.sourceID] = true
		}
	}
	gone := []int{}
	landing := prefixSources{ids: []int{}, oldSlugs: []string{}, newSlugs: []string{}}
	for i, id := range src.ids {
		if moving[id] {
			gone = append(gone, id)
		}
		if !held[id] {
			landing.ids = append(landing.ids, id)
			landing.oldSlugs = append(landing.oldSlugs, src.oldSlugs[i])
			landing.newSlugs = append(landing.newSlugs, src.newSlugs[i])
		}
	}
	if err := checkRawCollisions(ctx, tx, in, raw, gone, landing.newSlugs); err != nil {
		return PrefixPreview{}, err
	}
	if err := checkLandingOnStationaryRaw(ctx, tx, in, raw, landing); err != nil {
		return PrefixPreview{}, err
	}
	return PrefixPreview{WouldMove: len(src.ids), Conflicts: conflicts}, nil
}

// MovePrefix rewrites OldPrefix to NewPrefix on every live note under it in
// the namespace, with its chunks and sync mappings, in one transaction (the
// three must move together). The chunks and mappings take the note's exact
// new slug. A destination slug that already holds a live
// note is soft-deleted first when it is in OverwriteSlugs; otherwise the
// source note that collides with it stays where it is. A destination that
// is not a valid slug refuses the whole move with a 400, and a raw chunk
// that would land on a live note, or a raw chunk or a note that would land
// on a raw file that does not move, refuses it with a 409, before any write.
func (s *Service) MovePrefix(ctx context.Context, in MovePrefixInput) (PrefixMoved, error) {
	if err := s.checkPrefixMove(ctx, in); err != nil {
		return PrefixMoved{}, err
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return PrefixMoved{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	// One prefix move at a time per namespace. The raw chunks are not
	// locked row by row, so two moves over the same raw chunks could each
	// work out a destination from a file name that the other then changes.
	// The lock is held until this transaction ends, and under READ
	// COMMITTED every statement after it sees what an earlier move
	// committed.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, hashtext($2))", moveFolderLockClass, in.Namespace); err != nil {
		return PrefixMoved{}, err
	}
	// The fence's checks, under the lock (exclusive here) and before the
	// first row lock. A folder move is a rename of every note under the
	// prefix, so the writer needs what a note move needs on its source
	// (permissions.MoveSourceOps), as the routes check.
	if err := in.Fence.check(ctx, tx, in.Namespace, permissions.MoveSourceOps...); err != nil {
		return PrefixMoved{}, err
	}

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

	// Which chunks are raw (no live note) is decided here, before any note
	// moves or is overwritten. Decided after the notes moved, a raw chunk
	// could pass for a moved note's chunk at that note's new slug, or the
	// other way round.
	raw, err := readRawChunkMoves(ctx, tx, in)
	if err != nil {
		return PrefixMoved{}, err
	}
	// Refuse the whole move, before any write, when a destination is not a
	// valid slug. Skipping only that note would leave the folder half moved.
	if err := checkPrefixDestinations(in, src, raw); err != nil {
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
	// With the real plan, refuse the whole move when a raw chunk would land
	// on a live note, or a raw chunk or a note on a raw file that does not
	// move, before any write.
	gone, landing := notesAfterMove(src, moving, overwrites)
	if err := checkRawCollisions(ctx, tx, in, raw, gone, landing.newSlugs); err != nil {
		return PrefixMoved{}, err
	}
	if err := checkLandingOnStationaryRaw(ctx, tx, in, raw, landing); err != nil {
		return PrefixMoved{}, err
	}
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
	// the lock. Each one leaves the namespace's usage counters as a delete
	// does: the rows this UPDATE returns (live ones only, sized under its
	// row lock) are credited after every other statement of the move.
	creditCount, creditBytes := 0, 0
	if len(overwriteIDs) > 0 {
		rows, err := tx.Query(ctx, `
                UPDATE documents SET deleted_at = NOW()
                WHERE id = ANY($1) AND deleted_at IS NULL
                RETURNING octet_length(content)
            `, overwriteIDs)
		if err != nil {
			return PrefixMoved{}, err
		}
		for rows.Next() {
			var size int
			if err := rows.Scan(&size); err != nil {
				rows.Close()
				return PrefixMoved{}, err
			}
			creditCount++
			creditBytes += size
		}
		rows.Close()
		if err := rows.Err(); err != nil {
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
	// (matched without case) take its exact new slug; the raw chunk files
	// read above (matched by exact name) take the destination read with
	// them, unless a live note sits at the file. Saves and restores wait for
	// the move lock, so none lands at the file during this move; the check
	// stays as a guard. A skipped note's chunks have their live note and
	// stay. unnest
	// of two arrays pairs them up row by row: (old, new).
	if _, err := tx.Exec(ctx, `
            UPDATE memory_chunks mc
            SET source_file = x.dest
            FROM (
                SELECT c.id, m.new_slug AS dest
                FROM memory_chunks c
                JOIN unnest($2::text[], $3::text[]) AS m(old_slug, new_slug)
                  ON LOWER(c.source_file) = LOWER(m.old_slug)
                WHERE c.namespace = $1
                UNION ALL
                SELECT c.id, r.new_file
                FROM memory_chunks c
                JOIN unnest($4::text[], $5::text[]) AS r(old_file, new_file)
                  ON c.source_file = r.old_file
                WHERE c.namespace = $1
                  AND NOT EXISTS (
                      SELECT 1 FROM documents d
                      WHERE d.namespace = c.namespace
                        AND LOWER(d.slug) = LOWER(c.source_file)
                        AND d.deleted_at IS NULL
                  )
            ) x
            WHERE mc.id = x.id
        `, in.Namespace, oldSlugs, newSlugs, raw.oldFiles, raw.newFiles); err != nil {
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

	// The overwritten notes' credit, as the last row lock (the order in
	// moveFolderLockClass). The renames change no size and stay in the
	// namespace, so they move no usage.
	if creditCount > 0 {
		if err := addUsage(ctx, tx, in.Namespace, -creditCount, -creditBytes); err != nil {
			return PrefixMoved{}, err
		}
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
// overwritten only when a source that moves lands on it. A source with an
// incoming conflict (another source with the same destination key) never
// moves. skipped counts the sources that stay where they are and stay
// live.
//
// The rules depend on each other, because a source can sit at another
// source's destination: a move of "a/" to the root takes "a/a/x" onto
// "a/x", and "a/x" onto "x". With "a/x" and "x" both named, "a/x" is
// overwritten, so it does not move, so "x" stays. Of the sources that can
// move, each note is at the destination of at most one (two sources with
// one destination key both stay), so the dependencies form chains,
// followed here from the source whose own slug is no source's destination.
func planPrefixMove(sourceIDs []int, conflicts []PrefixConflict, locked map[int]bool) (moving map[int]bool, overwrites []PrefixConflict, skipped int) {
	// conflictsOf: a source's conflicts (one, unless an ICU collation makes
	// two notes match one destination). landsOn: the sources whose
	// destination holds a note. An incoming conflict is not a landing: the
	// other source is not at that destination.
	conflictsOf := map[int][]PrefixConflict{}
	landsOn := map[int][]int{}
	for _, c := range conflicts {
		conflictsOf[c.sourceID] = append(conflictsOf[c.sourceID], c)
		if !c.incoming {
			landsOn[c.id] = append(landsOn[c.id], c.sourceID)
		}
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
			if c.incoming || !locked[c.id] {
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

// checkPrefixDestinations refuses a move that would turn a valid name into
// one that ValidateSlug refuses for a saved note. A prefix without a
// trailing "/" can do that: "notes/fo" to "archive/" takes "notes/fo/bar"
// to "archive//bar", and "notes/fo" to the root takes "notes/fo" itself to
// "". The 400 names the first such source (in byte order of its name, the
// notes before the raw chunk files) and its destination.
//
// A name that is already invalid is not checked. Raw chunk files are named
// at ingest with no slug rules, so a raw file may already hold "//" or end
// in "/"; refusing every move that takes it would leave the folder unable
// to move at all, and its destination is no worse than the name it had.
func checkPrefixDestinations(in MovePrefixInput, src prefixSources, raw rawChunkMoves) error {
	check := func(oldNames, newNames []string) error {
		order := make([]int, len(oldNames))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(a, b int) bool { return oldNames[order[a]] < oldNames[order[b]] })
		for _, i := range order {
			if ValidateSlug(oldNames[i], false, false) != nil {
				continue
			}
			err := ValidateSlug(newNames[i], false, false)
			if err == nil {
				continue
			}
			reason := err.Error()
			var apiErr *apierr.Error
			if errors.As(err, &apiErr) {
				reason = apiErr.Message
			}
			return apierr.New(http.StatusBadRequest,
				`Cannot move prefix "`+in.OldPrefix+`" to "`+in.NewPrefix+`": "`+oldNames[i]+`" would move to "`+newNames[i]+`", which is not a valid slug (`+reason+`).`)
		}
		return nil
	}
	if err := check(src.oldSlugs, src.newSlugs); err != nil {
		return err
	}
	return check(raw.oldFiles, raw.newFiles)
}

// notesAfterMove is the move's plan as checkRawCollisions and
// checkLandingOnStationaryRaw take it: gone is the sources that move and
// the notes overwritten, landing the sources that move.
func notesAfterMove(src prefixSources, moving map[int]bool, overwrites []PrefixConflict) (gone []int, landing prefixSources) {
	gone = []int{}
	landing = prefixSources{ids: []int{}, oldSlugs: []string{}, newSlugs: []string{}}
	for i, id := range src.ids {
		if moving[id] {
			gone = append(gone, id)
			landing.ids = append(landing.ids, id)
			landing.oldSlugs = append(landing.oldSlugs, src.oldSlugs[i])
			landing.newSlugs = append(landing.newSlugs, src.newSlugs[i])
		}
	}
	for _, c := range overwrites {
		gone = append(gone, c.id)
	}
	return gone, landing
}

// checkRawCollisions refuses the whole move with a 409 when a raw chunk
// file would move onto the LOWER key of a live note that exists after the
// move. Chunks belong to a note by LOWER(source_file) = LOWER(slug), so
// such a raw chunk would be read as part of that note from then on. The
// notes after the move are the live notes at their slugs, less gone, plus
// a note at each slug in landing.
//
// It also refuses two raw files with different keys whose destinations
// share one key, which would merge them into one file. That happens only
// under an ICU collation (the "a/Σ" and "a/ς" of readPrefixConflicts).
// Files that already share a key ("a/X" and "a/x") are not checked: they
// are one file now, and a move can at most split them (under ICU), which
// merges nothing.
//
// Postgres does the lowering, so the checks follow the same collation as
// the chunk-to-note match. The first collision is the one with the
// lowest raw file name in byte order (COLLATE "C").
//
// gone is the live notes that leave their slugs; landing is the slugs that
// a moving note takes.
func checkRawCollisions(ctx context.Context, q queryer, in MovePrefixInput, raw rawChunkMoves, gone []int, landing []string) error {
	if len(raw.oldFiles) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `
        SELECT r.old_file, r.new_file, n.slug
        FROM unnest($2::text[], $3::text[]) AS r(old_file, new_file)
        JOIN (
            SELECT d.slug FROM documents d
            WHERE d.namespace = $1 AND d.deleted_at IS NULL AND d.id <> ALL($4::int[])
            UNION ALL
            SELECT m.slug FROM unnest($5::text[]) AS m(slug)
        ) n ON LOWER(n.slug) = LOWER(r.new_file)
        ORDER BY r.old_file COLLATE "C", n.slug COLLATE "C"
        LIMIT 1
    `, in.Namespace, raw.oldFiles, raw.newFiles, gone, landing)
	if err != nil {
		return err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Old, New, Note string }])
	if err != nil {
		return err
	}
	if len(found) > 0 {
		f := found[0]
		return apierr.New(http.StatusConflict,
			`Cannot move prefix "`+in.OldPrefix+`" to "`+in.NewPrefix+`": the raw chunk file "`+f.Old+`" would move to "`+f.New+`", onto the note "`+f.Note+`".`)
	}

	if len(raw.oldFiles) < 2 {
		return nil
	}
	rows, err = q.Query(ctx, `
        SELECT a.old_file, a.new_file, b.old_file, b.new_file
        FROM unnest($1::text[], $2::text[]) AS a(old_file, new_file)
        JOIN unnest($1::text[], $2::text[]) AS b(old_file, new_file)
          ON LOWER(a.new_file) = LOWER(b.new_file) AND LOWER(a.old_file) <> LOWER(b.old_file)
        ORDER BY a.old_file COLLATE "C", b.old_file COLLATE "C"
        LIMIT 1
    `, raw.oldFiles, raw.newFiles)
	if err != nil {
		return err
	}
	merged, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ OldA, NewA, OldB, NewB string }])
	if err != nil {
		return err
	}
	if len(merged) > 0 {
		m := merged[0]
		return apierr.New(http.StatusConflict,
			`Cannot move prefix "`+in.OldPrefix+`" to "`+in.NewPrefix+`": the raw chunk files "`+m.OldA+`" and "`+m.OldB+`" would move to "`+m.NewA+`" and "`+m.NewB+`", one file name without case.`)
	}
	return nil
}

// checkLandingOnStationaryRaw refuses the whole move with a 409 when a note
// in landing or a moving raw chunk file would land on the LOWER key of a raw
// file that does not move. Such a raw file is a chunk file in the namespace
// with no live note at its key that is not among raw's files (matched by
// exact name, as the chunk update moves them). A raw file landing on it
// would merge the two files into one, and a note landing on it would take
// its chunks as the note's own, because chunks belong to a note by
// LOWER(source_file) = LOWER(slug).
//
// Whether a key has a live note is read as it is before the move, and that
// holds after it too: the move takes every chunk at a key that it moves a
// note away from, and deletes every chunk at a key that it overwrites, so
// the move makes no other chunk file raw.
//
// Postgres does the lowering, so the check follows the same collation as
// the chunk-to-note match. The first collision named is a note's before a
// raw file's, then the lowest moving name in byte order (COLLATE "C").
func checkLandingOnStationaryRaw(ctx context.Context, q queryer, in MovePrefixInput, raw rawChunkMoves, landing prefixSources) error {
	if len(landing.ids) == 0 && len(raw.oldFiles) == 0 {
		return nil
	}
	// kind 0 is a note, 1 a raw file. The memory_chunks join scans the
	// namespace (there is no index on LOWER(source_file)), the same as the
	// raw read.
	rows, err := q.Query(ctx, `
        SELECT m.kind, m.old_name, m.new_name, c.source_file
        FROM (
            SELECT 0 AS kind, s.old_slug AS old_name, s.new_slug AS new_name
            FROM unnest($2::text[], $3::text[]) AS s(old_slug, new_slug)
            UNION ALL
            SELECT 1, r.old_file, r.new_file
            FROM unnest($4::text[], $5::text[]) AS r(old_file, new_file)
        ) m
        JOIN memory_chunks c
          ON c.namespace = $1 AND LOWER(c.source_file) = LOWER(m.new_name)
        WHERE c.source_file <> ALL($4::text[])
          AND NOT EXISTS (
              SELECT 1 FROM documents d
              WHERE d.namespace = c.namespace
                AND LOWER(d.slug) = LOWER(c.source_file)
                AND d.deleted_at IS NULL
          )
        ORDER BY m.kind, m.old_name COLLATE "C", c.source_file COLLATE "C"
        LIMIT 1
    `, in.Namespace, landing.oldSlugs, landing.newSlugs, raw.oldFiles, raw.newFiles)
	if err != nil {
		return err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Kind          int
		Old, New, Raw string
	}])
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return nil
	}
	f := found[0]
	what := "the note"
	if f.Kind == 1 {
		what = "the raw chunk file"
	}
	return apierr.New(http.StatusConflict,
		`Cannot move prefix "`+in.OldPrefix+`" to "`+in.NewPrefix+`": `+what+` "`+f.Old+`" would move to "`+f.New+`", onto the raw chunk file "`+f.Raw+`", which does not move.`)
}

// readRawChunkMoves reads the raw chunk files under in.OldPrefix (chunks
// with no live note at their file, matched without case) and the
// destination of each. The rows are not locked: MovePrefix holds the
// namespace's move lock instead.
func readRawChunkMoves(ctx context.Context, q queryer, in MovePrefixInput) (rawChunkMoves, error) {
	// DISTINCT first, so the prefix cut runs once per file, not once per
	// chunk.
	rows, err := q.Query(ctx, `
        SELECT r.source_file, $3 || substring(r.source_file FROM cut.k + 1)
        FROM (
            SELECT DISTINCT c.source_file
            FROM memory_chunks c
            WHERE c.namespace = $1 AND LOWER(c.source_file) LIKE LOWER($2) || '%'
              AND NOT EXISTS (
                  SELECT 1 FROM documents d
                  WHERE d.namespace = c.namespace
                    AND LOWER(d.slug) = LOWER(c.source_file)
                    AND d.deleted_at IS NULL
              )
        ) r
        `+prefixCut("r.source_file", "$4")+`
    `, in.Namespace, memory.EscapeLikePattern(in.OldPrefix), in.NewPrefix, in.OldPrefix)
	if err != nil {
		return rawChunkMoves{}, err
	}
	defer rows.Close()
	raw := rawChunkMoves{oldFiles: []string{}, newFiles: []string{}}
	for rows.Next() {
		var oldFile, newFile string
		if err := rows.Scan(&oldFile, &newFile); err != nil {
			return rawChunkMoves{}, err
		}
		raw.oldFiles = append(raw.oldFiles, oldFile)
		raw.newFiles = append(raw.newFiles, newFile)
	}
	return raw, rows.Err()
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
// changes case) is not a conflict. After them come the incoming conflicts:
// two sources whose destinations have one LOWER key.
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
	// A transaction's connection runs one query at a time, so the rows are
	// closed before the next query. The deferred Close covers an early
	// return.
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(src.ids) < 2 {
		return conflicts, nil
	}

	// Distinct old slugs can give destinations with one LOWER key. Under a
	// libc collation LOWER maps one character to one, so the prefix cut
	// keeps distinct keys distinct. An ICU LOWER is context-sensitive: "a/Σ"
	// and "a/ς" lower to "a/σ" and "a/ς", but moved to "bΣ" and "bς" both
	// lower to "bς". Both moves would then fail on the unique index, so each
	// source gets the other as a conflict, with the other's destination and
	// title. Postgres does the lowering, so the check follows the same
	// collation as the index.
	rows, err = q.Query(ctx, `
        SELECT o.id, o.new_slug, d.title, s.source_id
        FROM unnest($1::int[], $2::text[]) AS s(source_id, new_slug)
        JOIN unnest($1::int[], $2::text[]) AS o(id, new_slug)
          ON LOWER(o.new_slug) = LOWER(s.new_slug) AND o.id <> s.source_id
        JOIN documents d ON d.id = o.id
        ORDER BY o.new_slug
    `, src.ids, src.newSlugs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c := PrefixConflict{incoming: true}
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
