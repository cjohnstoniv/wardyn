// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package vmsnapstate

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestThawMarker_WrittenWholeReadBackRemoved(t *testing.T) {
	state := t.TempDir()
	th := Thaw{RunID: uuid.New(), SnapshotID: uuid.New(), ContainerID: "c1"}
	p, err := WriteThaw(state, th)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Dir(p)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("thaws directory = %v, %v; want 0700", fi, err)
	}
	if tmps, _ := filepath.Glob(filepath.Join(state, thawsDir, "*.tmp-*")); len(tmps) != 0 {
		t.Fatalf("temporary files left: %q", tmps)
	}
	l := Capture(state)
	if len(l.Thaws) != 1 || l.Thaws[0] != (Marker{Path: p, Thaw: th}) {
		t.Fatalf("captured thaws = %+v", l.Thaws)
	}
	if err := RemoveThaw(p); err != nil {
		t.Fatal(err)
	}
	if err := RemoveThaw(p); err != nil {
		t.Fatalf("a second remove = %v, want nil", err)
	}
	if l := Capture(state); len(l.Thaws) != 0 {
		t.Fatalf("captured after remove = %+v", l.Thaws)
	}
}

func TestThawMarker_RefusesWhatCannotNameItsVM(t *testing.T) {
	state := t.TempDir()
	for _, th := range []Thaw{{SnapshotID: uuid.New(), ContainerID: "c"}, {RunID: uuid.New(), ContainerID: "c"}, {RunID: uuid.New(), SnapshotID: uuid.New()}} {
		if _, err := WriteThaw(state, th); err == nil {
			t.Errorf("WriteThaw(%+v) = nil, want an error", th)
		}
	}
	// A marker whose content names another run than its file, or that is not JSON, is reported as bad, invalid
	// (never a VM to thaw), and left in place.
	good := Thaw{RunID: uuid.New(), SnapshotID: uuid.New(), ContainerID: "c"}
	p, err := WriteThaw(state, good)
	if err != nil {
		t.Fatal(err)
	}
	other := thawPath(state, Thaw{RunID: uuid.New(), SnapshotID: good.SnapshotID})
	b, _ := os.ReadFile(p)
	if err := os.WriteFile(other, b, 0o600); err != nil {
		t.Fatal(err)
	}
	junk := filepath.Join(state, thawsDir, "junk.json")
	if err := os.WriteFile(junk, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := Capture(state)
	slices.Sort(l.BadThaws)
	wantBad := []string{other, junk}
	slices.Sort(wantBad)
	if len(l.Thaws) != 1 || l.Thaws[0].Path != p || !slices.Equal(l.BadThaws, wantBad) || l.ThawsErr != nil {
		t.Fatalf("captured thaws = %+v, bad %q, err %v; want only %s and bad %q", l.Thaws, l.BadThaws, l.ThawsErr, p, wantBad)
	}
	for _, f := range []string{other, junk} {
		if _, err := ReadThaw(f); !errors.Is(err, ErrInvalid) {
			t.Errorf("ReadThaw(%s) = %v, want ErrInvalid", f, err)
		}
		if _, err := os.Stat(f); err != nil {
			t.Errorf("unreadable marker %s was removed: %v", f, err)
		}
	}
	if id, ok := RunOf(other); !ok || id.String()+"."+good.SnapshotID.String()+".json" != filepath.Base(other) {
		t.Errorf("RunOf(%s) = %s, %v", other, id, ok)
	}
	if _, ok := RunOf(junk); ok {
		t.Errorf("RunOf(%s) names a run", junk)
	}
}

// A marker that cannot be read is bad but not invalid: the read may pass later. A thaws directory that cannot
// be listed leaves the inventory incomplete.
func TestCapture_KeepsWhatItCannotReadOrList(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, thawsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, uuid.NewString()+"."+uuid.NewString()+".json")
	if err := os.Mkdir(unreadable, 0o700); err != nil { // reading it fails for every user, root included
		t.Fatal(err)
	}
	l := Capture(state)
	if !slices.Equal(l.BadThaws, []string{unreadable}) || l.ThawsErr != nil {
		t.Fatalf("bad %q, err %v", l.BadThaws, l.ThawsErr)
	}
	if _, err := ReadThaw(unreadable); err == nil || errors.Is(err, ErrInvalid) {
		t.Fatalf("ReadThaw of an unreadable marker = %v, want a read error", err)
	}
	notDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(notDir, thawsDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if l := Capture(notDir); l.ThawsErr == nil {
		t.Fatal("a thaws directory that cannot be listed answered no error")
	}
}

func TestCapture_ListsOnlyWhatExistsNowGroupedByRun(t *testing.T) {
	state := t.TempDir()
	runA, runB := uuid.New(), uuid.New()
	mk := func(p string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tA := mk(filepath.Join(state, "runs", runA.String(), "disk", "snap-"+uuid.NewString()+".qcow2"))
	tB := mk(filepath.Join(state, "runs", runB.String(), "disk", "snap-"+uuid.NewString()+".qcow2"))
	mk(filepath.Join(state, "runs", "not-a-run", "disk", "snap-"+uuid.NewString()+".qcow2"))
	half := mk(filepath.Join(state, "snapshots", uuid.NewString()+".tmp-123", "layer.qcow2"))
	halfMark := mk(filepath.Join(state, thawsDir, runA.String()+".tmp-9"))
	thA, err := WriteThaw(state, Thaw{RunID: runA, SnapshotID: uuid.New(), ContainerID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	l := Capture(state)

	// What appears after the capture is not in it.
	mk(filepath.Join(state, "runs", runA.String(), "disk", "snap-"+uuid.NewString()+".qcow2"))
	mk(filepath.Join(state, "snapshots", uuid.NewString()+".tmp-456", "layer.qcow2"))
	if _, err := WriteThaw(state, Thaw{RunID: runB, SnapshotID: uuid.New(), ContainerID: "b"}); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(l.Half, []string{filepath.Dir(half), halfMark}) {
		t.Fatalf("half = %q", l.Half)
	}
	by := l.ByRun()
	if len(by) != 2 {
		t.Fatalf("runs = %d, want 2", len(by))
	}
	if a := by[runA]; len(a.Thaws) != 1 || a.Thaws[0].Path != thA || len(a.Targets) != 1 || a.Targets[0] != (Target{File: tA, Dir: filepath.Join(state, "runs", runA.String()), RunID: runA}) {
		t.Fatalf("run A = %+v", a)
	}
	if b := by[runB]; len(b.Thaws) != 0 || len(b.Targets) != 1 || b.Targets[0].File != tB {
		t.Fatalf("run B = %+v", b)
	}
}

func TestRunThaws_OnlyThatRun(t *testing.T) {
	state := t.TempDir()
	run, other := uuid.New(), uuid.New()
	var want []string
	for _, r := range []uuid.UUID{run, run, other} {
		p, err := WriteThaw(state, Thaw{RunID: r, SnapshotID: uuid.New(), ContainerID: "c"})
		if err != nil {
			t.Fatal(err)
		}
		if r == run {
			want = append(want, p)
		}
	}
	var got []string
	marks, bad, err := RunThaws(state, run)
	if err != nil || len(bad) != 0 {
		t.Fatalf("bad %q, err %v", bad, err)
	}
	for _, m := range marks {
		if m.Thaw.RunID != run || m.StateDir() != state {
			t.Fatalf("marker %+v, state dir %s", m, m.StateDir())
		}
		got = append(got, m.Path)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("run thaws = %q, want %q", got, want)
	}
}

// A marker of the run that cannot be read, or that is malformed, is reported, never dropped; so is a thaws
// directory that cannot be listed. Another run's bad marker is not this run's.
func TestRunThaws_KeepsWhatItCannotDecide(t *testing.T) {
	state := t.TempDir()
	run := uuid.New()
	if marks, bad, err := RunThaws(state, run); marks != nil || bad != nil || err != nil {
		t.Fatalf("no thaws directory = %+v, %q, %v", marks, bad, err)
	}
	if _, err := WriteThaw(state, Thaw{RunID: uuid.New(), SnapshotID: uuid.New(), ContainerID: "c"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(state, thawsDir)
	unreadable := filepath.Join(dir, run.String()+"."+uuid.NewString()+".json")
	if err := os.Mkdir(unreadable, 0o700); err != nil { // reading it fails for every user, root included
		t.Fatal(err)
	}
	malformed := filepath.Join(dir, run.String()+"."+uuid.NewString()+".json")
	if err := os.WriteFile(malformed, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, uuid.NewString()+"."+uuid.NewString()+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	marks, bad, err := RunThaws(state, run)
	slices.Sort(bad)
	want := []string{unreadable, malformed}
	slices.Sort(want)
	if len(marks) != 0 || !slices.Equal(bad, want) || err != nil {
		t.Fatalf("marks %+v, bad %q, err %v; want bad %q", marks, bad, err, want)
	}

	notDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(notDir, thawsDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RunThaws(notDir, run); err == nil {
		t.Fatal("a thaws directory that cannot be listed answered no error")
	}
}
