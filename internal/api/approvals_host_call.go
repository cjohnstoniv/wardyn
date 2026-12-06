// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// isHostCallRow reports whether ap asks a person to decide one host rule hold: a host, method and path a
// host rule with effect hold names (types.HostCallScope). It is a tool_call known STRUCTURALLY by
// call_sha256 and host, with no grant id. Only the proxy writes one, and the raise checked its key
// (refuseBadHostCallScope). It is never an MCP call row (types.IsMCPCallScope excludes it), and
// approval.TallyKey's host arm restates it.
//
// Who decides one: as for a kubectl write, the run's owner or a security operator, once;
// WARDYN_EGRESS_SECOND_HUMAN or WARDYN_CAPABILITY_SECOND_HUMAN makes it four-eyes (secondHumanGate), a unit's egress_domain deciders rule governs it,
// and an approval rule never decides one.
func isHostCallRow(ap types.ApprovalRequest) bool {
	return ap.Kind == types.ApprovalToolCall && (ap.GrantID == nil || *ap.GrantID == uuid.Nil) &&
		types.IsHostCallScope(ap.RequestedScope)
}

// hostCallScopeKeys are the keys of types.HostCallScope a raise may write. Each must appear at most once,
// spelled exactly so, and no other key may appear: accepts_once is the control plane's to write
// (hostCallAcceptingOnce), from the raise's own field beside requested_scope.
var hostCallScopeKeys = []string{"host", "method", "path", "call_sha256", "hold_seconds", "exact"}

// hostExactKeys are the eleven keys of types.HostExactCall: an exact hold writes every one, none omitted.
var hostExactKeys = []string{"scheme", "port", "instance", "query_sha256", "query_bytes", "media_type",
	"content_type_sha256", "content_type_bytes", "content_encoding", "body_sha256", "body_bytes"}

// hostExactKeysExact reports whether raw is an object whose keys are exactly hostExactKeys, each spelled
// so and named once.
func hostExactKeysExact(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		k, isKey := tok.(string)
		if err != nil || !isKey || seen[k] || !slices.Contains(hostExactKeys, k) {
			return false
		}
		seen[k] = true
		// A null would decode to 0 or "" without error, so no member may be one.
		var val json.RawMessage
		if dec.Decode(&val) != nil || bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			return false
		}
	}
	return len(seen) == len(hostExactKeys)
}

// hostCallKeysPresent reports whether scope is an object with a top-level key that folds to host, one
// that folds to call_sha256 and one that folds to method or path, read from the keys alone, as
// kubeCallKeyPresent reads its own: they pick the strict host call path. A host alone is an egress_domain
// scope, and passes on; a host and a hash with neither method nor path goes to
// the MCP call check, whose exact-key walk refuses the stray host (mcpCallScopeKeysExact). A host with an
// exact key also picks it, hash or not, so an approve_each raise missing its digest is refused and audited,
// not stored as an ordinary row.
func hostCallKeysPresent(scope json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(scope))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	var host, hash, call, exact bool
	for dec.More() {
		tok, err := dec.Token()
		k, isKey := tok.(string)
		if err != nil || !isKey {
			return false
		}
		host = host || strings.EqualFold(k, "host")
		hash = hash || strings.EqualFold(k, "call_sha256")
		call = call || strings.EqualFold(k, "method") || strings.EqualFold(k, "path")
		exact = exact || strings.EqualFold(k, "exact")
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return false
		}
	}
	return host && ((hash && call) || exact)
}

// hostCallScopeKeysExact reports whether scope's top-level keys are each one of hostCallScopeKeys,
// spelled exactly so and named at most once; an exact key's value must itself carry exactly the eleven
// hostExactKeys.
func hostCallScopeKeysExact(scope json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(scope))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		k, isKey := tok.(string)
		if err != nil || !isKey || seen[k] || !slices.Contains(hostCallScopeKeys, k) {
			return false
		}
		seen[k] = true
		var val json.RawMessage
		if dec.Decode(&val) != nil || (k == "exact" && !hostExactKeysExact(val)) {
			return false
		}
	}
	return true
}

// refuseBadHostCallScope accepts a host rule hold's scope only on a tool_call raise, with exactly its own
// keys, written the way a host rule names them (types.HostCallScope.Validate) and whose call_sha256 is the
// key the control plane recomputes from those fields. Anything else is a 400 with an auth.fail row: only a
// misbehaving proxy writes one. An accepted scope comes back re-marshalled from its typed form.
func (s *Server) refuseBadHostCallScope(w http.ResponseWriter, r *http.Request, kind types.ApprovalKind, scope json.RawMessage) (json.RawMessage, bool) {
	var sc types.HostCallScope
	dec := json.NewDecoder(bytes.NewReader(scope))
	dec.DisallowUnknownFields()
	if kind == types.ApprovalToolCall && len(scope) <= maxSidecarBody && hostCallScopeKeysExact(scope) && dec.Decode(&sc) == nil &&
		sc.Validate() == nil && sc.ComputeKey() == sc.CallSHA256 {
		if out, err := json.Marshal(sc); err == nil {
			return out, false
		}
	}
	s.auditAuthFailedAs(r, internalApprovalActor, reasonHostCallScopeInvalid)
	writeErrorReason(w, http.StatusBadRequest, reasonHostCallScopeInvalid, "requested_scope is not the hash of its own host, method and path")
	return nil, true
}

// hostCallAcceptingOnce is a validated host rule hold scope (refuseBadHostCallScope's answer) stamped
// accepts_once, for a raise whose proxy said it spends a "once" answer on the one held request; ok=false when
// scope is not a host rule hold's. The stamp rides in the stored scope, so the console reads it, and a raise
// without it (a proxy from before it) never folds into a row with it (approval.findPendingDup hashes the scope).
func hostCallAcceptingOnce(scope json.RawMessage) (json.RawMessage, bool) {
	var sc types.HostCallScope
	if !hostCallKeysPresent(scope) || json.Unmarshal(scope, &sc) != nil {
		return nil, false
	}
	sc.AcceptsOnce = true
	out, err := json.Marshal(sc)
	return out, err == nil
}

// hostCallAcceptsOnce reports whether ap is a host rule hold whose proxy spends a "once" answer on the one
// held request (types.HostCallScope.AcceptsOnce).
func hostCallAcceptsOnce(ap types.ApprovalRequest) bool {
	var sc types.HostCallScope
	return isHostCallRow(ap) && json.Unmarshal(ap.RequestedScope, &sc) == nil && sc.AcceptsOnce
}

// hostCallExact reports whether ap is a host rule hold approved by its exact bytes (approve_each), which takes
// no scope but once.
func hostCallExact(ap types.ApprovalRequest) bool {
	var sc types.HostCallScope
	return isHostCallRow(ap) && json.Unmarshal(ap.RequestedScope, &sc) == nil && sc.Exact != nil
}

// hostCallDecisionRule is decide's scope rule for a host rule hold. The proxy keeps a "run" answer for the
// rest of the run (internal/egress/proxy/host_call_hold.go), so the row says so: "run" stores "run". A row
// whose proxy accepts once (hostCallAcceptsOnce) also takes "once", which answers the one held request, and a
// bodyless decision on it is left to the deciders cap: once under a rule whose max_scope is below run, as for
// an egress_domain request (capScopeToRule), else run (decide). On any other row a bodyless decision stores
// "run" here, before the cap, so a rule whose max_scope is below run refuses it (decision_scope_above_rule):
// its proxy would read "once" as the run. An exact row (approve_each) takes no decision_scope or "once", and
// stores once. Any other scope is refused. isHost reports whether the row is one;
// ok=false means the refusal is written.
func hostCallDecisionRule(w http.ResponseWriter, ap types.ApprovalRequest, scope types.ApprovalScope) (types.ApprovalScope, bool, bool) {
	if !isHostCallRow(ap) {
		return scope, false, true
	}
	var sc types.HostCallScope
	if json.Unmarshal(ap.RequestedScope, &sc) == nil && sc.Exact != nil {
		// An exact row is approved once, by its own bytes, never for the run (decision 7).
		if scope == "" || scope == types.ScopeOnce {
			return types.ScopeOnce, true, true
		}
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionScopeInvalidForKind,
			`A request approved by its exact bytes is approved once: send no decision_scope, or "once"`)
		return scope, true, false
	}
	once := hostCallAcceptsOnce(ap)
	switch {
	case once && (scope == "" || scope == types.ScopeOnce):
		return scope, true, true
	case scope == "" || scope == types.ScopeRun:
		return types.ScopeRun, true, true
	case once:
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionScopeInvalidForKind,
			`A host request approval answers the one held request, or that host, method and path for the rest of the run: send no decision_scope, "once" or "run"`)
	default:
		writeErrorReason(w, http.StatusBadRequest, reasonDecisionScopeInvalidForKind,
			`A host request approval answers that host, method and path for the rest of the run: send no decision_scope, or "run"`)
	}
	return scope, true, false
}
