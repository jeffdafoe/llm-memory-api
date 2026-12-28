// Package notes is the documents service: save, list, read, delete, restore,
// edit and move notes (Node's services/documents.js). Every write keeps the
// note's search chunks (memory package) and the namespace usage counters in
// step. The usage counters change inside the transaction of the write that
// changes the note (addUsage, chargeUsage, moveUsage), in bytes, and the
// storage quota is a hard cap checked there (chargeUsage).
package notes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/events"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/pgbind"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/syserrors"
)

// Service runs the notes operations against one database.
type Service struct {
	DB       db.DB
	Config   *config.Store
	Actors   *actors.Cache
	Memory   *memory.Service
	Errors   *syserrors.Recorder
	Events   events.Broadcaster
	Enricher Enricher
}

// DuplicateSlugError is a save's 409 at a slug that already holds a live
// note. It unwraps to the apierr.Error the routes answer with; the MCP tool
// rewrites the message from Slug and Namespace, as Node read them off the
// thrown error.
type DuplicateSlugError struct {
	API       *apierr.Error
	Slug      string
	Namespace string
}

func (e *DuplicateSlugError) Error() string { return e.API.Error() }

func (e *DuplicateSlugError) Unwrap() error { return e.API }

// ChangedNote is the row an edit or a move returns.
type ChangedNote = changedNote

// Note returns the edited row, or nil when the update touched none.
func (e Edited) Note() *ChangedNote { return e.changedNote }

// Time is a timestamptz in a response, as node-postgres put it in JSON.
type Time = *string

func jsTime(t *time.Time) Time {
	if t == nil {
		return nil
	}
	s := jsutil.DateISO(*t)
	return &s
}

// JSON is a jsonb column in a response: node-postgres parsed it and
// JSON.stringify wrote it again, so it is re-encoded the same way. NULL is
// null.
type JSON []byte

// MarshalJSON writes the value as JSON.stringify would.
func (j JSON) MarshalJSON() ([]byte, error) {
	if j == nil {
		return []byte("null"), nil
	}
	s, err := jsutil.Stringify(j)
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}

// noteEvent is the note_updated payload, in Node's key order.
type noteEvent struct {
	Namespace string `json:"namespace"`
	Slug      string `json:"slug"`
	Operation string `json:"operation"`
}

func (s *Service) broadcast(namespace, slug, operation string) {
	if s.Events != nil {
		s.Events.Broadcast("note_updated", noteEvent{Namespace: namespace, Slug: slug, Operation: operation})
	}
}

// background runs fn off the request; an error is recorded in
// system_errors under source "documents" with code and the note's
// namespace and slug.
func (s *Service) background(code, namespace, slug string, fn func(ctx context.Context) error) {
	db.Background(s.recordFailure(code, namespace, slug, fn))
}

// backgroundUnbounded is background for a job with no time bound of its
// own (db.BackgroundUnbounded).
func (s *Service) backgroundUnbounded(code, namespace, slug string, fn func(ctx context.Context) error) {
	db.BackgroundUnbounded(s.recordFailure(code, namespace, slug, fn))
}

func (s *Service) recordFailure(code, namespace, slug string, fn func(ctx context.Context) error) func(ctx context.Context) {
	return func(ctx context.Context) {
		if err := fn(ctx); err != nil && s.Errors != nil {
			s.Errors.Record(ctx, "", "documents", code, map[string]string{"namespace": namespace, "slug": slug, "error": err.Error()})
		}
	}
}

// usageSQL adds $2 notes and $3 bytes to the namespace_usage row of
// namespace $1. Each counter stops at zero: a delta that would take it
// below zero is lost, not kept for later. A namespace with no row gets one
// with the deltas, each at least zero, so a credit to a namespace whose row
// is missing gives a row at zero, not a negative one; DO UPDATE adds the
// raw deltas. The casts give the parameters the column types (integer,
// bigint): next to the literal 0 in GREATEST, Postgres would otherwise type
// $3 as integer, and a byte delta past 2^31 - 1 would fail.
//
// The bytes are octet_length(content), the stored size in bytes, in every
// writer and in the recount (RecountUsage): the storage quota is in bytes.
// Every writer reads the size in the statement that locks the note's row,
// so a write that commits between a read and the write cannot make a delta
// wrong.
const usageSQL = `
        INSERT INTO namespace_usage (namespace, note_count, total_bytes, updated_at)
        VALUES ($1, GREATEST(0, $2::integer), GREATEST(0, $3::bigint), NOW())
        ON CONFLICT (namespace) DO UPDATE SET
            note_count = GREATEST(0, namespace_usage.note_count + $2),
            total_bytes = GREATEST(0, namespace_usage.total_bytes + $3),
            updated_at = NOW()
    `

// addUsage adds countDelta notes and bytesDelta bytes to namespace's usage
// counters, inside tx, the transaction that changes the note. It checks no
// quota: it is for the writes that do not grow the namespace (chargeUsage
// is for the others).
//
// Each write of a note charges or credits its namespace in its own
// transaction, after its document and chunk writes, as the last row lock it
// takes. The counters then change in the order the writes commit. When they
// changed in the background after the commit, two writes of one note were
// not ordered: a delete's credit could land before the save's charge, stop
// at zero, and the charge after it left the namespace counting a note it
// does not hold. A failure here fails the write.
//
// The cost: the usage row stays locked from this statement to the commit,
// so a write waits for every write ahead of it on its namespace's row to
// commit, and holds its own earlier locks (its documents row, and for Save
// and Restore the folder-move lock shared) while it waits. The writer ahead
// can itself wait: a Move or the retention job on its next usage row, and
// the admin actor delete, which holds a usage row through its later
// namespaces. For the writes that take their usage rows last (these, Move,
// the decay retire, retention), the waits on usage rows form no cycle. The
// actor delete does not take them last; notes.moveFolderLockClass says why
// it cannot close a cycle through them either, and which older cycles over
// documents and chunks rows it retries.
func addUsage(ctx context.Context, tx pgx.Tx, namespace string, countDelta, bytesDelta int) error {
	_, err := tx.Exec(ctx, usageSQL, namespace, countDelta, bytesDelta)
	return err
}

// chargeUsage is addUsage for a write that can grow the namespace (Save,
// Edit, Restore, and the target of a Move). When bytesDelta is positive and
// the namespace's total after it passes the storage quota, it returns the
// 413 and the caller's transaction rolls back, so nothing of the write
// lands. A write that does not grow (bytesDelta 0 or less) is never
// refused, also when the namespace is over its quota already.
//
// The quota is a hard cap. The total it compares is the one addUsage just
// wrote, read back while this transaction holds the usage row's lock,
// which every write of the namespace takes as its last row lock: two
// writes that each fit but together do not cannot both pass, because the
// second sees the first one's total. A check before the transaction could
// not stop that.
//
// The limit itself is read before the usage row is locked, so the lock is
// not held during that read. A write already in flight when an admin
// changes the quota keeps the limit it read.
func (s *Service) chargeUsage(ctx context.Context, tx pgx.Tx, namespace string, countDelta, bytesDelta int) error {
	if bytesDelta <= 0 {
		return addUsage(ctx, tx, namespace, countDelta, bytesDelta)
	}
	quota, err := s.quotaBytes(ctx, tx, namespace)
	if err != nil {
		return err
	}
	if err := addUsage(ctx, tx, namespace, countDelta, bytesDelta); err != nil {
		return err
	}
	var total int64
	if err := tx.QueryRow(ctx, "SELECT total_bytes FROM namespace_usage WHERE namespace = $1", namespace).Scan(&total); err != nil {
		return err
	}
	if quota > 0 && total > quota {
		const mb = 1024 * 1024
		current := total - int64(bytesDelta)
		return apierr.New(http.StatusRequestEntityTooLarge,
			"Storage quota exceeded ("+jsutil.ToFixed(float64(current)/mb, 1)+" MB / "+jsutil.ToFixed(float64(quota)/mb, 1)+" MB limit)")
	}
	return nil
}

// moveUsage moves a note of size bytes from namespace from to namespace
// to, inside tx, the transaction of a Move that changes the note's
// namespace. The target's charge is checked against its quota
// (chargeUsage); a refused charge fails the move, and its transaction rolls
// back the note, its chunks and the source's credit with it.
//
// It runs in the move's transaction, not in the background after the
// commit, so the target is charged when the note becomes visible there.
// Any write that finds the note at the target and credits it back (a
// delete, the decay retire) then comes after the charge. With the charge in
// the background, such a credit could land first, stop at zero, and the
// charge after it left the target counting a note it does not hold. A
// failure here fails the move, as a failed credit fails the decay retire.
//
// The size comes from the move's UPDATE, under its row lock, so it is the
// size of the content that moves, even when a save changed the note after
// Move first read it.
//
// The two rows are updated in namespace order, so two moves in opposite
// directions lock them in the same order and cannot deadlock on them. Move
// takes the namespace folder-move locks before any row lock, and these
// rows come last (notes.moveFolderLockClass has the order).
func (s *Service) moveUsage(ctx context.Context, tx pgx.Tx, size int, from, to string) error {
	if strings.Compare(to, from) < 0 {
		if err := s.chargeUsage(ctx, tx, to, 1, size); err != nil {
			return err
		}
		return addUsage(ctx, tx, from, -1, -size)
	}
	if err := addUsage(ctx, tx, from, -1, -size); err != nil {
		return err
	}
	return s.chargeUsage(ctx, tx, to, 1, size)
}

// quotaBytes is the namespace's storage quota in bytes, 0 for none: the
// agent's agent_configuration.storage_quota when set, else
// default_storage_quota. A missing, unparseable or non-positive quota means
// none. tx is the write's transaction.
func (s *Service) quotaBytes(ctx context.Context, tx pgx.Tx, namespace string) (int64, error) {
	var agentQuota *int64
	err := tx.QueryRow(ctx, `SELECT agc.storage_quota
         FROM agent_configuration agc
         JOIN actors ac ON ac.id = agc.actor_id
         WHERE ac.name = $1`, namespace).Scan(&agentQuota)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if agentQuota != nil {
		if *agentQuota <= 0 {
			return 0, nil
		}
		return *agentQuota, nil
	}
	v, ok := s.Config.Lookup("default_storage_quota")
	if !ok {
		return 0, nil
	}
	n, parsed := jsutil.ParseInt(v)
	if !parsed || n <= 0 {
		return 0, nil
	}
	// A configured quota past the int64 range is no limit in practice.
	if n >= math.MaxInt64 {
		return 0, nil
	}
	return int64(n), nil
}

func (s *Service) maxNoteBytes() (int, error) {
	v, err := s.Config.Get("note_maximum_size")
	if err != nil {
		return 0, err
	}
	return jsutil.IntOr(v, 512000), nil
}

func kb(n int) string {
	return jsutil.NumberString(jsutil.Round(float64(n) / 1024))
}

// createdByName resolves created_by_actor_id to the actor's name.
func (s *Service) createdByName(ctx context.Context, id *int) (*string, error) {
	if id == nil || *id == 0 {
		return nil, nil
	}
	a, ok, err := s.Actors.ResolveByID(ctx, *id)
	if err != nil || !ok {
		return nil, err
	}
	return &a.Name, nil
}

// SaveInput is one save. Slug "" derives the slug from the title;
// SlugNotString marks a slug of another JSON type, which Node refused as
// "Slug is required". Metadata is the raw JSON value or nil; Extension ""
// is none.
type SaveInput struct {
	Namespace     string
	Title         string
	Content       string
	Slug          string
	SlugNotString bool
	CreatedBy     string
	Metadata      json.RawMessage
	Extension     string
	// Upsert overwrites the live note at the slug instead of a 409.
	Upsert bool
	// NamespaceActorID is the id of the actor whose namespace Namespace is,
	// as the caller read it when it decided to write: the agent row a job
	// loaded, the session's own actor writing its own namespace, an actor
	// the caller just created, or the target's actor a route read before
	// its access check (memory.ReadNamespaceOwners). 0 means not given, and
	// Save reads the namespace's actor itself, after its own checks.
	//
	// Why: Save refuses a write whose namespace actor changed since that
	// read (memory.CheckNamespaceOwners, under the folder-move lock), which
	// keeps the admin actor delete's erasure (GDPR Art. 17) from being
	// undone. That covers only a read that came before the delete's commit.
	// A caller that decides long before it calls Save (the dream reads the
	// agent, then waits minutes for the model) would otherwise have Save
	// read after the commit, see a name no actor holds, and write the note
	// and its usage row back into the erased namespace.
	//
	// It must be the id of the actor that holds Namespace, not of whoever
	// writes: Save refuses with 409 NAMESPACE_DELETED when this id does not
	// hold Namespace under the lock. A caller that writes into a namespace
	// no actor holds leaves it 0.
	NamespaceActorID int
	// Writer is the actor a route writes for when it writes with that
	// actor's access, as its access check saw it. Save checks that access
	// again under the folder-move lock (permissions.RecheckAccess). nil
	// (a background job, a write with no request) checks nothing.
	Writer *permissions.Writer
}

// SavedNote is the save response.
type SavedNote struct {
	ID               int     `json:"id"`
	Namespace        string  `json:"namespace"`
	Slug             string  `json:"slug"`
	Title            *string `json:"title"`
	CreatedByActorID *int    `json:"created_by_actor_id"`
	CreatedAt        Time    `json:"created_at"`
	UpdatedAt        Time    `json:"updated_at"`
	Metadata         JSON    `json:"metadata"`
	Extension        *string `json:"extension"`
	CreatedBy        *string `json:"created_by"`
}

const savedColumns = "id, namespace, slug, title, created_by_actor_id, created_at, updated_at, metadata, extension"

func scanSaved(row pgx.Row) (SavedNote, error) {
	return scanSavedBytes(row)
}

// scanSavedBytes is scanSaved for a row of savedColumns followed by more
// columns (a note's octet_length), which it scans into extra.
func scanSavedBytes(row pgx.Row, extra ...any) (SavedNote, error) {
	var n SavedNote
	var created, updated *time.Time
	var meta []byte
	dest := []any{&n.ID, &n.Namespace, &n.Slug, &n.Title, &n.CreatedByActorID, &created, &updated, &meta, &n.Extension}
	dest = append(dest, extra...)
	err := row.Scan(dest...)
	n.CreatedAt, n.UpdatedAt, n.Metadata = jsTime(created), jsTime(updated), meta
	return n, err
}

// Save creates a note, or with Upsert overwrites the live one at its slug.
// The usage counters move in its transaction (chargeUsage). Afterwards, in the
// background: the note is indexed for search, and enrichment runs when it
// is turned on.
func (s *Service) Save(ctx context.Context, in SaveInput) (SavedNote, error) {
	return s.save(ctx, in, 1, nil)
}

// maxSaveAttempts bounds how often an upsert starts again because the note
// it found was moved or deleted before its write, or because another save
// created the note it did not find. Real writes do not repeat that often.
const maxSaveAttempts = 3

// save is Save; attempt counts the starts (see the upsert's guard below).
// owners is the namespace's actor as the first start read it, nil before
// that read.
func (s *Service) save(ctx context.Context, in SaveInput, attempt int, owners memory.NamespaceOwners) (SavedNote, error) {
	if in.Title == "" || in.Content == "" {
		return SavedNote{}, badRequest("Required fields: title, content")
	}
	maxBytes, err := s.maxNoteBytes()
	if err != nil {
		return SavedNote{}, err
	}
	// Node gave this a 500 status; the route answers "Failed: save".
	if len(in.Content) > maxBytes {
		return SavedNote{}, apierr.New(http.StatusInternalServerError,
			"Note content exceeds maximum size ("+kb(len(in.Content))+"KB / "+kb(maxBytes)+"KB limit)")
	}

	slug := in.Slug
	if slug == "" && !in.SlugNotString {
		slug = TitleToSlug(in.Title)
		if slug == "" {
			return SavedNote{}, badRequest("Could not generate slug from title")
		}
	}
	if err := ValidateSlug(slug, in.SlugNotString, false); err != nil {
		return SavedNote{}, err
	}
	if strings.HasPrefix(slug, in.Namespace+"/") {
		return SavedNote{}, badRequest(`Slug "` + slug + `" starts with its own namespace "` + in.Namespace + `/". ` +
			`The namespace is already implicit — use "` + slug[len(in.Namespace)+1:] + `" instead.`)
	}

	// The namespace's actor, checked again under the folder-move lock
	// (memory.CheckNamespaceOwners): a save cannot bring back a note and its
	// usage row in a namespace the admin actor delete erased while the save
	// ran. It is the caller's id when given (in.NamespaceActorID says why),
	// else read once here, after the checks above and before anything else
	// reads the database. A retry of the upsert checks against this first
	// value, not a new read that could come after the delete.
	if owners == nil {
		if in.NamespaceActorID != 0 {
			owners = memory.NamespaceOwners{in.Namespace: in.NamespaceActorID}
		} else {
			owners, err = memory.ReadNamespaceOwners(ctx, s.DB, in.Namespace)
			if err != nil {
				return SavedNote{}, err
			}
		}
	}

	// The live note an upsert overwrites, by id: matching (namespace,
	// LOWER(slug)) in the UPDATE would also revive a soft-deleted row at the
	// same slug, and two live rows break the partial unique index. This read
	// only chooses between update and insert; the old size is read again
	// under the row lock below.
	var existingID int
	existing := false
	if in.Upsert {
		err := s.DB.QueryRow(ctx,
			"SELECT id FROM documents WHERE namespace = $1 AND LOWER(slug) = LOWER($2) AND deleted_at IS NULL",
			in.Namespace, slug).Scan(&existingID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return SavedNote{}, err
		}
		if err == nil {
			existing = true
		}
	}

	var createdByID *int
	if in.CreatedBy != "" {
		a, ok, err := s.Actors.ResolveByName(ctx, in.CreatedBy)
		if err != nil {
			return SavedNote{}, err
		}
		if ok {
			createdByID = &a.ID
		}
	}

	kind := SlugToKind(slug)
	metadata, err := metadataJSON(in.Metadata)
	if err != nil {
		return SavedNote{}, err
	}
	extension := cleanExtension(in.Extension)

	// The write holds the namespace's folder-move lock, shared, until it
	// commits. A folder move checks where its raw chunk files land against
	// the live notes, then moves the chunks; a note saved between the two
	// would take moved raw chunks as its own. With the lock the save waits
	// for a running move, and a move waits for the save and then sees the
	// note. Rollback after Commit is a no-op; the uncancelled context lets
	// it run if ctx is cancelled mid-save.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return SavedNote{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := memory.LockNamespacesShared(ctx, tx, in.Namespace); err != nil {
		return SavedNote{}, err
	}
	if err := memory.CheckNamespaceOwners(ctx, tx, owners); err != nil {
		return SavedNote{}, err
	}
	if err := permissions.RecheckAccess(ctx, tx, in.Writer, in.Namespace, permissions.Write); err != nil {
		return SavedNote{}, err
	}

	// retry starts the save again from the lookup, which then finds the note
	// at the slug, or none (an insert). The rollback comes first: the next
	// attempt takes the lock on its own connection, and could queue behind a
	// folder move that waits for this one.
	retry := func() (SavedNote, error) {
		if attempt == maxSaveAttempts {
			return SavedNote{}, apierr.New(http.StatusConflict,
				`Note at slug "`+slug+`" was created, moved or deleted during the save; save it again.`)
		}
		tx.Rollback(context.WithoutCancel(ctx))
		return s.save(ctx, in, attempt+1, owners)
	}

	var doc SavedNote
	// newBytes and oldBytes are the stored sizes of the note after and
	// before the write (usageSQL), read by Postgres under the row's lock.
	var newBytes, oldBytes int
	if existing {
		// The lookup above ran before the lock, so the note it found may
		// have been moved (to another namespace too) or deleted since. This
		// locks the note only while it is still live at this slug in this
		// namespace, the one whose lock this save holds, and reads its size
		// under that lock: a write that changed the note after the lookup
		// has committed, and the size is the one this save replaces.
		err = tx.QueryRow(ctx, `
            SELECT octet_length(content) FROM documents
            WHERE id = $1 AND namespace = $2 AND LOWER(slug) = LOWER($3) AND deleted_at IS NULL
            FOR UPDATE`, existingID, in.Namespace, slug).Scan(&oldBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return retry()
		}
		if err != nil {
			return SavedNote{}, err
		}
		sets := ""
		params := []any{in.Title, in.Content, existingID, kind, in.Namespace, slug}
		// Explicit casts: the optional parameters have no other type
		// context in the assignment.
		if metadata != nil {
			params = append(params, *metadata)
			sets += fmt.Sprintf(", metadata = $%d::jsonb", len(params))
		}
		if extension != nil {
			params = append(params, *extension)
			sets += fmt.Sprintf(", extension = $%d::varchar", len(params))
		}
		// The same guard as the lock above; the row is locked, so the
		// UPDATE finds it.
		doc, err = scanSavedBytes(tx.QueryRow(ctx, `
            UPDATE documents
            SET title = $1, content = $2, deleted_at = NULL, updated_at = NOW(), kind = $4`+sets+`
            WHERE id = $3 AND namespace = $5 AND LOWER(slug) = LOWER($6) AND deleted_at IS NULL
            RETURNING `+savedColumns+`, octet_length(content)`, params...), &newBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return retry()
		}
		if err != nil {
			return SavedNote{}, err
		}
	} else {
		doc, err = scanSavedBytes(tx.QueryRow(ctx, `
                INSERT INTO documents (namespace, slug, title, content, created_by_actor_id, kind, metadata, extension)
                VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
                RETURNING `+savedColumns+`, octet_length(content)`,
			in.Namespace, slug, in.Title, in.Content, createdByID, kind, metadata, extension), &newBytes)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				// Another save created the note after the lookup. An upsert
				// overwrites it.
				if in.Upsert {
					return retry()
				}
				return SavedNote{}, &DuplicateSlugError{
					API: apierr.WithCode(http.StatusConflict, "DUPLICATE_SLUG",
						`Note already exists at slug "`+slug+`" in namespace "`+in.Namespace+`". Use edit_note to update existing notes, or pass upsert:true to overwrite.`),
					Slug:      slug,
					Namespace: in.Namespace,
				}
			}
			return SavedNote{}, err
		}
	}
	countDelta := 1
	if existing {
		countDelta = 0
	}
	if err := s.chargeUsage(ctx, tx, in.Namespace, countDelta, newBytes-oldBytes); err != nil {
		return SavedNote{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SavedNote{}, err
	}

	if doc.CreatedBy, err = s.createdByName(ctx, doc.CreatedByActorID); err != nil {
		return SavedNote{}, err
	}

	namespace, content, documentID := in.Namespace, in.Content, doc.ID
	s.background("AUTO_INDEX_FAILED", namespace, slug, func(ctx context.Context) error {
		_, err := s.Memory.IngestDocument(ctx, documentID, namespace, slug, content)
		return err
	})
	s.broadcast(namespace, slug, "saved")
	// Node parsed the stored metadata in the save itself, so metadata kept
	// by an upsert that is a JSON string holding no JSON fails the save
	// (after the row is written), with the enrichment on or off.
	meta, err := EnrichMetadata([]byte(doc.Metadata))
	if err != nil {
		return SavedNote{}, err
	}
	if s.Enricher != nil {
		title := in.Title
		// Unbounded: the classification is a provider call, which has its
		// own timeout (virtual_agent_request_timeout, 120 s by default).
		s.backgroundUnbounded("NOTE_ENRICHMENT_FAILED", namespace, slug, func(ctx context.Context) error {
			return s.Enricher.Enrich(ctx, documentID, namespace, slug, title, content, meta)
		})
	}
	return doc, nil
}

// serverOwnedMetadataKeys are the metadata keys only the server writes, each
// with its own SQL, never through a save (LLM-1314). A save drops them from
// the metadata it is given, so a client cannot set them:
//
//   - purged_at marks a retention tombstone (cleanup's stage 2). A note that
//     already has one is never emptied, and a restore of it is refused
//     (410), so a client-set one would keep its content past retention.
//   - cognitive_type and _enriched_at are the enricher's. cognitive_type
//     picks the note's decay half-life and can exempt it from the decay
//     cleanup; _enriched_at makes the enricher skip the note.
//   - dreamed_at marks a villager's visit log that the dream job has read
//     (dream/visits.go). A client-set one would keep the visit from being
//     dreamed.
//
// The upsert replaces the whole metadata of a live note, and a tombstone is
// a deleted note, which a save never writes to; so dropping purged_at here
// never removes a real one. The enricher writes its two keys after the save
// with its own UPDATE. An upsert that brings metadata still replaces the
// whole object, the enricher's keys included, as it did before LLM-1314.
var serverOwnedMetadataKeys = []string{"purged_at", "cognitive_type", "_enriched_at", "dreamed_at"}

// metadataJSON is a save's metadata as stored: a plain object of at most
// 10 KB serialized (JSON.stringify of the value, in UTF-16 units), without
// the server-owned keys. A falsy value is no metadata.
func metadataJSON(raw json.RawMessage) (*string, error) {
	if !pgbind.Truthy(raw) {
		return nil, nil
	}
	raw = bytes.TrimSpace(raw)
	if raw[0] != '{' {
		return nil, badRequest("metadata must be a plain object")
	}
	// Node kept a lone surrogate and Postgres refused the jsonb at the
	// write, a 500; Go's decoder would store U+FFFD instead.
	if jsutil.HasLoneSurrogateEscape(raw) {
		return nil, errors.New("metadata holds a lone UTF-16 surrogate, which jsonb cannot store")
	}
	// Parse then Marshal is jsutil.Stringify, with the keys dropped in
	// between. The keys are dropped without an error: a refused upload is
	// sent again by the client on each sync.
	parsed, err := jsutil.Parse(raw)
	if err != nil {
		return nil, badRequest("metadata must be a plain object")
	}
	object, isObject := parsed.(*jsutil.Object)
	if !isObject {
		return nil, badRequest("metadata must be a plain object")
	}
	for _, key := range serverOwnedMetadataKeys {
		object.Delete(key)
	}
	serialized := jsutil.Marshal(object)
	if jsutil.UTF16Len(serialized) > 10240 {
		return nil, badRequest("metadata exceeds 10KB limit")
	}
	return &serialized, nil
}

// cleanExtension keeps an extension of the form ".abc" (dot, lowercase
// letters and digits, 2 to 20 characters); anything else is none.
func cleanExtension(ext string) *string {
	if ext == "" {
		return nil
	}
	ext = jsutil.ToLower(ext)
	ext = "." + strings.TrimPrefix(ext, ".")
	var b strings.Builder
	for _, r := range ext {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' {
			b.WriteRune(r)
		}
	}
	clean := b.String()
	if len(clean) < 2 || len(clean) > 20 || strings.Contains(clean[1:], ".") {
		return nil
	}
	return &clean
}

// ListInput is one listing. Limit and Offset are the caller's raw JSON
// values (nil when absent); List applies `limit || 50` and `offset || 0`.
type ListInput struct {
	Namespace      string
	Limit, Offset  json.RawMessage
	Prefix         string
	IncludeDeleted bool
}

// ListedNote is one row of a listing.
type ListedNote struct {
	ID             int     `json:"id"`
	Slug           string  `json:"slug"`
	Title          *string `json:"title"`
	Snippet        string  `json:"snippet"`
	ContentHash    string  `json:"content_hash"`
	CreatedBy      *string `json:"created_by"`
	CreatedAt      Time    `json:"created_at"`
	UpdatedAt      Time    `json:"updated_at"`
	UpdatedAtExact *string `json:"updated_at_exact"`
	LastAccessed   Time    `json:"last_accessed"`
}

// ListedNoteWithDeleted adds deleted_at, which only include_deleted lists.
type ListedNoteWithDeleted struct {
	ListedNote
	DeletedAt Time `json:"deleted_at"`
}

// List returns a namespace's notes, newest update first. A prefix filters
// by slug like a folder; it is a LIKE pattern, not escaped, as in Node.
// updated_at_exact is the microsecond text memory-sync passes back to a
// conditional delete.
func (s *Service) List(ctx context.Context, in ListInput) (any, error) {
	plain, withDeleted, err := s.list(ctx, in)
	if err != nil {
		return nil, err
	}
	if in.IncludeDeleted {
		return struct {
			Notes []ListedNoteWithDeleted `json:"notes"`
		}{withDeleted}, nil
	}
	return struct {
		Notes []ListedNote `json:"notes"`
	}{plain}, nil
}

// ListLive is List without deleted notes, as rows for a caller that uses
// them itself (memory-sync). IncludeDeleted is ignored.
func (s *Service) ListLive(ctx context.Context, in ListInput) ([]ListedNote, error) {
	in.IncludeDeleted = false
	plain, _, err := s.list(ctx, in)
	return plain, err
}

func (s *Service) list(ctx context.Context, in ListInput) ([]ListedNote, []ListedNoteWithDeleted, error) {
	deletedFilter, deletedCol := " AND d.deleted_at IS NULL", ""
	if in.IncludeDeleted {
		deletedFilter, deletedCol = "", ", d.deleted_at"
	}
	cols := `
            SELECT d.id, d.slug, d.title,
                   LEFT(d.content, 200) AS snippet,
                   MD5(d.content) AS content_hash,
                   ac.name AS created_by, d.created_at, d.updated_at,
                   to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS updated_at_exact,
                   d.last_accessed` + deletedCol + `
            FROM documents d
            LEFT JOIN actors ac ON ac.id = d.created_by_actor_id`
	var sql string
	params := []any{in.Namespace, pgbind.OrDefault(in.Limit, 50), pgbind.OrDefault(in.Offset, 0)}
	if in.Prefix != "" {
		sql = cols + `
            WHERE d.namespace = $1 AND LOWER(d.slug) LIKE LOWER($4)` + deletedFilter + `
            ORDER BY d.updated_at DESC, d.slug ASC
            LIMIT $2 OFFSET $3`
		params = append(params, in.Prefix+"%")
	} else {
		sql = cols + `
            WHERE d.namespace = $1` + deletedFilter + `
            ORDER BY d.updated_at DESC
            LIMIT $2 OFFSET $3`
	}

	rows, err := s.DB.Query(ctx, sql, params...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	plain := []ListedNote{}
	withDeleted := []ListedNoteWithDeleted{}
	for rows.Next() {
		var n ListedNote
		var created, updated, accessed, deleted *time.Time
		dest := []any{&n.ID, &n.Slug, &n.Title, &n.Snippet, &n.ContentHash, &n.CreatedBy, &created, &updated, &n.UpdatedAtExact, &accessed}
		if in.IncludeDeleted {
			dest = append(dest, &deleted)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		n.CreatedAt, n.UpdatedAt, n.LastAccessed = jsTime(created), jsTime(updated), jsTime(accessed)
		if in.IncludeDeleted {
			withDeleted = append(withDeleted, ListedNoteWithDeleted{ListedNote: n, DeletedAt: jsTime(deleted)})
		} else {
			plain = append(plain, n)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return plain, withDeleted, nil
}

// Note is a read response. TotalLines is set for a paginated read.
type Note struct {
	ID         int     `json:"id"`
	Namespace  string  `json:"namespace"`
	Slug       string  `json:"slug"`
	Title      *string `json:"title"`
	Content    string  `json:"content"`
	CreatedBy  *string `json:"created_by"`
	CreatedAt  Time    `json:"created_at"`
	UpdatedAt  Time    `json:"updated_at"`
	Metadata   JSON    `json:"metadata"`
	Extension  *string `json:"extension"`
	TotalLines *int    `json:"total_lines,omitempty"`
}

func notFound(slug string) error {
	return apierr.New(http.StatusNotFound, "Note not found: "+slug)
}

// Read returns a live note (slug matched case-insensitively) and stamps its
// last_accessed in the background, which feeds the search decay and boost.
//
// The stamp matches the row by the id the read returned, not by the slug:
// when the note is deleted and saved again at the slug before the stamp
// runs, the new note (another id) was not read and keeps its value, and
// the deleted one is not stamped. GREATEST keeps a newer stamp: NOW() is
// the time the stamp's statement began, and when it waits for the row lock
// of another write that stamps the row (an edit, another read, a search),
// that write's later time is on the row when the wait ends.
func (s *Service) Read(ctx context.Context, namespace, slug string) (Note, error) {
	n, err := s.read(ctx, namespace, slug)
	if err != nil {
		return Note{}, err
	}
	s.background("LAST_ACCESSED_UPDATE_FAILED", namespace, slug, func(ctx context.Context) error {
		_, err := s.DB.Exec(ctx, "UPDATE documents SET last_accessed = GREATEST(last_accessed, NOW()) WHERE id = $1 AND deleted_at IS NULL", n.ID)
		return err
	})
	return n, nil
}

// read is Read without the last_accessed stamp. Edit reads through it and
// stamps the note in its own update, so an edit that does not commit a
// write stamps no note.
func (s *Service) read(ctx context.Context, namespace, slug string) (Note, error) {
	var n Note
	var created, updated *time.Time
	var meta []byte
	err := s.DB.QueryRow(ctx, `
        SELECT d.id, d.namespace, d.slug, d.title, d.content,
               ac.name AS created_by, d.created_at, d.updated_at, d.metadata, d.extension
        FROM documents d
        LEFT JOIN actors ac ON ac.id = d.created_by_actor_id
        WHERE d.namespace = $1 AND LOWER(d.slug) = LOWER($2) AND d.deleted_at IS NULL
    `, namespace, slug).Scan(&n.ID, &n.Namespace, &n.Slug, &n.Title, &n.Content, &n.CreatedBy, &created, &updated, &meta, &n.Extension)
	if errors.Is(err, pgx.ErrNoRows) {
		return Note{}, notFound(slug)
	}
	if err != nil {
		return Note{}, err
	}
	n.CreatedAt, n.UpdatedAt, n.Metadata = jsTime(created), jsTime(updated), meta
	return n, nil
}

// Deleted is the delete response.
type Deleted struct {
	Deleted bool   `json:"deleted"`
	Slug    string `json:"slug"`
}

// Delete soft-deletes a live note and hard-deletes its chunks (in the
// background), so stale text stops reaching search. With expectedUpdatedAt
// (updated_at_exact from a listing) the delete happens only if the note is
// still that version: a note rewritten since is a 409, one already gone a
// 404. memory-sync's prune relies on this.
func (s *Service) Delete(ctx context.Context, namespace, slug string, expectedUpdatedAt *string) (Deleted, error) {
	return s.DeleteFor(ctx, namespace, slug, expectedUpdatedAt, Fence{})
}

// DeleteFor is Delete for a caller: it refuses, with nothing deleted, when
// the fence's actor no longer holds the namespace or the fence's writer no
// longer holds delete there (Fence says why).
func (s *Service) DeleteFor(ctx context.Context, namespace, slug string, expectedUpdatedAt *string, fence Fence) (Deleted, error) {
	params := []any{namespace, slug}
	versionClause := ""
	if expectedUpdatedAt != nil {
		params = append(params, *expectedUpdatedAt)
		versionClause = " AND updated_at = $3::timestamptz"
	}
	// The soft delete and the chunk removal are one transaction. The chunks
	// must go before a new note can be saved at the slug: as a background
	// job keyed by slug, the removal could run after the new note's
	// re-index and take its chunks. The new note's save waits on this row
	// until the commit (the live-slug unique index), and an in-flight
	// re-index of this note holds the row, so the update waits for its
	// chunks and then removes them.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Deleted{}, err
	}
	// Rollback after Commit is a no-op; this covers every early return.
	defer tx.Rollback(ctx)
	// The folder-move lock, shared, for the fence's checks, which must see
	// the actor delete either not started or committed (Fence.check). It
	// comes first, before the note's row lock (the order at
	// moveFolderLockClass).
	if err := memory.LockNamespacesShared(ctx, tx, namespace); err != nil {
		return Deleted{}, err
	}
	if err := fence.check(ctx, tx, namespace, permissions.Delete); err != nil {
		return Deleted{}, err
	}
	var id int
	var length *int
	err = tx.QueryRow(ctx, `
        UPDATE documents
        SET deleted_at = NOW()
        WHERE namespace = $1 AND LOWER(slug) = LOWER($2) AND deleted_at IS NULL`+versionClause+`
        RETURNING id, octet_length(content) AS content_length
    `, params...).Scan(&id, &length)
	if errors.Is(err, pgx.ErrNoRows) {
		if expectedUpdatedAt != nil {
			var one int
			err := tx.QueryRow(ctx, "SELECT 1 FROM documents WHERE namespace = $1 AND LOWER(slug) = LOWER($2) AND deleted_at IS NULL", namespace, slug).Scan(&one)
			if err == nil {
				return Deleted{}, apierr.New(http.StatusConflict, "Note changed since it was read: "+slug)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return Deleted{}, err
			}
		}
		return Deleted{}, notFound(slug)
	}
	if err != nil {
		return Deleted{}, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM memory_chunks WHERE namespace = $1 AND LOWER(source_file) = LOWER($2)", namespace, slug); err != nil {
		return Deleted{}, err
	}
	bytes := 0
	if length != nil {
		bytes = *length
	}
	if err := addUsage(ctx, tx, namespace, -1, -bytes); err != nil {
		return Deleted{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Deleted{}, err
	}
	s.broadcast(namespace, slug, "deleted")
	return Deleted{Deleted: true, Slug: slug}, nil
}

// Restored is the restore response.
type Restored struct {
	ID        int     `json:"id"`
	Namespace string  `json:"namespace"`
	Slug      string  `json:"slug"`
	Title     *string `json:"title"`
}

// purgedError is Restore's 410 for a retention tombstone.
func purgedError(slug, purgedAt string) error {
	return apierr.New(http.StatusGone,
		"Note content was purged by retention on "+purgedAt+" and cannot be restored: "+slug)
}

// Restore clears deleted_at on a soft-deleted note. Its chunks were removed
// at delete; a later save re-indexes it. A retention tombstone (content
// purged, metadata.purged_at set) is 410: restoring it would bring back an
// empty note.
func (s *Service) Restore(ctx context.Context, namespace, slug string) (Restored, error) {
	return s.RestoreFor(ctx, namespace, slug, Fence{})
}

// RestoreFor is Restore for a caller: it refuses, with nothing restored,
// when the fence's actor no longer holds the namespace or the fence's
// writer no longer holds write there (Fence says why).
func (s *Service) RestoreFor(ctx context.Context, namespace, slug string, fence Fence) (Restored, error) {
	var id int
	var purgedAt *string
	err := s.DB.QueryRow(ctx,
		`SELECT id, metadata->>'purged_at' AS purged_at
         FROM documents WHERE namespace = $1 AND LOWER(slug) = LOWER($2) AND deleted_at IS NOT NULL`,
		namespace, slug).Scan(&id, &purgedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Restored{}, apierr.New(http.StatusNotFound, "No deleted note found: "+slug)
	}
	if err != nil {
		return Restored{}, err
	}
	if purgedAt != nil && *purgedAt != "" {
		return Restored{}, purgedError(slug, *purgedAt)
	}

	// A restore makes a note live at its slug, as a save does, so it holds
	// the folder-move lock the same way (see Save).
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Restored{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := memory.LockNamespacesShared(ctx, tx, namespace); err != nil {
		return Restored{}, err
	}
	if err := fence.check(ctx, tx, namespace, permissions.Write); err != nil {
		return Restored{}, err
	}
	var r Restored
	var bytes int
	// The read above ran before the lock. The guard restores the row only
	// if it is still a deleted note at this slug in this namespace, and its
	// content was not purged since (the same test as above: an empty
	// purged_at is no purge). The retention purge empties the content of a
	// deleted note; without the purge test a purge between the read and
	// this UPDATE would bring back an empty note. The size is the restored
	// content's, read under this UPDATE's row lock.
	err = tx.QueryRow(ctx, `
        UPDATE documents d
        SET deleted_at = NULL
        WHERE d.id = $1 AND d.namespace = $2 AND LOWER(d.slug) = LOWER($3) AND d.deleted_at IS NOT NULL
          AND COALESCE(d.metadata->>'purged_at', '') = ''
        RETURNING d.id, d.namespace, d.slug, d.title, octet_length(d.content)
    `, id, namespace, slug).Scan(&r.ID, &r.Namespace, &r.Slug, &r.Title, &bytes)
	if errors.Is(err, pgx.ErrNoRows) {
		// The note the read found changed before the lock. A purge of it
		// is a 410 as above; anything else (a concurrent restore that won,
		// a move, a hard delete) is the 404 a restore gave before.
		var purged *string
		err := tx.QueryRow(ctx, `
            SELECT metadata->>'purged_at' FROM documents
            WHERE id = $1 AND namespace = $2 AND LOWER(slug) = LOWER($3) AND deleted_at IS NOT NULL`,
			id, namespace, slug).Scan(&purged)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Restored{}, err
		}
		if err == nil && purged != nil && *purged != "" {
			return Restored{}, purgedError(slug, *purged)
		}
		return Restored{}, apierr.New(http.StatusNotFound, "No deleted note found: "+slug)
	}
	if err != nil {
		// The one-live-note-per-slug index ignores case: a live note at
		// this slug in any case blocks the restore.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return Restored{}, apierr.New(http.StatusConflict,
				"A live note already exists at slug: "+slug+". Move or delete it before restoring.")
		}
		return Restored{}, err
	}
	if err := s.chargeUsage(ctx, tx, namespace, 1, bytes); err != nil {
		return Restored{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Restored{}, err
	}
	s.broadcast(namespace, slug, "restored")
	return r, nil
}

// changedNote is the row an edit or a move returns.
type changedNote struct {
	ID               int     `json:"id"`
	Namespace        string  `json:"namespace"`
	Slug             string  `json:"slug"`
	Title            *string `json:"title"`
	CreatedByActorID *int    `json:"created_by_actor_id"`
	CreatedAt        Time    `json:"created_at"`
	UpdatedAt        Time    `json:"updated_at"`
	CreatedBy        *string `json:"created_by"`
}

// scanChanged reads the first row of an UPDATE ... RETURNING that may touch
// several rows (the WHERE does not exclude soft-deleted rows at the slug, as
// in Node). ok is false when it touched none. created_by is resolved by the
// caller, at the point Node resolved it. Columns after the note's seven
// (sizes for the usage counters) are scanned into extra.
func scanChanged(rows pgx.Rows, extra ...any) (changedNote, bool, error) {
	var n changedNote
	found := false
	for rows.Next() {
		if found {
			continue
		}
		var created, updated *time.Time
		dest := []any{&n.ID, &n.Namespace, &n.Slug, &n.Title, &n.CreatedByActorID, &created, &updated}
		dest = append(dest, extra...)
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return changedNote{}, false, err
		}
		n.CreatedAt, n.UpdatedAt = jsTime(created), jsTime(updated)
		found = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return changedNote{}, false, err
	}
	return n, found, nil
}

// Edited is the edit response: the note's row and how many occurrences
// were replaced.
type Edited struct {
	*changedNote
	Replacements int `json:"replacements"`
}

// MarshalJSON writes the note's fields then replacements, or only
// replacements when the update touched no row (as Node's spread of
// undefined did).
func (e Edited) MarshalJSON() ([]byte, error) {
	if e.changedNote == nil {
		return []byte(fmt.Sprintf(`{"replacements":%d}`, e.Replacements)), nil
	}
	type plain Edited
	return json.Marshal(plain(e))
}

// EditInput is one search-and-replace edit. NewString nil is a missing
// new_string. ReplaceAll is the truthiness of replace_all.
type EditInput struct {
	Namespace, Slug string
	OldString       string
	NewString       *string
	ReplaceAll      bool
	// Fence is who the edit is for: the edit writes nothing when its actor
	// no longer holds the namespace or its writer no longer holds write
	// there. The zero Fence checks nothing.
	Fence Fence
}

// Edit replaces OldString in the note's content. It must occur exactly once
// unless ReplaceAll. The replacement is literal. The note is re-indexed in
// the background.
//
// The new content is built in Go from a read of the note, so the update
// writes only the row that read returned, and only while that row still
// holds the content the edit was built from (see the guard in edit). When
// a concurrent write changed the note first, the edit reads it again and
// applies the same replacement to the new content.
//
// The edit's reads do not stamp last_accessed (see read). The note's write
// stamps it, so an edit that does not commit a write stamps nothing.
func (s *Service) Edit(ctx context.Context, in EditInput) (Edited, error) {
	if in.OldString == "" || in.NewString == nil {
		return Edited{}, badRequest("Required fields: old_string, new_string")
	}
	return s.edit(ctx, in, 1, 0, 0)
}

// maxEditAttempts bounds how often an edit writes: each write after the
// first comes after a concurrent write changed the note between the
// edit's read and its write. Concurrent edits of one note do not keep
// winning that race often.
const maxEditAttempts = 3

// edit is Edit; attempt counts the starts. From the second start, noteID is
// the id of the note the first start read, and replacements is what the
// start before would have answered.
func (s *Service) edit(ctx context.Context, in EditInput, attempt, noteID, replacements int) (Edited, error) {
	doc, err := s.read(ctx, in.Namespace, in.Slug)
	if attempt > 1 {
		// The note the edit started on is gone from the slug: deleted,
		// moved, or deleted and saved again as a new note (a new id). The
		// edit does not write into another note. The answer is the one an
		// edit gave when the note went away between its read and its
		// write: the replacements and no note, with nothing written,
		// re-indexed or broadcast.
		var apiErr *apierr.Error
		gone := errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
		if err == nil && doc.ID != noteID {
			gone = true
		}
		if gone {
			return Edited{Replacements: replacements}, nil
		}
	}
	if err != nil {
		return Edited{}, err
	}
	if attempt > maxEditAttempts {
		return Edited{}, apierr.New(http.StatusConflict,
			`Note at slug "`+in.Slug+`" kept changing during the edit; edit it again.`)
	}
	content := doc.Content
	count := strings.Count(content, in.OldString)
	if count == 0 {
		return Edited{}, badRequest("old_string not found in document")
	}
	if count > 1 && !in.ReplaceAll {
		return Edited{}, badRequest(fmt.Sprintf("old_string appears %d times — use replace_all to replace all occurrences, or provide more context to make it unique", count))
	}
	updated := strings.ReplaceAll(content, in.OldString, *in.NewString)
	replaced := 1
	if in.ReplaceAll {
		replaced = count
	}

	maxBytes, err := s.maxNoteBytes()
	if err != nil {
		return Edited{}, err
	}
	if len(updated) > maxBytes {
		return Edited{}, apierr.New(http.StatusInternalServerError,
			"Edit would exceed maximum note size ("+kb(len(updated))+"KB / "+kb(maxBytes)+"KB limit)")
	}
	// The update and its usage delta are one transaction (chargeUsage).
	// Rollback after Commit is a no-op; the uncancelled context lets it run
	// if ctx is cancelled mid-edit.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Edited{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	// The folder-move lock, shared, for the fence's checks, before the
	// UPDATE's row lock (see DeleteFor). Each start of the edit takes it in
	// its own transaction.
	if err := memory.LockNamespacesShared(ctx, tx, in.Namespace); err != nil {
		return Edited{}, err
	}
	if err := in.Fence.check(ctx, tx, in.Namespace, permissions.Write); err != nil {
		return Edited{}, err
	}
	// Only the live row: soft-deleted copies of the slug are the note's
	// restore points, and writing into them would make every restore give
	// back today's content.
	//
	// The guard: the row the read returned (id), still holding the content
	// the edit was built from, still live at this namespace and slug. The
	// content, not updated_at, because the new content is a function of it:
	// when it is unchanged the edit is right to write, whatever else
	// happened. The namespace and slug keep a note that was moved away
	// unchanged from being edited, and charged to this namespace. The
	// UPDATE locks the row (or waits for a write that holds it, then checks
	// the guard against the row that write left), so no write can land
	// between the check and this one.
	//
	// The edit is the note's access, so the same UPDATE stamps
	// last_accessed: on the row it writes (by id), once, and only when the
	// edit commits. An edit that does not commit stamps nothing. NOW() is
	// the transaction's start, so a read that stamped the row after this
	// transaction began holds a later time; GREATEST keeps that one and
	// never moves the stamp back (it skips a NULL).
	//
	// The usage delta is the stored size after the edit minus the size of
	// the content the edit was built from ($5). The guard makes that the
	// size the row held: d.content = $5 under the default (deterministic)
	// collation holds only for the same bytes.
	rows, err := tx.Query(ctx, `
        UPDATE documents d
        SET content = $1, updated_at = NOW(), last_accessed = GREATEST(d.last_accessed, NOW())
        WHERE d.id = $4 AND d.content = $5
          AND d.namespace = $2 AND LOWER(d.slug) = LOWER($3) AND d.deleted_at IS NULL
        RETURNING d.id, d.namespace, d.slug, d.title, d.created_by_actor_id, d.created_at, d.updated_at,
                  octet_length(d.content), octet_length($5::text)
    `, updated, in.Namespace, in.Slug, doc.ID, content)
	if err != nil {
		return Edited{}, err
	}
	var newBytes, oldBytes int
	note, found, err := scanChanged(rows, &newBytes, &oldBytes)
	if err != nil {
		return Edited{}, err
	}
	if !found {
		// The note changed or went away after the read. Nothing was
		// written, so the usage, the index and listeners are left alone
		// (a re-index here would bring back chunks for a deleted note).
		// Start again from the read, which tells the two apart. The
		// rollback comes first, so the next start holds no connection or
		// lock of this one.
		tx.Rollback(context.WithoutCancel(ctx))
		return s.edit(ctx, in, attempt+1, doc.ID, replaced)
	}
	if err := s.chargeUsage(ctx, tx, in.Namespace, 0, newBytes-oldBytes); err != nil {
		return Edited{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Edited{}, err
	}
	if note.CreatedBy, err = s.createdByName(ctx, note.CreatedByActorID); err != nil {
		return Edited{}, err
	}
	namespace, slug, documentID := in.Namespace, in.Slug, note.ID
	s.background("REINDEX_FAILED", namespace, slug, func(ctx context.Context) error {
		_, err := s.Memory.IngestDocument(ctx, documentID, namespace, slug, updated)
		return err
	})
	s.broadcast(namespace, slug, "edited")

	return Edited{changedNote: &note, Replacements: replaced}, nil
}

// MoveInput is one move. NewNamespace "" keeps the namespace.
// NewSlugNotString marks a new_slug of another JSON type.
type MoveInput struct {
	Namespace, Slug  string
	NewSlug          string
	NewSlugNotString bool
	NewNamespace     string
	// TargetActorID is the id of the actor whose namespace the target is,
	// as a route read it before its access check, as
	// SaveInput.NamespaceActorID is for a save (it says why). 0 means not
	// given, and Move reads the target's actor itself.
	TargetActorID int
	// SourceActorID is the id of the actor whose namespace the source is,
	// read the same way (Fence.NamespaceActorID says how and why): Move
	// refuses with 409 NAMESPACE_DELETED when that actor no longer holds
	// the source under the lock, so a caller whose account was deleted, and
	// whose name a new account took since, does not move the new account's
	// note out. 0 means not given, and the source's actor is not checked.
	SourceActorID int
	// Writer is the actor a route moves the note for, as
	// SaveInput.Writer is for a save. Move checks its write access to the
	// target, and permissions.MoveSourceOps on the source, again under the
	// folder-move locks.
	Writer *permissions.Writer
}

// Move renames a note (and optionally moves it to another namespace),
// recomputing its kind, and moves its chunks with it. The target slug must
// not hold a live note (409), nor a raw chunk file (409, see
// checkMoveOntoRawFile).
func (s *Service) Move(ctx context.Context, in MoveInput) (any, error) {
	if err := ValidateSlug(in.NewSlug, in.NewSlugNotString, false); err != nil {
		return nil, err
	}
	target := in.NewNamespace
	if target == "" {
		target = in.Namespace
	}
	// The target's actor, checked again under the lock (see Save): the
	// caller's id when given, else read here. The source's actor, when the
	// caller gives it (SourceActorID), is checked with it.
	var owners memory.NamespaceOwners
	var err error
	if in.TargetActorID != 0 {
		owners = memory.NamespaceOwners{target: in.TargetActorID}
	} else {
		owners, err = memory.ReadNamespaceOwners(ctx, s.DB, target)
		if err != nil {
			return nil, err
		}
	}
	// A rename in one namespace has one entry: the target's, which the
	// route read the same way.
	if in.SourceActorID != 0 && in.Namespace != target {
		owners[in.Namespace] = in.SourceActorID
	}

	var sourceID int
	var title *string
	err = s.DB.QueryRow(ctx,
		"SELECT id, title FROM documents WHERE namespace = $1 AND LOWER(slug) = LOWER($2) AND deleted_at IS NULL",
		in.Namespace, in.Slug).Scan(&sourceID, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(in.Slug)
	}
	if err != nil {
		return nil, err
	}

	// The note itself is not a conflict, so a rename that only changes case
	// ("notes/a" to "Notes/A") goes through.
	var conflict int
	err = s.DB.QueryRow(ctx,
		"SELECT id FROM documents WHERE namespace = $1 AND LOWER(slug) = LOWER($2) AND deleted_at IS NULL AND id <> $3",
		target, in.NewSlug, sourceID).Scan(&conflict)
	if err == nil {
		return nil, apierr.New(http.StatusConflict, "Target slug already exists: "+target+"/"+in.NewSlug)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	// The note and its chunks move in one transaction. As two writes, a
	// second move of the note could run between them, find no chunks at
	// the middle slug, and the first move would then leave the chunks
	// there. In one transaction the UPDATE's row lock makes the second move
	// wait until both writes commit. Rollback after Commit is a no-op; the
	// uncancelled context lets it run if ctx is cancelled mid-move.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	// The note lands at a slug of the target namespace with its chunks, and
	// its chunks leave the source namespace, so the move holds the
	// folder-move lock of both, shared (see Save). A shared request waits
	// behind a folder move that is itself waiting for the lock, so two
	// moves that took the two namespaces in opposite orders could deadlock
	// through two folder moves. LockNamespacesShared takes them in the
	// order of their lock keys.
	if err := memory.LockNamespacesShared(ctx, tx, in.Namespace, target); err != nil {
		return nil, err
	}
	if err := memory.CheckNamespaceOwners(ctx, tx, owners); err != nil {
		return nil, err
	}
	// Both namespaces, as the route checked them: write on the target, where
	// the note and its chunks land, and permissions.MoveSourceOps (write,
	// read and delete) on the source they leave, also when the two are one
	// namespace (a rename). Both locks are held, so the check of each sees
	// the delete of its actor either not started or committed.
	if target != in.Namespace {
		if err := permissions.RecheckAccess(ctx, tx, in.Writer, target, permissions.Write); err != nil {
			return nil, err
		}
	}
	if err := permissions.RecheckAll(ctx, tx, in.Writer, in.Namespace, permissions.MoveSourceOps...); err != nil {
		return nil, err
	}

	// Only the live row (sourceID). Soft-deleted copies stay at the old slug
	// as its restore points; moving them too made the RETURNING row (the
	// note this answers with) whichever copy came back first. The row must
	// still be live and still at the source: a delete or move that ran since
	// the SELECT above leaves no row, and the move stops before the chunks
	// and the usage counters move.
	rows, err := tx.Query(ctx, `
        UPDATE documents
        SET slug = $1, namespace = $2, updated_at = NOW(), kind = $4
        WHERE id = $3 AND deleted_at IS NULL AND namespace = $5 AND LOWER(slug) = LOWER($6)
        RETURNING id, namespace, slug, title, created_by_actor_id, created_at, updated_at, octet_length(content)
    `, in.NewSlug, target, sourceID, SlugToKind(in.NewSlug), in.Namespace, in.Slug)
	if err != nil {
		return nil, err
	}
	var size int
	note, found, err := scanChanged(rows, &size)
	if err != nil {
		// The conflict check above runs before this transaction, so another
		// move, save or restore can make a note live at the target after it.
		// The one-live-note-per-slug index (which ignores case) then refuses
		// this UPDATE: the same 409 as the check. The UPDATE waits for that
		// writer to commit or roll back before it decides, so a rollback
		// lets this move go on. Only that index's violation is the 409;
		// any other error is returned as it is.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == liveSlugIndex {
			return nil, apierr.New(http.StatusConflict, "Target slug already exists: "+target+"/"+in.NewSlug)
		}
		return nil, err
	}
	if !found {
		return nil, notFound(in.Slug)
	}
	// The chunks leave the source key and land at the target key. A raw
	// ingest at either key takes its per-file lock and holds the folder-move
	// lock only shared, as this move does, so without the per-file lock it
	// could write between the raw-file check below and the chunk update: at
	// the target its chunks would be merged with the note's, at the source
	// the note's chunks would be replaced by its own and carried along.
	// With it, the ingest commits first (and the check sees its chunks) or
	// waits for this commit. Step 4 of the lock order (moveFolderLockClass):
	// after the documents row, before the chunks.
	if err := memory.LockIngestKeys(ctx, tx,
		memory.IngestKey{Namespace: in.Namespace, SourceFile: in.Slug},
		memory.IngestKey{Namespace: target, SourceFile: in.NewSlug}); err != nil {
		return nil, err
	}
	if err := checkMoveOntoRawFile(ctx, tx, in, target); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		"UPDATE memory_chunks SET source_file = $1, namespace = $2 WHERE namespace = $3 AND LOWER(source_file) = LOWER($4)",
		in.NewSlug, target, in.Namespace, in.Slug); err != nil {
		return nil, err
	}
	if target != in.Namespace {
		if err := s.moveUsage(ctx, tx, size, in.Namespace, target); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if note.CreatedBy, err = s.createdByName(ctx, note.CreatedByActorID); err != nil {
		return nil, err
	}
	s.broadcast(in.Namespace, in.Slug, "moved")
	s.broadcast(target, in.NewSlug, "moved")
	return note, nil
}

// liveSlugIndex is the unique index that allows one live note per
// (namespace, LOWER(slug)) (migration LLM-1035).
const liveSlugIndex = "documents_namespace_lower_slug_active_key"

// checkMoveOntoRawFile refuses a note move with a 409 when chunks other
// than the note's own sit at the target key: a raw file (chunks with no
// live note). Chunks belong to a note by LOWER(source_file) = LOWER(slug),
// so the chunk update would make the raw file's chunks part of the moved
// note. MovePrefix has the same rule (checkLandingOnStationaryRaw).
//
// It runs after the note's UPDATE, so the only live note at the target key
// is the moved one (the unique index on (namespace, LOWER(slug)) allows no
// other); any chunk there that is not at the source key is not the note's.
// The source key is left out for a rename that changes only the case, where
// both keys are one and the chunks there are the note's own. Postgres does
// the lowering, under the same collation as the chunk match. The caller
// holds the ingest lock of both keys, so no ingest writes there until it
// commits.
func checkMoveOntoRawFile(ctx context.Context, tx pgx.Tx, in MoveInput, target string) error {
	var raw string
	err := tx.QueryRow(ctx, `
        SELECT source_file FROM memory_chunks
        WHERE namespace = $1 AND LOWER(source_file) = LOWER($2)
          AND NOT (namespace = $3 AND LOWER(source_file) = LOWER($4))
        ORDER BY source_file COLLATE "C"
        LIMIT 1
    `, target, in.NewSlug, in.Namespace, in.Slug).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return apierr.New(http.StatusConflict, "Target slug holds a raw chunk file: "+target+"/"+raw)
}
