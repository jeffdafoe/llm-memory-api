package dream

import (
	"errors"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// Spend limits of the dream job (LLM-1286). Its calls skip the per-agent
// rate and cost limits, because one dream agent serves every dreaming
// account and its own budget would stop all of them together. Before
// these limits the spend had no bound: dream_mode is set per agent by its
// owner, and a day's cost grew with the size of the logs and the number of
// people in them.

// Every dream-job call (and /sim/soul's) carries InvokeOptions.DreamBudget:
// Invoke refuses it once today's spend of the dream, soul, people and
// learnings writers, summed across all agents, has reached
// dream_daily_budget (virtualagent.DreamBudgetContexts).

// noteBudget reports whether err is the dream budget's refusal, and if so
// records that the budget is spent, so the rest of the run stops asking
// (runChunkLoop, processChunk). A dream-job call skips the per-agent cost
// limit, so an *OverCostLimitError on one can only be the dream budget.
func (j *Job) noteBudget(err error) bool {
	var over *virtualagent.OverCostLimitError
	if errors.As(err, &over) {
		j.budgetSpent.Store(true)
		return true
	}
	return false
}

// Defaults for a missing or unreadable config value.
const (
	defaultMaxLogChars       = 200000
	defaultMaxPeoplePerChunk = 20
	maxLogCharsConfigKey     = "dream_max_log_chars"
	maxPeopleConfigKey       = "dream_max_people_per_chunk"
)

// configCap reads a cap from the config table: fallback when the key is
// missing or not a number, 0 (no cap) for 0 or less.
func (j *Job) configCap(key string, fallback int) int {
	raw, err := j.Config.Get(key)
	if err != nil {
		return fallback
	}
	n := parseInt10(raw)
	if math.IsNaN(n) {
		return fallback
	}
	if n <= 0 {
		return 0
	}
	return int(n)
}

// capLog cuts a day's log to maxChars characters, at the last line break
// inside the limit when there is one, so a cut never splits a line.
// maxChars 0 is no cap. cut says whether anything was dropped.
func capLog(log string, maxChars int) (out string, cut bool) {
	if maxChars <= 0 || utf8.RuneCountInString(log) <= maxChars {
		return log, false
	}
	// Byte offset of the first character past the limit.
	end, n := 0, 0
	for i := range log {
		if n == maxChars {
			end = i
			break
		}
		n++
	}
	head := log[:end]
	if nl := strings.LastIndexByte(head, '\n'); nl > 0 {
		head = head[:nl]
	}
	return head, true
}

// capPeople keeps the max people of a day with the most to write about
// (ledger lines and speech together), in their first-seen order. Each
// person is one call to the people writer, and a log can name any number
// of speakers. max 0 is no cap.
func capPeople(sections []*personSection, max int) []*personSection {
	if max <= 0 || len(sections) <= max {
		return sections
	}
	ranked := make([]int, len(sections))
	for i := range ranked {
		ranked[i] = i
	}
	weight := func(i int) int { return len(sections[i].ledger) + len(sections[i].said) }
	// SliceStable keeps first-seen order among equal weights, so the
	// choice is the same every run.
	sort.SliceStable(ranked, func(a, b int) bool { return weight(ranked[a]) > weight(ranked[b]) })
	keep := make([]bool, len(sections))
	for _, i := range ranked[:max] {
		keep[i] = true
	}
	out := make([]*personSection, 0, max)
	for i, s := range sections {
		if keep[i] {
			out = append(out, s)
		}
	}
	return out
}

// maxImpressionWords is the longest relationship file a sim NPC may have.
// The file goes into the NPC's prompt whole for each person nearby, so its
// size is paid for on every turn. The writer is told a lower number
// (impressionWordsAsked), because it overshoots.
const (
	maxImpressionWords   = 500
	impressionWordsAsked = 350
)

// wordCount counts words as the writer's limit means them: runs of
// characters between white space.
func wordCount(s string) int { return len(strings.Fields(s)) }

// acceptImpressions decides whether an updated file may replace the
// existing one. A file over the limit is refused, except where the existing
// file is longer still: a file from before the limit then gets shorter each
// night instead of staying as it is.
func acceptImpressions(existing, updated string) bool {
	n := wordCount(updated)
	return n <= maxImpressionWords || n < wordCount(existing)
}

// impressionEntry is a dated entry at the start of a line:
// "- [2026-12-15] He kept his word." Some older files have no dash. The
// group is the date.
var impressionEntry = regexp.MustCompile(`(?m)^[ \t]*(?:- )?\[(\d{4}-\d{2}-\d{2})\][ \t]*\S`)

// hasImpressionEntry tells a relationship file from a reply that only talks
// about one. Asked to return an unchanged file, the writer sometimes answers
// "The file is unchanged", and saving that would lose the file.
func hasImpressionEntry(s string) bool { return impressionEntry.MatchString(s) }

func (j *Job) logCapped(action string, agent, chunkDate string, total, kept int) {
	j.log(action, logger.Fields{
		{Key: "agent", Value: agent}, {Key: "chunkDate", Value: chunkDate},
		{Key: "total", Value: total}, {Key: "kept", Value: kept},
	})
}
