// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// createMac creates a macOS VM sandbox on r.
func createMac(t *testing.T, r *macRig) (runner.Sandbox, runner.SandboxSpec) {
	t.Helper()
	spec := macSpec()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return sb, spec
}

func wantDisk(t *testing.T, d *Driver, ref string, state, reason string) runner.MacOSVMDisk {
	t.Helper()
	got, ok := d.MacOSVMDisk(ref)
	if !ok || got.State != state || got.Reason != reason {
		t.Fatalf("report = %+v (%v), want %s/%q", got, ok, state, reason)
	}
	return got
}

// A teardown records removed, and the report stays where every later read finds it.
func TestMacVMDiskTeardownRecordsRemoved(t *testing.T) {
	r := newMacRig(t)
	sb, spec := createMac(t, r)
	before := time.Now()
	if err := r.d.StopSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	got := wantDisk(t, r.d, sb.Ref, runner.MacOSVMDiskRemoved, "")
	if got.RunID != spec.RunID || got.At.Before(before) || got.At.After(after) {
		t.Fatalf("report %+v, want run %s at a time in [%v, %v]", got, spec.RunID, before, after)
	}
	if again, _ := r.d.MacOSVMDisk(sb.Ref); again != got {
		t.Fatalf("a second read = %+v, want %+v", again, got)
	}
	if all := r.d.MacOSVMDisks(); len(all) != 1 || all[0] != got {
		t.Fatalf("held reports %+v, want exactly %+v", all, got)
	}
}

// A helper that outlives its kill keeps the disk: kept, helper_alive, with the run directory in place. The
// record precedes the timeout-or-not split, so this case covers a destroy that ran out of time too.
func TestMacVMDiskHelperOutlivesItsKill(t *testing.T) {
	r := newMacRig(t)
	r.c.helperWait = 100 * time.Millisecond
	sb, spec := createMac(t, r)
	r.host.mu.Lock()
	r.host.pinned = map[int]bool{macHelperPID: true}
	r.host.mu.Unlock()
	_ = r.d.StopSandbox(context.Background(), sb.Ref)
	wantDisk(t, r.d, sb.Ref, runner.MacOSVMDiskKept, runner.MacOSVMDiskHelperAlive)
	if _, err := os.Lstat(r.c.runDir(spec.RunID)); err != nil {
		t.Fatalf("run directory gone with the helper alive: %v", err)
	}
}

// A delete that fails keeps the disk (remove_failed); the orphan sweep that then deletes it turns the report
// to removed, through recordMacOSVMDisk's kept-to-removed move.
func TestMacVMDiskKeptThenTheSweepRemovesIt(t *testing.T) {
	r := newMacRig(t)
	sb, spec := createMac(t, r)
	r.c.removeAll = func(string) error { return errors.New("operation not permitted") }
	_ = r.d.StopSandbox(context.Background(), sb.Ref)
	wantDisk(t, r.d, sb.Ref, runner.MacOSVMDiskKept, runner.MacOSVMDiskRemoveFailed)
	r.c.removeAll = os.RemoveAll
	if _, err := r.d.SweepOrphanedSandboxes(context.Background(), 0, func(uuid.UUID) bool { return true }); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, r.d, sb.Ref, runner.MacOSVMDiskRemoved, "")
	if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
		t.Fatalf("run directory left after the sweep: %v", err)
	}
}

// The offline queue's path calls KillSandbox directly; it records removed the same way.
func TestMacVMDiskKillRecordsRemoved(t *testing.T) {
	r := newMacRig(t)
	sb, _ := createMac(t, r)
	if err := r.d.KillSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatal(err)
	}
	wantDisk(t, r.d, sb.Ref, runner.MacOSVMDiskRemoved, "")
}

// A Linux VM run and a container run record no report.
func TestMacVMDiskNoneForOtherKinds(t *testing.T) {
	ctx := context.Background()
	vm := newVMRig(t)
	vsb, err := vm.d.CreateSandbox(ctx, vmSpec())
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.d.StopSandbox(ctx, vsb.Ref); err != nil {
		t.Fatal(err)
	}
	d := newWithClient(newFakeDocker(), Config{ProxyImage: "wardyn-proxy:dev"})
	csb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.StopSandbox(ctx, csb.Ref); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		d   *Driver
		ref string
	}{"linux_vm": {vm.d, vsb.Ref}, "container": {d, csb.Ref}} {
		if all := c.d.MacOSVMDisks(); all != nil {
			t.Errorf("%s: held reports %+v, want none", name, all)
		}
		if got, ok := c.d.MacOSVMDisk(c.ref); ok {
			t.Errorf("%s: report %+v, want none", name, got)
		}
	}
}

// A report older than macOSVMDiskKeep is left out, and forgotten.
func TestMacVMDiskPrunesOldReports(t *testing.T) {
	d := newWithClient(newFakeDocker(), Config{ProxyImage: "wardyn-proxy:dev"})
	id := uuid.New()
	d.macDisks.Store(id, runner.MacOSVMDisk{RunID: id, State: runner.MacOSVMDiskRemoved, At: time.Now().Add(-7 * time.Hour)})
	if all := d.MacOSVMDisks(); len(all) != 0 {
		t.Fatalf("held reports %+v, want the 7-hour-old one left out", all)
	}
	n := 0
	d.macDisks.Range(func(any, any) bool { n++; return true })
	if n != 0 {
		t.Fatalf("%d reports still in the map, want it forgotten", n)
	}
}

// Removed is final: a later kept never replaces it, kept turns into removed, and racing writers end on removed.
func TestMacVMDiskRemovedIsFinal(t *testing.T) {
	d := newWithClient(newFakeDocker(), Config{ProxyImage: "wardyn-proxy:dev"})
	read := func(id uuid.UUID) runner.MacOSVMDisk {
		v, ok := d.macDisks.Load(id)
		if !ok {
			t.Fatalf("no report for %s", id)
		}
		return v.(runner.MacOSVMDisk)
	}

	id := uuid.New()
	d.recordMacOSVMDisk(id, runner.MacOSVMDiskRemoved, "")
	first := read(id)
	d.recordMacOSVMDisk(id, runner.MacOSVMDiskKept, runner.MacOSVMDiskHelperAlive)
	if got := read(id); got != first {
		t.Fatalf("after a later kept: %+v, want the first removed %+v", got, first)
	}

	id2 := uuid.New()
	d.recordMacOSVMDisk(id2, runner.MacOSVMDiskKept, runner.MacOSVMDiskRemoveFailed)
	d.recordMacOSVMDisk(id2, runner.MacOSVMDiskRemoved, "")
	if got := read(id2); got.State != runner.MacOSVMDiskRemoved || got.Reason != "" {
		t.Fatalf("kept then removed: %+v, want removed", got)
	}

	id3 := uuid.New()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				d.recordMacOSVMDisk(id3, runner.MacOSVMDiskRemoved, "")
			} else {
				d.recordMacOSVMDisk(id3, runner.MacOSVMDiskKept, runner.MacOSVMDiskHelperAlive)
			}
		}()
	}
	wg.Wait()
	if got := read(id3); got.State != runner.MacOSVMDiskRemoved {
		t.Fatalf("after racing writers: %+v, want removed", got)
	}
}

// The prune read an expired report, then a sweep stored a fresh one for the same run: forgetting what the prune
// saw leaves the fresh report in place.
func TestMacVMDiskPruneKeepsAFreshReportStoredAfterItsRead(t *testing.T) {
	d := newWithClient(newFakeDocker(), Config{ProxyImage: "wardyn-proxy:dev"})
	id := uuid.New()
	d.macDisks.Store(id, runner.MacOSVMDisk{RunID: id, State: runner.MacOSVMDiskKept, At: time.Now().Add(-7 * time.Hour)})
	seen, _ := d.macDisks.Load(id)
	d.macDisks.Store(id, runner.MacOSVMDisk{RunID: id, State: runner.MacOSVMDiskRemoved, At: time.Now()})
	d.forgetMacOSVMDisk(id, seen)
	v, ok := d.macDisks.Load(id)
	if !ok || v.(runner.MacOSVMDisk).State != runner.MacOSVMDiskRemoved {
		t.Fatalf("report = %+v (%v), want the fresh removed one kept", v, ok)
	}
}

// The same interleaving through the prune itself: MacOSVMDisks reads an expired report, and a sweep stores a
// fresh one before the prune forgets it. The fresh report is still held afterwards.
func TestMacVMDisksPruneKeepsAReportStoredBetweenItsReadAndItsForget(t *testing.T) {
	d := newWithClient(newFakeDocker(), Config{ProxyImage: "wardyn-proxy:dev"})
	id := uuid.New()
	stale := runner.MacOSVMDisk{RunID: id, State: runner.MacOSVMDiskKept, At: time.Now().Add(-7 * time.Hour)}
	fresh := runner.MacOSVMDisk{RunID: id, State: runner.MacOSVMDiskRemoved, At: time.Now()}
	d.macDisks.Store(id, stale)
	afterMacOSVMDiskRead = func() { d.macDisks.Store(id, fresh) }
	t.Cleanup(func() { afterMacOSVMDiskRead = nil })
	if all := d.MacOSVMDisks(); len(all) != 0 {
		t.Fatalf("held reports %+v, want the expired one left out", all)
	}
	if v, ok := d.macDisks.Load(id); !ok || v.(runner.MacOSVMDisk) != fresh {
		t.Fatalf("report = %+v (%v), want the fresh one kept", v, ok)
	}
}

// A stop, a kill or a lease end that sees the helper outlive its kill is not answered as done: the VM is
// not known to have stopped. Once the helper has exited, the same call ends the run.
func TestMacVMStopWithTheHelperAliveIsNotDone(t *testing.T) {
	for name, stop := range map[string]func(*Driver, string) error{
		"stop": func(d *Driver, ref string) error { return d.StopSandbox(context.Background(), ref) },
		"kill": func(d *Driver, ref string) error { return d.KillSandbox(context.Background(), ref) },
		"end":  func(d *Driver, ref string) error { return d.EndSandbox(context.Background(), ref) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newMacRig(t)
			r.c.helperWait = 100 * time.Millisecond
			sb, spec := createMac(t, r)
			r.host.mu.Lock()
			r.host.pinned = map[int]bool{macHelperPID: true}
			r.host.mu.Unlock()
			err := stop(r.d, sb.Ref)
			unconfirmed := (*runner.TeardownUnconfirmedError)(nil)
			if !errors.Is(err, errMacVMHelperAlive) || !errors.As(err, &unconfirmed) || runner.KeptDespiteAWSCacheWipe(context.Background(), sb.Ref, err) == nil {
				t.Fatalf("with the helper alive = %v, want errMacVMHelperAlive", err)
			}
			r.host.mu.Lock()
			r.host.pinned = nil
			r.host.mu.Unlock()
			r.host.gone(macHelperPID)
			if err := stop(r.d, sb.Ref); runner.KeptDespiteAWSCacheWipe(context.Background(), sb.Ref, err) != nil {
				t.Fatalf("once the helper exited = %v, want the run ended", err)
			}
			if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
				t.Fatalf("run directory left once the helper exited: %v", err)
			}
		})
	}
}

// A runner restarted with macOS VMs off still finds a VM started before, and its end stops it. The end is
// answered as done only then: with no ledger to say the helper is gone, or with a run.json that cannot be read
// while the helper lives, it is unconfirmed and the run directory stays. A start is refused throughout.
func TestMacVMEndAfterARestartWithMacVMsOff(t *testing.T) {
	for name, stop := range map[string]func(d *Driver, ref string) error{
		"end":    func(d *Driver, ref string) error { return d.EndSandbox(context.Background(), ref) },
		"end at": func(d *Driver, ref string) error { return d.EndSandboxAt(context.Background(), ref, 1) },
		"stop":   func(d *Driver, ref string) error { return d.StopSandbox(context.Background(), ref) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newMacRig(t)
			sb, spec := createMac(t, r)
			restart := func(l *admission.Ledger) *Driver {
				d := newWithClient(r.f, Config{ProxyImage: "wardyn-proxy:dev"})
				if err := d.EnableMacVM(&MacVMConfig{Layout: r.c.Layout, Ledger: l, Host: r.host, RunnerID: r.c.RunnerID,
					SockRoot: r.c.SockRoot, sockFstat: r.c.sockFstat, sweepSock: r.c.sweepSock, EndOnly: true}); err != nil {
					t.Fatal(err)
				}
				return d
			}
			answer := func(d *Driver) error {
				return runner.KeptDespiteAWSCacheWipe(context.Background(), sb.Ref, stop(d, sb.Ref))
			}
			unconfirmed := (*runner.TeardownUnconfirmedError)(nil)

			d := restart(r.c.Ledger)
			if st, err := d.Status(context.Background(), sb.Ref); err != nil || st.State != types.RunRunning {
				t.Fatalf("status after the restart = %+v, %v; want running", st, err)
			}
			if _, err := d.CreateSandbox(context.Background(), macSpec()); err == nil || !strings.Contains(err.Error(), "does not offer macOS VM") {
				t.Fatalf("a start with macOS VMs off = %v, want refused", err)
			}
			conf := filepath.Join(r.c.runDir(spec.RunID), macvm.RunConfigFile)
			good, err := os.ReadFile(conf)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(conf, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := answer(d); !errors.As(err, &unconfirmed) {
				t.Fatalf("with run.json unreadable and the helper alive = %v, want unconfirmed", err)
			}
			if err := os.WriteFile(conf, good, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := answer(restart(nil)); !errors.As(err, &unconfirmed) {
				t.Fatalf("with no ledger = %v, want unconfirmed", err)
			}
			if _, err := os.Lstat(conf); err != nil {
				t.Fatalf("the run directory went with the VM not known to have stopped: %v", err)
			}
			if err := answer(restart(r.c.Ledger)); err != nil {
				t.Fatalf("with the ledger back = %v, want the run ended", err)
			}
			if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
				t.Fatalf("run directory left after the end: %v", err)
			}
			if held := r.held(t); len(held) != 0 {
				t.Fatalf("entries left after the end: %+v", held)
			}
			r.f.fakeDocker.mu.Lock()
			defer r.f.fakeDocker.mu.Unlock()
			if c := r.f.containers[vmnetName(spec.RunID)]; c == nil || !c.removed {
				t.Fatalf("the VM's network relay after the end: %+v, want removed", c)
			}
		})
	}
}

// A run whose own ledger entry cannot be read is not known to have stopped: its end is unconfirmed and its
// directory stays, with or without a readable run.json, until the entry reads again. Another entry that cannot
// be read does not hold up the end of a run whose own entry can.
func TestMacVMEndWithAnUnreadableLedgerEntry(t *testing.T) {
	r := newMacRig(t)
	r.c.helperWait = 100 * time.Millisecond
	sb, spec := createMac(t, r)
	dir := r.c.runDir(spec.RunID)
	cfg, err := macvm.ReadRunConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	entry, conf := filepath.Join(r.ledger, "e-"+cfg.LedgerEntry+".json"), filepath.Join(dir, macvm.RunConfigFile)
	wholeEntry, err := os.ReadFile(entry)
	if err != nil {
		t.Fatal(err)
	}
	wholeConf, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, b []byte) {
		t.Helper()
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	end := func() error {
		return runner.KeptDespiteAWSCacheWipe(context.Background(), sb.Ref, r.d.EndSandbox(context.Background(), sb.Ref))
	}
	r.host.mu.Lock()
	r.host.pinned = map[int]bool{macHelperPID: true}
	r.host.mu.Unlock()
	unconfirmed := (*runner.TeardownUnconfirmedError)(nil)

	write(entry, []byte("{"))
	if err := end(); !errors.As(err, &unconfirmed) {
		t.Fatalf("with the run's entry unreadable = %v, want unconfirmed", err)
	}
	wantDisk(t, r.d, sb.Ref, runner.MacOSVMDiskKept, runner.MacOSVMDiskHelperAlive)
	write(conf, []byte("{"))
	if err := end(); !errors.As(err, &unconfirmed) {
		t.Fatalf("with run.json unreadable too = %v, want unconfirmed", err)
	}
	write(conf, wholeConf)
	if n, err := r.d.sweepMacVMOrphans(context.Background(), time.Now(), func(uuid.UUID) bool { return true }); n != 0 || err != nil {
		t.Fatalf("the orphan sweep cleaned %d (%v), want 0", n, err)
	}
	if _, err := os.Lstat(conf); err != nil {
		t.Fatalf("the run directory went with the VM not known to have stopped: %v", err)
	}

	write(entry, wholeEntry)
	write(filepath.Join(r.ledger, "e-other.json"), []byte("{"))
	r.host.mu.Lock()
	r.host.pinned = nil
	r.host.mu.Unlock()
	r.host.gone(macHelperPID)
	if err := end(); err != nil {
		t.Fatalf("with only another entry unreadable = %v, want the run ended", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("run directory left after the end: %v", err)
	}
	if held := r.held(t); len(held) != 0 {
		t.Fatalf("entries left after the end: %+v", held)
	}
}

// A macOS VM reads as stopped only once its helper is known gone. A restarted runner that cannot read its run.json,
// or one whose helper's socket is missing, answers no state while the ledger shows the helper alive or cannot say,
// and stopped once the helper has exited.
func TestMacVMStatusIsStoppedOnlyOnceTheHelperIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		hide    func(t *testing.T, r *macRig, runID uuid.UUID)
		restart bool
	}{
		"run.json unreadable after a restart": {restart: true, hide: func(t *testing.T, r *macRig, runID uuid.UUID) {
			if err := os.WriteFile(filepath.Join(r.c.runDir(runID), macvm.RunConfigFile), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"no control socket": {hide: func(t *testing.T, r *macRig, runID uuid.UUID) {
			if err := os.Remove(filepath.Join(r.c.sockDir(runID), macvm.ControlSock)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newMacRig(t)
			sb, spec := createMac(t, r)
			d := r.d
			if tc.restart {
				d = newWithClient(r.f, Config{ProxyImage: "wardyn-proxy:dev"})
				if err := d.EnableMacVM(&MacVMConfig{Layout: r.c.Layout, Ledger: r.c.Ledger, Host: r.host, RunnerID: r.c.RunnerID,
					SockRoot: r.c.SockRoot, sockFstat: r.c.sockFstat, sweepSock: r.c.sweepSock, EndOnly: true}); err != nil {
					t.Fatal(err)
				}
			}
			tc.hide(t, r, spec.RunID)
			want := func(when string, state types.RunState) {
				t.Helper()
				if st, err := d.Status(context.Background(), sb.Ref); err != nil || st.State != state {
					t.Fatalf("%s: status %+v, %v; want state %q", when, st, err, state)
				}
				if st, err := d.AgentStatus(context.Background(), sb.Ref, "guest-exec"); state == "" && (err != nil || st.State != "") {
					t.Fatalf("%s: agent status %+v, %v; want no state", when, st, err)
				}
			}
			want("with the helper alive", "")
			held := r.held(t)
			if len(held) != 1 {
				t.Fatalf("entries %+v", held)
			}
			entry := filepath.Join(r.ledger, "e-"+held[0].ID+".json")
			whole, err := os.ReadFile(entry)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(entry, []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
			r.host.gone(macHelperPID)
			want("with the ledger entry unreadable", "")
			if err := os.WriteFile(entry, whole, 0o644); err != nil {
				t.Fatal(err)
			}
			want("with the helper gone", types.RunStopped)
		})
	}
}
