// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// droppingKeptStore is the one store call a creating row's drop makes; the embedded interface is never reached.
type droppingKeptStore struct {
	store.KeptMachineStore
	dropped []uuid.UUID
}

func (d *droppingKeptStore) DropUnstartedKeptMachine(_ context.Context, id, _ uuid.UUID) error {
	d.dropped = append(d.dropped, id)
	return nil
}

// TestReconcileKeepsALegacyMacsCreatingRowItDoesNotList: an older Mac's inventory leaving out a creating machine
// says nothing about the create, so the row stays; a Mac that names stops can show it was never made.
func TestReconcileKeepsALegacyMacsCreatingRowItDoesNotList(t *testing.T) {
	for _, tc := range []struct {
		name        string
		conditional bool
		wantDrops   int
	}{
		{"a legacy Mac", false, 0},
		{"a Mac that names stops", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := keepingCaps()
			caps.KeptConditionalDelete = tc.conditional
			r := newKeptRig(t, caps)
			m := r.kept("dev", func(m *types.KeptMachine) {
				id := uuid.New() // a run the store does not know: gone
				m.State, m.RunID = types.KeptMachineCreating, &id
			})
			ks := &droppingKeptStore{}
			if err := r.srv.reconcileKeptMachine(context.Background(), ks, m, map[string]runnerwire.MacVMKeptMachine{}); err != nil {
				t.Fatal(err)
			}
			if len(ks.dropped) != tc.wantDrops || tc.wantDrops == 1 && ks.dropped[0] != m.ID {
				t.Errorf("dropped %v, want %d drop(s) of %s", ks.dropped, tc.wantDrops, m.ID)
			}
		})
	}
}
