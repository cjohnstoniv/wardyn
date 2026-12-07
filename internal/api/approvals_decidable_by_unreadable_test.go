// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestDecidableByMe_AnUnreadableDecidersListIsAnError: a deciders read that fails is a retryable 503, never the caller's
// own runs alone, which would read as nothing waiting. With the rules empty and readable the same member is
// answered 200 with their own rows, as before.
func TestDecidableByMe_AnUnreadableDecidersListIsAnError(t *testing.T) {
	f := newDCFix(t)
	dcInboxRules(f)
	f.seedAll()
	f.st.rulesErr = errors.New("database down")
	w, rows := f.inbox(dcMember(t, dcOwner), "?decidable_by=me")
	if w.Code != http.StatusServiceUnavailable || len(rows) != 0 || wireReason(t, w) != reasonDecidersUnreadable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("decidable_by=me with the deciders unreadable = %d (%d rows) %s, want a retryable 503 %s and no rows", w.Code, len(rows), w.Body, reasonDecidersUnreadable)
	}

	g := newDCFix(t)
	all := g.seedAll()
	wantIDs(t, "owner, no rules", g.inboxIDs(dcMember(t, dcOwner)),
		holdIDsOf(all, types.DeciderKindEgressDomain, types.DeciderKindADOEscalation, types.DeciderKindMCPCall))
}
