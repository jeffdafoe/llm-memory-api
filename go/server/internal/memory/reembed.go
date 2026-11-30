package memory

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// The re-embed pass fills the embeddings of chunks that an ingest wrote
// without them during a provider outage (see Ingest). It runs on its own
// short interval, not in the nightly cleanup job, so a note saved during an
// outage gets back into the vector search minutes after the provider
// recovers, not the next night.
const (
	// ReembedInterval is the time between passes. A pass runs only when
	// embedsSettled is false, so in normal operation a tick costs no query.
	ReembedInterval = 5 * time.Minute
	// reembedBatch is how many chunks one round reads and embeds.
	// embedBatched splits a round into requests by the provider's limits.
	reembedBatch = 256
	// reembedMaxRounds bounds one pass, so a large backlog is spread over
	// several ticks instead of one long run.
	reembedMaxRounds = 20
)

// ReembedPass embeds chunks that have no embedding, oldest first, and
// writes the vectors. It stops at the first provider outage (the next pass
// tries again) and after reembedMaxRounds rounds. It returns the number of
// chunks it filled.
//
// A batch the provider refuses for its input (400, 413 or 422, see
// embedOutage) is embedded again one chunk at a time, so one bad chunk
// cannot hold back the rest. Each chunk embedded there is committed on its
// own, so an outage or a database error later in that loop keeps the
// chunks already written (and counted); the pass then stays unsettled. A
// chunk refused on its own is left without an embedding (the keyword
// search still finds it), added to Service.reembedRejected, which later
// passes skip, and recorded once in system_errors as REEMBED_REJECTED. The
// set lives in memory: after a restart the chunk is tried once more, which
// costs one request.
//
// The pass clears its flag before it reads, and an ingest sets the flag
// after its commit. So an ingest that writes NULL chunks after the read
// leaves the flag set, and the next tick runs another pass. Any return
// other than "no chunk left to try" sets the flag again.
//
// The write needs no lock against a concurrent ingest of the same file: an
// ingest replaces a file's chunks by DELETE and INSERT, so a row the pass
// read is either still the same row (same id, same text) or gone, and the
// UPDATE by id then changes nothing. "embedding IS NULL" in the UPDATE
// keeps a pass from overwriting a vector that something else wrote first.
func (s *Service) ReembedPass(ctx context.Context) (filled int, err error) {
	s.embedsSettled.Store(true)
	settled := false
	defer func() {
		if !settled {
			s.embedsSettled.Store(false)
		}
	}()
	for round := 0; round < reembedMaxRounds; round++ {
		chunks, err := s.pendingChunks(ctx)
		if err != nil {
			return filled, err
		}
		if len(chunks) == 0 {
			settled = true
			return filled, nil
		}
		texts := make([]string, len(chunks))
		for i, c := range chunks {
			texts[i] = c.text
		}
		vectors, err := s.embedBatched(ctx, texts)
		if err != nil {
			if embedOutage(err) {
				return filled, err
			}
			n, err := s.reembedOneByOne(ctx, chunks)
			filled += n
			if err != nil {
				return filled, err
			}
			continue
		}
		n, err := s.writeEmbeddings(ctx, chunks, vectors)
		if err != nil {
			return filled, err
		}
		filled += n
	}
	return filled, nil
}

// pendingChunk is a chunk without an embedding, as the pass reads it.
type pendingChunk struct {
	id                    int
	namespace, sourceFile string
	text                  string
}

// pendingChunks reads the next round: the oldest chunks without an
// embedding, except those the provider refused.
func (s *Service) pendingChunks(ctx context.Context) ([]pendingChunk, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT id, namespace, source_file, chunk_text FROM memory_chunks
        WHERE embedding IS NULL AND NOT (id = ANY($1::int[]))
        ORDER BY id LIMIT $2`,
		s.rejectedIDs(), reembedBatch)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (pendingChunk, error) {
		var p pendingChunk
		err := row.Scan(&p.id, &p.namespace, &p.sourceFile, &p.text)
		return p, err
	})
}

// reembedOneByOne embeds a refused batch one chunk at a time. A chunk the
// provider refuses on its own is marked rejected; an outage stops it.
func (s *Service) reembedOneByOne(ctx context.Context, chunks []pendingChunk) (int, error) {
	filled := 0
	for _, c := range chunks {
		vectors, err := s.embedBatched(ctx, []string{c.text})
		if err != nil {
			if embedOutage(err) {
				return filled, err
			}
			s.reject(ctx, c, err)
			continue
		}
		n, err := s.writeEmbeddings(ctx, []pendingChunk{c}, vectors)
		if err != nil {
			return filled, err
		}
		filled += n
	}
	return filled, nil
}

// writeEmbeddings stores the vectors in one transaction and returns how
// many rows took one. The count is returned only after the commit, so a
// rolled-back round adds nothing.
func (s *Service) writeEmbeddings(ctx context.Context, chunks []pendingChunk, vectors [][]float64) (int, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	written := 0
	for i, c := range chunks {
		tag, err := tx.Exec(ctx,
			"UPDATE memory_chunks SET embedding = $1 WHERE id = $2 AND embedding IS NULL",
			VectorLiteral(vectors[i]), c.id)
		if err != nil {
			return 0, err
		}
		written += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return written, nil
}

// reject marks a chunk the provider refused, so later passes skip it, and
// records it once.
func (s *Service) reject(ctx context.Context, c pendingChunk, err error) {
	s.rejectedMu.Lock()
	if s.reembedRejected == nil {
		s.reembedRejected = map[int]bool{}
	}
	s.reembedRejected[c.id] = true
	s.rejectedMu.Unlock()
	s.log("reembed-rejected", logger.Fields{
		{Key: "chunk_id", Value: c.id},
		{Key: "namespace", Value: c.namespace},
		{Key: "source_file", Value: c.sourceFile},
		{Key: "error", Value: embedErrorDetail(err)},
	})
	if s.Errors != nil {
		s.Errors.Record(ctx, "", "memory", "REEMBED_REJECTED", map[string]string{
			"chunk_id":    strconv.Itoa(c.id),
			"namespace":   c.namespace,
			"source_file": c.sourceFile,
			"error":       embedErrorDetail(err),
		})
	}
}

func (s *Service) rejectedIDs() []int32 {
	s.rejectedMu.Lock()
	defer s.rejectedMu.Unlock()
	ids := make([]int32, 0, len(s.reembedRejected))
	for id := range s.reembedRejected {
		ids = append(ids, int32(id))
	}
	return ids
}

// Reembedder runs ReembedPass every ReembedInterval while chunks may lack
// embeddings.
type Reembedder struct {
	Service *Service
	// Every is the interval; 0 means ReembedInterval.
	Every time.Duration
	// ticks replaces the ticker in tests.
	ticks <-chan time.Time
}

// Run runs passes until ctx is done. Passes do not overlap: the loop waits
// for one to return before it reads the next tick. When ctx ends during a
// pass, Run waits up to drain for it, cancels it, waits up to drain again,
// and reports whether it returned. The pass runs on a context that ctx's end
// does not cancel at once (context.WithoutCancel), so a pass in the middle
// of a write gets the drain time to finish it.
func (r *Reembedder) Run(ctx context.Context, drain time.Duration) bool {
	every := r.Every
	if every <= 0 {
		every = ReembedInterval
	}
	passCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	ticks := r.ticks
	if ticks == nil {
		tick := time.NewTicker(every)
		defer tick.Stop()
		ticks = tick.C
	}
	s := r.Service
	for {
		select {
		case <-ctx.Done():
			return true
		case <-ticks:
		}
		// select picks at random when the tick and the cancel are both
		// ready; a tick after the cancel starts nothing.
		if ctx.Err() != nil || s.embedsSettled.Load() {
			continue
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			filled, err := s.ReembedPass(passCtx)
			if err != nil {
				s.log("reembed-failed", logger.Fields{
					{Key: "filled", Value: filled},
					{Key: "error", Value: embedErrorDetail(err)},
				})
				return
			}
			if filled > 0 {
				s.log("reembed", logger.Fields{{Key: "filled", Value: filled}})
			}
		}()
		select {
		case <-done:
			continue
		case <-ctx.Done():
		}
		select {
		case <-done:
			return true
		case <-time.After(drain):
		}
		cancel()
		select {
		case <-done:
			return true
		case <-time.After(drain):
			return false
		}
	}
}
