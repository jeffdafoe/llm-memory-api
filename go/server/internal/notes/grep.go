package notes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsregex"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/pgbind"
)

// GrepMaxContext caps the context lines per side of a match.
const GrepMaxContext = 50

// grepMatchSteps bounds the regex matching work of one grep request across
// all its lines. Node had no bound; a pattern that passes safe-regex but
// backtracks badly (for example (a|aa)+$) held its event loop until done.
// Past the budget the request is a 500.
const grepMatchSteps = 20_000_000

// grepRegexMaxLength caps a regex pattern, in UTF-16 units. Length alone does
// not prevent catastrophic backtracking, but it bounds parsing and pairs
// with the safe-regex check.
const grepRegexMaxLength = 200

// GrepInput is one grep. The raw values are the caller's JSON (nil when
// absent). Namespace "" or "*" searches across namespaces, filtered by
// Readable unless FilterReadable is false (a wildcard reader).
type GrepInput struct {
	Pattern        string
	Namespace      string
	Limit          json.RawMessage
	Readable       []string
	FilterReadable bool
	ContextBefore  json.RawMessage
	ContextAfter   json.RawMessage
	Context        json.RawMessage
	// Regex is true only for a JSON true.
	Regex bool
}

// GrepLine is one line of a result: a match or a context line. NewBlock
// marks the first line of a block that does not follow the previous line,
// where a formatter prints a "--" separator.
type GrepLine struct {
	LineNumber int    `json:"lineNumber"`
	Line       string `json:"line"`
	IsMatch    bool   `json:"isMatch"`
	NewBlock   bool   `json:"newBlock,omitempty"`
}

// GrepResult is one note that matched (in its content or its title).
type GrepResult struct {
	Namespace  string     `json:"namespace"`
	Slug       string     `json:"slug"`
	Title      *string    `json:"title"`
	MatchCount int        `json:"matchCount"`
	Matches    []GrepLine `json:"matches"`
}

// contextLines resolves one side of the context window: the specific value,
// else the symmetric context, else 2. It must be an integer from 0 to 50.
func contextLines(specific, both json.RawMessage, name string) (int, error) {
	raw := specific
	if !present(raw) {
		raw = both
	}
	if !present(raw) {
		return 2, nil
	}
	n, ok := jsInteger(raw)
	if !ok || n < 0 || n > GrepMaxContext {
		return 0, badRequest(fmt.Sprintf("%s must be an integer between 0 and %d", name, GrepMaxContext))
	}
	return int(n), nil
}

// grepMaxLimit caps how many notes one grep reads (LLM-1284): every
// candidate note's full text is loaded before the results are written.
const grepMaxLimit = 100

// grepLimit is the limit as the mail listings take theirs (mail.limitParam):
// absent or falsy is 20, a value past grepMaxLimit is grepMaxLimit, and one
// that is not a number is NaN, which Postgres refuses, as before.
func grepLimit(raw json.RawMessage) (jsutil.Number, error) {
	n := 20.0
	if pgbind.Truthy(raw) {
		var err error
		if n, err = jsutil.ToNumberE(raw); err != nil {
			return "", err
		}
	}
	if !math.IsNaN(n) && n > grepMaxLimit {
		n = grepMaxLimit
	}
	return jsutil.Num(n), nil
}

// grepByteBudget bounds what one grep holds (LLM-1437): the text of the notes
// it reads, and again the lines it returns. grepMaxLimit notes of the largest
// size (note_maximum_size, 500 KB) are 50 MB. 8 MiB holds the default 20
// notes at 400 KB each, so an ordinary grep does not meet it.
const grepByteBudget = 8 * 1024 * 1024

// grepLineCost is what a returned line costs on top of its text: its
// GrepLine in memory and its keys in the JSON. Without it, a note of very
// short lines would give an answer many times its own size.
const grepLineCost = 64

// lineCost is what a returned line takes in the answer: its text as JSON
// writes it, where a control character is six bytes, plus grepLineCost.
func lineCost(line string) int {
	n := grepLineCost
	for _, r := range line {
		switch {
		case r < 0x20, r == 0x2028, r == 0x2029:
			n += len(`\u0001`)
		case r == '"', r == '\\':
			n += 2
		default:
			n += utf8.RuneLen(r)
		}
	}
	return n
}

// GrepAnswer is what a grep found. Truncated is set when grepByteBudget left
// out notes (the ones updated longest ago) or lines of the last note; a full
// answer has no such key in its JSON.
type GrepAnswer struct {
	Results   []GrepResult `json:"results"`
	Truncated bool         `json:"truncated,omitempty"`
}

// likeEscaper escapes LIKE's wildcards and its escape character (a
// backslash, Postgres's default), so a substring pattern matches literally
// (LLM-1284). Before, "_" matched any character and "%" any run, so a
// pattern like "%%%%" matched every note.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// Grep searches live notes for a pattern: Postgres picks the candidate notes
// (ILIKE '%pattern%' with the pattern's own % and _ escaped, so they match
// themselves; or ~* for a regex), then each note's lines are matched with JavaScript's
// rules (a lowercase substring test, or the regex with the i flag) and
// returned with their context. A regex is refused when it is over 200
// characters, invalid in JavaScript, or flagged by the safe-regex check. It
// stops at grepByteBudget and says so (GrepAnswer.Truncated).
func (s *Service) Grep(ctx context.Context, in GrepInput) (GrepAnswer, error) {
	if in.Pattern == "" {
		return GrepAnswer{}, badRequest("Required field: pattern")
	}
	before, err := contextLines(in.ContextBefore, in.Context, "context_before")
	if err != nil {
		return GrepAnswer{}, err
	}
	after, err := contextLines(in.ContextAfter, in.Context, "context_after")
	if err != nil {
		return GrepAnswer{}, err
	}
	limit, err := grepLimit(in.Limit)
	if err != nil {
		return GrepAnswer{}, err
	}

	var match func(string) (bool, error)
	sqlPattern, op := "%"+likeEscaper.Replace(in.Pattern)+"%", "ILIKE"
	if in.Regex {
		if jsutil.UTF16Len(in.Pattern) > grepRegexMaxLength {
			return GrepAnswer{}, badRequest(fmt.Sprintf("regex pattern exceeds %d characters", grepRegexMaxLength))
		}
		parsed, err := jsregex.Parse(in.Pattern)
		if err != nil {
			return GrepAnswer{}, badRequest("Invalid regex pattern: " + err.Error())
		}
		if !parsed.Safe() {
			return GrepAnswer{}, badRequest("regex pattern rejected by safety check (possible catastrophic backtracking). Simplify the pattern or use substring mode.")
		}
		re, err := jsregex.CompileIgnoreCase(in.Pattern)
		if err != nil {
			return GrepAnswer{}, err
		}
		budget := jsregex.NewBudget(ctx, grepMatchSteps)
		match = func(line string) (bool, error) { return re.MatchString(line, budget) }
		sqlPattern, op = in.Pattern, "~*"
	} else {
		needle := jsutil.ToLower(in.Pattern)
		match = func(line string) (bool, error) {
			return strings.Contains(jsutil.ToLower(line), needle), nil
		}
	}

	var sql string
	var params []any
	switch {
	case in.Namespace != "" && in.Namespace != "*":
		sql = `
            SELECT id, namespace, slug, title, content, updated_at
            FROM documents
            WHERE namespace = $1 AND deleted_at IS NULL AND (content ` + op + ` $2 OR title ` + op + ` $2)
            ORDER BY updated_at DESC
            LIMIT $3
        `
		params = []any{in.Namespace, sqlPattern, limit}
	case in.FilterReadable:
		sql = `
            SELECT id, namespace, slug, title, content, updated_at
            FROM documents
            WHERE namespace = ANY($1) AND deleted_at IS NULL AND (content ` + op + ` $2 OR title ` + op + ` $2)
            ORDER BY updated_at DESC
            LIMIT $3
        `
		params = []any{nonNil(in.Readable), sqlPattern, limit}
	default:
		sql = `
            SELECT id, namespace, slug, title, content, updated_at
            FROM documents
            WHERE deleted_at IS NULL AND (content ` + op + ` $1 OR title ` + op + ` $1)
            ORDER BY updated_at DESC
            LIMIT $2
        `
		params = []any{sqlPattern, limit}
	}

	rows, err := s.DB.Query(ctx, sql, params...)
	if err != nil {
		return GrepAnswer{}, err
	}
	type doc struct {
		namespace, slug, content string
		title                    *string
	}
	var docs []doc
	answer := GrepAnswer{Results: []GrepResult{}}
	loaded := 0
	for rows.Next() {
		var d doc
		var id int
		var updated any
		if err := rows.Scan(&id, &d.namespace, &d.slug, &d.title, &d.content, &updated); err != nil {
			rows.Close()
			return GrepAnswer{}, err
		}
		// The first note is read whatever its size, so a large note cannot
		// make the answer empty. Close reads the rows left over without
		// keeping them.
		loaded += len(d.content)
		if len(docs) > 0 && loaded > grepByteBudget {
			answer.Truncated = true
			break
		}
		docs = append(docs, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return GrepAnswer{}, err
	}

	written := 0
	for _, d := range docs {
		lines := strings.Split(d.content, "\n")
		matched := make([]bool, len(lines))
		count := 0
		for i, line := range lines {
			ok, err := match(line)
			if err != nil {
				return GrepAnswer{}, err
			}
			if ok {
				matched[i] = true
				count++
			}
		}
		// Lines within the window of any match, in order.
		shown := make([]bool, len(lines))
		for i := range lines {
			if !matched[i] {
				continue
			}
			for j := max(0, i-before); j <= i+after && j < len(lines); j++ {
				shown[j] = true
			}
		}
		out := GrepResult{Namespace: d.namespace, Slug: d.slug, Title: d.title, MatchCount: count, Matches: []GrepLine{}}
		prev := -1
		full := false
		for i := range lines {
			if !shown[i] {
				continue
			}
			// The answer's first line is kept whatever its size. A later note
			// may be listed with its match count and no lines.
			first := written == 0
			written += lineCost(lines[i])
			if !first && written > grepByteBudget {
				full = true
				break
			}
			out.Matches = append(out.Matches, GrepLine{LineNumber: i + 1, Line: lines[i], IsMatch: matched[i], NewBlock: prev != -1 && i > prev+1})
			prev = i
		}
		answer.Results = append(answer.Results, out)
		if full {
			answer.Truncated = true
			break
		}
	}
	return answer, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// GrepNamespaces is what a grep will read, for permissions.StartRead: the
// namespace asked for, or the readable list of a grep across namespaces
// (none for a wildcard reader, which reads every namespace).
func GrepNamespaces(in GrepInput) []string {
	if in.Namespace != "" && in.Namespace != "*" {
		return []string{in.Namespace}
	}
	return in.Readable
}

// GrepReadItems is what a grep's answer holds, for permissions.ReadFence:
// the namespace it was asked for, or, across namespaces, each namespace its
// results come from. A grep accepts no note share, so no item has a slug.
func GrepReadItems(in GrepInput, results []GrepResult) []permissions.ReadItem {
	if in.Namespace != "" && in.Namespace != "*" {
		return []permissions.ReadItem{{Namespace: in.Namespace}}
	}
	items := make([]permissions.ReadItem, 0, len(results))
	for _, res := range results {
		items = append(items, permissions.ReadItem{Namespace: res.Namespace})
	}
	return items
}
