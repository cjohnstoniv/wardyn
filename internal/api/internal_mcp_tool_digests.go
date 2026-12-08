// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// maxMCPToolDigestsBody caps the body of POST /internal/mcp/tool-digests: at most maxMCPToolDigestTools entries
// of a 64-digit name hash and a "sha256:" digest each.
const maxMCPToolDigestsBody = 128 << 10

// maxMCPToolDigestTools is the most tools one post may name, the store's cap for one server.
const maxMCPToolDigestTools = store.MaxRunMCPToolDigestsPerServer

var (
	// mcpToolNameHashPattern is the SHA-256 of a tool name in lower-case hex; the control plane never sees the name.
	mcpToolNameHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// mcpToolDigestPattern is the form types.MCPToolDescriptorDigest answers: "sha256:" and 64 lower-case hex digits.
	mcpToolDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// mcpToolDigestsRequest is the body of POST /internal/mcp/tool-digests: one MCP server's tools as the run's proxy
// read them from a list answer.
type mcpToolDigestsRequest struct {
	Server string `json:"server"`
	Tools  []struct {
		NameSHA256 string `json:"name_sha256"`
		Digest     string `json:"digest"`
	} `json:"tools"`
}

// mcpToolDigestsAnswer is the answer: the first digest the run has for each name it could keep.
type mcpToolDigestsAnswer struct {
	Tools []mcpToolDigestFirst `json:"tools"`
}

type mcpToolDigestFirst struct {
	NameSHA256 string `json:"name_sha256"`
	First      string `json:"first"`
}

// valid is false for a body the proxy never sends: a server key that is not an MCP server key, no tools or more
// than the cap, or a name hash or digest that is not in its form.
func (q mcpToolDigestsRequest) valid() bool {
	if !gatewayMCPKeyPattern.MatchString(q.Server) || len(q.Tools) == 0 || len(q.Tools) > maxMCPToolDigestTools {
		return false
	}
	for _, t := range q.Tools {
		if !mcpToolNameHashPattern.MatchString(t.NameSHA256) || !mcpToolDigestPattern.MatchString(t.Digest) {
			return false
		}
	}
	return true
}

// handleInternalMCPToolDigests keeps the first descriptor digest the run's proxy saw for each tool of one MCP
// server and answers the first digest of each name, so a tool whose entry later differs can be hidden and its
// calls refused. The run is the token's, as at the decision door; the body names none. A name repeated in the body
// is kept once, at its first entry. The answer leaves out a name a cap left unrecorded; the proxy sends it again on
// its next list. A run already holding the most digests it may keep is answered 400.
func (s *Server) handleInternalMCPToolDigests(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	var q mcpToolDigestsRequest
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxMCPToolDigestsBody), &q, true); err != nil || !q.valid() {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "invalid MCP tool digests")
		return
	}
	st, ok := s.cfg.Store.(store.RunMCPToolDigestStore)
	if !ok {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonInternalMCPToolDigestsUnavailable, "MCP tool digests are not kept")
		return
	}
	seen := make([]store.MCPToolDigest, 0, len(q.Tools))
	once := make(map[string]bool, len(q.Tools))
	for _, t := range q.Tools {
		if once[t.NameSHA256] {
			continue
		}
		once[t.NameSHA256] = true
		seen = append(seen, store.MCPToolDigest{NameSHA256: t.NameSHA256, Digest: t.Digest})
	}
	first, err := st.RecordRunMCPToolDigests(r.Context(), claims.RunID, q.Server, seen)
	if errors.Is(err, store.ErrRunMCPToolDigestsFull) {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "this run already holds the most MCP tool digests")
		return
	}
	if err != nil {
		writeServerError(w, r, "record mcp tool digests", err)
		return
	}
	out := mcpToolDigestsAnswer{Tools: make([]mcpToolDigestFirst, 0, len(seen))}
	for _, t := range seen {
		if f, ok := first[t.NameSHA256]; ok {
			out.Tools = append(out.Tools, mcpToolDigestFirst{NameSHA256: t.NameSHA256, First: f})
		}
	}
	writeJSON(w, http.StatusOK, out)
}
