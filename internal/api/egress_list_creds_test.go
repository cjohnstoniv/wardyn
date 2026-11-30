// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
)

// Two absence passes can both retire one name. The second keeps the first retirement's time, so a registration
// that lands after both ends with the first retirement's grace, not a later one.
func TestListCredSecondEvictionKeepsTheFirstCutoff(t *testing.T) {
	reg := secretmask.NewRegistry()
	t0 := time.Now()
	now := t0
	s := &Server{cfg: Config{MaskRegistry: reg, Now: func() time.Time { return now }}}
	const name, token = listCredSecretPrefix + "first-cutoff", "listsrc-cutoff-token-cccc-0003"
	masked := func() bool {
		return !bytes.Contains(reg.JSONVariantMasker(uuid.Nil).Mask([]byte(token)), []byte(token))
	}
	if err := s.registerListCredMask(0, name, token); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(time.Minute)
	s.evictListCredMask(name)
	now = t0.Add(10 * time.Minute)
	s.evictListCredMask(name) // a second pass that snapshotted the name before the first retired it
	if at := s.listCreds.evicted[name]; !at.Equal(t0.Add(time.Minute)) {
		t.Fatalf("the second retirement moved the cutoff to %v, want the first's %v", at, t0.Add(time.Minute))
	}
	now = t0.Add(11 * time.Minute)
	if err := s.registerListCredMask(0, name, token); err != nil { // a late read registers the value again
		t.Fatal(err)
	}
	reg.SweepGlobals(t0.Add(time.Minute + 30*time.Second)) // the first retirement's grace has ended
	if masked() {
		t.Fatal("the value outlived the first retirement's grace: a later retirement moved its cutoff")
	}
}
