// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// handleLocalMCPUsage is GET /api/v1/site-config/local-mcp-usage (operator-only,
// read-only, no audit row, like GET /site-config): how many templates and
// components hold an MCP server that starts from a command, which the console
// shows before it saves Local MCP servers as Off. Organisation templates are
// named (three at most); people's components are counted and never named.
func (s *Server) handleLocalMCPUsage(w http.ResponseWriter, r *http.Request) {
	rd, ok := s.cfg.Store.(store.LocalMCPUsageReader)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonComponentStoreUnavailable, "counting local MCP servers requires the Postgres store backend")
		return
	}
	usage, err := rd.LocalMCPUsage(r.Context())
	if err != nil {
		writeServerError(w, r, "count local MCP servers", err)
		return
	}
	writeJSON(w, http.StatusOK, usage)
}
