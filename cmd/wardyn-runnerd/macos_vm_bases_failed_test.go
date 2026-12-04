// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
}

func newFailedBaseRig(t *testing.T) *failedBaseRig {
	t.Helper()
	m := newMacLedgerRig(t).open(t)
	f := &failedBaseRig{t: t, m: m, dir: t.TempDir()}
	f.writeList("a")
	m.bases.dir = f.dir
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

// The base's list changing clears the refusal for one fresh attempt, which, refused again, is kept again;
// Standard changing does the same.
func TestMacOSVMTerminalRefusalClearsOnAChange(t *testing.T) {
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
	writeToolsRecord(t, f.m.layout.BaseDir(0), macvm.ToolsRecord{Harnesses: []string{"none"}})
	f.restart()
	if got := f.base(); got.State != runnerwire.MacVMDerivedRebuilding {
		t.Fatalf("after Standard changed %+v, want rebuilding", got)
	}
	waitStarted(t, f.m)
	if f.started != 3 {
		t.Fatalf("%d derivations started, want 3", f.started)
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
