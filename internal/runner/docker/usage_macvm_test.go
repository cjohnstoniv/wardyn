// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// macUsageRun is a macOS VM run as the reading sees it: a ledger entry whose helper is claimed and alive, and a run.json
// naming the entry. It has no helper process of its own, so nothing writes vmtimes.json but the test.
func (r *macRig) macUsageRun(t *testing.T, cpus int, mem uint64) (uuid.UUID, admission.Entry) {
	t.Helper()
	runID := uuid.New()
	e, err := r.c.Ledger.Admit(admission.Request{Kind: admission.KindRun, RunID: runID.String(), GuestCPUs: cpus, GuestMemory: mem,
		DiskReserve: admission.RunDiskReservation(macvm.BaseDiskBytes), OwnerPID: os.Getpid(), OwnerStart: 1})
	if err != nil {
		t.Fatal(err)
	}
	r.host.set(admission.Proc{PID: macHelperPID, UID: 501, Start: 7, Name: admission.HelperProcess})
	if _, err := r.c.Ledger.ClaimHelper(e.ID, macHelperPID, 7); err != nil {
		t.Fatal(err)
	}
	if err := macvm.WriteRunConfig(r.c.runDir(runID), macvm.RunConfig{RunID: runID.String(), BaseDir: r.c.Layout.BaseDir(0), CPUs: cpus,
		MemoryMiB: mem >> 20, Identity: macvm.IdentityFresh, RunnerID: r.c.RunnerID, LedgerEntry: e.ID}); err != nil {
		t.Fatal(err)
	}
	return runID, e
}

// putVMTimes writes the run's vmtimes.json as the helper would.
func (r *macRig) putVMTimes(t *testing.T, runID uuid.UUID, v macvm.VMTimes) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.c.runDir(runID), macvm.VMTimesFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// sampleMac reads the run's usage once.
func (r *macRig) sampleMac(t *testing.T, runID uuid.UUID) (runner.SandboxUsage, bool) {
	t.Helper()
	got, err := r.d.SampleUsage(context.Background(), []string{SandboxRef(runID)})
	if err != nil {
		t.Fatal(err)
	}
	u, ok := got[SandboxRef(runID)]
	return u, ok
}

// onePart is the reserved reading's one counter part, which every reading must be.
func onePart(t *testing.T, u runner.SandboxUsage) runner.UsagePart {
	t.Helper()
	if !u.Reserved || !u.Complete || len(u.Parts) != 1 || u.Parts[0].CPUSecondsTotal == nil || u.Parts[0].CPUCores != nil {
		t.Fatalf("not one reserved counter part: %+v", u)
	}
	return u.Parts[0]
}

func startedMacTimes(held time.Duration) macvm.VMTimes {
	now := time.Now()
	return macvm.VMTimes{HeldNS: int64(held), BootSession: "boot-1", StartedAt: now.Add(-held).UnixMicro(), WrittenAt: now.UnixMicro()}
}

// 4 vCPUs held for 300 s are 1200 CPU-seconds and the entry's memory; the reading is reserved, whole, one part.
func TestSampleUsage_MacRefReserved(t *testing.T) {
	r := newMacRig(t)
	runID, e := r.macUsageRun(t, 4, 8<<30)
	r.putVMTimes(t, runID, startedMacTimes(300*time.Second))
	u, ok := r.sampleMac(t, runID)
	if !ok {
		t.Fatal("no reading for a live macOS VM run")
	}
	p := onePart(t, u)
	if math.Abs(*p.CPUSecondsTotal-1200) > 1e-9 || p.WorkingSetBytes != 8<<30 || p.Instance != "reserved:"+e.ID || p.At.IsZero() || u.Omitted != 0 {
		t.Fatalf("reading %+v part %+v, want 1200 CPU-seconds and 8 GiB held", u, p)
	}
}

func TestSampleUsage_MacRefNoEntryNoReading(t *testing.T) {
	r := newMacRig(t)
	runID, e := r.macUsageRun(t, 4, 8<<30)
	r.putVMTimes(t, runID, startedMacTimes(60*time.Second))
	if _, ok := r.sampleMac(t, runID); !ok {
		t.Fatal("no reading with an entry")
	}
	// No ledger entry: the helper's entry is gone.
	if err := os.Remove(filepath.Join(r.ledger, "e-"+e.ID+".json")); err != nil {
		t.Fatal(err)
	}
	if u, ok := r.sampleMac(t, runID); ok {
		t.Fatalf("a reading with no ledger entry: %+v", u)
	}
	// No vCPUs recorded, and no start time, are no reading either.
	r2 := newMacRig(t)
	runID2, _ := r2.macUsageRun(t, 1, 8<<30)
	r2.putVMTimes(t, runID2, startedMacTimes(60*time.Second))
	cfg, _ := readMacRun(r2.c.runDir(runID2), runID2)
	ents, _ := os.ReadDir(r2.ledger)
	for _, de := range ents {
		if de.Name() == "e-"+cfg.LedgerEntry+".json" {
			b, _ := os.ReadFile(filepath.Join(r2.ledger, de.Name()))
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			m["guest_cpus"] = 0
			b, _ = json.Marshal(m)
			if err := os.WriteFile(filepath.Join(r2.ledger, de.Name()), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if u, ok := r2.sampleMac(t, runID2); ok {
		t.Fatalf("a reading with no vCPUs: %+v", u)
	}
	r.putVMTimes(t, runID, macvm.VMTimes{HeldNS: int64(time.Minute)})
	if u, ok := r.sampleMac(t, runID); ok {
		t.Fatalf("a reading with no start time: %+v", u)
	}
}

// The held time is taken as written: a file written an hour ago holds 120 s, and the reading never adds the hour.
func TestSampleUsage_MacRefNoExtrapolation(t *testing.T) {
	r := newMacRig(t)
	runID, _ := r.macUsageRun(t, 4, 8<<30)
	v := startedMacTimes(120 * time.Second)
	v.WrittenAt = time.Now().Add(-time.Hour).UnixMicro()
	v.StartedAt = time.Now().Add(-time.Hour - 120*time.Second).UnixMicro()
	r.putVMTimes(t, runID, v)
	u, ok := r.sampleMac(t, runID)
	if !ok {
		t.Fatal("no reading")
	}
	if got := *onePart(t, u).CPUSecondsTotal; math.Abs(got-480) > 1e-9 {
		t.Fatalf("CPU-seconds %v, want exactly 4 x 120 = 480", got)
	}
}

// A helper that died with no final write leaves the figure at its last write, for every later reading.
func TestVMTimes_DeadHelperFrozen(t *testing.T) {
	r := newMacRig(t)
	runID, _ := r.macUsageRun(t, 4, 8<<30)
	r.putVMTimes(t, runID, startedMacTimes(90*time.Second))
	r.host.gone(macHelperPID)
	if cfg, err := readMacRun(r.c.runDir(runID), runID); err != nil {
		t.Fatal(err)
	} else if e, ok, _ := r.c.entry(cfg.LedgerEntry); !ok || r.c.helperAlive(e) {
		t.Fatalf("the helper should be gone with its entry still held: %+v %v", e, ok)
	}
	var totals []float64
	for range 3 {
		u, ok := r.sampleMac(t, runID)
		if !ok {
			t.Fatal("no reading for a run whose helper died")
		}
		totals = append(totals, *onePart(t, u).CPUSecondsTotal)
		time.Sleep(10 * time.Millisecond)
	}
	if totals[0] != 360 || totals[1] != totals[0] || totals[2] != totals[0] {
		t.Fatalf("readings %v, want 360 three times", totals)
	}
}

// macBootHost is the rig's host with a boot session that a test moves, as a reboot does.
type macBootHost struct {
	*macTestHost
	sm      sync.Mutex
	session string
}

func (h *macBootHost) BootSession() (string, error) {
	h.sm.Lock()
	defer h.sm.Unlock()
	return h.session, nil
}

func (h *macBootHost) setSession(s string) { h.sm.Lock(); h.session = s; h.sm.Unlock() }

func (r *macRig) openOn(t *testing.T, h admission.Host, uid int, runnerID string) *admission.Ledger {
	t.Helper()
	l, err := admission.Open(admission.Config{Dir: r.ledger, UID: uid, RunnerID: runnerID, Host: h, DockerMemoryBytes: 8 << 30, Volume: r.ledger, FileOwner: r.owner,
		Fstat: func(fd int, _ string) (unix.Stat_t, error) {
			var st unix.Stat_t
			err := unix.Fstat(fd, &st)
			st.Uid, st.Gid = 0, 0
			return st, err
		}})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// A disk-only debt holds no CPU or memory, and the helper is long gone: its reading stays at the last held time. Once
// the Mac reboots the ledger no longer counts the entry at all, so there is no reading, and no time for the gap is
// ever added.
func TestVMTimes_DebtAfterRebootFrozen(t *testing.T) {
	r := newMacRig(t)
	bh := &macBootHost{macTestHost: r.host, session: "boot-A"}
	r.c.Host = bh
	r.c.Ledger = r.openOn(t, bh, 501, "runner-a")
	runID, e := r.macUsageRun(t, 4, 8<<30)
	if e.BootSession != "boot-A" {
		t.Fatalf("the entry records boot %q, want boot-A", e.BootSession)
	}
	v := startedMacTimes(120 * time.Second)
	v.BootSession = "boot-A"
	r.putVMTimes(t, runID, v)

	// The login ended: helper and runner are gone, and another login tombstones the entry, leaving its disk as a debt.
	r.host.gone(macHelperPID)
	r.host.gone(os.Getpid())
	if n, err := r.openOn(t, bh, 502, "runner-b").Sweep(); n != 1 || err != nil {
		t.Fatalf("other login's sweep = %d, %v", n, err)
	}
	r.mu.Lock()
	r.owners["e-"+e.ID+".json.tombstone"] = 502
	r.mu.Unlock()
	if debts, _ := r.c.Ledger.Debts(); len(debts) != 1 || debts[0].ID != e.ID {
		t.Fatalf("the entry is not a debt: %+v", debts)
	}
	before, ok := r.sampleMac(t, runID)
	if !ok || *onePart(t, before).CPUSecondsTotal != 480 {
		t.Fatalf("a debt's reading %+v %v, want its last held time, 4 x 120 = 480", before, ok)
	}

	// The Mac reboots: the entry is from an earlier boot.
	bh.setSession("boot-B")
	if !admission.EarlierBoot(bh, e) {
		t.Fatal("the entry should read as from an earlier boot")
	}
	if u, ok := r.sampleMac(t, runID); ok {
		if got := *onePart(t, u).CPUSecondsTotal; got > 480 {
			t.Fatalf("after the reboot the reading grew to %v CPU-seconds", got)
		}
	}
}

func TestSampleUsage_MacRefBadFileNoReading(t *testing.T) {
	r := newMacRig(t)
	runID, _ := r.macUsageRun(t, 4, 8<<30)
	path := filepath.Join(r.c.runDir(runID), macvm.VMTimesFile)
	if _, ok := r.sampleMac(t, runID); ok {
		t.Fatal("a reading with no vmtimes.json")
	}
	for name, body := range map[string]string{
		"not json":      "{held_ns:",
		"empty":         "",
		"wrong type":    `{"held_ns":"soon","started_at":1}`,
		"negative held": `{"held_ns":-5,"started_at":1}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if u, ok := r.sampleMac(t, runID); ok {
			t.Fatalf("%s: a reading from a bad file: %+v", name, u)
		}
	}
}

// The relay container of a macOS VM run is never added to its reserved figure, and its stats are not read.
func TestSampleUsage_MacRefNoRelayPart(t *testing.T) {
	r := newMacRig(t)
	runID, e := r.macUsageRun(t, 4, 8<<30)
	r.putVMTimes(t, runID, startedMacTimes(10*time.Second))
	f := r.f.fakeDocker
	f.stats = map[string]container.StatsResponse{}
	f.listItems = []container.Summary{usageSummary("relay1", runID, componentVMNet), usageSummary("proxy1", runID, componentProxy)}
	seedStats(f, "relay1", 5_000_000_000, 100, nil, time.Now())
	seedStats(f, "proxy1", 5_000_000_000, 100, nil, time.Now())
	u, ok := r.sampleMac(t, runID)
	if !ok {
		t.Fatal("no reading")
	}
	if p := onePart(t, u); p.Instance != "reserved:"+e.ID || *p.CPUSecondsTotal != 40 {
		t.Fatalf("part %+v, want only the reserved 40 CPU-seconds", p)
	}
	f.mu.Lock()
	n := len(f.statsCalls)
	f.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d container stats reads for a macOS VM run", n)
	}
}

// A record that lost held_ns, or set it null, is no reading: read as 0 it would look like a counter that restarted, and
// the next good file would add the whole lifetime again. After it the figure picks up where it was.
func TestSampleUsage_MacRefHeldNSAbsentThenRecovers(t *testing.T) {
	r := newMacRig(t)
	runID, _ := r.macUsageRun(t, 4, 8<<30)
	r.putVMTimes(t, runID, startedMacTimes(100*time.Second))
	u, ok := r.sampleMac(t, runID)
	if !ok || *onePart(t, u).CPUSecondsTotal != 400 {
		t.Fatalf("first reading %+v %v, want 400 CPU-seconds", u, ok)
	}
	path := filepath.Join(r.c.runDir(runID), macvm.VMTimesFile)
	started := time.Now().Add(-time.Minute).UnixMicro()
	for name, body := range map[string]string{
		"absent": `{"started_at":` + strconv.FormatInt(started, 10) + `}`,
		"null":   `{"held_ns":null,"started_at":` + strconv.FormatInt(started, 10) + `}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if u, ok := r.sampleMac(t, runID); ok {
			t.Fatalf("%s: a reading from a record with no held_ns: %+v", name, u)
		}
	}
	r.putVMTimes(t, runID, startedMacTimes(150*time.Second))
	u, ok = r.sampleMac(t, runID)
	if !ok || *onePart(t, u).CPUSecondsTotal != 600 {
		t.Fatalf("recovered reading %+v %v, want 600 CPU-seconds", u, ok)
	}
	// An explicit 0 is a held time, not a missing one.
	r.putVMTimes(t, runID, startedMacTimes(0))
	if u, ok := r.sampleMac(t, runID); !ok || *onePart(t, u).CPUSecondsTotal != 0 {
		t.Fatalf("held_ns 0: %+v %v, want a reading of 0 CPU-seconds", u, ok)
	}
}

// noListerClient is the engine with no way to list containers; failListClient lists with an error.
type noListerClient struct{ dockerAPI }

type failListClient struct{ dockerAPI }

func (failListClient) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{}, errors.New("daemon unavailable")
}

// A macOS VM ref is read from the Mac's own records: a missing lister, or a daemon that fails to list, never costs it.
func TestSampleUsage_MacRefNeedsNoDocker(t *testing.T) {
	for name, wrap := range map[string]func(dockerAPI) dockerAPI{
		"no lister":    func(c dockerAPI) dockerAPI { return noListerClient{c} },
		"list failing": func(c dockerAPI) dockerAPI { return failListClient{c} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newMacRig(t)
			runID, _ := r.macUsageRun(t, 4, 8<<30)
			r.putVMTimes(t, runID, startedMacTimes(300*time.Second))
			r.d.cli = wrap(r.f)
			u, ok := r.sampleMac(t, runID) // fails the test on any error: a Mac-only request needs no daemon
			if !ok || *onePart(t, u).CPUSecondsTotal != 1200 {
				t.Fatalf("reading %+v %v, want 1200 CPU-seconds", u, ok)
			}
			// A mixed request keeps the Mac reading; a failed listing is still reported for the containers.
			other := SandboxRef(uuid.New())
			got, err := r.d.SampleUsage(context.Background(), []string{SandboxRef(runID), other})
			if mac, ok := got[SandboxRef(runID)]; !ok || *onePart(t, mac).CPUSecondsTotal != 1200 || len(got) != 1 {
				t.Fatalf("mixed request %+v, want only the Mac reading", got)
			}
			if (name == "list failing") != (err != nil) {
				t.Fatalf("mixed request error %v: want one only when the listing failed", err)
			}
			// A container-only request still fails when the daemon does.
			if _, err := r.d.SampleUsage(context.Background(), []string{other}); (name == "list failing") != (err != nil) {
				t.Fatalf("container-only request error %v", err)
			}
		})
	}
}
