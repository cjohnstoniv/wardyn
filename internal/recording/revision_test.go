// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// A store with no revisions says so, and the file store is one: nothing about its casts is remembered, so they are read
// again. (The Postgres store's revisions are pinned in revision_pg_test.go.)
func TestJoinedRevision_StoresWithoutRevisionsSayNone(t *testing.T) {
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]recording.Store{"fs": fs, "keep-only": keepOnly{}} {
		if rev, ok, err := recording.JoinedRevision(t.Context(), s, "run"); ok || err != nil || rev != "" {
			t.Errorf("%s: JoinedRevision = %q, %v, %v, want no revision", name, rev, ok, err)
		}
	}
}
