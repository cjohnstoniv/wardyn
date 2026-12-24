// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// The caps carry when the base was prepared and its build, from its manifest; a manifest with neither
// (an older base) sends neither.
func TestMacOSVMBaseCarriesItsAge(t *testing.T) {
	m := newMacLedgerRig(t).open(t)
	if _, b := m.base(); b.CreatedAt != "" || b.BuildVersion != "" {
		t.Fatalf("a manifest with no age sent %+v", b)
	}
	man := `{"format":2,"state":"ready","guest_os":"macOS 26.6.2 (25G83)","build_version":"25G83","created_at":"2026-10-28T09:30:00+02:00","agent_version":"1.0.0","min_cpus":4,"min_memory_mib":8192,"desktop":"control","harnesses":["claude-code"]}`
	if err := os.WriteFile(filepath.Join(m.layout.BaseDir(0), macvm.ManifestFile), []byte(man), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, b := m.base(); b.CreatedAt != "2026-10-28T07:30:00Z" || b.BuildVersion != "25G83" {
		t.Fatalf("base = %+v, want created_at in UTC and the build", b)
	}
}

// The status base line names when the base was prepared and how long ago, and this Mac's macOS beside the
// base's; a base that is not ready, or an older runner's with no date, has neither.
func TestMacOSVMStatusBaseLine(t *testing.T) {
	prev := statusNow
	statusNow = func() time.Time { return time.Date(2026, 10, 30, 12, 0, 0, 0, time.Local) }
	t.Cleanup(func() { statusNow = prev })
	prepared := time.Date(2026, 10, 28, 9, 30, 0, 0, time.Local)
	line := func(st macOSVMStatus) string {
		var out strings.Builder
		st.writeText(&out)
		return strings.SplitN(out.String(), "\n", 2)[0]
	}
	want := "base: ready, macOS 26.6.2 (25G83), prepared " + prepared.Local().Format(time.DateOnly) + " (2 days ago); this Mac: macOS 26.7"
	if got := line(macOSVMStatus{State: runnerwire.MacVMBaseReady, Base: "macOS 26.6.2 (25G83)", PreparedAt: prepared.Format(time.RFC3339), HostOS: "26.7"}); got != want {
		t.Fatalf("base line = %q, want %q", got, want)
	}
	if got := line(macOSVMStatus{State: runnerwire.MacVMBaseReady, Base: "macOS 26.6.2 (25G83)"}); got != "base: ready, macOS 26.6.2 (25G83)" {
		t.Fatalf("a base with no date = %q", got)
	}
	if got := line(macOSVMStatus{State: runnerwire.MacVMBasePreparing, Base: "macOS 26.7", PreparedAt: prepared.Format(time.RFC3339), HostOS: "26.7"}); strings.Contains(got, "prepared") || strings.Contains(got, "this Mac") {
		t.Fatalf("a base still preparing = %q", got)
	}
}

// One day reads "1 day ago", every other count "<n> days ago", on the status base line too.
func TestMacOSVMStatusBaseLineDayPlural(t *testing.T) {
	prev := statusNow
	statusNow = func() time.Time { return time.Date(2026, 10, 30, 12, 0, 0, 0, time.Local) }
	t.Cleanup(func() { statusNow = prev })
	for _, tc := range []struct {
		prepared time.Time
		want     string
	}{
		{time.Date(2026, 10, 29, 9, 30, 0, 0, time.Local), "(1 day ago)"},
		{time.Date(2026, 10, 28, 9, 30, 0, 0, time.Local), "(2 days ago)"},
		{time.Date(2026, 10, 30, 9, 30, 0, 0, time.Local), "(0 days ago)"},
		// Yesterday late in the evening, read this morning: the date printed is yesterday's, so it is 1 day ago.
		{time.Date(2026, 10, 29, 23, 30, 0, 0, time.Local), "(1 day ago)"},
	} {
		var out strings.Builder
		macOSVMStatus{State: runnerwire.MacVMBaseReady, Base: "macOS 26.6.2", PreparedAt: tc.prepared.Format(time.RFC3339)}.writeText(&out)
		if line := strings.SplitN(out.String(), "\n", 2)[0]; !strings.Contains(line, tc.want) {
			t.Errorf("base line %q, want it to contain %q", line, tc.want)
		}
	}
}

// With a ready base, status also says how the prepare of a new one is doing, or why the last one failed.
func TestStatusSaysHowABaseReplacementIsDoing(t *testing.T) {
	r := newMacLedgerRig(t)
	r.host.setProcs(admission.Proc{PID: os.Getpid(), UID: 501, Start: 3, Name: "wardyn-runnerd"})
	m := r.open(t)
	text := func(log string) string {
		t.Helper()
		if err := os.WriteFile(m.layout.PrepareLog(), []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := m.status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		st.writeText(&out)
		if !strings.HasPrefix(out.String(), "base: ready") {
			t.Fatalf("the ready base's own line went:\n%s", out.String())
		}
		return out.String()
	}
	const progress = `{"phase":"validate","fraction":0.5}` + "\n"
	if got := text(progress); strings.Contains(got, "new base") {
		t.Fatalf("with no prepare running:\n%s", got)
	}
	if got := text(progress + helperFailurePrefix + "macvm: no space left\n"); !strings.Contains(got, "the last prepare of a new base failed: macvm: no space left; this one stays in use") {
		t.Fatalf("after a failed replacement:\n%s", got)
	}
	if _, err := m.ledger.Admit(admission.Request{Kind: admission.KindPrepare, GuestCPUs: 4, GuestMemory: 8 << 30,
		DiskReserve: admission.PrepareDiskReservation(macvm.BaseDiskBytes), OwnerPID: os.Getpid(), OwnerStart: 3}); err != nil {
		t.Fatal(err)
	}
	if got := text(progress); !strings.Contains(got, "a new base is being prepared: 25%; this one stays in use") {
		t.Fatalf("while a replacement is prepared:\n%s", got)
	}
}
