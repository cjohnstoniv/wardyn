// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

const refusalLine = helperFailurePrefix + `macvm: base item corp-ca (file): guestagent: 403 Forbidden: "guestagent: tools mode refuses: /bin/mkdir with 4 arguments"` + "\n"

// failedBaseRig is a Mac with one other base, whose derivation's helper (stubbed) writes helperWrote to the
// derivation log and ends.
type failedBaseRig struct {
	t           *testing.T
	m           *macOSVMs
	man         macvm.Manifest
	dir         string
	started     int
	helperWrote string
	clock       time.Time
}

func newFailedBaseRig(t *testing.T) *failedBaseRig {
	t.Helper()
	m := newMacLedgerRig(t).open(t)
	f := &failedBaseRig{t: t, m: m, dir: t.TempDir()}
	f.writeList("a")
	m.bases.dir = f.dir
	f.clock = time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	m.bases.now = func() time.Time { return f.clock }
	m.bases.start = func(macvm.BaseVariant, macvm.Manifest) error {
		f.started++
		return f.append(f.helperWrote)
	}
	f.man, _ = macvm.ReadManifest(m.layout.BaseDir(0))
	return f
}

// writeList sets the base's install list; another letter is another list.
func (f *failedBaseRig) writeList(c string) {
	f.t.Helper()
	list := `{"version":1,"items":[{"kind":"pkg","name":"xcode","path":"/opt/x.pkg","sha256":"` + strings.Repeat(c, 64) + `"}]}`
	if err := os.WriteFile(filepath.Join(f.dir, "xcode-16.json"), []byte(list), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *failedBaseRig) append(s string) error {
	fh, err := os.OpenFile(filepath.Join(f.m.layout.Root, deriveBaseLog), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer fh.Close()
	_, err = fh.WriteString(s)
	return err
}

func (f *failedBaseRig) base() runnerwire.MacVMDerivedBase {
	f.t.Helper()
	got := f.m.derivedBases(f.man)
	if len(got) != 1 {
		f.t.Fatalf("bases %+v", got)
	}
	return got[0]
}

// settle reads the caps until the derivation has been started and has ended.
func (f *failedBaseRig) settle() runnerwire.MacVMDerivedBase {
	f.t.Helper()
	f.base()
	waitStarted(f.t, f.m)
	return f.base()
}

// restart is a runnerd restart: what it holds in memory is gone, what is on disk stays.
func (f *failedBaseRig) restart() {
	f.m.mu.Lock()
	f.m.bases.failed, f.m.bases.asked = nil, ""
	f.m.mu.Unlock()
}

// A derivation the guest refuses for good is attempted once: the base reads failed with the refused item
// and the guest's words, nothing starts again, and a restart of runnerd keeps that.
func TestMacOSVMTerminalRefusalIsKeptAndNotRetried(t *testing.T) {
	f := newFailedBaseRig(t)
	f.helperWrote = refusalLine
	got := f.settle()
	want := "file item corp-ca: guestagent: tools mode refuses: /bin/mkdir with 4 arguments"
	if got.State != runnerwire.MacVMDerivedFailed || got.Reason != want {
		t.Fatalf("base %+v, want failed with %q", got, want)
	}
	for range 3 {
		f.base()
	}
	f.restart()
	if got = f.base(); got.State != runnerwire.MacVMDerivedFailed || got.Reason != want {
		t.Fatalf("after a restart %+v", got)
	}
	if f.started != 1 {
		t.Fatalf("%d derivations started, want 1", f.started)
	}
	fi, err := os.Stat(filepath.Join(f.m.layout.Root, derivedFailedFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("kept refusal: %v %v", fi, err)
	}
	var out strings.Builder
	macOSVMStatus{State: runnerwire.MacVMBaseReady, Bases: []runnerwire.MacVMDerivedBase{got}}.writeText(&out)
	if !strings.Contains(out.String(), "other base xcode-16: failed — "+want+"\n") || !strings.Contains(out.String(), failedBaseHint) || strings.Contains(out.String(), "rebuilding") {
		t.Fatalf("status text:\n%s", out.String())
	}
}

// The base's list changing clears the refusal for one fresh attempt, which, refused again, is kept again.
// A Standard tools update that leaves the guest agent as it was (tools.json's tried_at moves) does not clear it;
// a new guest agent does.
func TestMacOSVMTerminalRefusalClearsOnAListOrAgentChange(t *testing.T) {
	f := newFailedBaseRig(t)
	f.helperWrote = refusalLine
	f.settle()
	f.writeList("b")
	if got := f.base(); got.State != runnerwire.MacVMDerivedRebuilding {
		t.Fatalf("after a list change %+v, want rebuilding", got)
	}
	if got := f.settle(); got.State != runnerwire.MacVMDerivedFailed || !strings.Contains(got.Reason, "tools mode refuses") {
		t.Fatalf("second attempt %+v", got)
	}
	f.base()
	if f.started != 2 {
		t.Fatalf("%d derivations started, want 2", f.started)
	}
	for _, at := range []time.Time{f.clock, f.clock.Add(time.Hour)} {
		writeToolsRecord(t, f.m.layout.BaseDir(0), macvm.ToolsRecord{Harnesses: []string{"none"}, TriedAt: at})
		f.restart()
		f.man, _ = macvm.ReadManifest(f.m.layout.BaseDir(0))
		if got := f.base(); got.State != runnerwire.MacVMDerivedFailed || !strings.Contains(got.Reason, "tools mode refuses") {
			t.Fatalf("after a tools update of Standard %+v, want failed", got)
		}
	}
	if f.started != 2 {
		t.Fatalf("%d derivations started after tools updates, want 2", f.started)
	}
	mf := filepath.Join(f.m.layout.BaseDir(0), macvm.ManifestFile)
	b, err := os.ReadFile(mf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mf, []byte(strings.Replace(string(b), `"agent_version":"1.0.0"`, `"agent_version":"1.0.1"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.man, _ = macvm.ReadManifest(f.m.layout.BaseDir(0))
	if got := f.base(); got.State != runnerwire.MacVMDerivedRebuilding {
		t.Fatalf("after a new guest agent %+v, want rebuilding", got)
	}
	waitStarted(t, f.m)
	if f.started != 3 {
		t.Fatalf("%d derivations started, want 3", f.started)
	}
}

// The caps' Reason holds at most maxBaseError bytes, whatever the item and the guest's words come to.
func TestMacOSVMTerminalRefusalReasonIsBounded(t *testing.T) {
	f := newFailedBaseRig(t)
	f.helperWrote = helperFailurePrefix + "macvm: base item " + strings.Repeat("n", 400) + " (file): guestagent: tools mode refuses: " + strings.Repeat("x", 900) + "\n"
	got := f.settle()
	if got.State != runnerwire.MacVMDerivedFailed || len(got.Reason) == 0 || len(got.Reason) > maxBaseError {
		t.Fatalf("base state %s, reason of %d bytes, want failed and 1 to %d", got.State, len(got.Reason), maxBaseError)
	}
}

// Any other end is transient: failed in this process without a kept refusal, and derived again after a restart.
// An earlier derivation's refusal in the same log is not this one's.
func TestMacOSVMTransientFailureIsRetriedAfterRestart(t *testing.T) {
	f := newFailedBaseRig(t)
	if err := f.append(refusalLine); err != nil {
		t.Fatal(err)
	}
	f.helperWrote = helperFailurePrefix + "macvm: base item xcode (pkg): installer exited 1\n"
	got := f.settle()
	if got.State != runnerwire.MacVMDerivedFailed || got.Reason != "" {
		t.Fatalf("base %+v, want failed without a refusal", got)
	}
	if _, err := os.Stat(filepath.Join(f.m.layout.Root, derivedFailedFile)); !os.IsNotExist(err) {
		t.Fatalf("a refusal was kept for a transient failure: %v", err)
	}
	f.restart()
	f.base()
	waitStarted(t, f.m)
	if f.started != 2 {
		t.Fatalf("%d derivations started, want 2", f.started)
	}
}

func TestTerminalFailure(t *testing.T) {
	for _, c := range []struct {
		msg, item, reason string
		ok                bool
	}{
		{strings.TrimSuffix(strings.TrimPrefix(refusalLine, helperFailurePrefix), "\n"), "file item corp-ca", "guestagent: tools mode refuses: /bin/mkdir with 4 arguments", true},
		{`macvm: the base items' stage directory: guestagent: tools mode refuses: /bin/mkdir with 4 arguments`, "the items' stage directory", "guestagent: tools mode refuses: /bin/mkdir with 4 arguments", true},
		{`macvm: base item x (file): guestagent: 422 Unprocessable Entity: "push /a: \"/a\" is /b: not a place a base item may write"`, "file item x", `push /a: "/a" is /b: not a place a base item may write`, true},
		{`macvm: base item x (pkg): installer exited 1`, "", "", false},
		{``, "", "", false},
	} {
		item, reason, ok := terminalFailure(c.msg)
		if item != c.item || reason != c.reason || ok != c.ok {
			t.Errorf("terminalFailure(%q) = %q, %q, %v; want %q, %q, %v", c.msg, item, reason, ok, c.item, c.reason, c.ok)
		}
	}
}

// A transient failure is derived again without a restart, after a wait that doubles from a minute to half an
// hour and then holds; the base reads failed meanwhile. A refusal the guest keeps making is never derived again,
// however many ticks and however long.
func TestMacOSVMTransientFailureIsRetriedWithBackoff(t *testing.T) {
	f := newFailedBaseRig(t)
	f.helperWrote = helperFailurePrefix + "macvm: base item xcode (pkg): installer exited 1\n"
	if got := f.settle(); got.State != runnerwire.MacVMDerivedFailed {
		t.Fatalf("base %+v", got)
	}
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		want := i + 1
		f.clock = f.clock.Add(wait - time.Second)
		for range 3 {
			if got := f.base(); got.State != runnerwire.MacVMDerivedFailed || f.started != want {
				t.Fatalf("wait %d, a second early: %+v after %d starts, want failed after %d", i, got, f.started, want)
			}
		}
		f.clock = f.clock.Add(time.Second)
		if got := f.base(); got.State != runnerwire.MacVMDerivedRebuilding {
			t.Fatalf("wait %d: %+v at the due time, want rebuilding", i, got)
		}
		waitStarted(t, f.m)
		if f.started != want+1 {
			t.Fatalf("wait %d: %d starts, want %d", i, f.started, want+1)
		}
		if got := f.base(); got.State != runnerwire.MacVMDerivedFailed {
			t.Fatalf("wait %d: %+v after the retry ended, want failed", i, got)
		}
	}
}

func TestMacOSVMTerminalRefusalIsNeverRetriedOnLaterTicks(t *testing.T) {
	f := newFailedBaseRig(t)
	f.helperWrote = refusalLine
	f.settle()
	for range 40 {
		f.clock = f.clock.Add(time.Hour)
		if got := f.base(); got.State != runnerwire.MacVMDerivedFailed {
			t.Fatalf("base %+v", got)
		}
	}
	if f.started != 1 {
		t.Fatalf("%d derivations started, want 1", f.started)
	}
}
