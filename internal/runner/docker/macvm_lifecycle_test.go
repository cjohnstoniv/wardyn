// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// offer is the rig runner's offer at the base's size.
func (r *macRig) offer(t *testing.T) admission.Offer {
	t.Helper()
	o, err := r.c.Ledger.Offer(4096<<20, admission.RunDiskReservation(macvm.BaseDiskBytes))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// held is every entry the rig's ledger still counts or holds as a disk debt.
func (r *macRig) held(t *testing.T) []admission.Entry {
	t.Helper()
	counted, err := r.c.Ledger.Counted()
	if err != nil {
		t.Fatal(err)
	}
	debts, _ := r.c.Ledger.Debts()
	return append(counted, debts...)
}

// A create that fails before the helper claims its entry (the helper never started, or never opened its
// socket) releases the entry at once, though the runnerd that took it is alive: two such failures leave
// nothing counted and the offer as it was.
func TestMacVMFailedCreateBeforeClaimReleasesItsSlot(t *testing.T) {
	for name, spawn := range map[string]func(string) error{
		"spawn fails":         func(string) error { return errors.New("exec: no such file") },
		"helper never starts": func(string) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := newMacRig(t)
			r.c.spawn = spawn
			before := r.offer(t)
			for range 2 {
				spec := macSpec()
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				_, err := r.d.CreateSandbox(ctx, spec)
				cancel()
				if err == nil {
					t.Fatal("the create succeeded with no helper")
				}
				if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
					t.Fatalf("run directory left: %v", err)
				}
			}
			if held := r.held(t); len(held) != 0 {
				t.Fatalf("entries left after failed creates: %+v", held)
			}
			if after := r.offer(t); after != before {
				t.Fatalf("offer %+v after failed creates, %+v before", after, before)
			}
		})
	}
}

// A guest that shuts itself down, with no stop asked by the runner, ends the run, and its teardown
// releases the slot: nothing stays counted and the offer is back to what it was.
func TestMacVMGuestInitiatedStopEndsRunAndReleasesSlot(t *testing.T) {
	r := newMacRig(t)
	before := r.offer(t)
	sb, err := r.d.CreateSandbox(context.Background(), macSpec())
	if err != nil {
		t.Fatal(err)
	}
	if during := r.offer(t); during.Headroom != before.Headroom-1 {
		t.Fatalf("offer %+v with a run, %+v before", during, before)
	}
	ms := r.eng.Machines()
	if len(ms) != 1 {
		t.Fatalf("machines %+v", ms)
	}
	_ = ms[0].Stop() // the guest's own shutdown
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := r.d.Status(context.Background(), sb.Ref)
		if err == nil && st.State == types.RunStopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run did not end after the guest stopped: %+v %v", st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := r.d.Wait(context.Background(), sb.Ref); err == nil {
		t.Fatal("wait reported a clean exit for a VM that stopped")
	}
	if err := r.d.StopSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatal(err)
	}
	if held := r.held(t); len(held) != 0 {
		t.Fatalf("entries left after the guest stopped: %+v", held)
	}
	if after := r.offer(t); after != before {
		t.Fatalf("offer %+v after the run, %+v before", after, before)
	}
}

// A run directory is created new: one already there is refused (and kept), and a directory whose
// run.json names another run that shares the 12-digit prefix is never opened as this run's.
func TestMacVMRunDirNeverReusedAndCheckedByFullRunID(t *testing.T) {
	r := newMacRig(t)
	spec := macSpec()
	dir := r.c.runDir(spec.RunID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "already at") {
		t.Fatalf("create over an existing run directory: %v", err)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("the existing directory was removed: %v", err)
	}
	if held := r.held(t); len(held) != 0 {
		t.Fatalf("entries left: %+v", held)
	}
	other := spec.RunID
	other[15] ^= 0xff // same first 12 hex digits, another run
	if err := macvm.WriteRunConfig(dir, macvm.RunConfig{RunID: other.String(), BaseDir: r.c.Layout.BaseDir(0)}); err != nil {
		t.Fatal(err)
	}
	if v := r.d.macVMLookup(agentContainerName(spec.RunID)); v != nil {
		t.Fatal("the lookup opened another run's directory")
	}
	if r.d.teardownMacVM(context.Background(), spec.RunID) {
		t.Fatal("the teardown destroyed another run's directory")
	}
	e, err := r.c.Ledger.Admit(admission.Request{Kind: admission.KindRun, RunID: spec.RunID.String(), GuestCPUs: 2, GuestMemory: 4 << 30,
		DiskReserve: admission.RunDiskReservation(macvm.BaseDiskBytes), OwnerPID: os.Getpid(), OwnerStart: 1})
	if err != nil {
		t.Fatal(err)
	}
	if run, err := r.d.EndNewestMacVM(context.Background(), 1<<30); run != "" || err != nil {
		t.Fatalf("the low-disk check ended %q (%v) through another run's directory", run, err)
	}
	_ = r.c.Ledger.Release(e.ID, admission.Destroyed{Stopped: true})
}

// The low-disk check ends the newest run that has a VM: a newer entry still reserved, whose create has
// not written its run directory, is passed over.
func TestMacVMEndNewestSkipsAReservedEntryWithNoRunDir(t *testing.T) {
	r := newMacRig(t)
	spec := macSpec()
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // a later Created
	if _, err := r.c.Ledger.Admit(admission.Request{Kind: admission.KindRun, RunID: uuid.NewString(), GuestCPUs: 2, GuestMemory: 4 << 30,
		DiskReserve: admission.RunDiskReservation(macvm.BaseDiskBytes), OwnerPID: os.Getpid(), OwnerStart: 1}); err != nil {
		t.Fatal(err)
	}
	if run, err := r.d.EndNewestMacVM(context.Background(), 1<<30); run != spec.RunID.String() || err != nil {
		t.Fatalf("ended %q, %v; want the running %s", run, err, spec.RunID)
	}
}

// With only macOS VMs on, a container's ref is looked up once: the miss is remembered, so later calls
// open no run directory for it. The engine holds the container: linuxVMRef remembers only a ref it
// inspected and found to be a container.
func TestMacVMLookupRemembersAContainer(t *testing.T) {
	r := newMacRig(t)
	id := uuid.New()
	seedSandbox(r.f.fakeDocker, id)
	ref := agentContainerName(id)
	if v, err := r.d.vmLookup(context.Background(), ref); v != nil || err != nil {
		t.Fatalf("lookup of a container: %v %v", v, err)
	}
	if _, ok := r.d.notVMs.Load(ref); !ok {
		t.Fatal("the container's miss was not remembered")
	}
}

// The run's agent may not update the pinned harness CLIs: a macOS guest's Init always turns the
// harnesses' own auto-updater off, whatever the spec's env says.
func TestMacGuestInitTurnsTheAutoUpdaterOff(t *testing.T) {
	spec := macSpec()
	spec.Env["DISABLE_AUTOUPDATER"] = "0"
	in, err := macGuestInit(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	if v := in.Env["DISABLE_AUTOUPDATER"]; v != "1" {
		t.Fatalf("DISABLE_AUTOUPDATER = %q", v)
	}
}

// A run's boot never asks for tools mode (vsock 1026): run.json has no field that could carry it, and
// the run.json a create writes holds only the run boot's own keys. A field added to RunConfig fails
// this test, so tools mode can reach a run boot only by a reviewed change here. disks is the run's disk
// drives (macvm.Disk: id, path, read_only, size_bytes), which a prepare or tools-update boot refuses.
// desktop_view_only is the one key written for one kind of run: present and true on a background run's
// boot, whose desktop the helper forces to view only, and absent on an interactive one's. kept is a kept
// machine's session (macvm.KeptRun, whose fields are pinned here the same way), absent on any other run.
func TestMacVMRunBootCarriesNoToolsMode(t *testing.T) {
	const viewOnly = "desktop_view_only"
	want := []string{"base_dir", "cpus", viewOnly, "disks", "identity", "kept", "ledger_dir", "ledger_entry", "memory_mib", "run_id", "runner_id", "shares", "sock_root"}
	var got []string
	rt := reflect.TypeFor[macvm.RunConfig]()
	for i := range rt.NumField() {
		got = append(got, strings.Split(rt.Field(i).Tag.Get("json"), ",")[0])
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("run.json fields %v, want exactly %v", got, want)
	}
	got = got[:0]
	kt := reflect.TypeFor[macvm.KeptRun]()
	for i := range kt.NumField() {
		got = append(got, strings.Split(kt.Field(i).Tag.Get("json"), ",")[0])
	}
	slices.Sort(got)
	if kept := []string{"base", "base_digest", "id", "idle_days", "mode", "name", "owner_hash", "runner_id"}; !slices.Equal(got, kept) {
		t.Fatalf("run.json's kept fields %v, want exactly %v", got, kept)
	}
	for name, background := range map[string]bool{"an interactive boot": false, "a background boot": true} {
		t.Run(name, func(t *testing.T) {
			r := newMacRig(t)
			spec := macSpec()
			spec.DesktopViewOnly = background
			sb, err := r.d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(r.c.runDir(spec.RunID), macvm.RunConfigFile))
			if err != nil {
				t.Fatal(err)
			}
			var written map[string]any
			if err := json.Unmarshal(b, &written); err != nil {
				t.Fatal(err)
			}
			for k := range written {
				if !slices.Contains(want, k) || k == "kept" || strings.Contains(strings.ToLower(k), "tool") {
					t.Fatalf("run.json carries %q", k)
				}
			}
			if v, present := written[viewOnly]; present != background || (background && v != true) {
				t.Fatalf("run.json's %s = %v (present %v) on a boot with background = %v", viewOnly, v, present, background)
			}
			_ = r.d.StopSandbox(context.Background(), sb.Ref)
		})
	}
}

// A macOS VM's start says each phase as it enters it, and a failure says the phase it stopped in: the
// clone (the helper never opened its socket), and the disk short of the run's reservation before the
// clone began, with its figures.
func TestMacVMStartReportsItsPhases(t *testing.T) {
	detail := func(reason string) string { return runner.MacOSStartDetail(reason) }
	run := func(t *testing.T, r *macRig) ([]string, error) {
		t.Helper()
		var said []string
		spec := macSpec()
		spec.OnWaiting = func(d string) { said = append(said, d) }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := r.d.CreateSandbox(ctx, spec)
		return said, err
	}

	r := newMacRig(t)
	said, err := run(t, r)
	if want := []string{detail(runner.MacOSCloning), detail(runner.MacOSStarting), detail(runner.MacOSConnecting)}; err != nil || !slices.Equal(said, want) {
		t.Fatalf("a good start said %q (%v), want %q", said, err, want)
	}

	r = newMacRig(t)
	r.c.spawn = func(string) error { return nil } // the helper never starts
	said, err = run(t, r)
	if want := []string{detail(runner.MacOSCloning), detail(runner.MacOSCloneFailed)}; err == nil || !slices.Equal(said, want) {
		t.Fatalf("a helper that never starts said %q (%v), want %q", said, err, want)
	}

	r = newMacRig(t)
	r.host.freeDisk = 30 << 30
	said, err = run(t, r)
	need := admission.RunDiskReservation(macvm.BaseDiskBytes) + admission.DiskFloorBytes
	if want := []string{detail(runner.MacOSCloning), runner.MacOSDiskShortMessage(need, 30<<30)}; err == nil || !slices.Equal(said, want) {
		t.Fatalf("a Mac short of disk said %q (%v), want %q", said, err, want)
	}

	// The run's network and proxy are the start's, not the clone's: their failure is said as the start's,
	// before any clone began.
	r = newMacRig(t)
	r.f.networkCreateErr = errors.New("no network")
	said, err = run(t, r)
	if want := []string{detail(runner.MacOSStartFailed)}; err == nil || !slices.Equal(said, want) {
		t.Fatalf("a run whose network failed said %q (%v), want %q", said, err, want)
	}
}

// With this Mac's inspection CA set and a base that trusts it, a create hands the proxy the run CA re-issued
// by the Mac CA, sends the guest no run CA to trust, and records the CA as trusted on the machine.
func TestMacVMCreateSignsTheProxyCAWithTheMacsInspectionCA(t *testing.T) {
	r := newMacRig(t)
	ca, err := macvm.OpenInspectionCA(context.Background(), r.c.Layout.InspectionCADir())
	if err != nil {
		t.Fatal(err)
	}
	writeInspectionTools(t, r.c.Layout.BaseDir(0), ca, macvm.ItemTrusted)
	r.c.InspectionCA = ca
	spec := inspectionSpec(t)
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		MITMCACertPEM string `json:"mitm_ca_cert_pem"`
	}
	if err := json.Unmarshal(r.f.stdinOf(proxyContainerName(spec.RunID)), &cfg); err != nil {
		t.Fatal(err)
	}
	cross := parseInspectionCert(t, cfg.MITMCACertPEM)
	mac := parseInspectionCert(t, ca.PEM())
	if string(cross.RawIssuer) != string(mac.RawSubject) || cross.CheckSignatureFrom(mac) != nil {
		t.Errorf("the proxy's CA is not issued by the Mac CA: issuer %q", cross.Issuer)
	}
	r.mu.Lock()
	in := r.init
	r.mu.Unlock()
	if in == nil || in.RunCA != "" {
		t.Errorf("the guest's Init %+v", in)
	}
	if sb.Machine == nil || sb.Machine.InspectionCA != types.InspectionCATrusted {
		t.Errorf("machine %+v", sb.Machine)
	}
	_ = r.d.StopSandbox(context.Background(), sb.Ref)
}

// A runner that crashed after a create took its ledger entry and before it wrote run.json leaves a directory
// with no config. The orphan sweep of the next runner deletes it and frees the slot, but not while the runnerd
// that took the entry lives, nor for a run that still owns its sandbox.
func TestMacVMSweepFreesACreateThatDiedBeforeItsRunConfig(t *testing.T) {
	const deadPID = 777
	r := newMacRig(t)
	before := r.offer(t)
	runID := uuid.New()
	dir, err := r.c.makeRunDir(runID)
	if err != nil {
		t.Fatal(err)
	}
	r.host.set(admission.Proc{PID: deadPID, UID: 501, Start: 5, Name: "wardyn-runnerd"})
	if _, err := r.c.Ledger.Admit(admission.Request{Kind: admission.KindRun, RunID: runID.String(), GuestCPUs: 2, GuestMemory: 4 << 30,
		DiskReserve: admission.RunDiskReservation(macvm.BaseDiskBytes), OwnerPID: deadPID, OwnerStart: 5}); err != nil {
		t.Fatal(err)
	}
	sweep := func(orphan bool) (int, error) {
		return r.d.SweepOrphanedSandboxes(context.Background(), 0, func(id uuid.UUID) bool { return orphan && id == runID })
	}
	if n, err := sweep(true); n != 0 || err != nil {
		t.Fatalf("with the create's runnerd alive the sweep cleaned %d (%v), want 0", n, err)
	}
	r.host.gone(deadPID)
	if n, err := sweep(false); n != 0 || err != nil || len(r.held(t)) != 1 {
		t.Fatalf("for a run that still owns its sandbox the sweep cleaned %d (%v), want 0", n, err)
	}
	if n, err := sweep(true); n != 1 || err != nil {
		t.Fatalf("the sweep cleaned %d (%v), want 1", n, err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the directory is still there: %v", err)
	}
	if held, after := r.held(t), r.offer(t); len(held) != 0 || after != before {
		t.Fatalf("entries %+v, offer %+v after the sweep; want none and %+v", held, after, before)
	}
}

// A create that died before it took a ledger entry leaves a directory that says whose it is: the orphan sweep
// deletes it once that runnerd is gone. One that says nothing, or names another runner or another run, stays.
func TestMacVMSweepFreesACreateThatDiedBeforeItsLedgerEntry(t *testing.T) {
	r := newMacRig(t)
	runID := uuid.New()
	dir, err := r.c.makeRunDir(runID)
	if err != nil {
		t.Fatal(err)
	}
	sweep := func() int {
		t.Helper()
		n, err := r.d.SweepOrphanedSandboxes(context.Background(), 0, func(uuid.UUID) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := sweep(); n != 0 {
		t.Fatalf("with the create's runnerd alive the sweep cleaned %d, want 0", n)
	}
	ours := macCreate{RunID: runID.String(), RunnerID: r.c.RunnerID, OwnerPID: 777, OwnerStart: 5} // not in the process table
	write := func(m macCreate) {
		t.Helper()
		b, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, macCreateFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	otherRunner, otherRun, noOwner := ours, ours, ours
	otherRunner.RunnerID, otherRun.RunID, noOwner.OwnerPID = "runner-b", uuid.NewString(), 0
	for name, m := range map[string]macCreate{"another runner": otherRunner, "another run": otherRun, "no owner": noOwner} {
		if write(m); sweep() != 0 {
			t.Fatalf("the sweep deleted a directory that names %s", name)
		}
	}
	if err := os.Remove(filepath.Join(dir, macCreateFile)); err != nil {
		t.Fatal(err)
	}
	if n := sweep(); n != 0 {
		t.Fatalf("the sweep cleaned %d directories nothing accounts for, want 0", n)
	}
	if write(ours); sweep() != 1 {
		t.Fatal("the sweep did not clean the dead create's directory")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the directory is still there: %v", err)
	}
}

// A create that died before its directory said whose it is leaves only a directory of another name: the run's
// next create goes through, and the sweep deletes the leftover once the runnerd its name holds is gone. A
// directory whose name is not wholly the one a create makes stays.
func TestMacVMSweepFreesARunDirectoryNeverFinished(t *testing.T) {
	r := newMacRig(t)
	runID := uuid.New()
	start, err := admission.Self(r.c.Host, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	key, runs := macvm.RunKey(runID.String()), r.c.Layout.RunsDir()
	dead := macNewDirPrefix(key, 777, 5) + "1" // not in the process table
	keep := []string{macNewDirPrefix(key, os.Getpid(), start) + "1", dead + "-copy", "saved-" + dead, key + ".new-1"}
	for _, name := range append(keep, dead) {
		if err := os.MkdirAll(filepath.Join(runs, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := r.c.makeRunDir(runID)
	if err != nil {
		t.Fatalf("the run's next create: %v", err)
	}
	if n, err := r.d.SweepOrphanedSandboxes(context.Background(), 0, func(uuid.UUID) bool { return true }); n != 0 || err != nil {
		t.Fatalf("the sweep cleaned %d runs, %v, want 0", n, err)
	}
	if _, err := os.Lstat(filepath.Join(runs, dead)); !os.IsNotExist(err) {
		t.Fatalf("the unfinished directory is still there: %v", err)
	}
	for _, name := range append(keep, filepath.Base(dir)) {
		if _, err := os.Lstat(filepath.Join(runs, name)); err != nil {
			t.Fatalf("the sweep deleted %s: %v", name, err)
		}
	}
	if _, err := r.c.makeRunDir(runID); err == nil || !strings.Contains(err.Error(), "already at") {
		t.Fatalf("a second create over the run's directory: %v", err)
	}
	if des, err := os.ReadDir(runs); err != nil || len(des) != len(keep)+1 {
		t.Fatalf("the refused create left its own directory: %v, %v", des, err)
	}
}
