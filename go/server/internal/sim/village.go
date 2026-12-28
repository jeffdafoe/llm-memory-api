package sim

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/peopleslug"
)

// village.go: a villager's visits to other villages (LLM-1548).
//
// A villager may spend part of a day in another village, where people have
// the same names as at home. His notes about it are kept apart from those
// of home, in a folder for each village inside his own folder:
//
//	villages/beverly/conversations/2026-12-24-sim-day               (an agent of his own)
//	lewis-walker/villages/beverly/conversations/2026-12-24-sim-day  (a shared agent)
//
// with dreams/ and learnings/ beside conversations/. The dockind package
// knows these folders too, by the same shape.

// MaxVillageNameLen is the most characters a village name may have.
const MaxVillageNameLen = 40

// villageNameShape: words of plain Latin letters, the first with a capital,
// with one space, hyphen or apostrophe between two of them.
var villageNameShape = regexp.MustCompile(`^[A-Z][A-Za-z]*(?:[ '-][A-Za-z]+)*$`)

// villageNameOf finds the word "of". A guest is called "John Ellis of
// Beverly", so in a village name it would hide where the person's name ends.
var villageNameOf = regexp.MustCompile(`(?i)\bof\b`)

// ParseVillageName returns the name without spaces around it, or an error
// that says what is wrong with it. The rules are those of ParseVillageName
// in the salem engine, which checks a name when a village gets it. (The
// engine also refuses two places of its story; no village can have those.)
func ParseVillageName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	switch {
	case len(name) > MaxVillageNameLen: // the shape allows only one-byte characters
		return "", errors.New("a village name has at most 40 characters")
	case !villageNameShape.MatchString(name):
		return "", errors.New("a village name has only Latin letters (one space, hyphen or apostrophe between words) and starts with a capital")
	case villageNameOf.MatchString(name):
		return "", errors.New(`a village name cannot have the word "of" in it`)
	}
	return name, nil
}

// VillageSlug is the village's name in a path: "St Johns" is "st-johns". It
// is made like the name of a file about a person, so that the file about
// "John Ellis of St Johns" ends with "-of-" and this. Two names can give one
// slug ("St Johns" and "St-Johns"); whoever names the villages must keep
// them apart.
func VillageSlug(name string) string { return peopleslug.Slug(name) }

// VisitFolder is the folder of a village's notes, inside the villager's own.
func VisitFolder(villageSlug string) string { return "villages/" + villageSlug + "/" }

// visitLogSlug matches a visit's day log below the villager's own folder.
var visitLogSlug = regexp.MustCompile(`^villages/([a-z]+(?:-[a-z]+)*)/conversations/([0-9]{4}-[0-9]{2}-[0-9]{2})-sim-day$`)

// ParseVisitLog reads the village's slug and the day from the slug of a
// visit's day log, without the villager's prefix. ok is false for any other
// note.
func ParseVisitLog(slug string) (villageSlug string, day time.Time, ok bool) {
	m := visitLogSlug.FindStringSubmatch(slug)
	if m == nil {
		return "", time.Time{}, false
	}
	day, err := time.Parse(time.DateOnly, m[2])
	return m[1], day, err == nil
}

// visitMark stands before the village's name in the first line of a visit's
// day log.
const visitMark = " — away from home, in the village of "

// DayHeader is the first line of a day log. village is "" for a day at home.
func DayHeader(day, actor, village string) string {
	header := "Day: " + day + " — " + actor
	if village != "" {
		header += visitMark + village
	}
	return header
}

// VisitVillage is the name of the village in the first line of a visit's day
// log. When the line does not give a name that fits the log's folder (someone
// changed the note), it is made from the folder.
func VisitVillage(content, villageSlug string) string {
	header, _, _ := strings.Cut(content, "\n")
	if i := strings.LastIndex(header, visitMark); i >= 0 {
		name, err := ParseVillageName(header[i+len(visitMark):])
		if err == nil && VillageSlug(name) == villageSlug {
			return name
		}
	}
	return SlugToDisplay(villageSlug)
}
