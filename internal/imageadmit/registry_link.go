// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import "strings"

// linkNext is the target of the first link-value of an RFC 8288 Link header whose rel names "next". The parameters'
// quoted strings may hold commas, semicolons and escaped quotes, which do not end a link-value or a parameter.
// Parameters follow the grammar: a token name, then optionally '=' and a token or a quoted string, which is not
// optional once '=' is there; a valueless extension parameter is fine. found is false for a header that names no
// next relation, and malformed is true, apart from that, for one that does not parse: the two are not the same, since a header that cannot be read may hide a next page.
func linkNext(h string) (target string, found, malformed bool) {
	i := 0
	for {
		for i < len(h) && (isLinkSpace(h[i]) || h[i] == ',') {
			i++
		}
		if i >= len(h) {
			return "", false, false
		}
		if h[i] != '<' {
			return "", false, true
		}
		end := strings.IndexByte(h[i:], '>')
		if end < 0 {
			return "", false, true
		}
		target := h[i+1 : i+end]
		i += end + 1
		next, relSeen := false, false
		for {
			i = skipLinkSpace(h, i)
			if i >= len(h) || h[i] == ',' {
				break
			}
			if h[i] != ';' {
				return "", false, true
			}
			name, val, hasValue, after, ok := linkParam(h, i+1)
			if !ok {
				return "", false, true
			}
			i = after
			if name != "rel" || relSeen {
				continue
			}
			relSeen = true
			rels := strings.Fields(val)
			if !hasValue || len(rels) == 0 { // rel names at least one relation type: bare or empty is unreadable
				return "", false, true
			}
			for _, f := range rels {
				if strings.EqualFold(f, "next") {
					next = true
				}
			}
		}
		if !relSeen { // RFC 8288 section 3.3: every link-value carries a rel; one without cannot be told from a hidden next page
			return "", false, true
		}
		if next {
			return target, true, false
		}
	}
}

// linkParam reads one link-param of h starting at i, just past its ';': a token name, then an optional '=' with a
// token or quoted-string value. It returns the lower-cased name, the value, whether an '=' was present, and the
// index after the param; ok is false when the param is malformed.
func linkParam(h string, i int) (name, val string, hasValue bool, after int, ok bool) {
	i = skipLinkSpace(h, i)
	start := i
	for i < len(h) && isTchar(h[i]) {
		i++
	}
	if i == start { // a parameter name is a token: not empty, not '='
		return "", "", false, i, false
	}
	name = strings.ToLower(h[start:i])
	i = skipLinkSpace(h, i)
	if i >= len(h) || h[i] != '=' {
		return name, "", false, i, true
	}
	i = skipLinkSpace(h, i+1)
	if i < len(h) && h[i] == '"' {
		var b strings.Builder
		for i++; i < len(h) && h[i] != '"'; i++ {
			if h[i] == '\\' && i+1 < len(h) {
				i++
			}
			b.WriteByte(h[i])
		}
		if i >= len(h) {
			return "", "", false, i, false
		}
		return name, b.String(), true, i + 1, true
	}
	start = i
	for i < len(h) && isTchar(h[i]) {
		i++
	}
	if i == start { // a value after '=' is a token or a quoted string, and is not optional
		return "", "", false, i, false
	}
	return name, h[start:i], true, i, true
}

func isLinkSpace(c byte) bool { return c == ' ' || c == '\t' }

func skipLinkSpace(h string, i int) int {
	for i < len(h) && isLinkSpace(h[i]) {
		i++
	}
	return i
}

// isTchar is a character of an HTTP token (RFC 9110 section 5.6.2), the grammar of a Link parameter's name and
// of its unquoted value.
func isTchar(c byte) bool {
	switch {
	case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}
