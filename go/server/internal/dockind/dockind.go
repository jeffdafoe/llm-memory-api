// Package dockind is the document kind a note's slug implies. The kind is
// written to documents.kind when a note is saved or moved; search weights,
// search decay, the cleanup job's decay and conversation retention, and
// note enrichment are all keyed on it.
package dockind

import (
	"regexp"
	"strings"
)

// Of is the kind a slug's folder implies. Matching is case-sensitive.
func Of(slug string) string {
	switch {
	case strings.HasPrefix(slug, "instructions/"):
		return "instruction"
	case strings.HasPrefix(slug, "notes/codebase/"):
		return "reference"
	case strings.HasPrefix(slug, "conversations/"):
		return "conversation"
	case strings.HasPrefix(slug, "context/"):
		return "context"
	case strings.HasPrefix(slug, "dreams/"):
		return "dream"
	case strings.HasPrefix(slug, "tasks/"):
		return "task"
	case strings.HasPrefix(slug, "learnings/"):
		return "learning"
	case isPrefixedConversation(slug):
		return "conversation"
	}
	return visitKind(slug)
}

// IsConversation reports whether a slug is a conversation log.
func IsConversation(slug string) bool {
	return Of(slug) == "conversation"
}

// isPrefixedConversation matches <prefix>/conversations/..., where the
// prefix is one segment. A sim-shared virtual agent keeps one folder per
// villager, so its sim-day logs live at
// <villager>/conversations/<day>-sim-day (simapi/distill.go), and the
// villager prefix is a single kebab segment (sim.NormalizeSlugPrefix).
//
// Of checks it after every top-level folder, so a reserved folder keeps its
// kind (context/conversations/x stays context). Only the one-segment shape
// is matched: a conversation log falls under conversation retention and is
// deleted after conversation_retention_days, so an ordinary note in a
// deeper folder that happens to be named "conversations"
// (projects/acme/conversations/kickoff) must stay a note.
func isPrefixedConversation(slug string) bool {
	i := strings.IndexByte(slug, '/')
	return i > 0 && strings.HasPrefix(slug[i+1:], "conversations/")
}

// visitKind is the kind of a note about a villager's visit to another
// village (sim/village.go), "note" for any other. Such a note is at
// villages/<village>/..., or at <villager>/villages/<village>/... for a
// villager of a shared agent.
//
// The day log is a conversation, so it falls under conversation retention.
// Because that deletes notes, the whole shape must fit, the date included:
// projects/villages/plan/conversations/kickoff stays a note. The dreams and
// learnings get the kind of those of home beside them: dream and learning at
// the top, note under a shared villager's prefix.
func visitKind(slug string) string {
	if visitLog.MatchString(slug) {
		return "conversation"
	}
	if m := visitNote.FindStringSubmatch(slug); m != nil {
		return strings.TrimSuffix(m[1], "s")
	}
	return "note"
}

var (
	visitLog  = regexp.MustCompile(`^(?:[^/]+/)?villages/[a-z]+(?:-[a-z]+)*/conversations/[0-9]{4}-[0-9]{2}-[0-9]{2}-sim-day$`)
	visitNote = regexp.MustCompile(`^villages/[a-z]+(?:-[a-z]+)*/(dreams|learnings)/.`)
)
