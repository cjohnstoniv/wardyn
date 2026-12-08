// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/livebus"
	"github.com/google/uuid"
)

// suspensionNotice is a KindSuspension's data: when the suspension began. It names no one, because the drop it
// asks for is every cached session's, not one person's.
type suspensionNotice struct {
	Start time.Time `json:"start"`
}

// suspensionCut ends the sessions this replica reuses without a store read, as the first step of a suspension that
// began at start, and tells the other replicas to do the same. Each replica times its own drop in
// wardyn_revocation_seconds (kind suspend), from start.
func (s *Server) suspensionCut(start time.Time) {
	s.dropInboundSessions()
	s.metrics.suspendObserved(time.Since(start))
	s.publishNotice(livebus.KindSuspension, uuid.Nil, suspensionNotice{Start: start})
}

// onSuspensionNotice is another replica's suspension: drop the sessions this one reuses without a store read. The
// sender dropped its own before it published. A notice that does not decode still drops, since a drop is the safe
// answer, and records no time.
func (s *Server) onSuspensionNotice(m livebus.Message) {
	if m.Origin == s.replicaName() {
		return
	}
	s.dropInboundSessions()
	var n suspensionNotice
	if err := json.Unmarshal(m.Data, &n); err != nil || n.Start.IsZero() {
		return
	}
	s.metrics.suspendObserved(time.Since(n.Start))
}
