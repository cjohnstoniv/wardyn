// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
)

// A claimed runner's AUTH_OK names the spool record version this organisation stores: 2, this build's.
func TestHub_AuthOKSpoolVersion(t *testing.T) {
	if runnerspool.RecordVersion != 2 {
		t.Fatalf("this build's record version is %d, want 2", runnerspool.RecordVersion)
	}
	eachTransport(t, func(t *testing.T, realWire bool) {
		f := newInventoryFixture(t, realWire)
		if _, ok, _ := f.open(t, nil); ok.SpoolVersion != runnerspool.RecordVersion {
			t.Fatalf("AUTH_OK named spool version %d, want %d", ok.SpoolVersion, runnerspool.RecordVersion)
		}
	})
}
