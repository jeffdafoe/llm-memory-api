// Package memory is the search pipeline: chunking, embedding, ingest into
// memory_chunks, and search with its scoring (Node's services/memory.js,
// chunker.js and embeddings.js). The REST routes, the MCP tools and the notes
// service all call it.
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/dockind"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/syserrors"
)

// Service runs the pipeline against one database.
type Service struct {
	DB       db.DB
	Config   *config.Store
	Embedder Embedder
	// Errors records failures of background work; nil drops them.
	Errors *syserrors.Recorder
	// Log takes the embeddings-outage lines (search-embed-failed,
	// ingest-embed-failed, the re-embed pass); nil drops them.
	Log Logger

	// embedsSettled is true once a re-embed pass found no chunk without an
	// embedding and no ingest has written one since. The zero value (false)
	// makes the first pass after a start look, which catches chunks left
	// by an outage before a restart. sync/atomic because ingests and the
	// pass run on different goroutines.
	embedsSettled atomic.Bool
	// reembedRejected holds the ids of chunks the provider refused to
	// embed (see ReembedPass); rejectedMu guards it.
	rejectedMu      sync.Mutex
	reembedRejected map[int]bool
}

// Logger is the part of *logger.Logger the service uses.
type Logger interface {
	Log(subsystem, action string, details logger.Fields)
}

func (s *Service) log(action string, details logger.Fields) {
	if s.Log != nil {
		s.Log.Log("memory", action, details)
	}
}

// ingestLockClass is the first key of the two-key advisory lock that
// serializes the ingests of one source file (the second key is a hash of the
// file's identity).
const ingestLockClass = 919001

// IngestResult is the ingest response. A context/ document that is not
// indexed (see policyFor) answers only {"chunks_created":0}.
type IngestResult struct {
	ChunksCreated int    `json:"chunks_created"`
	SourceFile    string `json:"source_file,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	// EmbeddingDeferred is an ingest that wrote its chunks without
	// embeddings because the provider failed or timed out (see
	// embedOutage). The keyword search finds the chunks at once; the
	// re-embed pass fills the embeddings later.
	EmbeddingDeferred bool `json:"embedding_deferred,omitempty"`
	// Skipped is an IngestDocument whose note was deleted, or changed, by
	// the time its chunks were to be written; nothing was written.
	Skipped bool `json:"-"`
}

// Ingest replaces a document's chunks: it chunks the content, embeds every
// chunk, then deletes the old rows and inserts the new ones in one
// transaction. Conversation logs are chunked by message window, everything
// else by heading. When the embeddings provider is down the chunks are
// written with a NULL embedding (EmbeddingDeferred), so a note saved during
// an outage is still found by the keyword search.
//
// The chunks are keyed by the namespace name with no documents row, so the
// write is fenced against the admin actor delete like the other writes of
// rows keyed by a namespace name (CheckNamespaceOwners): ingestOnce reads
// the namespace's actor before the slow embedding and checks it again
// under the folder-move lock.
//
// A live note owns its key: Ingest at a key that holds a live note writes
// nothing and returns ErrNoteOwnsKey (409), on an indexed path or not. See
// refuseANotesKey for what the check promises.
func (s *Service) Ingest(ctx context.Context, namespace, sourceFile, content string) (IngestResult, error) {
	return s.IngestFor(ctx, namespace, sourceFile, content, IngestFence{})
}

// IngestFence is what a route that ingests for a request read before its
// access check, for the erasure fence (CheckNamespaceOwners).
type IngestFence struct {
	// NamespaceActorID is the namespace's actor as the route read it
	// before its access check (ReadNamespaceOwners), as
	// notes.SaveInput.NamespaceActorID is for a note save. 0: the ingest
	// reads it itself.
	NamespaceActorID int
	// Writer is the actor the route ingests for; the ingest checks its
	// write access again under the folder-move lock
	// (permissions.RecheckAccess). nil checks nothing.
	Writer *permissions.Writer
}

// IngestFor is Ingest for a route that read the namespace's actor before
// its access check and writes with its caller's access.
func (s *Service) IngestFor(ctx context.Context, namespace, sourceFile, content string, fence IngestFence) (IngestResult, error) {
	res, _, err := s.ingestOnce(ctx, namespace, sourceFile, content, 0, fence)
	return res, err
}

// IngestDocument is Ingest for the note in documents row documentID, as the
// notes service runs it in the background after a save or an edit. The
// background job can run after a later delete, move or edit of the note:
//   - It first reads the note's live location and prepares (chunks and
//     embeds) for that slug, since the slug decides how a note is indexed.
//   - The transaction that writes the chunks then locks the row and checks
//     it is still live and still holds content. If not, nothing is written
//     (the result is Skipped): a deleted note gets no chunks back, and a
//     newer edit has its own re-index on the way. The check must sit in the
//     writing transaction; one before the slow embedding call would leave
//     the window open.
//   - A note that moved during the embedding gets its chunks at its current
//     slug, or is prepared again there when the move changed how it is
//     indexed (into or out of a conversations/ path, or into a context/
//     path that is not indexed, where nothing is written).
//   - A note that moved to another namespace during the embedding is
//     prepared again there, so the namespace whose folder-move lock the
//     write holds is the one it writes to.
func (s *Service) IngestDocument(ctx context.Context, documentID int, namespace, slug, content string) (IngestResult, error) {
	for attempt := 1; ; attempt++ {
		res, retry, err := s.ingestOnce(ctx, namespace, slug, content, documentID, IngestFence{})
		if err != nil || !retry {
			return res, err
		}
		// The bound only stops a note that keeps moving across indexing
		// rules from looping; a real move does not repeat that often.
		if attempt == maxIngestAttempts {
			return IngestResult{}, fmt.Errorf("note %d moved during each of %d re-index attempts", documentID, attempt)
		}
	}
}

const maxIngestAttempts = 3

// indexPolicy is how a source file is indexed, which its path decides.
type indexPolicy int

const (
	indexByHeading indexPolicy = iota
	indexByMessageWindow
	notIndexed
)

// rowQuerier is the one method policyFor needs, so it can read through the
// pool or through the transaction that writes the chunks.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// policyFor is how a source file is indexed. The path decides, except for
// context/people/, where the namespace's agent decides too. lockAgent is
// for the check in the transaction that writes the chunks.
func policyFor(ctx context.Context, q rowQuerier, namespace, sourceFile string, lockAgent bool) (indexPolicy, error) {
	switch {
	// context/people/<person> in a dedicated sim NPC's namespace holds the
	// NPC's impressions of that person, written by the dream's people
	// agent. Salem's recall tool searches the NPC's namespace for them, so
	// they are indexed. In every other namespace context/people is a
	// virtual agent's mail and chat person context, which goes into the
	// session whole like the soul, so it is not searched.
	case strings.HasPrefix(sourceFile, "context/people/"):
		sim, err := isSimNamespace(ctx, q, namespace, lockAgent)
		if err != nil {
			return notIndexed, err
		}
		if sim {
			return indexByHeading, nil
		}
		return notIndexed, nil
	// Other context documents (context/soul) go into sessions whole; they
	// are not searched.
	case strings.HasPrefix(sourceFile, "context/"):
		return notIndexed, nil
	case isConversationSource(sourceFile):
		return indexByMessageWindow, nil
	}
	return indexByHeading, nil
}

// isSimNamespace reports whether the namespace belongs to a dedicated sim
// NPC: an agent with dream_mode 'sim'. A dedicated agent's namespace is its
// own name (the dream writes the agent's notes to the namespace named
// after it), so the namespace names the agent. A sim-shared agent
// (salem-vendor) is not one: its villagers' impressions live at
// <villager>/context/people/..., which is not a context/ path and is
// indexed like any note.
//
// With lock, the agent's configuration row is read FOR SHARE, so a change
// to its dream mode waits until the transaction that writes the chunks
// commits. A cleanup started after that change (a scoped reindex) then
// sees the chunks and removes them. Without the lock the change, and the
// cleanup, could run between this check and the commit, and the chunks of
// an agent that is no longer sim would stay.
func isSimNamespace(ctx context.Context, q rowQuerier, namespace string, lock bool) (bool, error) {
	sql := `SELECT agc.dream_mode FROM agent_configuration agc
        JOIN actors a ON a.id = agc.actor_id
        WHERE a.name = $1`
	if lock {
		sql += " FOR SHARE OF agc"
	}
	var mode string
	err := q.QueryRow(ctx, sql, namespace).Scan(&mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return mode == "sim", nil
}

// ingestOnce is one prepare-and-write, guarded by the documents row
// documentID when that is not 0. retry reports a guarded note whose move
// during the embedding changed its indexing policy or its namespace:
// nothing was written, and the caller prepares again.
func (s *Service) ingestOnce(ctx context.Context, namespace, sourceFile, content string, documentID int, fence IngestFence) (res IngestResult, retry bool, err error) {
	// A note saved under context/ is not indexed (except a sim NPC's
	// impressions), so there is nothing to prepare and no row to check. A
	// move never re-indexes a note (Move carries the chunks it has), so one
	// that later leaves context/ stays unindexed until its next save, as
	// before.
	early, err := policyFor(ctx, s.DB, namespace, sourceFile, false)
	if err != nil {
		return IngestResult{}, false, err
	}
	if early == notIndexed {
		// A raw ingest writes nothing here either way; it only gives the
		// caller the same answer at a live note's key as on an indexed path.
		if documentID == 0 {
			return IngestResult{}, false, s.refuseANotesKeyFenced(ctx, namespace, sourceFile, fence)
		}
		return IngestResult{}, false, nil
	}
	// A plain Ingest (no documents row) reads the namespace's actor now,
	// before the slow embedding, and checks it again under the folder-move
	// lock (CheckNamespaceOwners). A note's re-index needs no check: it
	// re-reads the note's documents row under the lock, and the actor
	// delete removes that row. Its owners stay nil, which checks nothing.
	var owners NamespaceOwners
	if documentID == 0 {
		owners, err = rawIngestOwners(ctx, s.DB, namespace, fence)
		if err != nil {
			return IngestResult{}, false, err
		}
	}
	if documentID != 0 {
		// No lock: the embedding below is slow, and the row must not be
		// held through it. The write re-checks under a lock.
		err := s.DB.QueryRow(ctx,
			"SELECT namespace, slug FROM documents WHERE id = $1 AND deleted_at IS NULL AND content = $2",
			documentID, content).Scan(&namespace, &sourceFile)
		if errors.Is(err, pgx.ErrNoRows) {
			return IngestResult{Skipped: true}, false, nil
		}
		if err != nil {
			return IngestResult{}, false, err
		}
	}
	policy, err := policyFor(ctx, s.DB, namespace, sourceFile, false)
	if err != nil {
		return IngestResult{}, false, err
	}
	if policy == notIndexed {
		return IngestResult{}, false, nil
	}

	var chunks []Chunk
	if policy == indexByMessageWindow {
		window, err := s.Config.Get("conversation_chunk_window")
		if err != nil {
			return IngestResult{}, false, err
		}
		overlap, err := s.Config.Get("conversation_chunk_overlap")
		if err != nil {
			return IngestResult{}, false, err
		}
		maxChars, err := s.Config.Get("conversation_chunk_max_chars")
		if err != nil {
			return IngestResult{}, false, err
		}
		chunks = ChunkConversation(content, jsutil.IntOr(window, 5), jsutil.IntOr(overlap, 2), jsutil.IntOr(maxChars, 0))
	} else {
		chunks = ChunkByHeading(content)
	}
	if len(chunks) == 0 {
		return IngestResult{}, false, ErrNoChunks
	}
	chunks = SplitOversized(chunks, DefaultChunkLimit)

	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.ChunkText
	}
	vectors, err := s.embedForIngest(ctx, texts)
	deferred := false
	if err != nil {
		// ctx.Err() set means the caller's own context ended (the
		// background job's bound, a client gone): the transaction below
		// could not run either, so the error is returned as before.
		if ctx.Err() != nil || !embedOutage(err) {
			return IngestResult{}, false, err
		}
		s.log("ingest-embed-failed", logger.Fields{
			{Key: "namespace", Value: namespace},
			{Key: "source_file", Value: sourceFile},
			{Key: "error", Value: embedErrorDetail(err)},
		})
		deferred = true
	} else if len(vectors) < len(chunks) {
		return IngestResult{}, false, errors.New("expected array or sparse vector")
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return IngestResult{}, false, err
	}
	// The uncancelled context lets the rollback run when ctx is cancelled
	// while this waits for a lock below.
	defer tx.Rollback(context.WithoutCancel(ctx))
	// The folder-move lock, shared, before any other lock (the order is at
	// notes.moveFolderLockClass). A folder move checks where its raw chunk
	// files land and then moves them; chunks written between the two would
	// be merged with the moved ones. With the lock this ingest waits for a
	// running move, and a move waits for this ingest to commit.
	if err := LockNamespacesShared(ctx, tx, namespace); err != nil {
		return IngestResult{}, false, err
	}
	if err := CheckNamespaceOwners(ctx, tx, owners); err != nil {
		return IngestResult{}, false, err
	}
	if err := permissions.RecheckAccess(ctx, tx, fence.Writer, namespace, permissions.Write); err != nil {
		return IngestResult{}, false, err
	}
	if documentID != 0 {
		lockedNamespace := namespace
		// FOR UPDATE holds the row until commit: a delete, move or edit of
		// the note waits for these chunks to land, and then does its own
		// chunk work after them. Under READ COMMITTED the row is re-read
		// once a concurrent writer commits, so the check sees its result.
		err := tx.QueryRow(ctx, `
            SELECT namespace, slug FROM documents
            WHERE id = $1 AND deleted_at IS NULL AND content = $2
            FOR UPDATE
        `, documentID, content).Scan(&namespace, &sourceFile)
		if errors.Is(err, pgx.ErrNoRows) {
			return IngestResult{Skipped: true}, false, nil
		}
		if err != nil {
			return IngestResult{}, false, err
		}
		// The note moved to another namespace after the read before the
		// embedding. The lock above is on the old namespace, and the new
		// one cannot be locked now, after the row lock, without breaking
		// the lock order. Prepare again; the deferred Rollback releases
		// both locks first.
		if namespace != lockedNamespace {
			return IngestResult{}, true, nil
		}
	}
	// The final policy check, in the writing transaction, with the agent row
	// locked (see isSimNamespace).
	current, err := policyFor(ctx, tx, namespace, sourceFile, true)
	if err != nil {
		return IngestResult{}, false, err
	}
	if current != policy {
		if documentID != 0 {
			// The deferred Rollback releases the row before the retry.
			return IngestResult{}, true, nil
		}
		// A plain Ingest has a fixed path, so only the agent can have
		// changed the policy: it left sim, and nothing is written. The
		// lookup gives the same answer at a live note's key as below.
		if err := refuseANotesKey(ctx, tx, namespace, sourceFile); err != nil {
			return IngestResult{}, false, err
		}
		return IngestResult{}, false, nil
	}
	// Two ingests of one file at once would both run their DELETE before
	// either inserts, and both versions' chunks would stay. The lock makes
	// the second wait for the first to commit; its DELETE is a later
	// statement, so under READ COMMITTED it sees and removes the first one's
	// rows. The key matches the DELETE: the namespace as is, the source file
	// lowercased.
	if _, err := tx.Exec(ctx,
		"SELECT pg_advisory_xact_lock($1, hashtext($2::text || '/' || LOWER($3::text)))",
		ingestLockClass, namespace, sourceFile); err != nil {
		return IngestResult{}, false, err
	}
	if documentID == 0 {
		if err := refuseANotesKey(ctx, tx, namespace, sourceFile); err != nil {
			return IngestResult{}, false, err
		}
	}
	if _, err := tx.Exec(ctx,
		"DELETE FROM memory_chunks WHERE namespace = $1 AND LOWER(source_file) = LOWER($2)",
		namespace, sourceFile); err != nil {
		return IngestResult{}, false, err
	}
	for i, c := range chunks {
		// A nil interface value is sent as SQL NULL.
		var embedding any
		if !deferred {
			embedding = VectorLiteral(vectors[i])
		}
		if _, err := tx.Exec(ctx,
			"INSERT INTO memory_chunks (namespace, source_file, heading, chunk_text, embedding) VALUES ($1, $2, $3, $4, $5)",
			namespace, sourceFile, c.Heading, c.ChunkText, embedding); err != nil {
			return IngestResult{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return IngestResult{}, false, err
	}
	if deferred {
		// After the commit, so a re-embed pass that sees the flag also
		// sees the rows (see ReembedPass).
		s.embedsSettled.Store(false)
	}
	return IngestResult{ChunksCreated: len(chunks), SourceFile: sourceFile, Namespace: namespace, EmbeddingDeferred: deferred}, false, nil
}

// ErrNoChunks is an ingest of text that gives no chunk, such as blank text.
// Nothing is written, and the chunks already at the key stay.
var ErrNoChunks = apierr.New(http.StatusBadRequest, "No chunks extracted from content")

// ErrNoteOwnsKey is the answer to a raw ingest (no documents row) at a key
// that holds a live note. Note chunks and raw-file chunks share one key
// space, (namespace, LOWER(source_file)), and every note write treats all
// chunks at its note's key as the note's own; so a live note owns its key,
// and a raw ingest there would replace the note's search content with text
// nothing checks against the note. A note is re-indexed through
// IngestDocument instead (POST /admin/notes/reindex with ids).
var ErrNoteOwnsKey = apierr.WithCode(http.StatusConflict, "NOTE_OWNS_KEY",
	"A note is saved at this source_file; re-index the note with POST /admin/notes/reindex and its id instead")

// refuseANotesKey returns ErrNoteOwnsKey when a live note sits at the key a
// raw ingest is about to write. It runs after the per-key lock, as a new
// statement: under READ COMMITTED a statement sees every commit before it
// started, so it sees a note whose save committed while the ingest waited
// for the lock.
//
// The lookup takes no row lock, on purpose. IngestDocument locks the
// note's row first and then waits for the key lock; a FOR UPDATE here,
// after the key lock, would take the two in the other order and could
// deadlock with it.
//
// The contract is: refused when a live note is at the key when this
// statement starts. A note save does not take the key lock, so a note can
// still claim the key after the lookup:
//   - A note that is live before this statement starts is seen, and the
//     ingest is refused. A retire, delete or move of the note that has not
//     committed yet does not change that: the committed row is still live.
//   - A note saved after this statement starts has its re-index queued.
//     That re-index waits for this ingest's key lock and then replaces the
//     raw chunks with the note's. Until it does (or if it fails) the raw
//     chunks sit at the note's key, the same state as a note saved where an
//     older raw file already was. If that note is deleted or retired before
//     this ingest commits, the raw chunks stay as a raw file at a key no
//     live note holds, which is what the caller asked for.
//
// The match is the key's: the namespace as is, the slug lowercased, which
// the documents (namespace, LOWER(slug)) unique index serves.
func refuseANotesKey(ctx context.Context, q rowQuerier, namespace, sourceFile string) error {
	var owned bool
	err := q.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM documents WHERE namespace = $1 AND LOWER(slug) = LOWER($2) AND deleted_at IS NULL)",
		namespace, sourceFile).Scan(&owned)
	if err != nil {
		return err
	}
	if owned {
		return ErrNoteOwnsKey
	}
	return nil
}

// rawIngestOwners is the namespace's actor a raw ingest checks under the
// folder-move lock: the route's id when it gives one, else read now.
func rawIngestOwners(ctx context.Context, q querier, namespace string, fence IngestFence) (NamespaceOwners, error) {
	if fence.NamespaceActorID != 0 {
		return NamespaceOwners{namespace: fence.NamespaceActorID}, nil
	}
	return ReadNamespaceOwners(ctx, q, namespace)
}

// refuseANotesKeyFenced is refuseANotesKey for a raw ingest on a path that
// is not indexed, which writes nothing. The lookup still runs behind the
// same fence as a write (the folder-move lock, the owner check, the grant
// re-check), so the answer says nothing about the documents of a namespace
// that was erased or re-registered, or whose grant was dropped, since the
// route's access check. It needs no key lock: nothing is written. The
// transaction is read-only and is rolled back.
func (s *Service) refuseANotesKeyFenced(ctx context.Context, namespace, sourceFile string, fence IngestFence) error {
	owners, err := rawIngestOwners(ctx, s.DB, namespace, fence)
	if err != nil {
		return err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := LockNamespacesShared(ctx, tx, namespace); err != nil {
		return err
	}
	if err := CheckNamespaceOwners(ctx, tx, owners); err != nil {
		return err
	}
	if err := permissions.RecheckAccess(ctx, tx, fence.Writer, namespace, permissions.Write); err != nil {
		return err
	}
	return refuseANotesKey(ctx, tx, namespace, sourceFile)
}

// isConversationSource reports a conversation log, chunked by message window:
// a session log at conversations/..., or a log under an agent folder such as
// salem-vendor's <npc>/conversations/<day>-sim-day. It is the same rule that
// sets documents.kind (dockind), so a log is chunked as a conversation
// exactly when it is stored as one.
func isConversationSource(sourceFile string) bool {
	return dockind.IsConversation(sourceFile)
}

// The embeddings endpoint takes at most 300,000 tokens and 2048 inputs per
// request. A batch closes at embedBatchBytes bytes of UTF-8: a token covers
// at least one byte (see MaxChunkBytes), so the token limit holds for any
// script.
const (
	embedBatchBytes  = 290000
	embedBatchInputs = 512
)

// ingestWriteReserve is the part of the caller's deadline an ingest keeps
// for writing its chunks. The background save job has 30 seconds in all
// (db.Background); each embeddings request has its own timeout, so a large
// note's batches could use up the whole bound and leave no time to write
// the chunks without embeddings.
const ingestWriteReserve = 5 * time.Second

// embedForIngest is embedBatched with the whole embedding phase ending
// ingestWriteReserve before the caller's deadline, when it has one. If the
// phase runs out, the error is a timeout on the phase's own context, the
// caller's context is still live, and the chunks are written without
// embeddings in the time kept back. A caller with no more than the reserve
// left keeps its whole deadline for the embedding, as before: shortening
// it would fail the request before it was sent.
func (s *Service) embedForIngest(ctx context.Context, texts []string) ([][]float64, error) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > ingestWriteReserve {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-ingestWriteReserve))
		defer cancel()
	}
	return s.embedBatched(ctx, texts)
}

// embedBatched embeds texts in as many requests as the per-request limits
// need, and returns the vectors in the order of texts. A note of ordinary
// size goes in one request, as before.
func (s *Service) embedBatched(ctx context.Context, texts []string) ([][]float64, error) {
	var vectors [][]float64
	start := 0
	for start < len(texts) {
		end := start
		size := 0
		for end < len(texts) && end-start < embedBatchInputs {
			n := len(texts[end])
			if end > start && size+n > embedBatchBytes {
				break
			}
			size += n
			end++
		}
		batch, err := s.embed(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		// A short answer would shift every later vector onto the wrong
		// chunk, so it fails the ingest here rather than at the end.
		if len(batch) < end-start {
			return nil, errors.New("expected array or sparse vector")
		}
		vectors = append(vectors, batch[:end-start]...)
		start = end
	}
	return vectors, nil
}

// SearchResult is one note in a search answer: its best chunk, the note's
// number of matching chunks, and its score.
type SearchResult struct {
	SourceFile string   `json:"source_file"`
	Heading    *string  `json:"heading"`
	ChunkText  string   `json:"chunk_text"`
	Namespace  string   `json:"namespace"`
	CreatedAt  *string  `json:"created_at"`
	Similarity *Float   `json:"similarity"`
	ChunkCount BigCount `json:"chunk_count"`
	// docID is the id of the note the search scored, 0 for a raw ingest (no
	// document row). Only the background last_accessed stamp reads it.
	// encoding/json skips unexported fields, so the response keys stay as
	// they are.
	docID int
}

// SearchResults is the search response. Mode is SearchModeVector, or
// SearchModeKeyword when the query could not be embedded and the results
// are full-text matches.
type SearchResults struct {
	Results []SearchResult `json:"results"`
	Mode    string         `json:"mode"`
}

const (
	SearchModeVector  = "vector"
	SearchModeKeyword = "keyword"
)

// Float is a float8 column. node-postgres read NaN and ±Infinity as
// numbers, which JSON.stringify writes as null.
type Float float64

// MarshalJSON writes the number as JSON.stringify does.
func (f Float) MarshalJSON() ([]byte, error) {
	s := jsutil.NumberString(float64(f))
	if s == "NaN" || s == "Infinity" || s == "-Infinity" {
		return []byte("null"), nil
	}
	return []byte(s), nil
}

// BigCount is a bigint column. node-postgres returns bigint as a string, and
// clients read it that way.
type BigCount int64

// MarshalJSON writes the count as a JSON string.
func (c BigCount) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf(`"%d"`, int64(c))), nil
}

// Search runs the scored search, then stamps last_accessed on the notes it
// returned, in the background, unless in.NoAccessStamp. When the query cannot be embedded (the
// provider fails, or takes longer than embedding_timeout_seconds) it runs
// the keyword search instead (buildKeywordSearch) and says so in Mode.
func (s *Service) Search(ctx context.Context, in SearchInput) (SearchResults, error) {
	if in.LimitErr != nil {
		return SearchResults{}, in.LimitErr
	}
	cleaned := PreprocessQuery(in.Query)
	vectors, err := s.embed(ctx, []string{cleaned})
	if err == nil && len(vectors) == 0 {
		err = errors.New("expected array or sparse vector")
	}
	// The caller's own context ended (the client went away): the query
	// below would fail too, so the error is returned as before.
	if err != nil && ctx.Err() != nil {
		return SearchResults{}, err
	}
	// Logged before anything else can fail, so every embedding failure
	// leaves its line.
	if err != nil {
		s.log("search-embed-failed", logger.Fields{
			{Key: "namespace", Value: in.Namespace},
			{Key: "error", Value: embedErrorDetail(err)},
		})
	}
	cfg, cfgErr := loadSearchConfig(s.Config)
	if cfgErr != nil {
		return SearchResults{}, cfgErr
	}
	mode := SearchModeVector
	var sql string
	var params []any
	if err != nil {
		mode = SearchModeKeyword
		sql, params = buildKeywordSearch(in, cfg, cleaned)
	} else {
		sql, params = buildSearch(in, cfg, cleaned, VectorLiteral(vectors[0]))
	}

	rows, err := s.DB.Query(ctx, sql, params...)
	if err != nil {
		return SearchResults{}, err
	}
	defer rows.Close()
	out := SearchResults{Results: []SearchResult{}, Mode: mode}
	for rows.Next() {
		var r SearchResult
		var created *time.Time
		var sim *float64
		var count int64
		var docID *int
		if err := rows.Scan(&r.SourceFile, &r.Heading, &r.ChunkText, &r.Namespace, &created, &sim, &count, &docID); err != nil {
			return SearchResults{}, err
		}
		if docID != nil {
			r.docID = *docID
		}
		if created != nil {
			iso := jsutil.DateISO(*created)
			r.CreatedAt = &iso
		}
		if sim != nil {
			f := Float(*sim)
			r.Similarity = &f
		}
		r.ChunkCount = BigCount(count)
		out.Results = append(out.Results, r)
	}
	if err := rows.Err(); err != nil {
		return SearchResults{}, err
	}

	if len(out.Results) > 0 && !in.NoAccessStamp {
		s.stampLastAccessed(out.Results)
	}
	return out, nil
}

// stampLastAccessed resets last_accessed on the documents a search returned.
// A recalled memory is reinforced: the stamp feeds the access boost and
// resets the decay age. It never delays or fails the search; a failure is
// recorded in system_errors so a broken stamp is visible.
//
// The stamp matches the ids the search read, not the slugs. It runs after
// the search returns, and by then a returned note can be deleted and another
// note saved at its slug; a match by slug would stamp that note, which the
// search did not return. A deleted note is not stamped. A raw-ingest result
// has no document row and is left out.
//
// GREATEST keeps a newer stamp: NOW() is the time the statement began, and
// when it waits for the row lock of another write that stamps the row (an
// edit, a read, another search), that write's later time is on the row
// when the wait ends.
func (s *Service) stampLastAccessed(results []SearchResult) {
	var ids []int
	for _, r := range results {
		if r.docID != 0 {
			ids = append(ids, r.docID)
		}
	}
	if len(ids) == 0 {
		return
	}
	db.Background(func(ctx context.Context) {
		_, err := s.DB.Exec(ctx,
			`UPDATE documents
         SET last_accessed = GREATEST(last_accessed, NOW())
         WHERE id = ANY($1) AND deleted_at IS NULL`,
			ids)
		if err != nil && s.Errors != nil {
			s.Errors.Record(ctx, "", "memory", "LAST_ACCESSED_STAMP_FAILED", map[string]string{"error": err.Error()})
		}
	})
}

// DeleteResult is the delete response.
type DeleteResult struct {
	ChunksDeleted int64 `json:"chunks_deleted"`
}

// Delete removes one source file's chunks. The match is exact, unlike
// ingest's case-insensitive replace.
func (s *Service) Delete(ctx context.Context, namespace, sourceFile string) (DeleteResult, error) {
	return s.DeleteFor(ctx, namespace, sourceFile, IngestFence{})
}

// DeleteFor is Delete for a route's caller. It deletes nothing (409 or 403)
// when the fence's actor no longer holds the namespace or the fence's
// writer no longer holds delete there. In its own namespace a caller needs
// only its name; after the admin delete of its account a new account can
// take the name and index files at the same keys, which a request checked
// before the delete's commit would otherwise remove (notes.Fence says why
// for a note). A fence with NamespaceActorID 0 skips the owner check, and
// one with no Writer the access re-check.
func (s *Service) DeleteFor(ctx context.Context, namespace, sourceFile string, fence IngestFence) (DeleteResult, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return DeleteResult{}, err
	}
	// Rollback after Commit is a no-op; the uncancelled context lets it run
	// if ctx is cancelled.
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := checkChunkFence(ctx, tx, namespace, fence); err != nil {
		return DeleteResult{}, err
	}
	tag, err := tx.Exec(ctx, "DELETE FROM memory_chunks WHERE namespace = $1 AND source_file = $2", namespace, sourceFile)
	if err != nil {
		return DeleteResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return DeleteResult{}, err
	}
	return DeleteResult{ChunksDeleted: tag.RowsAffected()}, nil
}

// checkChunkFence takes the namespace's folder-move lock, shared, in tx and
// checks the fence under it for a chunk delete: under the lock the actor
// delete has either not started (it then waits for this write) or has
// committed (the actor is gone: 409; or its grants are: 403). Both checks
// are plain reads, right after the lock and before any row lock (the order
// at notes.moveFolderLockClass).
func checkChunkFence(ctx context.Context, tx pgx.Tx, namespace string, fence IngestFence) error {
	if err := LockNamespacesShared(ctx, tx, namespace); err != nil {
		return err
	}
	if fence.NamespaceActorID != 0 {
		if err := CheckNamespaceOwners(ctx, tx, NamespaceOwners{namespace: fence.NamespaceActorID}); err != nil {
			return err
		}
	}
	return permissions.RecheckAccess(ctx, tx, fence.Writer, namespace, permissions.Delete)
}

// CleanupResult is the cleanup response.
type CleanupResult struct {
	OrphansDeleted int64    `json:"orphans_deleted"`
	OrphanFiles    []string `json:"orphan_files"`
}

// Cleanup deletes the chunks of every source file in the namespace that is
// not in valid. Only string members of valid can match, as in a JavaScript
// Set of the decoded values.
func (s *Service) Cleanup(ctx context.Context, namespace string, valid []json.RawMessage) (CleanupResult, error) {
	return s.CleanupFor(ctx, namespace, valid, IngestFence{})
}

// CleanupFor is Cleanup for a route's caller, behind the same fence as
// DeleteFor: the read of the namespace's files and their delete run in one
// transaction, under the folder-move lock, after the fence's checks.
func (s *Service) CleanupFor(ctx context.Context, namespace string, valid []json.RawMessage, fence IngestFence) (CleanupResult, error) {
	keep := map[string]bool{}
	for _, raw := range valid {
		var v string
		if json.Unmarshal(raw, &v) == nil && len(raw) > 0 && raw[0] == '"' {
			keep[v] = true
		}
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return CleanupResult{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := checkChunkFence(ctx, tx, namespace, fence); err != nil {
		return CleanupResult{}, err
	}
	rows, err := tx.Query(ctx, "SELECT DISTINCT source_file FROM memory_chunks WHERE namespace = $1", namespace)
	if err != nil {
		return CleanupResult{}, err
	}
	orphans := []string{}
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			rows.Close()
			return CleanupResult{}, err
		}
		if !keep[f] {
			orphans = append(orphans, f)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return CleanupResult{}, err
	}
	if len(orphans) == 0 {
		return CleanupResult{OrphanFiles: orphans}, nil
	}
	tag, err := tx.Exec(ctx, "DELETE FROM memory_chunks WHERE namespace = $1 AND source_file = ANY($2)", namespace, orphans)
	if err != nil {
		return CleanupResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CleanupResult{}, err
	}
	return CleanupResult{OrphansDeleted: tag.RowsAffected(), OrphanFiles: orphans}, nil
}

// StatusFile is one source file's ingest state.
type StatusFile struct {
	Namespace  string   `json:"namespace"`
	SourceFile string   `json:"source_file"`
	IngestedAt string   `json:"ingested_at"`
	ChunkCount BigCount `json:"chunk_count"`
}

// StatusResult is the ingest-status response.
type StatusResult struct {
	Files []StatusFile `json:"files"`
}

// Status lists each source file with its newest ingest time and chunk count,
// for one namespace or (namespace "") all of them.
func (s *Service) Status(ctx context.Context, namespace string) (StatusResult, error) {
	sql := `
        SELECT namespace, source_file, MAX(ingested_at) as ingested_at, COUNT(*) as chunk_count
        FROM memory_chunks
    `
	var args []any
	if namespace != "" {
		sql += " WHERE namespace = $1"
		args = append(args, namespace)
	}
	sql += " GROUP BY namespace, source_file ORDER BY namespace, source_file"

	rows, err := s.DB.Query(ctx, sql, args...)
	if err != nil {
		return StatusResult{}, err
	}
	defer rows.Close()
	out := StatusResult{Files: []StatusFile{}}
	for rows.Next() {
		var f StatusFile
		var at time.Time
		var count int64
		if err := rows.Scan(&f.Namespace, &f.SourceFile, &at, &count); err != nil {
			return StatusResult{}, err
		}
		f.IngestedAt = jsutil.DateISO(at)
		f.ChunkCount = BigCount(count)
		out.Files = append(out.Files, f)
	}
	return out, rows.Err()
}
