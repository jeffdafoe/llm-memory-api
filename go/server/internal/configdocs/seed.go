// Package configdocs builds docs/configuration.md, the reference page for the
// config table, from the config rows in migrations/seed.sql. seed.sql is the
// one place every config key is written down with its default and its
// description, so the page is generated from it and cannot drift. The tests
// in this package check that the committed page is current and that every
// key the server reads has a seed row with a description.
package configdocs

import (
	"fmt"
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

// configInsert starts the one multi-row INSERT that holds every config key.
const configInsert = "INSERT INTO config (key, value, description) VALUES"

// ParseSeed returns the config rows of seed.sql in the order they are
// written. It reads only the INSERT INTO config statement, and it fails on
// anything in that statement it does not understand rather than guess.
func ParseSeed(sql string) ([]Row, error) {
	sql = strings.ReplaceAll(sql, "\r\n", "\n")
	start := strings.Index(sql, configInsert)
	if start < 0 {
		return nil, fmt.Errorf("seed.sql has no %q statement", configInsert)
	}
	if strings.Contains(sql[start+len(configInsert):], configInsert) {
		return nil, fmt.Errorf("seed.sql has more than one %q statement", configInsert)
	}
	p := &parser{text: sql, pos: start + len(configInsert)}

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

func (p *parser) skipSpace() {
	for p.pos < len(p.text) && strings.ContainsRune(" \t\n", rune(p.text[p.pos])) {
		p.pos++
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
	// E'...' strings use backslash escapes; none of the config rows needs
	// one, so refuse them instead of decoding them half right.
	if strings.HasPrefix(p.text[p.pos:], "E'") || strings.HasPrefix(p.text[p.pos:], "e'") {
		return field{}, p.errorf("E'' strings are not supported in config rows; use a plain '' string")
	}
	return p.expression()
}

// stringLiteral reads a standard SQL string: single quotes, with a doubled
// quote standing for one quote.
func (p *parser) stringLiteral() (string, error) {
	p.pos++ // opening quote
	var b strings.Builder
	for p.pos < len(p.text) {
		c := p.text[p.pos]
		p.pos++
		if c != '\'' {
			b.WriteByte(c)
			continue
		}
		if p.pos < len(p.text) && p.text[p.pos] == '\'' {
			b.WriteByte('\'')
			p.pos++
			continue
		}
		return b.String(), nil
	}
	return "", p.errorf("unterminated string literal")
}

// expression reads SQL source up to the ',' or ')' that ends the field,
// stepping over nested parentheses and string literals.
func (p *parser) expression() (field, error) {
	start := p.pos
	depth := 0
	for p.pos < len(p.text) {
		switch p.text[p.pos] {
		case '\'':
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
