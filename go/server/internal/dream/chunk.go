package dream

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/sim"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// agentNames are the virtual agents that write one identity's day: the
// dream itself, and optionally the soul, people and learnings writers.
type agentNames struct {
	dream, soul, people, learnings DreamAgent
}

// scope selects the slug subtree and the self identity of a chunk: the
// namespace root and the agent's own name for a dedicated agent, or a
// "<villager>/" prefix and the villager's display name for a shared-VA
// villager.
type scope struct {
	prefix   scopePrefix
	selfName string
}

// ledgerPrecedenceDirective tells the people writer how to weigh the
// ledger against speech (LLM-523, LLM-607): the ledger is what happened
// and wins; read its direction exactly; a one-way transfer is not a debt;
// overheard lines are not this pair's dealings.
var ledgerPrecedenceDirective = strings.Join([]string{
	"## How to weigh these",
	"",
	"The ledger is the record of what actually happened — coin and goods that truly changed hands. It is authoritative and complete: if something is not in it, it did not happen. Speech is only what someone said, and people misremember, overstate, and promise more than they deliver. Where the two disagree, the ledger wins.",
	"",
	"- A payment, gift, or delivery counts ONLY if the ledger records it. Someone saying they paid you, or promising to make good on a debt, is not payment. Do not write an unbacked promise into the file as a settled matter.",
	`- Read the ledger direction exactly as written. "(paid Josiah Thorne 1 coin for milk)" means you spent a coin and received milk — a purchase you made, not a gift you were given.`,
	`- Not everything that moves one way is owed back. A due, a levy, a gift, a wage — these are settled when they change hands, and the ledger records no return because none was ever coming. Do not turn a one-way line into a debt, and do not write that someone "never delivered" or "gave nothing back" unless the ledger itself shows goods promised and not handed over.`,
	`- Lines marked "overheard" were spoken while you were present but addressed to someone else. They tell you about this person's character and dealings; they are not your own transactions with them.`,
}, "\n")

// impressionsDirective closes the people writer's message for a sim NPC,
// whose file holds impressions and no dealings (LLM-1324). The engine
// already shows the NPC the exact coin that passed between it and each
// person nearby, and a writer that retells payments gets who paid whom wrong.
//
// It names the NPC, with its title if it has one, because the speech lines
// may use the title alone ("Good day, Constable") and the writer then took
// that for a third person.
//
// The rule on the NPC's own questions repeats one in dream-sim-people's
// instructions, here at the end where the writer follows it better. Without
// it the files kept a closed matter alive: the Constable asked every door
// about a stranger, each "no" became an entry, and the next day that entry
// sent him to ask again (LLM-1324).
//
// The loop also ran the other way: the other villagers' files on him kept
// each asking and each renewed promise to send word, so they raised the
// stranger themselves when they met him. Hence the rule covers the person's
// questions too. An answer that shows only character is written without
// naming the matter, because "without repeating the question" still left the
// stranger in the entry. New first-hand evidence stays, in an entry of its
// own: a rule that waited for the matter itself to change lost a first
// sighting and a first promise in replays (LLM-1403).
func impressionsDirective(self, title, person string) string {
	who := "You are " + self + ", and this file is about " + person + ". Where the text above names you, or calls you by a title, it means you"
	if title != "" {
		who = "You are " + title + " " + self + ", and this file is about " + person + `. Where the text above says "` + self + `", "` + title + `" or "the ` + title + `", it means you`
	}
	return strings.Join([]string{
		"## How to weigh these",
		"",
		"The ledger is the record of what actually happened. Speech is only what someone said. Use the ledger to judge whether this person kept their word, and do not copy it into the file.",
		"",
		"- No sums, prices, wages, quantities, counts or debts anywhere in the file. Write what a dealing showed about the person, or leave it out.",
		"- " + who + `: write "I" and "me". Keep straight who did a thing and who it was done to.`,
		"- Leave out your own questions to this person, a question they ask you again, an answer that adds nothing (a denial, a lack of knowledge, the same account given again), and a promise that is only made again. It is again when this file already holds the matter or today's speech shows it; otherwise do not guess. Keep new first-hand evidence or a real change, even in a repeated conversation, in an entry of its own, and keep each earlier account on its own date. If the only new thing is what the exchange showed about them, write that in words that name neither the question nor the matter.",
		`- Lines marked "overheard" were spoken while you were present but addressed to someone else. They tell you about this person's character; they are not your own dealings with them.`,
	}, "\n")
}

// tooLongNotice is added to the message of the second try after a reply
// over maxImpressionWords.
func tooLongNotice(words int) string {
	return "\n\n## Your last reply was too long\n\nIt had " + strconv.Itoa(words) + " words. The whole file must stay under " +
		strconv.Itoa(impressionWordsAsked) + " words. Merge entries that show the same trait, and drop the oldest entries that show least about the person."
}

type personMessage struct {
	selfLabel, display, today, existingFile string
	ledger                                  []string
	said                                    string
	// impressions selects impressionsDirective over ledgerPrecedenceDirective;
	// selfTitle is only used with it.
	impressions bool
	selfTitle   string
	// place is where the day was spent when that was not at home (night.place).
	place string
}

// buildPersonUserMessage is the people writer's user message: the current
// relationship file, the ledger section, the speech section and the
// directive. No speech is consolidation-only mode, which
// /admin/dream/consolidate-people drives with that sentinel wording; no
// ledger says so, because "nothing changed hands" is what stops a spoken
// promise being remembered as paid.
func buildPersonUserMessage(m personMessage) string {
	saidBlock := "(no new excerpts since last update — please consolidate any redundant bullets if present, or return file unchanged if already tight)"
	if jsutil.Trim(m.said) != "" {
		saidBlock = m.said
	}
	ledgerBlock := "(nothing — no coin or goods changed hands between you and " + m.display + " today)"
	if len(m.ledger) > 0 {
		ledgerBlock = strings.Join(m.ledger, "\n")
	}
	existing := m.existingFile
	if existing == "" {
		existing = "(empty — first encounter)"
	}
	directive := ledgerPrecedenceDirective
	if m.impressions {
		directive = impressionsDirective(sim.SlugToDisplay(m.selfLabel), m.selfTitle, m.display)
	}
	place := ""
	if m.place != "" {
		place = "## Place: " + m.place + "\n"
	}
	return "## Agent: " + m.selfLabel + "\n" +
		"## Person: " + m.display + "\n" +
		"## Today's date: " + m.today + "\n" + place + "\n" +
		"## Current relationship file\n\n" +
		existing +
		"\n\n## What the ledger records\n\n" +
		ledgerBlock +
		"\n\n## What was said in your hearing\n\n" +
		saidBlock +
		"\n\n" + directive
}

// PersonOptions are runPersonContextUpdate's options.
type PersonOptions struct {
	// SlugPrefix scopes the note under a shared-VA villager; "" is the
	// namespace root. PrefixNotString refuses a non-string prefix.
	SlugPrefix      string
	PrefixNotString bool
	// SelfLabel is who the relationship is for in the prompt; empty is
	// the agent.
	SelfLabel string
	Ledger    []string
	// Impressions is set for a sim NPC: its file holds impressions only and
	// has a word limit (maxImpressionWords).
	Impressions bool
	// SelfTitle is the NPC's title in the day's log (speakers.selfTitle), if
	// it has one. Used with Impressions.
	SelfTitle string
	// Place is where the day was spent when that was not at home.
	Place string
	// LineDates are the village dates of the person's lines. With today they
	// are the dates a new entry may have (fixEntryYears). Used with Impressions.
	LineDates []string
	// DryRun skips the write.
	DryRun bool
	// NamespaceActorID is the agent's actor id as the caller read it before
	// the model call, passed to the note save (notes.SaveInput says why); 0
	// lets the save read it.
	NamespaceActorID int
}

// PersonResult is runPersonContextUpdate's answer. UpdatedFile is the
// trimmed reply ("" when there was none).
type PersonResult struct {
	ExistingFile  string
	UpdatedFile   string
	Written       bool
	Changed       bool
	EmptyResponse bool
	Truncated     bool
	// TooLong: the reply was over the word limit, asking again gave none that
	// may be saved, and the prior file was kept.
	TooLong bool
	// NoEntries: the reply had no dated entry, so it was not a relationship
	// file, and the prior file was kept.
	NoEntries bool
}

// existingNote is the content of the note a writer is about to rewrite, ""
// when there is none. Any other failed read is returned: a writer told there
// is no note yet starts a new one, and saving that would replace the real one.
func (j *Job) existingNote(ctx context.Context, namespace, slug string) (string, error) {
	n, err := j.Notes.Read(ctx, namespace, slug)
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return n.Content, nil
}

// RunPersonContextUpdate is runPersonContextUpdate: one people-writer pass
// over one (agent, person) relationship file. It reads
// context/people/<slug> (under the scope's prefix), asks the people agent
// for the updated file and saves it when it changed. A truncated reply
// keeps the prior file, since the writer rewrites the whole file and a
// cut-off one would drop what it did not reach. With opts.Impressions a
// reply over the word limit is asked for once more, and the prior file is
// kept if that one is too long as well (acceptImpressions). A reply with no
// dated entry (hasImpressionEntry) keeps the prior file too, and a wrong year in
// an entry's date is corrected (fixEntryYears).
func (j *Job) RunPersonContextUpdate(ctx context.Context, agentName string, peopleAgent DreamAgent, slug, display, excerpts, today string, opts PersonOptions) (PersonResult, error) {
	selfLabel := opts.SelfLabel
	if selfLabel == "" {
		selfLabel = agentName
	}
	safeSlug := validatePersonSlug(slug)
	if safeSlug == "" {
		return PersonResult{}, errors.New("runPersonContextUpdate: invalid person slug: " + slug)
	}
	peopleSlug, err := peopleNotePath(scopePrefix{value: opts.SlugPrefix, notString: opts.PrefixNotString}, safeSlug)
	if err != nil {
		return PersonResult{}, err
	}
	// Note titles are editable in the admin UI; a display name with line
	// breaks could add "## " sections to the prompt.
	// (Node replaced the line breaks first; \s+ covers them.)
	safeDisplay := jsutil.Trim(collapseSpace(display))
	if safeDisplay == "" {
		safeDisplay = safeSlug
	}
	display = safeDisplay

	existingFile, err := j.existingNote(ctx, agentName, peopleSlug)
	if err != nil {
		return PersonResult{}, err
	}

	prompt := buildPersonUserMessage(personMessage{
		selfLabel: selfLabel, display: display, today: today, existingFile: existingFile,
		ledger: opts.Ledger, said: excerpts, impressions: opts.Impressions, selfTitle: opts.SelfTitle, place: opts.Place,
	})
	// ask is one call to the people writer. truncated is logged here, so
	// both tries report it the same way.
	ask := func(userMessage string) (updated string, truncated bool, err error) {
		res, err := j.Agents.Invoke(ctx, peopleAgent.Name, virtualagent.InvokeOptions{
			AgentID: peopleAgent.ID, DreamBudget: true,
			UserMessage:   userMessage,
			Context:       "people",
			SkipRateLimit: true,
			SkipCostLimit: true,
			Retry:         true,
		})
		if err != nil {
			return "", false, err
		}
		if res.Truncated {
			j.log("person-context-error", logger.Fields{
				{Key: "agent", Value: agentName}, {Key: "person", Value: display}, {Key: "slug", Value: safeSlug},
				{Key: "today", Value: today}, {Key: "reason", Value: "truncated"}, {Key: "finishReason", Value: res.FinishReason},
			})
			return "", true, nil
		}
		updated, err = trimmedText(res.Text, "rawUpdatedFile")
		return updated, false, err
	}

	updated, truncated, err := ask(prompt)
	if err != nil {
		return PersonResult{}, err
	}
	if truncated {
		return PersonResult{ExistingFile: existingFile, Truncated: true}, nil
	}
	if opts.Impressions && wordCount(updated) > maxImpressionWords {
		// The second try may fail, be cut off or be empty; the first reply
		// is whole, so it then stands and meets the same test.
		first := updated
		second, truncated, retryErr := ask(prompt + tooLongNotice(wordCount(first)))
		// The dream budget's refusal and a cancelled run stop more than this
		// file, so the caller has to see them. A run can be cancelled while
		// the call still answers.
		var over *virtualagent.OverCostLimitError
		if errors.As(retryErr, &over) {
			return PersonResult{}, retryErr
		}
		if err := ctx.Err(); err != nil {
			return PersonResult{}, err
		}
		if retryErr != nil {
			if !acceptImpressions(existingFile, first) {
				return PersonResult{}, retryErr
			}
			j.log("person-context-retry-error", logger.Fields{
				{Key: "agent", Value: agentName}, {Key: "person", Value: display}, {Key: "slug", Value: safeSlug},
				{Key: "today", Value: today}, {Key: "error", Value: message(retryErr)},
			})
		} else if !truncated && hasImpressionEntry(second) && (wordCount(second) < wordCount(first) || !hasImpressionEntry(first)) {
			updated = second
		}
		if !acceptImpressions(existingFile, updated) {
			j.log("person-context-too-long", logger.Fields{
				{Key: "agent", Value: agentName}, {Key: "person", Value: display}, {Key: "slug", Value: safeSlug},
				{Key: "today", Value: today}, {Key: "words", Value: wordCount(updated)}, {Key: "limit", Value: maxImpressionWords},
			})
			return PersonResult{ExistingFile: existingFile, TooLong: true}, nil
		}
	}
	if opts.Impressions {
		// Before the check for a change: a reply that differs from the file
		// only in a wrong year is no change.
		var corrected, unclear []string
		updated, corrected, unclear = fixEntryYears(existingFile, updated, append([]string{today}, opts.LineDates...))
		for _, l := range []struct {
			action string
			dates  []string
		}{{"person-context-year-corrected", corrected}, {"person-context-date-unclear", unclear}} {
			if len(l.dates) > 0 {
				j.log(l.action, logger.Fields{
					{Key: "agent", Value: agentName}, {Key: "person", Value: display}, {Key: "slug", Value: safeSlug},
					{Key: "today", Value: today}, {Key: "dates", Value: l.dates},
				})
			}
		}
	}
	changed := updated != "" && updated != jsutil.Trim(existingFile)
	if opts.Impressions && changed && !hasImpressionEntry(updated) {
		j.log("person-context-no-entries", logger.Fields{
			{Key: "agent", Value: agentName}, {Key: "person", Value: display}, {Key: "slug", Value: safeSlug},
			{Key: "today", Value: today}, {Key: "reply", Value: jsutil.TruncateUTF16(updated, 200)},
		})
		return PersonResult{ExistingFile: existingFile, NoEntries: true}, nil
	}
	empty := updated == ""
	if empty {
		j.log("person-context-empty-response", logger.Fields{
			{Key: "agent", Value: agentName}, {Key: "person", Value: display}, {Key: "slug", Value: safeSlug},
			{Key: "today", Value: today},
		})
	}
	written := false
	if changed && !opts.DryRun {
		if _, err := j.Notes.Save(ctx, notes.SaveInput{
			Namespace: agentName, Title: "People — " + display, Content: updated,
			Slug: peopleSlug, CreatedBy: peopleAgent.Name, Upsert: true,
			NamespaceActorID: opts.NamespaceActorID,
		}); err != nil {
			return PersonResult{}, err
		}
		written = true
	}
	return PersonResult{ExistingFile: existingFile, UpdatedFile: updated, Written: written, Changed: changed, EmptyResponse: empty}, nil
}

// collapseSpace is .replace(/\s+/g, ' ').
func collapseSpace(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if jsutil.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// trimmedText is `text && text.trim()` (or `text ? text.trim() : ”`) on
// a reply's text: "" for a falsy value, the trimmed string, and V8's
// TypeError for a truthy value that is not a string. name is the variable
// Node's message named.
func trimmedText(v any, name string) (string, error) {
	if !jsutil.Truthy(v) {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", errors.New(name + ".trim is not a function")
	}
	return jsutil.Trim(s), nil
}

// matchText is response.match on the dream reply: the string, or V8's
// TypeError for anything else.
func matchText(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case nil:
		return "", errors.New("Cannot read properties of null (reading 'match')")
	}
	if v == jsutil.Undefined {
		return "", errors.New("Cannot read properties of undefined (reading 'match')")
	}
	return "", errors.New("response.match is not a function")
}

// jsLength is (v || ”).length: ok is false where it is undefined (a
// number, boolean or object), and the key drops out of the log line.
func jsLength(v any) (int, bool) {
	if !jsutil.Truthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case string:
		return jsutil.UTF16Len(x), true
	case []any:
		return len(x), true
	}
	return 0, false
}

// night is the material of one night: the logs (or notes) that one dream is
// written from, and what the writers are told about them.
type night struct {
	// chunkDate is the date in the slugs and titles of the night's notes, and
	// logDate the day the writers are told. A sim villager's log of day D is
	// pushed after D ends and read by the run of D+1, so there chunkDate is D+1
	// and logDate the log's own day (LLM-1346).
	chunkDate, logDate string
	dates              lineDates
	fullLog, filtered  string
	logCount           int
	// village is the name of the other village when the night is about a visit
	// (visits.go), and folder where its notes go, inside the villager's own
	// folder. Both are "" for a night about home.
	village, folder string
}

// place tells a writer where the villager was, "" for a night about home. The
// log says it too, but only in its first line, which prefilterLog may drop.
func (n night) place() string {
	if n.village == "" {
		return ""
	}
	return n.village + ", another village (a visit, away from home)"
}

// tag adds the village of a visit to a log line or a result.
func (n night) tag(fields logger.Fields) logger.Fields {
	if n.village != "" {
		fields = append(fields, logger.Field{Key: "village", Value: n.village})
	}
	return fields
}

// resolveScope is the validated prefix and the self name of a scope.
func resolveScope(agent *agentRow, sc scope) (slugPrefix, selfName string, err error) {
	slugPrefix, err = resolveScopePrefix(sc.prefix)
	if err != nil {
		return "", "", err
	}
	// A shared scope must name its villager: falling back to the pooled
	// agent would read the villager's own lines as someone else's.
	if slugPrefix != "" && jsutil.Trim(sc.selfName) == "" {
		return "", "", errors.New("processDreamChunk: shared scope requires a non-empty selfName")
	}
	selfName = sc.selfName
	if slugPrefix != "" {
		selfName = jsutil.Trim(sc.selfName)
	} else if selfName == "" {
		selfName = agent.name
	}
	return slugPrefix, selfName, nil
}

// processChunk is the first half of processDreamChunk: one (from, to] window
// of one identity's days at home. It reads the window's conversation logs (or
// curated notes) and has dreamNight write the night. The logs of visits to
// other villages are in other folders and are not read here (visits.go).
func (j *Job) processChunk(ctx context.Context, agent *agentRow, names agentNames, c chunk, sc scope) (logger.Fields, error) {
	chunkDate := utcDate(c.from)
	logDate := chunkDate
	dates := lineDates{}
	simAgent := agent.dreamMode == "sim" || agent.dreamMode == "sim-shared"
	notesMode := agent.source() == "notes"

	slugPrefix, selfName, err := resolveScope(agent, sc)
	if err != nil {
		return nil, err
	}

	var fullLog, filtered string
	var logCount int
	if notesMode {
		// The excluded prefixes keep the dream from reading its own output.
		var kind any
		if agent.dreamNotesKind != "" {
			kind = agent.dreamNotesKind
		}
		rows, err := j.DB.Query(ctx, `SELECT slug, content, updated_at FROM documents
             WHERE namespace = $1 AND deleted_at IS NULL
             AND slug NOT LIKE 'conversations/%'
             AND slug NOT LIKE 'dreams/%'
             AND slug NOT LIKE 'context/%'
             AND slug NOT LIKE 'learnings/%'
             AND ($4::text IS NULL OR kind = $4)
             AND updated_at > $2 AND updated_at <= $3
             ORDER BY updated_at ASC`, agent.name, c.from, c.to, kind)
		if err != nil {
			return nil, err
		}
		var notesRows []noteRow
		for rows.Next() {
			var r noteRow
			if err := rows.Scan(&r.slug, &r.content, &r.updatedAt); err != nil {
				rows.Close()
				return nil, err
			}
			notesRows = append(notesRows, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		logCount = len(notesRows)
		if logCount > 0 {
			// Curated notes are already distilled and rarely carry the
			// conversational signals, so they go in whole.
			fullLog = buildNotesLog(notesRows)
			filtered = fullLog
		}
	} else {
		rows, err := j.DB.Query(ctx, `SELECT slug, content, created_at FROM documents
             WHERE namespace = $1 AND slug LIKE $4 AND deleted_at IS NULL
             AND created_at > $2 AND created_at <= $3
             ORDER BY created_at ASC`, agent.name, c.from, c.to, slugPrefix+"conversations/%")
		if err != nil {
			return nil, err
		}
		var contents []string
		newestLog := ""
		for rows.Next() {
			var slug, content string
			var created time.Time
			if err := rows.Scan(&slug, &content, &created); err != nil {
				rows.Close()
				return nil, err
			}
			contents = append(contents, content)
			if simAgent {
				logDay := simDayOf(slug)
				newestLog = max(newestLog, logDay)
				dates.add(content, logDay)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if newestLog != "" {
			logDate = newestLog
		}
		logCount = len(contents)
		fullLog = strings.Join(contents, "\n\n---\n\n")
	}
	return j.dreamNight(ctx, agent, names, slugPrefix, selfName, night{
		chunkDate: chunkDate, logDate: logDate, dates: dates,
		fullLog: fullLog, filtered: filtered, logCount: logCount,
	})
}

// dreamNight is the second half of processDreamChunk: it prefilters the
// night's logs, asks the dream agent for the dream and saves it as
// dreams/<date>-<title slug>, then runs the soul, people and learnings
// writers that are configured. A failed dream fails the night; the other
// writers' failures are logged and do not.
//
// A visit's dream and learnings go to the village's folder and have its name
// in the title. It writes no soul: that writer drops the village from a name,
// and the soul then held one person made of two namesakes (LLM-1548). The
// files about people stay in the one usual place, where the full name of a
// person ("john-ellis-of-beverly") keeps them apart.
func (j *Job) dreamNight(ctx context.Context, agent *agentRow, names agentNames, slugPrefix, selfName string, n night) (logger.Fields, error) {
	chunkDate, logDate, fullLog, filtered, logCount := n.chunkDate, n.logDate, n.fullLog, n.filtered, n.logCount
	notesMode := agent.source() == "notes"
	if logCount == 0 {
		j.log("chunk-no-logs", logger.Fields{{Key: "agent", Value: agent.name}, {Key: "source", Value: agent.dreamSource}, {Key: "chunkDate", Value: chunkDate}})
		return logger.Fields{{Key: "skipped", Value: true}, {Key: "reason", Value: "no logs"}, {Key: "chunkDate", Value: chunkDate}}, nil
	}
	if !notesMode {
		var ok bool
		if filtered, ok = prefilterLog(fullLog); !ok {
			j.log("chunk-no-signals", n.tag(logger.Fields{{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate}, {Key: "logCount", Value: logCount}}))
			return n.tag(logger.Fields{{Key: "skipped", Value: true}, {Key: "reason", Value: "no signals"}, {Key: "chunkDate", Value: chunkDate}, {Key: "logCount", Value: logCount}}), nil
		}
	}
	// prefilterLog cannot give "" for a log with a signal or ledger line,
	// and a notes log always has its headers, so filtered is not empty
	// here, as Node's !filtered check after it assumed.

	// The day's log goes to the dream, people and learnings writers, so
	// its size is their input cost (LLM-1286).
	if capped, cut := capLog(filtered, j.configCap(maxLogCharsConfigKey, defaultMaxLogChars)); cut {
		j.logCapped("chunk-log-capped", agent.name, chunkDate, jsutil.UTF16Len(filtered), jsutil.UTF16Len(capped))
		filtered = capped
	}

	j.log("chunk-processing", n.tag(logger.Fields{
		{Key: "agent", Value: agent.name},
		{Key: "mode", Value: agent.dreamMode},
		{Key: "source", Value: agent.dreamSource},
		{Key: "chunkDate", Value: chunkDate},
		{Key: "logCount", Value: logCount},
		{Key: "originalSize", Value: jsutil.UTF16Len(fullLog)},
		{Key: "filteredSize", Value: jsutil.UTF16Len(filtered)},
	}))

	var userMessage string
	if notesMode {
		userMessage = `Curated notes written or updated by agent "` + agent.name + `" on ` + chunkDate +
			" (this agent's memory lives in hand-curated notes — journals, identity documents, session summaries — rather than conversation logs):\n\n"
	} else {
		userMessage = `Conversation logs for agent "` + selfName + `" on ` + logDate
		if place := n.place(); place != "" {
			userMessage += ", in " + place
		}
		userMessage += ":\n\n"
	}
	userMessage += filtered + "\n\nAlso provide a brief title summarizing the overarching subject of the day."

	res, err := j.Agents.Invoke(ctx, names.dream.Name, virtualagent.InvokeOptions{
		UserMessage: userMessage, Context: "dream", SkipRateLimit: true, SkipCostLimit: true, Retry: true,
		AgentID: names.dream.ID, DreamBudget: true,
	})
	if err != nil {
		// A refused dream fails the chunk, so its cursor stays and the
		// next run dreams the day once the budget allows.
		j.noteBudget(err)
		return nil, err
	}
	content, err := matchText(res.Text)
	if err != nil {
		return nil, err
	}
	title := dreamTitle(content)
	noteTitle := title
	if n.village != "" && !strings.Contains(title, n.village) {
		noteTitle += " — " + n.village
	}

	// Dated by the chunk, so catching up several days gives one note each.
	// The save checks the agent's id as runAgents read it, before the model
	// calls, so an actor delete that commits meanwhile refuses it
	// (notes.SaveInput.NamespaceActorID). The soul, people and learnings
	// saves below do the same.
	//
	// A visit that is dreamed again (the server died before its mark was
	// written) may give the same title, and then replaces the note.
	slug := slugPrefix + n.folder + "dreams/" + chunkDate + "-" + slugify(title)
	if _, err := j.Notes.Save(ctx, notes.SaveInput{
		Namespace: agent.name, Title: noteTitle + " (" + chunkDate + ")", Content: content, Slug: slug, CreatedBy: names.dream.Name,
		Upsert: n.village != "", NamespaceActorID: agent.actorID,
	}); err != nil {
		return nil, err
	}
	j.log("chunk-saved", logger.Fields{{Key: "agent", Value: agent.name}, {Key: "slug", Value: slug}, {Key: "contentLength", Value: jsutil.UTF16Len(content)}})

	// The soul builds on the prior chunk's soul. A shared villager's soul
	// lives in the engine (actor_narrative_state.about_me), and one
	// namespace-root context/soul would be shared by every pooled villager,
	// so a prefixed scope never writes one.
	//
	// Once the dream budget is spent (LLM-1286), the passes still to run
	// are dropped, not retried: the dream is saved, and the cursor moves
	// on so the next run does not pay for the dream again. The chunk then
	// reports itself partial, with the passes it dropped.
	var dropped []string
	if names.soul.Name != "" && slugPrefix == "" && n.village == "" {
		if j.budgetSpent.Load() {
			dropped = append(dropped, "soul")
		} else if err := j.soulPass(ctx, agent, names.soul, chunkDate, logDate, content); err != nil {
			if j.noteBudget(err) {
				dropped = append(dropped, "soul")
			}
			j.log("chunk-soul-error", logger.Fields{{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate}, {Key: "error", Value: message(err)}})
		}
	}

	// Notes mode writes only dreams and the soul: the speaker parser would
	// read curated prose as phantom speakers.
	if names.people.Name != "" && !notesMode {
		if j.budgetSpent.Load() || !j.peoplePass(ctx, agent, names.people, filtered, selfName, slugPrefix, n) {
			dropped = append(dropped, "people")
		}
	}

	// The day's learnings note, for sim agents, whose turns are all tool
	// use and so never reach the per-turn extractor.
	if names.learnings.Name != "" && !notesMode {
		if j.budgetSpent.Load() {
			dropped = append(dropped, "learnings")
		} else if err := j.learningsPass(ctx, agent, names.learnings, filtered, selfName, slugPrefix, n); err != nil {
			if j.noteBudget(err) {
				dropped = append(dropped, "learnings")
			}
			j.log("chunk-learnings-error", logger.Fields{{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate}, {Key: "error", Value: message(err)}})
		}
	}
	if len(dropped) > 0 {
		j.log("chunk-partial", n.tag(logger.Fields{
			{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate},
			{Key: "reason", Value: "dream budget spent"}, {Key: "droppedPasses", Value: dropped},
		}))
		return n.tag(logger.Fields{
			{Key: "processed", Value: true},
			{Key: "partial", Value: true},
			{Key: "droppedPasses", Value: dropped},
			{Key: "chunkDate", Value: chunkDate},
			{Key: "slug", Value: slug},
			{Key: "title", Value: title},
		}), nil
	}

	return n.tag(logger.Fields{
		{Key: "processed", Value: true},
		{Key: "chunkDate", Value: chunkDate},
		{Key: "slug", Value: slug},
		{Key: "title", Value: title},
		{Key: "logCount", Value: logCount},
		{Key: "filteredSize", Value: jsutil.UTF16Len(filtered)},
		{Key: "responseSize", Value: jsutil.UTF16Len(content)},
	}), nil
}

// soulPass writes the agent's context/soul from the chunk's dream. With no
// usable prior soul (empty, or under dream_soul_min_chars, the mark of a
// truncated write) it rebuilds from the latest dreams instead of evolving
// the stub, which the writer would otherwise compound. A truncated reply,
// an empty one, or one that opens with the model's reasoning is not saved.
func (j *Job) soulPass(ctx context.Context, agent *agentRow, soulAgent DreamAgent, chunkDate, logDate, dreamContent string) error {
	existingSoul, err := j.existingNote(ctx, agent.name, "context/soul")
	if err != nil {
		return err
	}
	// A missing key (the server started before its migration) is off, as
	// for dream_backload_count.
	soulMinChars := 0.0
	if raw, err := j.Config.Get("dream_soul_min_chars"); err == nil {
		soulMinChars = parseInt10(raw)
	}
	trimmedLen := jsutil.UTF16Len(jsutil.Trim(existingSoul))
	needsRebuild := soulNeedsRebuild(existingSoul, soulMinChars)
	if needsRebuild && trimmedLen > 0 {
		j.log("chunk-soul-degraded-rebuild", logger.Fields{
			{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate},
			{Key: "size", Value: trimmedLen}, {Key: "minChars", Value: jsNum(soulMinChars)},
		})
	}
	backload := ""
	if needsRebuild {
		count := 0.0
		if raw, err := j.Config.Get("dream_backload_count"); err == nil {
			count = parseInt10(raw)
		}
		// Capped at 20 whatever the config says: a bound on the reads.
		count = max(0, min(count, 20))
		if count > 0 {
			list, err := j.Notes.ListLive(ctx, notes.ListInput{
				Namespace: agent.name, Limit: []byte(jsutil.NumberString(count)), Offset: []byte("0"), Prefix: "dreams/",
			})
			if err != nil {
				return err
			}
			var parts []string
			for _, n := range list {
				d, err := j.Notes.Read(ctx, agent.name, n.Slug)
				if err != nil || d.Content == "" {
					continue
				}
				parts = append(parts, "### "+d.Slug+"\n\n"+d.Content)
			}
			backload = strings.Join(parts, "\n\n---\n\n")
		}
	}

	res, err := j.Agents.Invoke(ctx, soulAgent.Name, virtualagent.InvokeOptions{
		AgentID: soulAgent.ID, DreamBudget: true,
		UserMessage: buildSoulUserMessage(soulMessage{
			agentName: agent.name, startupInstructions: str(agent.startupInstructions),
			existingSoul: existingSoul, needsRebuild: needsRebuild, backloadDreams: backload,
			logDate: logDate, dreamContent: dreamContent,
		}),
		Context: "soul", SkipRateLimit: true, SkipCostLimit: true, Retry: true,
	})
	if err != nil {
		return err
	}
	if res.Truncated {
		fields := logger.Fields{
			{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate},
			{Key: "reason", Value: "truncated"}, {Key: "finishReason", Value: res.FinishReason},
		}
		if n, ok := jsLength(res.Text); ok {
			fields = append(fields, logger.Field{Key: "size", Value: n})
		}
		j.log("chunk-soul-error", fields)
		return nil
	}
	trimmed, err := trimmedText(res.Text, "updatedSoul")
	if err != nil {
		return err
	}
	if trimmed == "" {
		var outputTokens any = 0
		if t := res.Usage.OutputTokens; t != nil && t != jsutil.Undefined {
			outputTokens = t
		}
		j.log("chunk-soul-empty-response", logger.Fields{
			{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate}, {Key: "outputTokens", Value: outputTokens},
		})
		return nil
	}
	if marker := detectReasoningPreamble(trimmed); marker != "" {
		// The soul text stays out of the log: it is the model's reasoning
		// or the character's state.
		j.log("chunk-soul-error", logger.Fields{
			{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate},
			{Key: "reason", Value: "reasoning-preamble-detected"}, {Key: "marker", Value: marker},
			{Key: "size", Value: jsutil.UTF16Len(trimmed)},
		})
		return nil
	}
	if _, err := j.Notes.Save(ctx, notes.SaveInput{
		Namespace: agent.name, Title: "Soul", Content: trimmed, Slug: "context/soul", CreatedBy: soulAgent.Name, Upsert: true,
		NamespaceActorID: agent.actorID,
	}); err != nil {
		return err
	}
	j.log("chunk-soul-updated", logger.Fields{{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate}, {Key: "size", Value: jsutil.UTF16Len(trimmed)}})
	return nil
}

// peoplePass updates the relationship file of each person in the day who
// has a ledger line or speech. One person's failure is logged and the
// others go on, except a refusal for the dream budget, which stops the
// pass: complete is false when it stopped so.
func (j *Job) peoplePass(ctx context.Context, agent *agentRow, peopleAgent DreamAgent, filtered, selfName, slugPrefix string, n night) (complete bool) {
	chunkDate := n.chunkDate
	var sections []*personSection
	speakers := extractSpeakers(filtered, selfName)
	for _, s := range buildPersonExcerptSections(filtered, selfName, speakers) {
		if len(s.ledger) > 0 || len(s.said) > 0 {
			sections = append(sections, s)
		}
	}
	// One people-writer call per person: a cap keeps a day that names
	// many speakers from becoming many calls (LLM-1286).
	if kept := capPeople(sections, j.configCap(maxPeopleConfigKey, defaultMaxPeoplePerChunk)); len(kept) < len(sections) {
		j.logCapped("chunk-people-capped", agent.name, chunkDate, len(sections), len(kept))
		sections = kept
	}
	for _, s := range sections {
		// The writer dates its new entry with this, so a person seen only on
		// the first evening of a sim log gets that evening's date.
		today := n.dates.last(s.lines, n.logDate)
		res, err := j.RunPersonContextUpdate(ctx, agent.name, peopleAgent, s.slug, s.display,
			strings.Join(s.said, "\n"), today,
			PersonOptions{
				SlugPrefix: slugPrefix, SelfLabel: selfName, Ledger: s.ledger, NamespaceActorID: agent.actorID,
				Impressions: agent.dreamMode == "sim", SelfTitle: speakers.selfTitle, Place: n.place(),
				LineDates: n.dates.of(s.lines),
			})
		if err != nil {
			j.log("chunk-people-error", logger.Fields{
				{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate},
				{Key: "person", Value: s.display}, {Key: "error", Value: message(err)},
			})
			if j.noteBudget(err) {
				return false
			}
			continue
		}
		if res.Written {
			j.log("chunk-people-updated", logger.Fields{
				{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate},
				{Key: "person", Value: s.display}, {Key: "size", Value: jsutil.UTF16Len(res.UpdatedFile)},
			})
		}
	}
	return true
}

// learningsPass writes learnings/<date>-sim-day, refining the day's note
// when one exists. A truncated reply keeps the prior note; NONE or an
// empty reply writes nothing.
func (j *Job) learningsPass(ctx context.Context, agent *agentRow, learningsAgent DreamAgent, filtered, selfName, slugPrefix string, n night) error {
	chunkDate := n.chunkDate
	slug := slugPrefix + n.folder + "learnings/" + chunkDate + "-sim-day"
	existing, err := j.existingNote(ctx, agent.name, slug)
	if err != nil {
		return err
	}
	msg := "## Agent: " + selfName + "\n" + "## Date: " + n.logDate + "\n"
	title := "Learnings — " + chunkDate
	if place := n.place(); place != "" {
		msg += "## Place: " + place + "\n"
		title = "Learnings — " + n.village + " — " + chunkDate
	}
	msg += "\n"
	if existing != "" {
		msg += "## Existing learnings for today (refine, integrate; do not duplicate)\n\n" + existing + "\n\n"
	}
	msg += "## Day's conversation excerpts\n\n" + filtered

	res, err := j.Agents.Invoke(ctx, learningsAgent.Name, virtualagent.InvokeOptions{
		UserMessage: msg, Context: "learnings", SkipRateLimit: true, SkipCostLimit: true, Retry: true,
		AgentID: learningsAgent.ID, DreamBudget: true,
	})
	if err != nil {
		return err
	}
	trimmed, err := trimmedText(res.Text, "extractionResult")
	if err != nil {
		return err
	}
	switch {
	case res.Truncated:
		j.log("chunk-learnings-error", logger.Fields{
			{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate},
			{Key: "reason", Value: "truncated"}, {Key: "finishReason", Value: res.FinishReason},
		})
	case trimmed != "" && strings.ToUpper(trimmed) != "NONE":
		if _, err := j.Notes.Save(ctx, notes.SaveInput{
			Namespace: agent.name, Title: title, Content: trimmed,
			Slug: slug, CreatedBy: learningsAgent.Name, Upsert: true,
			NamespaceActorID: agent.actorID,
		}); err != nil {
			return err
		}
		j.log("chunk-learnings-updated", logger.Fields{{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate}, {Key: "size", Value: jsutil.UTF16Len(trimmed)}})
	default:
		j.log("chunk-learnings-none", logger.Fields{{Key: "agent", Value: agent.name}, {Key: "chunkDate", Value: chunkDate}})
	}
	return nil
}
