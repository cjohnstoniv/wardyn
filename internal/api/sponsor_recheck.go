// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"sync"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/livebus"
)

// sponsorRecheck wakes this replica's open sessions for a re-check of their own ahead of their next tick. Zero value
// is ready.
type sponsorRecheck struct {
	mu sync.Mutex
	ch chan struct{}
}

// next is closed at the next wake. A watch takes it before its first check and again after each wake, ahead of the
// check it makes, so a wake during a check asks once more.
func (g *sponsorRecheck) next() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ch == nil {
		g.ch = make(chan struct{})
	}
	return g.ch
}

func (g *sponsorRecheck) wake() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ch != nil {
		close(g.ch)
		g.ch = nil
	}
}

// sponsorsChanged re-judges the open sessions once a service identity's sponsorship has ended for someone, here and
// on every other replica: a run that carries on may still hold that person's terminal, desktop or app session. It is
// called after the commit. A lost notice leaves another replica's sessions to their own re-check.
func (s *Server) sponsorsChanged() {
	s.recheckSponsors()
	s.publishNotice(livebus.KindSponsorChange, uuid.Nil, nil)
}

func (s *Server) onSponsorChangeNotice(m livebus.Message) {
	if m.Origin != s.replicaName() {
		s.recheckSponsors()
	}
}

// recheckSponsors drops the app sessions a request would reuse without a check, then wakes the open ones.
func (s *Server) recheckSponsors() {
	s.dropInboundSessions()
	s.sponsorMoves.wake()
}
