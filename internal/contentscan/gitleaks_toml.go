// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"fmt"
	"strconv"
	"strings"
)

// tomlRule and tomlAllow are the fields of gitleaks.toml that Wardyn reads.
type tomlRule struct {
	id          string
	regex       string
	path        string
	keywords    []string
	entropy     float64
	secretGroup int
	allowlists  []tomlAllow
}

type tomlAllow struct {
	regexes     []string
	stopwords   []string
	paths       []string
	regexTarget string
	condition   string
}

type tomlDoc struct {
	global tomlAllow
	rules  []tomlRule
}

// parseGitleaksTOML reads the subset of TOML that gitleaks' generated rule file uses: the
// [allowlist] table, [[rules]] and [[rules.allowlists]] arrays of tables, and string, number
// and string-array values. Anything else is an error, so a rule file this reader does not
// fully understand stops the build's tests instead of dropping rules. ponytail: a full TOML
// library would pull a new module for one vendored file; swap it in if the file's shape grows.
func parseGitleaksTOML(src string) (tomlDoc, error) {
	p := tomlParser{s: src}
	var doc tomlDoc
	var cur *tomlAllow // the table key=value lines currently fill; nil in the top-level preamble
	for {
		p.skipSpace()
		if p.eof() {
			return doc, nil
		}
		if p.s[p.i] == '[' {
			header := p.line()
			switch strings.TrimSpace(header) {
			case "[allowlist]":
				cur = &doc.global
			case "[[rules]]":
				doc.rules = append(doc.rules, tomlRule{})
				cur = nil
			case "[[rules.allowlists]]":
				if len(doc.rules) == 0 {
					return doc, fmt.Errorf("gitleaks.toml: allowlist before any rule")
				}
				r := &doc.rules[len(doc.rules)-1]
				r.allowlists = append(r.allowlists, tomlAllow{})
				cur = &r.allowlists[len(r.allowlists)-1]
			default:
				return doc, fmt.Errorf("gitleaks.toml: unknown table %q", strings.TrimSpace(header))
			}
			continue
		}
		key := p.key()
		p.skipInline()
		if !p.eat('=') {
			return doc, fmt.Errorf("gitleaks.toml: no '=' after key %q", key)
		}
		p.skipInline()
		val, err := p.value()
		if err != nil {
			return doc, fmt.Errorf("gitleaks.toml: key %q: %w", key, err)
		}
		var rule *tomlRule
		if len(doc.rules) > 0 && cur == nil {
			rule = &doc.rules[len(doc.rules)-1]
		}
		assignTOML(rule, cur, key, val)
	}
}

// assignTOML stores one key into the rule or allowlist it belongs to. Keys outside the set Wardyn
// reads (description, title, minVersion) are ignored; a value of the wrong type leaves the field empty.
func assignTOML(rule *tomlRule, al *tomlAllow, key string, val any) {
	str, _ := val.(string)
	strs, _ := val.([]string)
	num, _ := val.(float64)
	switch {
	case al != nil:
		switch key {
		case "regexes":
			al.regexes = strs
		case "stopwords":
			al.stopwords = strs
		case "paths":
			al.paths = strs
		case "regexTarget":
			al.regexTarget = str
		case "condition":
			al.condition = str
		}
	case rule != nil:
		switch key {
		case "id":
			rule.id = str
		case "regex":
			rule.regex = str
		case "path":
			rule.path = str
		case "keywords":
			rule.keywords = strs
		case "entropy":
			rule.entropy = num
		case "secretGroup":
			rule.secretGroup = int(num)
		}
	}
}

type tomlParser struct {
	s string
	i int
}

func (p *tomlParser) eof() bool { return p.i >= len(p.s) }

func (p *tomlParser) eat(c byte) bool {
	if !p.eof() && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}

// skipSpace skips whitespace, commas and # comments.
func (p *tomlParser) skipSpace() {
	for !p.eof() {
		switch c := p.s[p.i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',':
			p.i++
		case c == '#':
			p.line()
		default:
			return
		}
	}
}

func (p *tomlParser) skipInline() {
	for !p.eof() && (p.s[p.i] == ' ' || p.s[p.i] == '\t') {
		p.i++
	}
}

func (p *tomlParser) line() string {
	start := p.i
	for !p.eof() && p.s[p.i] != '\n' {
		p.i++
	}
	return p.s[start:p.i]
}

func (p *tomlParser) key() string {
	start := p.i
	for !p.eof() && p.s[p.i] != '=' && p.s[p.i] != ' ' && p.s[p.i] != '\t' && p.s[p.i] != '\n' {
		p.i++
	}
	return p.s[start:p.i]
}

func (p *tomlParser) value() (any, error) {
	if p.eof() {
		return nil, fmt.Errorf("value missing")
	}
	switch c := p.s[p.i]; {
	case c == '[':
		p.i++
		out := []string{}
		for {
			p.skipSpace()
			if p.eat(']') {
				return out, nil
			}
			if p.eof() {
				return nil, fmt.Errorf("unterminated array")
			}
			s, err := p.str()
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
	case c == '"' || c == '\'':
		return p.str()
	default:
		start := p.i
		for !p.eof() && p.s[p.i] != '\n' && p.s[p.i] != ' ' && p.s[p.i] != '#' {
			p.i++
		}
		return strconv.ParseFloat(strings.TrimSpace(p.s[start:p.i]), 64)
	}
}

// str reads a literal ('...' or ”'...”') or basic ("...") string.
func (p *tomlParser) str() (string, error) {
	q := p.s[p.i]
	if q != '"' && q != '\'' {
		return "", fmt.Errorf("expected a string at offset %d", p.i)
	}
	if rest := p.s[p.i:]; strings.HasPrefix(rest, strings.Repeat(string(q), 3)) {
		if q == '"' {
			return "", fmt.Errorf("multi-line basic strings are not supported")
		}
		end := strings.Index(rest[3:], "'''")
		if end < 0 {
			return "", fmt.Errorf("unterminated ''' string")
		}
		p.i += 3 + end + 3
		return rest[3 : 3+end], nil
	}
	p.i++
	if q == '\'' {
		end := strings.IndexByte(p.s[p.i:], '\'')
		if end < 0 {
			return "", fmt.Errorf("unterminated ' string")
		}
		s := p.s[p.i : p.i+end]
		p.i += end + 1
		return s, nil
	}
	start := p.i
	for !p.eof() && p.s[p.i] != '"' {
		if p.s[p.i] == '\\' {
			p.i++
		}
		p.i++
	}
	if p.eof() {
		return "", fmt.Errorf("unterminated string")
	}
	raw := p.s[start:p.i]
	p.i++
	return strconv.Unquote(`"` + raw + `"`)
}
