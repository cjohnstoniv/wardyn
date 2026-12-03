// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// DBClientSessions reads every other session's label and whether it is under the reader's own login: a labelled
// and an unlabelled session of the reader's login are SameRole, and a labelled session of another login is not,
// with its label still read although that login's sessions are masked from the reader.
func TestDBClientSessions_LabelAndLogin_PG(t *testing.T) {
	st, pool := isolatedStore(t)
	ctx := context.Background()
	viewer := viewerStore(t, pool)

	const (
		ownLabelled   = "wardynd/0.11.0-rc.8/replica-own"
		otherLabelled = "wardynd/0.11.0-rc.6/replica-other"
	)
	heldSession(t, pool, ownLabelled)
	heldSession(t, pool, "")
	heldSession(t, viewer.Pool, otherLabelled)

	seen, err := st.DBClientSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byLabel := map[string][]store.DBClientSession{}
	for _, c := range seen {
		byLabel[c.Label] = append(byLabel[c.Label], c)
	}
	check := func(label string, wantSameRole bool) {
		t.Helper()
		got := byLabel[label]
		if len(got) == 0 {
			t.Fatalf("no session labelled %q in %+v", label, seen)
		}
		for _, c := range got {
			if c.LabelNull || c.SameRole != wantSameRole {
				t.Errorf("session %q = %+v, want LabelNull false, SameRole %v", label, c, wantSameRole)
			}
		}
	}
	check(ownLabelled, true)
	check(otherLabelled, false)
	// The unlabelled held session is the owner's; the viewer's own unheld connection may carry the same empty label.
	unlabelledOwn := false
	for _, c := range byLabel[""] {
		unlabelledOwn = unlabelledOwn || (c.SameRole && !c.LabelNull)
	}
	if !unlabelledOwn {
		t.Errorf("no unlabelled session of the owner's login in %+v", seen)
	}

	// From the other login the owner's sessions are masked, but their labels are still read and judged not its own.
	fromViewer, err := viewer.DBClientSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sawOwn, sawOther bool
	for _, c := range fromViewer {
		switch c.Label {
		case ownLabelled:
			sawOwn = true
			if c.LabelNull || c.SameRole {
				t.Errorf("viewer reads the owner's session as %+v, want its label and SameRole false", c)
			}
		case otherLabelled:
			sawOther = true
			if !c.SameRole {
				t.Errorf("viewer reads its own session as %+v, want SameRole true", c)
			}
		}
	}
	if !sawOwn || !sawOther {
		t.Errorf("viewer saw own-login label %v, owner's label %v, want both: %+v", sawOther, sawOwn, fromViewer)
	}
}
