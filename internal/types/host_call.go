// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
)

// The call key of one host rule hold a person decides.
//
// A host rule with effect hold makes the proxy hold a request to that host,
// method and path until a person decides. The approval names the host, the
// method and the path in normal form (NormalizeRequestPath), never the query or
// the body: a yes covers every request with that host, method and path for the
// rest of the run in that proxy, and a no refuses them all. A person may instead
// answer once, for the one held request, when the proxy that raised it says it
// can keep to that (AcceptsOnce). The proxy that raises the approval and the
// control plane that checks it compute the key here, so they cannot disagree.

// HostCallScope is the requested_scope of a tool_call approval for one host
// rule hold. It is known structurally by call_sha256 together with host
// (IsHostCallScope), with no grant, and only the proxy writes it.
type HostCallScope struct {
	// Host is the request's host, lowercase and without a port.
	Host string `json:"host"`
	// Method is the request's method, uppercase.
	Method string `json:"method"`
	// Path is the request's path in normal form, without its query.
	Path       string `json:"path"`
	CallSHA256 string `json:"call_sha256"`
	// HoldSeconds is how long the proxy holds the open request for the answer.
	HoldSeconds int `json:"hold_seconds,omitempty"`
	// AcceptsOnce is written by the control plane alone, never in a raise's requested_scope: the proxy
	// that raised the approval said it spends a "once" answer on the one held request, so a person may
	// answer once. A proxy from before it reads every yes as one for the run, so its rows never carry it.
	AcceptsOnce bool `json:"accepts_once,omitempty"`
	// Exact is present on an approve_each hold only: the hashes and origin of the one request a person
	// decides. It is absent on an ordinary hold, whose meaning is unchanged.
	Exact *HostExactCall `json:"exact,omitempty"`
}

// MaxHostExactBytes is the most a body, and a query, may hold for an exact hold: 1 MiB.
const MaxHostExactBytes = 1 << 20

// The shapes of the two header values an exact hold shows as text; the full raw Content-Type is bound by its hash.
var (
	// HostExactMediaTypePattern matches a lowercased type/subtype.
	HostExactMediaTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]{0,63}/[a-z0-9][a-z0-9!#$&^_.+-]{0,63}$`)
	// HostExactEncodingPattern matches a raw Content-Encoding value; it is also at most 64 bytes.
	HostExactEncodingPattern = regexp.MustCompile(`^[a-z0-9-]+(, ?[a-z0-9-]+)*$`)
)

// HostExactCall is what an approve_each approval binds besides the host, method and path: the origin, the
// proxy that raised it, and the hashes and lengths of the query, the Content-Type, the Content-Encoding and the
// body. Every key is always written, none omitted.
type HostExactCall struct {
	// Scheme is the outgoing URL's scheme, lowercase: http or https.
	Scheme string `json:"scheme"`
	// Port is the effective port: the explicit one, else 443 for https and 80 for http.
	Port int `json:"port"`
	// Instance is 32 lowercase hex, random per proxy at construction.
	Instance          string `json:"instance"`
	QuerySHA256       string `json:"query_sha256"`
	QueryBytes        int    `json:"query_bytes"`
	MediaType         string `json:"media_type"`
	ContentTypeSHA256 string `json:"content_type_sha256"`
	ContentTypeBytes  int    `json:"content_type_bytes"`
	ContentEncoding   string `json:"content_encoding"`
	BodySHA256        string `json:"body_sha256"`
	BodyBytes         int    `json:"body_bytes"`
}

// HostExactKey is the identity of one exact request: the hex SHA-256 of the exact-key tag, the host, the method,
// the path and the eleven values of e in field order (numbers in decimal), each length-prefixed as HostCallKey.
func HostExactKey(host, method, path string, e HostExactCall) string {
	h := sha256.New()
	for _, part := range []string{"wardyn.host-call.exact.v1", host, method, path,
		e.Scheme, strconv.Itoa(e.Port), e.Instance, e.QuerySHA256, strconv.Itoa(e.QueryBytes), e.MediaType,
		e.ContentTypeSHA256, strconv.Itoa(e.ContentTypeBytes), e.ContentEncoding, e.BodySHA256, strconv.Itoa(e.BodyBytes)} {
		fmt.Fprintf(h, "%d:", len(part))
		h.Write([]byte(part))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// emptySHA256 is the hash of no bytes, which an absent value and an empty one share.
var emptySHA256 = func() string { sum := sha256.Sum256(nil); return hex.EncodeToString(sum[:]) }()

var hexRE = regexp.MustCompile(`^[0-9a-f]+$`)

// validHexN reports whether s is exactly n lowercase hex digits.
func validHexN(s string, n int) bool { return len(s) == n && hexRE.MatchString(s) }

// validate refuses an exact scope a proxy could not have raised.
func (e HostExactCall) validate() error {
	if e.Scheme != "http" && e.Scheme != "https" {
		return fmt.Errorf("exact.scheme: %q is neither http nor https", e.Scheme)
	}
	if e.Port < 1 || e.Port > 65535 {
		return fmt.Errorf("exact.port: %d is not in 1..65535", e.Port)
	}
	if !validHexN(e.Instance, 32) {
		return fmt.Errorf("exact.instance: want 32 lowercase hex digits")
	}
	for _, h := range []struct {
		name, sum string
		n         int
	}{
		{"query", e.QuerySHA256, e.QueryBytes},
		{"content_type", e.ContentTypeSHA256, e.ContentTypeBytes},
		{"body", e.BodySHA256, e.BodyBytes},
	} {
		if !validHexN(h.sum, 64) {
			return fmt.Errorf("exact.%s_sha256: want 64 lowercase hex digits", h.name)
		}
		if h.n < 0 || h.n > MaxHostExactBytes {
			return fmt.Errorf("exact.%s_bytes: %d is not in 0..%d", h.name, h.n, MaxHostExactBytes)
		}
		if h.n == 0 && h.sum != emptySHA256 {
			return fmt.Errorf("exact.%s_sha256: no bytes hash to the empty sum", h.name)
		}
	}
	if e.MediaType != "" && !HostExactMediaTypePattern.MatchString(e.MediaType) {
		return fmt.Errorf("exact.media_type: %q is not a lowercase type/subtype", e.MediaType)
	}
	if (e.ContentTypeBytes == 0) != (e.MediaType == "") {
		return fmt.Errorf("exact.content_type_bytes: %d with media_type %q (a Content-Type is present exactly when it has a media type)", e.ContentTypeBytes, e.MediaType)
	}
	if e.ContentEncoding != "" && (len(e.ContentEncoding) > 64 || !HostExactEncodingPattern.MatchString(e.ContentEncoding)) {
		return fmt.Errorf("exact.content_encoding: %q is not a Content-Encoding list", e.ContentEncoding)
	}
	return nil
}

// HostCallKey is the identity of one held host, method and path: the hex
// SHA-256 of the three, each length-prefixed.
func HostCallKey(host, method, path string) string {
	h := sha256.New()
	for _, part := range []string{"wardyn.host-call.v1", host, method, path} {
		fmt.Fprintf(h, "%d:", len(part))
		h.Write([]byte(part))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Validate refuses a scope a host rule could not have held: a host, method or
// path not written the way a rule names them (lowercase host with no port, an
// uppercase method token, a path in normal form), or a negative hold.
func (s HostCallScope) Validate() error {
	if err := validHostRule(HostRule{Host: s.Host, Methods: []string{s.Method}, Paths: []string{s.Path}, Effect: HostRuleAllow}); err != nil {
		return err
	}
	if s.HoldSeconds < 0 {
		return fmt.Errorf("hold_seconds: %d is negative", s.HoldSeconds)
	}
	if s.Exact != nil {
		return s.Exact.validate()
	}
	return nil
}

// ComputeKey recomputes the key from the scope's own fields, so what a person
// sees is what was hashed.
func (s HostCallScope) ComputeKey() string {
	if s.Exact != nil {
		return HostExactKey(s.Host, s.Method, s.Path, *s.Exact)
	}
	return HostCallKey(s.Host, s.Method, s.Path)
}

// IsHostCallScope reports whether raw is a host call scope: an object with a
// non-empty call_sha256 and a host key, and no cluster key (IsKubeCallScope).
func IsHostCallScope(raw json.RawMessage) bool {
	var s struct {
		CallSHA256 string          `json:"call_sha256"`
		Host       json.RawMessage `json:"host"`
	}
	return json.Unmarshal(raw, &s) == nil && s.CallSHA256 != "" && len(s.Host) > 0 && !IsKubeCallScope(raw)
}
