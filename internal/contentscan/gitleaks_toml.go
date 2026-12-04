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
	seen := map[string]bool{}
	for {
		p.skipSpace()
		if p.eof() {
			return doc, nil
		}
		if p.s[p.i] == '[' {
			header := p.line()
			seen = map[string]bool{}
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
		if seen[key] {
			return doc, fmt.Errorf("gitleaks.toml: key %q is set twice in one table", key)
		}
		seen[key] = true
		var rule *tomlRule
		if len(doc.rules) > 0 && cur == nil {
			rule = &doc.rules[len(doc.rules)-1]
		}
		if err := assignTOML(rule, cur, key, val); err != nil {
			return doc, fmt.Errorf("gitleaks.toml: %w", err)
		}
	}
}

// ignoredTOMLKeys are the keys the importer reads and discards on purpose. Each is documentation or
// metadata that cannot change what a rule matches or excuses; every other key a table does not
// support is an error, so an upgrade that adds a predicate (a required rule, a commit allowlist, a
// skip flag) stops the importer instead of being dropped.
var ignoredTOMLKeys = map[string]bool{"description": true, "title": true, "minVersion": true, "tags": true}

// tomlKind is the value type a supported key must have.
type tomlKind int

const (
	kindString tomlKind = iota
	kindStrings
	kindNumber
	kindInt
)

func (k tomlKind) String() string {
	return [...]string{"a string", "an array of strings", "a number", "a whole number"}[k]
}

// tomlRuleKeys, tomlAllowKeys and tomlPreambleKeys are every key the importer acts on, with the
// type it requires.
var (
	tomlRuleKeys = map[string]tomlKind{"id": kindString, "regex": kindString, "path": kindString,
		"keywords": kindStrings, "entropy": kindNumber, "secretGroup": kindInt}
	tomlAllowKeys = map[string]tomlKind{"regexes": kindStrings, "stopwords": kindStrings, "paths": kindStrings,
		"regexTarget": kindString, "condition": kindString}
	tomlPreambleKeys = map[string]tomlKind{}
)

// checkTOMLType reports a value whose type is not the one the key supports.
func checkTOMLType(key string, kind tomlKind, val any) error {
	ok := false
	switch kind {
	case kindString:
		_, ok = val.(string)
	case kindStrings:
		_, ok = val.([]string)
	case kindNumber:
		_, ok = val.(float64)
	case kindInt:
		f, isNum := val.(float64)
		ok = isNum && f == float64(int(f)) && f >= 0
	}
	if !ok {
		return fmt.Errorf("key %q must be %s, got %T", key, kind, val)
	}
	return nil
}

// assignTOML stores one key into the rule or allowlist it belongs to. A key in ignoredTOMLKeys is
// dropped; a key the table does not support, a value of the wrong type and an unknown regexTarget
// or condition are errors.
func assignTOML(rule *tomlRule, al *tomlAllow, key string, val any) error {
	if ignoredTOMLKeys[key] {
		return nil
	}
	keys := tomlPreambleKeys
	switch {
	case al != nil:
		keys = tomlAllowKeys
	case rule != nil:
		keys = tomlRuleKeys
	}
	kind, ok := keys[key]
	if !ok {
		return fmt.Errorf("unsupported key %q: the importer does not evaluate it", key)
	}
	if err := checkTOMLType(key, kind, val); err != nil {
		return err
	}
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
			if str != "match" && str != "line" && str != "secret" {
				return fmt.Errorf("unsupported regexTarget %q", str)
			}
			al.regexTarget = str
		case "condition":
			if up := strings.ToUpper(str); up != "AND" && up != "OR" {
				return fmt.Errorf("unsupported condition %q", str)
			}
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
			if num < 0 {
				return fmt.Errorf("negative entropy %v", num)
			}
			rule.entropy = num
		case "secretGroup":
			rule.secretGroup = int(num)
		}
	}
	return nil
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
