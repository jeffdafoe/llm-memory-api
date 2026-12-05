// Package configdocs builds docs/configuration.md, the reference page for the
// config table, from the config rows in migrations/seed.sql. seed.sql is the
// one place every config key is written down with its default and its
// description, so the page is generated from it and cannot drift. The tests
// in this package check that the committed page is current and that every
// key the server reads has a seed row with a description.
package configdocs

import (
	"fmt"
	"regexp"
	"strings"
)

// Row is one config row of seed.sql.
type Row struct {
	Key string
	// Default is the value a fresh install starts with. When
	// DefaultIsExpression is true it is SQL that computes the value at install
	// time (for example NOW()), not a literal.
	Default             string
	DefaultIsExpression bool
	Description         string
}

// configHeader is the one supported way to write the config INSERT.
var configHeader = regexp.MustCompile(`(?i)^insert\s+into\s+config\s*\(\s*key\s*,\s*value\s*,\s*description\s*\)\s*values`)

// anyConfigInsert finds any INSERT into the config table, however it is
// spelled, so that a second or differently written one is refused rather than
// left out of the page.
var anyConfigInsert = regexp.MustCompile(`(?i)\binsert\s+into\s+(?:only\s+)?(?:"?public"?\s*\.\s*)?"?config"?(?:\s|\(|$)`)

// ParseSeed returns the config rows of seed.sql in the order they are
// written. It reads only the INSERT INTO config statement, and it fails on
// anything in that statement it does not understand rather than guess.
func ParseSeed(sql string) ([]Row, error) {
	sql = strings.ReplaceAll(sql, "\r\n", "\n")
	masked, err := maskSQL(sql)
	if err != nil {
		return nil, err
	}
	matches := anyConfigInsert.FindAllStringIndex(masked, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("seed.sql has no INSERT INTO config statement")
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("seed.sql has %d INSERT INTO config statements; keep every config row in one", len(matches))
	}
	header := configHeader.FindString(masked[matches[0][0]:])
	if header == "" {
		return nil, fmt.Errorf("the config INSERT in seed.sql must be written as INSERT INTO config (key, value, description) VALUES")
	}
	p := &parser{text: sql, pos: matches[0][0] + len(header)}

	var rows []Row
	for {
		p.skipSpace()
		if !p.consume('(') {
			return nil, p.errorf("expected '(' to start a config row")
		}
		var fields [3]field
		for i := range fields {
			f, err := p.field()
			if err != nil {
				return nil, err
			}
			fields[i] = f
			p.skipSpace()
			if i < 2 && !p.consume(',') {
				return nil, p.errorf("expected ',' after field %d of a config row", i+1)
			}
		}
		if !p.consume(')') {
			return nil, p.errorf("expected ')' to end a config row (a row has exactly key, value, description)")
		}
		if fields[0].isExpression || fields[2].isExpression {
			return nil, p.errorf("a config row's key and description must be plain string literals")
		}
		rows = append(rows, Row{
			Key:                 fields[0].text,
			Default:             fields[1].text,
			DefaultIsExpression: fields[1].isExpression,
			Description:         fields[2].text,
		})
		p.skipSpace()
		if p.consume(';') {
			return rows, nil
		}
		if !p.consume(',') {
			return nil, p.errorf("expected ',' or ';' after a config row")
		}
	}
}

// maskSQL returns sql with the text of comments and string literals blanked
// out (line breaks kept, so offsets and line numbers still match). Searching
// the result finds only real SQL: an INSERT in a comment or inside a
// template's text does not count. E'...' strings are read with their backslash
// escapes. Dollar-quoted strings are refused, because seed.sql has none and
// reading them half right could hide an INSERT.
func maskSQL(sql string) (string, error) {
	out := []byte(sql)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	for i := 0; i < len(sql); {
		switch {
		case strings.HasPrefix(sql[i:], "--"):
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = len(sql) - i
			}
			blank(i, i+end)
			i += end
		case strings.HasPrefix(sql[i:], "/*"):
			// PostgreSQL block comments nest.
			depth, j := 0, i
			for j < len(sql) {
				if strings.HasPrefix(sql[j:], "/*") {
					depth++
					j += 2
				} else if strings.HasPrefix(sql[j:], "*/") {
					depth--
					j += 2
					if depth == 0 {
						break
					}
				} else {
					j++
				}
			}
			if depth != 0 {
				return "", fmt.Errorf("seed.sql has an unterminated /* comment")
			}
			blank(i, j)
			i = j
		case sql[i] == '$' && i+1 < len(sql) && (sql[i+1] == '$' || isIdentStart(sql[i+1])):
			return "", fmt.Errorf("seed.sql uses a dollar-quoted string, which the docs generator does not read")
		case sql[i] == '\'':
			end, err := stringEnd(sql, i, isEString(sql, i))
			if err != nil {
				return "", err
			}
			blank(i+1, end)
			i = end + 1
		default:
			i++
		}
	}
	return string(out), nil
}

// isEString reports whether the quote at i opens an E'...' string: it follows a
// lone E, not the end of a longer word.
func isEString(sql string, i int) bool {
	return i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i < 2 || !isIdentChar(sql[i-2]))
}

// stringEnd returns the index of the quote that closes the string literal
// opening at start. A doubled quote is a quote; in an E'...' string a backslash
// escapes the next character.
func stringEnd(sql string, start int, backslashEscapes bool) (int, error) {
	for j := start + 1; j < len(sql); j++ {
		if backslashEscapes && sql[j] == '\\' {
			j++
			continue
		}
		if sql[j] == '\'' {
			if j+1 < len(sql) && sql[j+1] == '\'' {
				j++
				continue
			}
			return j, nil
		}
	}
	return 0, fmt.Errorf("seed.sql has an unterminated string literal")
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// field is one value in a row: a string literal (its text unquoted), or any
// other SQL expression (its source text as written).
type field struct {
	text         string
	isExpression bool
}

type parser struct {
	text string
	pos  int
}

func (p *parser) errorf(format string, args ...any) error {
	line := strings.Count(p.text[:p.pos], "\n") + 1
	return fmt.Errorf("seed.sql line %d: %s", line, fmt.Sprintf(format, args...))
}

// skipSpace steps over white space and -- comments between fields and rows.
func (p *parser) skipSpace() {
	for p.pos < len(p.text) {
		switch {
		case strings.ContainsRune(" \t\n", rune(p.text[p.pos])):
			p.pos++
		case strings.HasPrefix(p.text[p.pos:], "--"):
			end := strings.IndexByte(p.text[p.pos:], '\n')
			if end < 0 {
				p.pos = len(p.text)
				return
			}
			p.pos += end
		default:
			return
		}
	}
}

func (p *parser) consume(c byte) bool {
	if p.pos < len(p.text) && p.text[p.pos] == c {
		p.pos++
		return true
	}
	return false
}

func (p *parser) field() (field, error) {
	p.skipSpace()
	if p.pos < len(p.text) && p.text[p.pos] == '\'' {
		s, err := p.stringLiteral()
		return field{text: s}, err
	}
	return p.expression()
}

// stringLiteral reads a standard SQL string: single quotes, with a doubled
// quote standing for one quote.
func (p *parser) stringLiteral() (string, error) {
	end, err := stringEnd(p.text, p.pos, false)
	if err != nil {
		return "", p.errorf("unterminated string literal")
	}
	s := strings.ReplaceAll(p.text[p.pos+1:end], "''", "'")
	p.pos = end + 1
	return s, nil
}

// expression reads SQL source up to the ',' or ')' that ends the field,
// stepping over nested parentheses and string literals. E'...' strings use
// backslash escapes; no config row needs one, so they are refused anywhere in
// a row rather than decoded half right.
func (p *parser) expression() (field, error) {
	start := p.pos
	depth := 0
	for p.pos < len(p.text) {
		switch p.text[p.pos] {
		case '\'':
			if isEString(p.text, p.pos) {
				return field{}, p.errorf("E'' strings are not supported in config rows; use a plain '' string")
			}
			if _, err := p.stringLiteral(); err != nil {
				return field{}, err
			}
			continue
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return p.finishExpression(start)
			}
			depth--
		case ',':
			if depth == 0 {
				return p.finishExpression(start)
			}
		}
		p.pos++
	}
	return field{}, p.errorf("unterminated expression in a config row")
}

func (p *parser) finishExpression(start int) (field, error) {
	text := strings.TrimSpace(p.text[start:p.pos])
	if text == "" {
		return field{}, p.errorf("empty field in a config row")
	}
	return field{text: text, isExpression: true}, nil
}
