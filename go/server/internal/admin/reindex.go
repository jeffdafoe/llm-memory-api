package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
)

// enrichPause is the pause after each note's enrichment call in a reindex,
// so the provider is not hammered.
const enrichPause = 200 * time.Millisecond

// reindexState is Node's in-memory reindexState: it survives page reloads
// and is lost on restart. Nil (no reindex since start, or cleared) answers
// {running: false}.
type reindexState struct {
	mu    sync.Mutex
	state *reindexProgress
}

type reindexError struct {
	Namespace string `json:"namespace"`
	Slug      string `json:"slug"`
	Error     string `json:"error"`
}

// reindexResult is the finished result, or {error} when the reindex itself
// failed.
type reindexResult struct {
	ChunksDeleted int64          `json:"chunks_deleted"`
	DocsIndexed   int            `json:"docs_indexed"`
	ChunksCreated int            `json:"chunks_created"`
	Errors        []reindexError `json:"errors"`
	// SkippedIDs is every note the run wrote nothing for because it was not
	// live, or no longer held the content the run read: deleted, retired or
	// edited since (an edit queues its own re-index). With ids it also
	// holds each id that named no live note when the run read its list.
	// omitempty keeps the answer as it was when nothing was skipped.
	SkippedIDs []int `json:"skipped_ids,omitempty"`
}

type reindexFailure struct {
	Error string `json:"error"`
}

type reindexProgress struct {
	running       bool
	current       int
	total         int
	chunksCreated int
	errors        []reindexError
	skippedIDs    []int
	result        any // nil, reindexResult or reindexFailure
}

type reindexStatus struct {
	Running       bool `json:"running"`
	Current       int  `json:"current"`
	Total         int  `json:"total"`
	ChunksCreated int  `json:"chunks_created"`
	ErrorsCount   int  `json:"errors_count"`
	Result        any  `json:"result"`
}

// notesReindex is POST /admin/notes/reindex: it answers at once and then,
// in the background, indexes every live note again, one at a time, oldest
// namespace and slug first. Nothing is deleted first: each note's
// IngestDocument replaces the chunks at its own key in the transaction that
// writes them, so a note keeps its old chunks until its new ones land, and
// chunks with no live note (a file stored by POST /memory/ingest) are not
// touched. A live note that has nothing to index, for its path or its text,
// loses any chunks it has.
//
// An optional slug_prefix (a non-empty string) limits the run to the notes
// whose slug starts with it, in every namespace: only they are indexed
// again. It is for a change to how one folder is indexed, such as a sim
// NPC's context/people/ impressions (LLM-1033), where re-embedding every
// note would be wasted provider calls. The match is case-sensitive, as the
// folder rules are.
//
// An optional ids (a non-empty array of documents ids) limits the run to
// those notes: each live one is indexed again at its current key, through
// IngestDocument like every note. It is the operator's re-index of named
// notes (LLM-1080). A raw ingest (POST /memory/ingest) is refused with 409
// when a live note is at its key at the time it looks
// (memory.refuseANotesKey has what that promises), because a live note owns
// its key. A re-index by id follows each note to
// its current key (a note moved since the operator listed it is indexed at
// its new key, or not at all when the new path is not indexed) and never
// writes at a key the note left; a note deleted, retired or edited since
// gets nothing written. Such a note, and an id with no live note, is
// reported in skipped_ids. A named note whose path is not indexed
// (context/, except a sim NPC's impressions) gets 0 chunks created, its
// existing chunks left alone, and is counted in docs_indexed as in a full
// run; IngestDocument returns for such a path before it checks the row, so
// that count does not say the note was still live. ids and slug_prefix
// cannot be combined.
func (rt *ContentRoutes) notesReindex(w http.ResponseWriter, r *http.Request) error {
	prefix := ""
	var ids []int
	if f, ok := httpapi.BodyFields(r); ok {
		if f.Raw("slug_prefix") != nil {
			s, isString := f.String("slug_prefix")
			if !isString || s == "" {
				return httpapi.BadRequest(w, "slug_prefix must be a non-empty string")
			}
			prefix = s
		}
		if f.Raw("ids") != nil {
			parsed, ok := reindexIDs(f)
			if !ok {
				return httpapi.BadRequest(w, "ids must be a non-empty array of note ids (positive integers)")
			}
			ids = parsed
		}
	}
	if prefix != "" && ids != nil {
		return httpapi.BadRequest(w, "ids and slug_prefix cannot be combined")
	}

	rt.reindex.mu.Lock()
	if rt.reindex.state != nil && rt.reindex.state.running {
		rt.reindex.mu.Unlock()
		httpapi.WriteError(w, http.StatusConflict, "CONFLICT", "Reindex already in progress")
		return nil
	}
	progress := &reindexProgress{running: true, errors: []reindexError{}}
	rt.reindex.state = progress
	rt.reindex.mu.Unlock()

	userID := User(r).ID
	// The run starts before the answer is written, so a failed write (the
	// client gone) cannot leave a state that says running with no run
	// behind it. Node's run had no bound; each step waits on the embeddings
	// API.
	if !db.BackgroundUnbounded(func(ctx context.Context) {
		rt.runReindex(ctx, progress, userID, prefix, ids)
	}) {
		// Shutting down: nothing will run, so nothing is running.
		rt.reindex.mu.Lock()
		progress.running = false
		progress.result = reindexFailure{Error: "server is shutting down"}
		rt.reindex.mu.Unlock()
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]bool{"started": true})
}

// reindexIDs reads the ids field: a non-empty JSON array whose every
// element is a whole number from 1 to the largest documents id (int4).
func reindexIDs(f httpapi.Fields) ([]int, bool) {
	elems, isArray := f.Array("ids")
	if !isArray || len(elems) == 0 {
		return nil, false
	}
	ids := make([]int, 0, len(elems))
	for _, raw := range elems {
		// Unmarshal into an int64 refuses a string, a fraction (1.5) and an
		// exponent form, so only a plain whole number gets through.
		var id int64
		if err := json.Unmarshal(raw, &id); err != nil || id < 1 || id > math.MaxInt32 {
			return nil, false
		}
		ids = append(ids, int(id))
	}
	return ids, true
}

func (rt *ContentRoutes) runReindex(ctx context.Context, p *reindexProgress, userID int, prefix string, ids []int) {
	fail := func(err error) {
		rt.Log.Errorf("Admin notes reindex error: %s", err)
		rt.reindex.mu.Lock()
		p.running = false
		p.result = reindexFailure{Error: err.Error()}
		rt.reindex.mu.Unlock()
	}
	selectSQL := "SELECT id, namespace, slug, content, title, metadata FROM documents WHERE deleted_at IS NULL ORDER BY namespace, slug"
	var args []any
	if prefix != "" {
		// The prefix is matched literally: EscapeLikePattern escapes the
		// LIKE wildcards in it, and the appended "%" is the one wildcard.
		args = []any{memory.EscapeLikePattern(prefix) + "%"}
		selectSQL = `SELECT id, namespace, slug, content, title, metadata FROM documents
            WHERE deleted_at IS NULL AND slug LIKE $1 ESCAPE '\'
            ORDER BY namespace, slug`
	}
	if ids != nil {
		args = []any{ids}
		selectSQL = `SELECT id, namespace, slug, content, title, metadata FROM documents
            WHERE deleted_at IS NULL AND id = ANY($1::int[])
            ORDER BY namespace, slug`
	}
	// chunksDeleted counts the chunks removed from notes with nothing to index.
	var chunksDeleted int64

	type doc struct {
		id                       int
		namespace, slug, content string
		title                    *string
		metadata                 []byte
	}
	rows, err := rt.DB.Query(ctx, selectSQL, args...)
	if err != nil {
		fail(err)
		return
	}
	var docs []doc
	for rows.Next() {
		var d doc
		if err := rows.Scan(&d.id, &d.namespace, &d.slug, &d.content, &d.title, &d.metadata); err != nil {
			rows.Close()
			fail(err)
			return
		}
		docs = append(docs, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		fail(err)
		return
	}
	// With ids, each id the list read found no live note for is skipped
	// (deleted, retired, or never a note). A map[int]bool is Go's set; an id
	// given twice is reported once.
	var missing []int
	if ids != nil {
		found := map[int]bool{}
		for _, d := range docs {
			found[d.id] = true
		}
		for _, id := range ids {
			if !found[id] {
				found[id] = true
				missing = append(missing, id)
			}
		}
	}
	rt.reindex.mu.Lock()
	p.total = len(docs)
	p.skippedIDs = append(p.skippedIDs, missing...)
	rt.reindex.mu.Unlock()

	// config.get threw on a missing key, outside the per-note try: the
	// whole reindex fails before any note.
	enabled, err := rt.Config.Get("note_enrichment_enabled")
	if err != nil {
		fail(err)
		return
	}
	enrich := enabled == "true"
	// skipped counts the notes of docs that IngestDocument skipped, so
	// docs_indexed counts only notes the run indexed.
	skipped := 0
	for _, d := range docs {
		// IngestDocument, not Ingest: the list above is a snapshot, and a
		// note can be deleted, edited or moved while the run embeds it. The
		// row guard writes nothing for a deleted or newer note and follows a
		// move, so the run cannot put back chunks a later write removed.
		res, err := rt.Memory.IngestDocument(ctx, d.id, d.namespace, d.slug, d.content)
		// An ingest that wrote nothing and was not skipped is a note whose
		// path is not indexed. With ids, its chunks are left alone.
		notIndexed := err == nil && !res.Skipped && res.SourceFile == ""
		if ids == nil && (notIndexed || errors.Is(err, memory.ErrNoChunks)) {
			// Only while the note is live with the path and text just
			// checked: a move or an edit since may have chunks to keep.
			tag, derr := rt.DB.Exec(ctx, `
                DELETE FROM memory_chunks mc USING documents d
                WHERE d.id = $1 AND d.namespace = $2 AND d.slug = $3 AND d.content = $4 AND d.deleted_at IS NULL
                  AND mc.namespace = d.namespace AND LOWER(mc.source_file) = LOWER(d.slug)`,
				d.id, d.namespace, d.slug, d.content)
			chunksDeleted += tag.RowsAffected()
			err = cmp.Or(err, derr)
		}
		rt.reindex.mu.Lock()
		if err != nil {
			p.errors = append(p.errors, reindexError{Namespace: d.namespace, Slug: d.slug, Error: err.Error()})
		} else if res.Skipped {
			skipped++
			p.skippedIDs = append(p.skippedIDs, d.id)
		} else {
			p.chunksCreated += res.ChunksCreated
		}
		rt.reindex.mu.Unlock()
		if err == nil && !res.Skipped && enrich && rt.Notes.Enricher != nil {
			metadata, perr := notes.EnrichMetadata(d.metadata)
			if perr != nil {
				// JSON.parse threw inside the per-note try: the note counts
				// as an error, its chunks stay.
				rt.reindex.mu.Lock()
				p.errors = append(p.errors, reindexError{Namespace: d.namespace, Slug: d.slug, Error: perr.Error()})
				rt.reindex.mu.Unlock()
			} else {
				// Node concatenated a NULL title into the prompt as "null".
				title := "null"
				if d.title != nil {
					title = *d.title
				}
				// Fire and forget, its failure dropped, as Node's .catch(() => {}).
				// Unbounded: the provider call has its own timeout.
				n := d
				db.BackgroundUnbounded(func(ctx context.Context) {
					rt.Notes.Enricher.Enrich(ctx, n.id, n.namespace, n.slug, title, n.content, metadata)
				})
				select {
				case <-ctx.Done():
				case <-time.After(enrichPause):
				}
			}
		}
		rt.reindex.mu.Lock()
		p.current++
		rt.reindex.mu.Unlock()
	}

	rt.reindex.mu.Lock()
	result := reindexResult{
		ChunksDeleted: chunksDeleted,
		DocsIndexed:   p.current - len(p.errors) - skipped,
		ChunksCreated: p.chunksCreated,
		Errors:        p.errors,
		SkippedIDs:    p.skippedIDs,
	}
	p.running = false
	p.result = result
	rt.reindex.mu.Unlock()
	rt.LogAdmin("notes_reindex", logger.Fields{
		{Key: "user_id", Value: userID},
		{Key: "slug_prefix", Value: prefix},
		{Key: "ids", Value: len(ids)},
		{Key: "skipped", Value: len(result.SkippedIDs)},
		{Key: "chunks_deleted", Value: result.ChunksDeleted},
		{Key: "docs_indexed", Value: result.DocsIndexed},
		{Key: "chunks_created", Value: result.ChunksCreated},
		{Key: "errors", Value: len(result.Errors)},
	})
}

// notesReindexStatus is POST /admin/notes/reindex-status: the progress of
// the current or last reindex.
func (rt *ContentRoutes) notesReindexStatus(w http.ResponseWriter, r *http.Request) {
	rt.reindex.mu.Lock()
	p := rt.reindex.state
	if p == nil {
		rt.reindex.mu.Unlock()
		httpapi.WriteJSON(w, http.StatusOK, map[string]bool{"running": false})
		return
	}
	st := reindexStatus{
		Running: p.running, Current: p.current, Total: p.total, ChunksCreated: p.chunksCreated,
		ErrorsCount: len(p.errors), Result: p.result,
	}
	rt.reindex.mu.Unlock()
	httpapi.WriteJSON(w, http.StatusOK, st)
}

// notesReindexClear is POST /admin/notes/reindex-clear: forget a finished
// reindex's result; a running one is kept.
func (rt *ContentRoutes) notesReindexClear(w http.ResponseWriter, r *http.Request) {
	rt.reindex.mu.Lock()
	if rt.reindex.state != nil && !rt.reindex.state.running {
		rt.reindex.state = nil
	}
	rt.reindex.mu.Unlock()
	httpapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
