// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RedactConfig is one sink's export redaction: each entry is a field class or a selector (redactClasses,
// parseSelector). Drop removes the value; Hash replaces it with HMAC-SHA256 under the site's redact_key.
type RedactConfig struct {
	Drop []string `json:"drop,omitempty"`
	Hash []string `json:"hash,omitempty"`
}

// RedactKey is the site key every sink's hash rules use.
type RedactKey struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

const (
	colActor    = "actor"
	colTarget   = "target"
	colSourceIP = "source_ip"

	// redactedFieldsKey is the data key that lists what a redaction changed, the same key and meaning as
	// the API's projected rows (auditRedactedFieldsKey in internal/api).
	redactedFieldsKey = "redacted_fields"

	redactMinSecret  = 32
	redactMaxDepth   = 8
	redactDigestSize = 12
)

var (
	redactKeyID    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	redactSelector = regexp.MustCompile(`^[a-z0-9_]+$`)
	// redactProtected are the fields a collector deduplicates and verifies on.
	redactProtected = []string{"id", "time", "run_id", "actor_type", "action", "outcome", "prev_hash", "row_hash", "seq"}
	redactColumns   = []string{colActor, colTarget, colSourceIP}
)

// ruleSet is one side (drop or hash) of a sink's rules, resolved from its entries.
type ruleSet struct {
	classes []string
	columns []string
	paths   [][]string
}

// redactor applies one sink's rules to a copy of an event. A nil redactor changes nothing.
type redactor struct {
	cfg        RedactConfig // each list sorted: the canonical form the digest covers
	keyID      string
	key        []byte
	drop, hash ruleSet
	digest     string
}

// newRedactor validates cfg against the site key (nil when none) and resolves it. Errors never echo the secret.
func newRedactor(cfg RedactConfig, key *RedactKey) (*redactor, error) {
	if len(cfg.Drop) == 0 && len(cfg.Hash) == 0 {
		return nil, errors.New("redact: empty")
	}
	if len(cfg.Hash) > 0 && key == nil {
		return nil, errors.New("redact: hash needs redact_key at the top level of the sinks config")
	}
	r := &redactor{cfg: RedactConfig{Drop: slices.Sorted(slices.Values(cfg.Drop)), Hash: slices.Sorted(slices.Values(cfg.Hash))}}
	for _, side := range []struct {
		entries []string
		set     *ruleSet
	}{{cfg.Drop, &r.drop}, {cfg.Hash, &r.hash}} {
		for i, e := range side.entries {
			if slices.Contains(side.entries[:i], e) {
				return nil, fmt.Errorf("redact: %q is listed twice", e)
			}
			if err := side.set.add(e); err != nil {
				return nil, err
			}
		}
	}
	if key != nil {
		r.keyID, r.key = key.ID, []byte(key.Secret)
	}
	canon, _ := json.Marshal(struct {
		RedactConfig
		KeyID string `json:"key_id,omitempty"`
	}{r.cfg, r.keyID})
	sum := sha256.Sum256(canon)
	r.digest = hex.EncodeToString(sum[:])[:redactDigestSize]
	return r, nil
}

// add resolves one entry: a field class, a column, or a data selector.
func (s *ruleSet) add(e string) error {
	switch {
	case redactClasses[e].isClass():
		s.classes = append(s.classes, e)
	case slices.Contains(redactColumns, e):
		s.columns = append(s.columns, e)
	case slices.Contains(redactProtected, e):
		return fmt.Errorf("redact: %q cannot be redacted: id, time, run_id, actor_type, action, outcome, prev_hash, row_hash and seq are what a collector deduplicates and verifies on", e)
	case e == "data":
		return errors.New(`redact: "data" names the whole payload; name its keys (data.<key>) or a class`)
	default:
		keys := strings.Split(strings.TrimPrefix(e, "data."), ".")
		if !strings.HasPrefix(e, "data.") || len(keys) > redactMaxDepth || slices.ContainsFunc(keys, func(k string) bool { return !redactSelector.MatchString(k) }) {
			return fmt.Errorf("redact: %q is not a field class or selector; want path, requester, tool_arguments, hostname, client_address, actor, target, source_ip or data.<key>[.<key>...]", e)
		}
		s.paths = append(s.paths, keys)
	}
	return nil
}

func (c fieldClass) isClass() bool { return c.exact != nil }

func (s *ruleSet) hitsColumn(ev types.AuditEvent, col string) bool {
	if slices.Contains(s.columns, col) {
		return true
	}
	return slices.ContainsFunc(s.classes, func(c string) bool {
		f := redactClasses[c].column
		return f != nil && f(ev, col)
	})
}

// hitsKey reports whether key k, under the parent path, is named by a selector or a class.
func (s *ruleSet) hitsKey(action string, parent []string, k string) bool {
	for _, p := range s.paths {
		if len(p) == len(parent)+1 && p[len(parent)] == k && slices.Equal(p[:len(parent)], parent) {
			return true
		}
	}
	return slices.ContainsFunc(s.classes, func(c string) bool { return keyInClass(redactClasses[c], action, k) })
}

// apply returns ev with the sink's rules applied, and whether anything changed. It works on a copy: ev's Data
// is never written, because Fanout hands one event to every child at once.
func (r *redactor) apply(ev types.AuditEvent) (types.AuditEvent, bool) {
	if r == nil {
		return ev, false
	}
	changed := map[string]bool{}
	ev.Actor = r.column(ev, colActor, ev.Actor, changed)
	ev.Target = r.column(ev, colTarget, ev.Target, changed)
	ev.SourceIP = r.column(ev, colSourceIP, ev.SourceIP, changed)
	obj, err := decodeData(ev.Data)
	switch {
	case err != nil:
		// A payload that is not an object cannot be searched, so it is withheld whole.
		obj = map[string]any{}
		changed["data"] = true
	case obj != nil:
		r.walk(ev.Action, obj, nil, changed)
	}
	if len(changed) == 0 {
		return ev, false
	}
	if obj == nil {
		obj = map[string]any{}
	}
	r.mark(obj, changed)
	ev.Data, _ = encodeJSON(obj)
	return ev, true
}

// column redacts one column value; changed gets col when the value moved.
func (r *redactor) column(ev types.AuditEvent, col, v string, changed map[string]bool) string {
	if v == "" {
		return v
	}
	switch {
	case r.drop.hitsColumn(ev, col):
		changed[col] = true
		return ""
	case r.hash.hitsColumn(ev, col):
		changed[col] = true
		return r.digestOf(v)
	}
	return v
}

// decodeData decodes raw into a fresh object tree (numbers kept as their text): nil for no data, an error for
// anything that is not one JSON object.
func decodeData(raw json.RawMessage) (map[string]any, error) {
	if t := bytes.TrimSpace(raw); len(t) == 0 || string(t) == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, errors.New("data is not one JSON object")
	}
	// dec.More is not an end check: a stray closing delimiter reads as no next value. Only EOF is the end.
	var rest json.RawMessage
	if err := dec.Decode(&rest); err != io.EOF {
		return nil, errors.New("data is not one JSON object")
	}
	return obj, nil
}

// walk redacts the objects under v in place (v is the caller's own decoded tree). A key matches at any depth
// through objects and arrays; path holds the object keys above v, for selectors. Drop wins over hash.
func (r *redactor) walk(action string, v any, path []string, changed map[string]bool) {
	switch t := v.(type) {
	case []any:
		for _, e := range t {
			r.walk(action, e, path, changed)
		}
	case map[string]any:
		for k, val := range t {
			here := append(path[:len(path):len(path)], k)
			switch {
			case r.drop.hitsKey(action, path, k):
				delete(t, k)
				changed["data."+strings.Join(here, ".")] = true
			case r.hash.hitsKey(action, path, k):
				if nv, ok := r.hashValue(val); ok {
					t[k] = nv
					changed["data."+strings.Join(here, ".")] = true
				}
			default:
				r.walk(action, val, here, changed)
			}
		}
	}
}

// hashValue replaces a value by its digest: a string by its decoded text, a number or boolean by its JSON
// text, an array of strings element by element, any other array or object by its compact JSON. null, "" and
// an empty array stay as they are.
func (r *redactor) hashValue(v any) (any, bool) {
	switch t := v.(type) {
	case nil:
		return v, false
	case string:
		if t == "" {
			return v, false
		}
		return r.digestOf(t), true
	case json.Number:
		return r.digestOf(t.String()), true
	case bool:
		return r.digestOf(fmt.Sprint(t)), true
	case []any:
		if len(t) == 0 {
			return v, false
		}
		out := make([]any, len(t))
		for i, e := range t {
			s, ok := e.(string)
			if !ok {
				return r.digestOf(compactJSON(v)), true
			}
			out[i] = s
			if s != "" {
				out[i] = r.digestOf(s)
			}
		}
		return out, true
	}
	return r.digestOf(compactJSON(v)), true
}

func (r *redactor) digestOf(s string) string {
	m := hmac.New(sha256.New, r.key)
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil))
}

// mark sets obj's redacted_fields to the sorted concrete paths changed, unioned with an array of strings the
// row already carried.
func (r *redactor) mark(obj map[string]any, changed map[string]bool) {
	if prev, ok := obj[redactedFieldsKey].([]any); ok {
		for _, p := range prev {
			if s, ok := p.(string); ok {
				changed[s] = true
			}
		}
	}
	obj[redactedFieldsKey] = slices.Sorted(maps.Keys(changed))
}

// compactJSON is the JSON text a non-string value is hashed as.
func compactJSON(v any) string {
	b, _ := encodeJSON(v)
	return string(b)
}

// encodeJSON marshals v without HTML escaping, so a digest does not depend on < > & escapes.
func encodeJSON(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// SinkRedaction is one configured audit sink's export rules as the boot row and the config gauge report them.
// Digest is "none" when the sink has no redact block.
type SinkRedaction struct {
	Drop   []string `json:"drop"`
	Hash   []string `json:"hash"`
	Digest string   `json:"digest"`
}

// Redactions returns the redaction of each audit sink cfgJSON configures, by sink name ("syslog", "webhook",
// "file", "otlp"), and the redact_key id ("" without a key). The secret is never returned.
func Redactions(cfgJSON []byte) (map[string]SinkRedaction, string, error) {
	cfg, err := decodeConfig(cfgJSON)
	if err != nil {
		return nil, "", configErr("sinks.Redactions", err)
	}
	out := map[string]SinkRedaction{}
	for name, r := range cfg.sinkRedactors() {
		out[name] = SinkRedaction{Drop: []string{}, Hash: []string{}, Digest: "none"}
		if r != nil {
			out[name] = SinkRedaction{Drop: append([]string{}, r.cfg.Drop...), Hash: append([]string{}, r.cfg.Hash...), Digest: r.digest}
		}
	}
	keyID := ""
	if cfg.RedactKey != nil {
		keyID = cfg.RedactKey.ID
	}
	return out, keyID, nil
}
