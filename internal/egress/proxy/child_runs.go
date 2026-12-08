// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// maxChildRunBody caps a child run's start request: a task and a few narrowing fields.
const maxChildRunBody = 64 << 10

// handleBrokerChildRun relays the agent's child run calls to the control plane with the run token: POST
// /wardyn/v1/runs/children (start), GET /wardyn/v1/runs/children/{id} (status) and POST .../{id}/kill. {id}
// must parse as a UUID, so the forwarded path cannot be traversed. The control plane decides everything.
func (p *Proxy) handleBrokerChildRun(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == routeChildRuns && r.Method == http.MethodPost {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxChildRunBody+1))
		if err != nil {
			http.Error(w, "read child run body", http.StatusBadRequest)
			return
		}
		if len(body) > maxChildRunBody {
			p.emitLocalDecision(r, egress.Deny, ruleSourceChildRun, nil)
			http.Error(w, "child run request too large", http.StatusRequestEntityTooLarge)
			return
		}
		p.relayControlPlane(w, r, http.MethodPost, "/api/v1/internal/runs/children", body,
			"application/json", ruleSourceChildRun, nil)
		return
	}
	if path != routeChildRuns {
		parts := strings.Split(strings.TrimPrefix(path, routeChildRuns+"/"), "/")
		if id, err := uuid.Parse(parts[0]); err == nil {
			switch {
			case len(parts) == 1 && r.Method == http.MethodGet:
				p.relayControlPlane(w, r, http.MethodGet, "/api/v1/internal/runs/children/"+id.String(),
					nil, "", ruleSourceChildRun, nil)
				return
			case len(parts) == 2 && parts[1] == "kill" && r.Method == http.MethodPost:
				p.relayControlPlane(w, r, http.MethodPost, "/api/v1/internal/runs/children/"+id.String()+"/kill",
					nil, "", ruleSourceChildRun, nil)
				return
			}
		}
	}
	http.Error(w, "unknown brokered route", http.StatusNotFound)
}
