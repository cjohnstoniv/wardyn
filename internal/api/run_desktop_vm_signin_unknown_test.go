// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
)

// TestDesktopSignIns_AResumeWhoseMarkCannotBeClearedIsNotReportedPaused: a resume the guest acknowledged whose mark then
// cannot be cleared leaves the state unknown. GET says the pause is unconfirmed rather than paused, and a pause stops the
// guest again under a newer generation before it answers paused; with the mark clear it answers as it did.
func TestDesktopSignIns_AResumeWhoseMarkCannotBeClearedIsNotReportedPaused(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, v, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK || !v.Paused {
		t.Fatalf("pause = %d %s", code, body)
	}
	f.st.clearErr = errors.New("store: pool closed")
	if code, _, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusServiceUnavailable {
		t.Fatalf("resume with the clear failing = %d %s, want 503", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1"}) || f.rn.agentStopped() {
		t.Fatalf("runner calls %v, stopped %t; want the continue sent and the agent running", got, f.rn.agentStopped())
	}
	code, v, body := f.do(t, http.MethodGet, "")
	if code != http.StatusOK || v.Paused || v.PausedAt != nil || !v.PauseUnconfirmed {
		t.Fatalf("GET = %d %s, want an unconfirmed pause, not paused", code, body)
	}

	f.st.clearErr = nil
	code, v, body = f.do(t, http.MethodPost, "/pause")
	if code != http.StatusOK || !v.Paused || v.PausedAt == nil || v.PauseUnconfirmed {
		t.Fatalf("pause = %d %s, want paused once the guest stopped again", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1", "pause vm-1"}) || !f.rn.agentStopped() {
		t.Fatalf("runner calls %v, stopped %t; want a second stop that landed", got, f.rn.agentStopped())
	}
	f.rn.pmu.Lock()
	gens := slices.Clone(f.rn.gens)
	f.rn.pmu.Unlock()
	if len(gens) != 3 || gens[2] <= gens[0] {
		t.Fatalf("generations %v, want the second stop under a newer one", gens)
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.ResumingAt != nil || row.PausedAt == nil {
		t.Fatalf("row = %+v, want a plain pause mark", row)
	}
}

// TestDesktopSignIns_AResumeThatCannotBeRecordedSendsNothing: a store that cannot record the resume answers 503
// before the guest is asked, so the agent stays stopped and the pause stays reported.
func TestDesktopSignIns_AResumeThatCannotBeRecordedSendsNothing(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	f.st.beginResumeErr = errors.New("store: pool closed")
	if code, _, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusServiceUnavailable {
		t.Fatalf("resume = %d %s, want 503", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1"}) || !f.rn.agentStopped() {
		t.Fatalf("runner calls %v, stopped %t; want no continue", got, f.rn.agentStopped())
	}
	if _, v, _ := f.do(t, http.MethodGet, ""); !v.Paused || v.PauseUnconfirmed {
		t.Fatalf("GET = %+v, want paused", v)
	}
}
