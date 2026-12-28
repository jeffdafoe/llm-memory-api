package virtualagent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
)

// ragMinSimilarity is the score a search hit needs to go into a prompt.
const ragMinSimilarity = 0.3

// Recall scope (LLM-1285). An agent answers many correspondents, and its
// namespace holds what they wrote: a search on one sender's mail must not
// put another sender's words into the reply.
//
// recallCounterpartPrefixes: each learning (learnings/) is drawn from one
// exchange, and its metadata names that exchange's counterpart
// (memory.CounterpartKey). Recall keeps a learning only for the counterpart
// it names, so the agent still remembers each sender's own history.
//
// recallExcludedPrefixes are never searched: conversations/ (a sim NPC's
// day logs, and a transcript a virtual agent saved before LLM-1298, which
// holds the whole system prompt and whatever was recalled for that reply,
// from anyone), dreams/ (the dream's summaries across those logs) and
// context/ (the soul and the impressions of every person), and villages/ (a
// sim NPC's day logs, dreams and learnings of his visits to other villages).
// The soul and the impressions of the current counterpart still reach the
// prompt, read by name (loadSoul, loadPeopleContext). Sim NPCs skip recall
// and replay their history instead.
var (
	recallCounterpartPrefixes = []string{"learnings/"}
	recallExcludedPrefixes    = []string{"conversations/", "dreams/", "context/", "villages/"}
)

// actorCounterpart is the counterpart of a mail or direct chat: the
// sender's actor id, not its name, which a later actor could claim. "" (no
// recall of learnings, none saved with one) when the id is unknown.
func actorCounterpart(id int) string {
	if id == 0 {
		return ""
	}
	return "actor:" + strconv.Itoa(id)
}

// discussionCounterpart is the counterpart of a discussion's learnings: the
// discussion, not one participant.
func discussionCounterpart(id string) string {
	return "discussion:" + id
}

// counterpartMetadata is a note's metadata naming its counterpart, or nil
// when there is none (such a note is never recalled).
func counterpartMetadata(counterpart string) json.RawMessage {
	if counterpart == "" {
		return nil
	}
	raw, _ := json.Marshal(map[string]string{memory.CounterpartKey: counterpart})
	return raw
}

// loadRAGContext is loadRAGContext: the agent's own notes that match query,
// in the recall scope above for counterpart, as "[<source file>] <chunk>"
// blocks, or "" when none score above ragMinSimilarity. A failed search is
// logged and gives "".
func (s *Service) loadRAGContext(ctx context.Context, agentName, counterpart, query string) string {
	res, err := s.Memory.Search(ctx, memory.SearchInput{
		Query: query, Namespace: agentName, Limit: 5,
		ExcludeSlugPrefixes:     recallExcludedPrefixes,
		CounterpartSlugPrefixes: recallCounterpartPrefixes, Counterpart: counterpart,
	})
	if err != nil {
		s.logVA("rag-error", logger.Fields{{Key: "agent", Value: agentName}, {Key: "error", Value: err.Error()}})
		return ""
	}
	var parts []string
	for _, r := range res.Results {
		if r.Similarity != nil && float64(*r.Similarity) > ragMinSimilarity {
			parts = append(parts, "["+r.SourceFile+"] "+r.ChunkText)
		}
	}
	return strings.Join(parts, "\n\n")
}

// soulLoads reports whether the agent's soul goes into its prompts: only a
// village NPC's (dream_mode sim). The dream writes a soul from an agent's
// transcripts, so a virtual agent that answers many correspondents would
// carry one correspondent's words into replies to another (LLM-1298). The
// dream job no longer writes a soul for such an agent, and a soul left from
// before, or from a mode change, is not read either. The village is one
// shared world by design, so its NPCs keep theirs.
func soulLoads(agent *Agent) bool {
	return agent.DreamMode != nil && *agent.DreamMode == "sim"
}

// loadSoul is loadSoul: the agent's context/soul note, or "" when it has
// none, it cannot be read, or soulLoads says it stays out of the prompt.
func (s *Service) loadSoul(ctx context.Context, agent *Agent) string {
	if !soulLoads(agent) {
		return ""
	}
	n, err := s.Notes.Read(ctx, agent.Name, "context/soul")
	if err != nil {
		return ""
	}
	return n.Content
}

// loadPeopleContext is loadPeopleContext: the agent's context/people/<slug>
// note for each counterpart, under a "## Your impressions of <name>"
// heading. A name with no usable slug is logged and skipped; a missing or
// empty note is skipped.
func (s *Service) loadPeopleContext(ctx context.Context, agentName string, counterparts []string) string {
	var sections []string
	for _, person := range counterparts {
		slug := personContextSlug(person)
		if slug == "" {
			s.logVA("people-context-invalid-name", logger.Fields{{Key: "agent", Value: agentName}, {Key: "person", Value: person}})
			continue
		}
		n, err := s.Notes.Read(ctx, agentName, "context/people/"+slug)
		if err == nil && n.Content != "" {
			sections = append(sections, "## Your impressions of "+person+"\n\n"+n.Content)
		}
	}
	return strings.Join(sections, "\n\n")
}

// personContextSlug is people-slug.js's personContextSlug: the name trimmed,
// NFKD-decomposed, lower-cased, whitespace runs turned into "-", then only
// [a-z0-9-] kept, "-" runs collapsed and edge hyphens dropped. "" when
// nothing is left, so a name like "../x" cannot reach outside
// context/people/. Node also strips the combining diacritics after the
// decomposition; the [a-z0-9-] filter drops them all the same.
func personContextSlug(name string) string {
	decomposed := norm.NFKD.String(jsutil.Trim(name))
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(decomposed) {
		if jsutil.IsSpace(r) {
			if !space {
				b.WriteByte('-')
			}
			space = true
			continue
		}
		space = false
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	var out strings.Builder
	for _, r := range b.String() {
		if r == '-' && strings.HasSuffix(out.String(), "-") {
			continue
		}
		out.WriteRune(r)
	}
	return strings.TrimSuffix(strings.TrimPrefix(out.String(), "-"), "-")
}
