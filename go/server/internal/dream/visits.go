package dream

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/sim"
)

// visits.go: the nights about a villager's visits to other villages
// (LLM-1548).
//
// The people of another village have the names of his neighbors at home. One
// night for both made one person of two namesakes in half of the daily
// learnings, and no dream told of the visit. So the engine pushes the hours in
// another village as a log of their own, in that village's folder
// (sim/village.go), and each such log gets a night of its own here.
//
// The days at home have a cursor, a time up to which all is dreamed. A visit
// does not use it: its log carries a mark, metadata.dreamed_at, that is set
// when its night is done. So a visit that failed is tried again without a
// second night for the day at home, the other way round too, and a log that
// arrives late is found whenever it comes. The mark stays when the engine
// pushes the same day again, so a dreamed visit is not dreamed twice. When the
// server dies inside a night, before the mark, that one visit is dreamed again.
// A visit that never succeeds ends when the conversation retention deletes its
// log, as a day at home does.

// visitLog is a visit's day log that has no night yet.
type visitLog struct {
	id      int
	content string
	village string // the village's slug, as in the log's folder
	day     time.Time
}

// pendingVisits is every visit log of one villager without the mark, the
// oldest day first. prefix is the villager's, "" for an agent of his own.
func (j *Job) pendingVisits(ctx context.Context, agentName, prefix string) ([]visitLog, error) {
	rows, err := j.DB.Query(ctx, `SELECT id, slug, content FROM documents
         WHERE namespace = $1 AND slug LIKE $2 AND deleted_at IS NULL
         AND metadata->>'dreamed_at' IS NULL`, agentName, prefix+"villages/%/conversations/%-sim-day")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var logs []visitLog
	for rows.Next() {
		var v visitLog
		var slug string
		if err := rows.Scan(&v.id, &slug, &v.content); err != nil {
			return nil, err
		}
		// "%" matches "/" too, so the slug's exact shape is checked here.
		var ok bool
		if v.village, v.day, ok = sim.ParseVisitLog(strings.TrimPrefix(slug, prefix)); ok {
			logs = append(logs, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(logs, func(a, b visitLog) int {
		return cmp.Or(a.day.Compare(b.day), cmp.Compare(a.village, b.village))
	})
	return logs, nil
}

// dreamVisits dreams one villager's visits, one night for each log, and
// returns a result for each. A failed night is logged and in its result, and
// the next visit goes on: unlike the days at home, no cursor would pass over
// the failed one. The error is only for what ends the whole run (abort).
func (j *Job) dreamVisits(ctx context.Context, agent *agentRow, names agentNames, sc scope, lock *runLock) ([]logger.Fields, error) {
	// Only sim villagers travel. Notes mode reads curated notes, no logs.
	if agent.dreamMode != "sim" && agent.dreamMode != "sim-shared" || agent.source() == "notes" {
		return nil, nil
	}
	var results []logger.Fields
	failed := func(v *visitLog, err error) {
		result := logger.Fields{{Key: "error", Value: message(err)}}
		if v != nil {
			result = append(result, logger.Field{Key: "village", Value: v.village}, logger.Field{Key: "day", Value: v.day.Format(time.DateOnly)})
		}
		results = append(results, result)
		j.log("visit-error", append(logger.Fields{{Key: "agent", Value: agent.name}, {Key: "prefix", Value: sc.prefix.value}}, result...))
		j.logError("visit-error", logger.ErrorOpts{Agent: agent.name, Context: sc.prefix.value, Message: message(err), Detail: detail(err)})
	}

	if err := boundary(ctx, lock); err != nil {
		return nil, err
	}
	slugPrefix, selfName, err := resolveScope(agent, sc)
	var logs []visitLog
	if err == nil {
		logs, err = j.pendingVisits(ctx, agent.name, slugPrefix)
	}
	var pause float64
	if err == nil && len(logs) > 0 {
		pause, err = j.dreamDelayMs("dream_interchunk_delay", 1000)
	}
	if err != nil {
		if abort(ctx, err) {
			return nil, err
		}
		failed(nil, err)
		return results, nil
	}

	for i := range logs {
		v := &logs[i]
		// The night before this one was the one at home, or another visit.
		if pause > 0 {
			if err := j.sleep(ctx, pause); err != nil {
				return nil, err
			}
		}
		if err := boundary(ctx, lock); err != nil {
			return nil, err
		}
		// The dream budget is spent: this visit and the later ones wait for
		// the next run, without a mark.
		if j.budgetSpent.Load() {
			result := logger.Fields{{Key: "village", Value: v.village}, {Key: "day", Value: v.day.Format(time.DateOnly)}, {Key: "skipped", Value: true}, {Key: "reason", Value: "dream budget spent"}}
			j.log("budget-stop", append(logger.Fields{{Key: "agent", Value: agent.name}, {Key: "prefix", Value: slugPrefix}}, result...))
			return append(results, result), nil
		}
		result, err := j.dreamNight(ctx, agent, names, slugPrefix, selfName, visitNight(v))
		if err == nil {
			// The night took minutes of model calls. Without the lock another
			// run may be underway, and nothing more may be written.
			if err = boundary(ctx, lock); err == nil {
				err = j.markDreamed(ctx, v.id)
			}
		}
		if err != nil {
			if abort(ctx, err) {
				return nil, err
			}
			failed(v, err)
			continue
		}
		results = append(results, result)
	}
	return results, nil
}

// visitNight is the night about one visit log. Its notes are dated the day
// after the log's, as those of a day at home are, also when the log came late.
func visitNight(v *visitLog) night {
	day := v.day.Format(time.DateOnly)
	dates := lineDates{}
	dates.add(v.content, day)
	return night{
		chunkDate: utcDate(v.day.AddDate(0, 0, 1)), logDate: day, dates: dates,
		fullLog: v.content, logCount: 1,
		village: sim.VisitVillage(v.content, v.village), folder: sim.VisitFolder(v.village),
	}
}

// markDreamed sets the mark on a visit log. updated_at stays: the note did not
// change. A log that was deleted in the meantime needs none.
func (j *Job) markDreamed(ctx context.Context, documentID int) error {
	_, err := j.DB.Exec(ctx, `UPDATE documents
         SET metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object('dreamed_at', $2::text)
         WHERE id = $1 AND deleted_at IS NULL`, documentID, jsutil.DateISO(j.now()))
	return err
}

// attachVisits adds the visits to the last result, which is the villager's.
func attachVisits(results []logger.Fields, visits []logger.Fields) {
	if len(results) > 0 {
		last := &results[len(results)-1]
		*last = append(*last, logger.Field{Key: "visits", Value: visits})
	}
}
