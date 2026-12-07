// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// auditNUL is the character neither Postgres text nor jsonb can hold (22021, 22P05); auditNULReplacement
// is what takes its place in a stored audit row.
const (
	auditNUL            = "\x00"
	auditNULReplacement = "�"
)

// auditNULEscape is how a NUL sits in JSON text. A literal backslash then "u0000" is written `\\u0000` and
// contains it too, which is why a match only decides whether to decode, never whether to change.
var auditNULEscape = []byte(`\u0000`)

// SanitizeAuditEvent makes ev storable: a NUL in its target, actor or source IP, or in any string value or
// member name of its data, becomes U+FFFD, and the row says it was done in data.sanitized, a list of where.
// It changes ev in place, so the sinks send what the store holds. Every append path calls it before it marshals
// data, so the hashed bytes are the stored bytes. A row with no NUL is left byte for byte as it was, and
// applying it again to a row it already changed changes nothing.
//
// A member name that collides with another once its NUL is replaced keeps the replaced name with a suffix
// ("name�#2", "#3", ...), so no field is lost. The list goes under "sanitized", or, when the row already
// has a member of that name, under the first free of "_sanitized", "__sanitized", ... .
//
// Two limits. Data that is not exactly one valid JSON value is kept as it came, so the insert's own validation
// error stands. Data that is valid but not a JSON object (an array or a bare string; nothing in this tree writes
// one) has its NULs replaced and carries no list, and no envelope is put around it, since that would change the
// shape its readers expect; a NUL in the target, actor or source IP of such a row is replaced and goes unlisted.
func SanitizeAuditEvent(ev *types.AuditEvent) {
	var paths []string
	fix := func(name string, s *string) {
		if strings.Contains(*s, auditNUL) {
			*s = strings.ReplaceAll(*s, auditNUL, auditNULReplacement)
			paths = append(paths, name)
		}
	}
	fix("target", &ev.Target)
	fix("actor", &ev.Actor)
	fix("source_ip", &ev.SourceIP)

	if bytes.Contains(ev.Data, auditNULEscape) {
		if data, dataPaths, ok := sanitizeAuditData(ev.Data); ok {
			ev.Data = data
			paths = append(paths, dataPaths...)
		}
	}
	if len(paths) == 0 {
		return
	}
	ev.Data = markSanitized(ev.Data, paths)
}

// sanitizeAuditData replaces NULs in every string value and member name of data. ok is false when data
// is not exactly one valid JSON value (the marshal that follows then reports it, as it always did) or holds no
// NUL after all, the `\\u0000` case. Numbers are kept as written.
func sanitizeAuditData(data json.RawMessage) (out json.RawMessage, paths []string, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, nil, false
	}
	if _, err := dec.Token(); err != io.EOF { // trailing bytes: not one value, so the original bytes stand
		return nil, nil, false
	}
	var changed bool
	v = cleanJSON(v, "data", &paths, &changed)
	if !changed {
		return nil, nil, false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, nil, false
	}
	return b, paths, true
}

// cleanJSON returns v with its NULs replaced, naming each place it changed in paths as a JSON pointer under
// at ("data/path", "data/items/0").
func cleanJSON(v any, at string, paths *[]string, changed *bool) any {
	switch x := v.(type) {
	case string:
		if strings.Contains(x, auditNUL) {
			*changed = true
			*paths = append(*paths, at)
			return strings.ReplaceAll(x, auditNUL, auditNULReplacement)
		}
	case []any:
		for i := range x {
			x[i] = cleanJSON(x[i], at+"/"+strconv.Itoa(i), paths, changed)
		}
	case map[string]any:
		return cleanObject(x, at, paths, changed)
	}
	return v
}

// cleanObject renames the members whose names hold a NUL, in sorted order of their original names so a
// collision resolves the same way every time, and cleans every value. A name nothing needs to change keeps
// its name, so a renamed one never takes it.
func cleanObject(m map[string]any, at string, paths *[]string, changed *bool) map[string]any {
	taken := make(map[string]bool, len(m))
	var bad []string
	for k := range m {
		if strings.Contains(k, auditNUL) {
			bad = append(bad, k)
		} else {
			taken[k] = true
		}
	}
	sort.Strings(bad)
	out := make(map[string]any, len(m))
	for k, v := range m {
		if taken[k] {
			out[k] = v
		}
	}
	for _, k := range bad {
		base := strings.ReplaceAll(k, auditNUL, auditNULReplacement)
		name := base
		for n := 2; taken[name]; n++ {
			name = base + "#" + strconv.Itoa(n)
		}
		taken[name] = true
		out[name] = m[k]
		*changed = true
		*paths = append(*paths, at+"/"+escapePointer(name))
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out[k] = cleanJSON(out[k], at+"/"+escapePointer(k), paths, changed)
	}
	return out
}

// escapePointer writes a member name as one JSON pointer segment (RFC 6901).
func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// markSanitized adds the list of where a row was changed to data, which is nil, JSON null or an object.
// Any other data is returned as it is.
func markSanitized(data json.RawMessage, paths []string) json.RawMessage {
	var m map[string]json.RawMessage
	trimmed := bytes.TrimSpace(data)
	switch {
	case len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")):
		m = map[string]json.RawMessage{}
	default:
		if json.Unmarshal(data, &m) != nil || m == nil {
			return data
		}
	}
	name := "sanitized"
	for {
		if _, taken := m[name]; !taken {
			break
		}
		name = "_" + name
	}
	list, err := json.Marshal(paths)
	if err != nil {
		return data
	}
	m[name] = list
	out, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return out
}
