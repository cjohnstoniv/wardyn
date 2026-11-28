// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// wallsTopoCandidateKey is a unit's candidate allowlist at one revision: a row counts only for the revision it
// was checked against.
type wallsTopoCandidateKey struct {
	unit uuid.UUID
	rev  string
}

// tallyCandidate counts an allow checked against a unit's candidate allowlist under the revision it was checked
// against, by verdict, with the row's weight n. A row not checked, or one that is not an allow, counts nowhere.
func (f *wallsTopoFold) tallyCandidate(unit uuid.UUID, row store.DecisionRow, n int64) {
	if row.Action != "egress.allow" || row.CandidateRev == "" {
		return
	}
	k := wallsTopoCandidateKey{unit: unit, rev: row.CandidateRev}
	c := f.candidate[k]
	if c == nil {
		c = &WallsUnitCandidate{Revision: row.CandidateRev}
		f.candidate[k] = c
	}
	switch row.CandidateVerdict {
	case egress.CandidateListed:
		c.Listed += n
	case egress.CandidateWouldDeny:
		c.WouldDeny += n
	case egress.CandidateBrokered:
		c.Brokered += n
	}
}

// candidateOf is a unit's counts for its current candidate revision, zero counts when no row was checked against it.
func (f *wallsTopoFold) candidateOf(unit uuid.UUID, rev string) *WallsUnitCandidate {
	if c := f.candidate[wallsTopoCandidateKey{unit: unit, rev: rev}]; c != nil {
		out := *c
		return &out
	}
	return &WallsUnitCandidate{Revision: rev}
}
