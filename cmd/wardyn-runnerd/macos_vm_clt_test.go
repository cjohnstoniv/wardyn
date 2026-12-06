// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
)

// acPower is a power source that reads *on.
type acPower struct{ on *bool }

func (p acPower) OnAC(context.Context) (bool, error) { return *p.on, nil }

// onAC puts m on a power source that reads AC until the returned bool is set false.
func onAC(m *macOSVMs) *bool {
	on := true
	m.power = acPower{&on}
	return &on
}

// cltBase makes the rig's ready base one prepared at created whose tools record says the Command Line Tools
// did not install at tried (withheld), or that claude-code installed (not withheld), and returns its manifest.
func cltBase(t *testing.T, m *macOSVMs, created, tried time.Time, withheld bool) macvm.Manifest {
	t.Helper()
	return cltBaseAgent(t, m, created, tried, withheld, m.version)
}

// cltBaseAgent is cltBase with the base's guest agent at agent.
func cltBaseAgent(t *testing.T, m *macOSVMs, created, tried time.Time, withheld bool, agent string) macvm.Manifest {
	t.Helper()
	dir := m.layout.BaseDir(0)
	harnesses := []string{"none", "claude-code"}
	rec := macvm.ToolsRecord{AgentVersion: agent, AgentRun: true, TriedAt: tried, ItemsDigest: macvm.BaseList{}.Digest(),
		Pins: map[string]macvm.PinRecord{"claude-code": {Version: "2.1.310", SHA256: "aa"}}}
	if withheld {
		harnesses, rec.Pins = []string{"none"}, map[string]macvm.PinRecord{}
		rec.Withheld = map[string]macvm.WithheldRecord{"claude-code": {PinRecord: macvm.PinRecord{Version: "2.1.310", SHA256: "aa"},
			Reason: macvm.CLTFailurePrefix + "softwareupdate offered no Command Line Tools"}}
	}
	rec.Harnesses = harnesses
	man := map[string]any{"format": macvm.BaseFormat, "state": "ready", "guest_os": "macOS 26.1", "agent_version": agent,
		"min_cpus": 4, "min_memory_mib": 8192, "harnesses": harnesses, "created_at": created}
	for name, v := range map[string]any{macvm.ManifestFile: man, macvm.ToolsRecordFile: rec} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := macvm.ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// cltClock sets checkCLT's clock to the returned pointer's time.
func cltClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	now := start
	prev := cltNow
	cltNow = func() time.Time { return now }
	t.Cleanup(func() { cltNow = prev })
	return &now
}

// A base whose Tools install found no offer gets them later with no command from a person: the runner asks for
// a tools update 1 minute after the failed try, then waits 2, 4, 8, 16 and 30 minutes from each try's end, for
// ever, and once an update installs the Tools the harness is offered on the same pins and the retry stops.
func TestMacOSVMCLTRetriedUntilInstalled(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	onAC(m)
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	created := t0.Add(-time.Hour)
	cltBase(t, m, created, t0, true)
	now := cltClock(t, t0)
	var asks []time.Time
	m.toolsUpdate = func(_ macvm.Manifest, cltRetry bool) {
		if !cltRetry {
			t.Error("the Tools retry asked for an update that is not marked as its own (macvm.EnvCLTRetry)")
		}
		asks = append(asks, *now)
	}
	defer serving(m)()
	at := func(d time.Duration) { *now = t0.Add(d); m.recompute() }

	at(30 * time.Second)
	if len(asks) != 0 {
		t.Fatalf("asked %d times inside the first minute", len(asks))
	}
	at(time.Minute)
	at(time.Minute) // one ask per wait
	if len(asks) != 1 {
		t.Fatalf("asks after 1 minute = %d, want 1", len(asks))
	}
	// That update ends 1 minute later, again with no offer: the next wait (2 minutes) runs from its end.
	cltBase(t, m, created, t0.Add(2*time.Minute), true)
	at(3*time.Minute + 59*time.Second)
	if len(asks) != 1 {
		t.Fatalf("asked again %v after the try ended, inside its 2-minute wait", asks[1].Sub(t0.Add(2*time.Minute)))
	}
	at(4 * time.Minute)
	if len(asks) != 2 {
		t.Fatalf("asks = %d, want 2", len(asks))
	}
	// Tries that never write a record wait from the ask: 4, 8, 16, 30, 30, 30 minutes. It never gives up.
	elapsed := 4 * time.Minute
	for i, wait := range []time.Duration{4, 8, 16, 30, 30, 30} {
		wait *= time.Minute
		at(elapsed + wait - time.Second)
		if len(asks) != 2+i {
			t.Fatalf("try %d asked before its %v wait", 3+i, wait)
		}
		elapsed += wait
		at(elapsed)
		if len(asks) != 3+i {
			t.Fatalf("try %d not asked after its %v wait", 3+i, wait)
		}
	}
	// The offer came back: the update installed the Tools and the harness, on the same pins.
	cltBase(t, m, created, t0.Add(elapsed+5*time.Minute), false)
	at(elapsed + 6*time.Minute)
	if c := m.current(); !slices.Contains(c.Harnesses, "claude-code") {
		t.Fatalf("harnesses = %v, want claude-code offered", c.Harnesses)
	}
	m.mu.Lock()
	reset := m.clt == derivedBackoff{}
	m.mu.Unlock()
	if !reset {
		t.Fatal("the retry state outlived the install")
	}
	n := len(asks)
	at(elapsed + 2*time.Hour)
	if len(asks) != n {
		t.Fatal("a base with the Tools was updated again")
	}
}

// A base that already has the Tools, and one whose agent drifted (checkAgent's update installs them), are never
// asked for by this trigger; and nothing is asked before serving.
func TestMacOSVMCLTNotAsked(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	onAC(m)
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	now := cltClock(t, t0)
	asked := 0
	m.toolsUpdate = func(macvm.Manifest, bool) { asked++ }
	cltBase(t, m, t0, t0, true)
	*now = t0.Add(time.Hour)
	m.recompute()
	if asked != 0 {
		t.Fatalf("%d tools updates asked before serving", asked)
	}
	defer serving(m)()
	cltBase(t, m, t0, t0, false)
	m.recompute()
	if asked != 0 {
		t.Fatalf("%d tools updates asked for a base with the Tools", asked)
	}
	man := cltBase(t, m, t0, t0, true)
	m.version = "1.0.1" // the base's agent is not this runner's, and its update has not started
	m.checkCLT(man)
	if asked != 0 {
		t.Fatalf("%d tools updates asked beside checkAgent's", asked)
	}
}

// A failed automatic update of a drifted base's agent does not stop the Tools retry for the rest of the session:
// checkAgent's update starts and its helper fails, the retry asks again once that job is gone, and that update
// installs the agent and the Tools, with no restart.
func TestMacOSVMCLTRetriedAfterAFailedDriftUpdate(t *testing.T) {
	r := newMacLedgerRig(t)
	self := admission.Proc{PID: os.Getpid(), UID: 501, Start: 3, Name: "wardyn-runnerd"}
	helper := admission.Proc{PID: 71, UID: 501, Start: 9, Name: admission.HelperProcess}
	r.host.setProcs(self, helper)
	m := r.open(t)
	onAC(m)
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	now := cltClock(t, t0)
	prevDrift := driftNow
	driftNow = func() time.Time { return *now }
	t.Cleanup(func() { driftNow = prevDrift })
	cltBaseAgent(t, m, t0, t0, true, "0.9.0") // drifted, and the Tools withheld
	var asks int
	m.toolsUpdate = func(man macvm.Manifest, _ bool) {
		asks++
		if asks == 1 { // checkAgent's: its helper starts, as startToolsUpdate records
			e, err := m.ledger.Admit(admission.Request{Kind: admission.KindToolsUpdate, GuestCPUs: 4, GuestMemory: 8 * gib,
				DiskReserve: admission.RunDiskReservation(macvm.BaseDiskBytes), OwnerPID: os.Getpid(), OwnerStart: 3})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.ledger.ClaimHelper(e.ID, helper.PID, helper.Start); err != nil {
				t.Fatal(err)
			}
			m.driftStarted(m.driftKey(man))
			return
		}
		cltBaseAgent(t, m, t0, *now, false, m.version) // the retry's update installed the agent and the Tools
	}
	defer serving(m)()
	*now = t0.Add(time.Minute)
	m.recompute()
	m.recompute()
	if asks != 1 {
		t.Fatalf("asks while the drift update runs = %d, want 1 (checkAgent's)", asks)
	}
	r.host.setProcs(self) // its helper failed: the base is still drifted, the Tools still withheld
	*now = now.Add(time.Second)
	m.recompute()
	if asks != 2 {
		t.Fatalf("asks after the drift update failed = %d, want the Tools retry", asks)
	}
	m.recompute()
	if c := m.current(); !slices.Contains(c.Harnesses, "claude-code") {
		t.Fatalf("harnesses = %v, want claude-code offered with no restart", c.Harnesses)
	}
}

// On battery the retry does not ask, holds no slot and uses no try; on AC it asks.
func TestMacOSVMCLTWaitsForACPower(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	ac := onAC(m)
	*ac = false
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	now := cltClock(t, t0.Add(time.Hour))
	man := cltBase(t, m, t0, t0, true)
	asked := 0
	m.toolsUpdate = func(macvm.Manifest, bool) { asked++ }
	defer serving(m)()
	m.checkCLT(man)
	*now = now.Add(time.Hour)
	m.checkCLT(man)
	m.mu.Lock()
	fails := m.clt.Fails
	m.mu.Unlock()
	if asked != 0 || fails != 0 {
		t.Fatalf("on battery: asked %d, tries %d; want none", asked, fails)
	}
	if counted, _ := m.ledger.Counted(); len(counted) != 0 {
		t.Fatalf("entries on battery: %+v", counted)
	}
	*ac = true
	m.checkCLT(man)
	if asked != 1 {
		t.Fatalf("asks on AC = %d, want 1", asked)
	}
}

// One at a time: while a tools update of this runner's is live, the trigger waits and holds nothing; it asks
// once that update is gone.
func TestMacOSVMCLTWaitsForALiveUpdate(t *testing.T) {
	r := newMacLedgerRig(t)
	self := admission.Proc{PID: os.Getpid(), UID: 501, Start: 3, Name: "wardyn-runnerd"}
	helper := admission.Proc{PID: 70, UID: 501, Start: 9, Name: admission.HelperProcess}
	r.host.setProcs(self, helper)
	m := r.open(t)
	onAC(m)
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	now := cltClock(t, t0.Add(time.Hour))
	man := cltBase(t, m, t0, t0, true)
	asked := 0
	m.toolsUpdate = func(macvm.Manifest, bool) { asked++ }
	defer serving(m)()
	e, err := m.ledger.Admit(admission.Request{Kind: admission.KindToolsUpdate, GuestCPUs: 4, GuestMemory: 8 * gib,
		DiskReserve: admission.RunDiskReservation(macvm.BaseDiskBytes), OwnerPID: os.Getpid(), OwnerStart: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ledger.ClaimHelper(e.ID, helper.PID, helper.Start); err != nil {
		t.Fatal(err)
	}
	m.checkCLT(man)
	if asked != 0 {
		t.Fatal("asked for a second tools update while one is live")
	}
	if counted, _ := m.ledger.Counted(); len(counted) != 1 {
		t.Fatalf("entries %+v, want only the live update's", counted)
	}
	r.host.setProcs(self) // the update's helper ended
	*now = now.Add(time.Second)
	m.recompute()
	if asked != 1 {
		t.Fatalf("asks after the update ended = %d, want 1", asked)
	}
}

// A new prepare (another base) or new pins start the waits again from the first.
func TestMacOSVMCLTKeyResets(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	onAC(m)
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	man := cltBase(t, m, t0, t0, true)
	m.mu.Lock()
	m.clt = derivedBackoff{Key: cltKey(man), Fails: 7, Due: t0.Add(30 * time.Minute)}
	m.mu.Unlock()
	cltClock(t, t0.Add(time.Minute))
	asked := 0
	m.toolsUpdate = func(macvm.Manifest, bool) { asked++ }
	defer serving(m)()
	m.checkCLT(man)
	if asked != 0 {
		t.Fatal("asked inside the 30-minute wait")
	}
	re := cltBase(t, m, t0.Add(time.Second), t0, true) // prepared again
	m.checkCLT(re)
	if asked != 1 {
		t.Fatalf("a new base kept the old base's wait: asks %d", asked)
	}
	m.mu.Lock()
	fails := m.clt.Fails
	m.mu.Unlock()
	if fails != 1 {
		t.Fatalf("fails after the new base's first try = %d, want 1", fails)
	}
}

// `macos-vm status` names the command that installs the Tools now, while they withhold the harnesses.
func TestMacOSVMStatusNamesUpdateToolsForCLT(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	cltBase(t, m, t0, t0, true)
	st, err := m.status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	st.writeText(&out)
	if !strings.Contains(out.String(), "wardyn-runnerd macos-vm update-tools") || !strings.Contains(out.String(), "Command Line Tools") {
		t.Fatalf("status does not name the fix:\n%s", out.String())
	}
	cltBase(t, m, t0, t0, false)
	if st, err = m.status(context.Background()); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	st.writeText(&out)
	if strings.Contains(out.String(), "update-tools") {
		t.Fatalf("status names update-tools for a base with the Tools:\n%s", out.String())
	}
}

// The retry's tools update counts as busy from the ask, before its background start has taken a ledger entry, so
// a derivation read in the same pass (derivedBases, after checkCLT) waits; it stops counting once the start returns.
func TestMacOSVMCLTAskIsBusyAtOnce(t *testing.T) {
	r := newMacLedgerRig(t)
	m := r.open(t)
	onAC(m)
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	man := cltBase(t, m, t0.Add(-time.Hour), t0, true)
	cltClock(t, t0.Add(time.Hour))
	release, started := make(chan struct{}), 0
	m.toolsUpdate = func(macvm.Manifest, bool) {
		started++
		m.goToolsUpdate(func() { <-release })
	}
	defer serving(m)()
	if m.jobBusy() {
		t.Fatal("busy before the ask")
	}
	m.checkCLT(man)
	if started != 1 || !m.jobBusy() {
		t.Fatalf("asks %d, busy %v: want one ask, counted busy before its start returns", started, m.jobBusy())
	}
	close(release)
	for deadline := time.Now().Add(5 * time.Second); m.jobBusy(); {
		if time.Now().After(deadline) {
			t.Fatal("still busy after the start returned")
		}
		time.Sleep(time.Millisecond)
	}
}
