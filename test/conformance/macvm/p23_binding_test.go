// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build macvm_live

package macvmlive

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
)

// vzProc is one process of ps's table.
type vzProc struct {
	pid, ppid, uid int
	started        time.Time
	comm           string
}

var psLine = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(\d+)\s+(\w{3} \w{3}\s+\d+ \d+:\d+:\d+ \d{4})\s+(.*\S)\s*$`)

// vzProcs parses `ps -axo pid=,ppid=,uid=,lstart=,comm=` and keeps the framework's per-VM processes and the one
// process helperPID.
func vzProcs(out string, helperPID int) (vz []vzProc, helper *vzProc) {
	for _, l := range strings.Split(out, "\n") {
		m := psLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		at, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", m[4], time.Local)
		if err != nil {
			continue
		}
		p := vzProc{started: at, comm: m[5]}
		p.pid, _ = strconv.Atoi(m[1])
		p.ppid, _ = strconv.Atoi(m[2])
		p.uid, _ = strconv.Atoi(m[3])
		if p.pid == helperPID {
			c := p
			helper = &c
		}
		if strings.Contains(p.comm, "com.apple.Virtualization.VirtualMachine") {
			vz = append(vz, p)
		}
	}
	return vz, helper
}

// TestP23_ProcessBinding: whether anything an unprivileged runner can read ties a run's VM to its Virtualization
// process, which a measured cost figure would need. R reports a reserved figure and attributes no process, so this
// row decides nothing today: it records what a real Mac shows, as notices, and its summary row reads BINDING_FOUND or
// NO_BINDING, counted apart from PASS (NOT_RUN anywhere but the rented Mac, never PASS). A BINDING_FOUND only reopens a measured design, through
// the lead; such a design must also pass a check in which two guests swap load and each run's charged CPU follows its
// own guest. Distinct pids alone do not.
func TestP23_ProcessBinding(t *testing.T) {
	live(t)
	id := start(t, spec{})
	helper := helperStatus(t, id)
	vt, err := macvm.ReadVMTimes(runDir(t, id))
	if err != nil {
		t.Fatalf("the run's vmtimes.json: %v", err)
	}
	record(t, "vmtimes_started_at", time.UnixMicro(vt.StartedAt).UTC().Format(time.RFC3339Nano))
	record(t, "vmtimes_held_ns", vt.HeldNS)
	record(t, "vmtimes_boot_session", vt.BootSession)

	r := sh(t, 30*time.Second, "ps", "-axo", "pid=,ppid=,uid=,lstart=,comm=")
	keep(t, "ps.txt", []byte(r.out))
	vz, hp := vzProcs(r.out, helper.HelperPID)
	if hp == nil {
		t.Fatalf("no process %d (the run's helper) in the process table", helper.HelperPID)
	}
	record(t, "helper_pid", hp.pid)
	record(t, "helper_ppid", hp.ppid)
	record(t, "helper_started", hp.started.Format(time.RFC3339))
	mine, parented := 0, 0
	for _, p := range vz {
		record(t, "vz_process", p.comm+" pid="+strconv.Itoa(p.pid)+" ppid="+strconv.Itoa(p.ppid)+" uid="+strconv.Itoa(p.uid)+
			" started="+p.started.Format(time.RFC3339)+" ahead_of_start_s="+strconv.FormatFloat(time.UnixMicro(vt.StartedAt).Sub(p.started).Seconds(), 'f', 0, 64))
		if p.uid != os.Getuid() {
			continue
		}
		mine++
		if p.ppid == hp.pid {
			parented++
		}
	}
	t.Logf("NOTICE: when the process appears relative to NewMachine is not observable from here; its start and vmtimes.json's started_at (taken just after Start) are recorded above")
	verdict := "NO_BINDING"
	if mine == 1 && parented == 1 {
		verdict = "BINDING_FOUND"
	}
	t.Logf(diagnosticMarker+"%s: %d Virtualization processes of this uid, %d with the helper as parent; no measured figure is built on this", verdict, mine, parented)

	t.Run("host_sleep", func(t *testing.T) {
		if !cfg.prompts {
			untested(t, "needs a person to sleep the Mac across the run: run with WARDYN_MACVM_PROMPTS=1")
		}
		before, err := macvm.ReadVMTimes(runDir(t, id))
		if err != nil {
			t.Fatal(err)
		}
		doStep(t, "Put the Mac to sleep for about a minute, wake it, then wait 30 seconds.")
		after, err := macvm.ReadVMTimes(runDir(t, id))
		if err != nil {
			t.Fatal(err)
		}
		wall := time.Duration(after.WrittenAt-before.WrittenAt) * time.Microsecond
		held := time.Duration(after.HeldNS - before.HeldNS)
		record(t, "wall_between_writes", wall)
		record(t, "held_between_writes", held)
		t.Logf("EVIDENCE: P23 host sleep: held_ns advanced %s while the wall clock advanced %s (equal means the monotonic clock counted sleep)", held, wall)
	})
}
