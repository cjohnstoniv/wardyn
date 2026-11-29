// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// twinOf is an id that shares id's folder key, its first 12 hex digits, and is not id.
func twinOf(id uuid.UUID) uuid.UUID {
	twin := uuid.MustParse(id.String()[:24] + "000000000000")
	if twin == id {
		twin = uuid.MustParse(id.String()[:24] + "111111111111")
	}
	return twin
}

// recordOf is a kept.json naming id; nil for "", and the bytes `{` for "bad".
func recordOf(t *testing.T, id string) []byte {
	t.Helper()
	switch id {
	case "":
		return nil
	case "bad":
		return []byte("{")
	}
	b, err := json.Marshal(macvm.KeptRecord{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// keptFolderWith makes dir (0700) holding the person's disk and, unless record is nil, record as its kept.json.
func keptFolderWith(t *testing.T, dir string, record []byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk.img"), []byte("the person's disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if record != nil {
		if err := os.WriteFile(filepath.Join(dir, macvm.KeptFile), record, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// plantCopy makes an old generation of the folder dir, as a failed swap back leaves one: the person's disk and,
// unless rec is "", a kept.json (recordOf). It returns the copy.
func plantCopy(t *testing.T, dir, rec string) string {
	t.Helper()
	cp := dir + ".update.old-" + uuid.NewString()
	keptFolderWith(t, cp, recordOf(t, rec))
	return cp
}

// keptRefused reports whether err is a refused reply: the Mac removed nothing.
func keptRefused(err error) bool {
	var we *runnerwire.Error
	return errors.As(err, &we) && we.Code == runnerwire.CodeRefused
}

// oldGenRig is one test's Mac and the clock its expiries read.
type oldGenRig struct {
	r   *macRig
	c   *MacVMConfig
	d   *Driver
	now time.Time
}

func newOldGenRig(t *testing.T) *oldGenRig {
	t.Helper()
	r, _ := newKeptRig(t)
	now := time.Now()
	keptAt(r, now)
	return &oldGenRig{r: r, c: r.d.macVMConfig(), d: r.d, now: now}
}

// folder writes id's folder holding only its record, expired or not.
func (g *oldGenRig) folder(t *testing.T, id uuid.UUID, expired bool) string {
	t.Helper()
	rec := macvm.KeptRecord{ID: id.String(), OwnerHash: keptOwnerHash, RunnerID: "runner-a"}
	if expired {
		rec.ExpiresAt = g.now.Add(-time.Hour)
	}
	return writeKeptFolder(t, g.r, rec)
}

// wantReply checks one delete answer: out and a nil error, or, with refusedWith, an empty out and a refused
// error whose text holds it.
func wantReply(t *testing.T, what, out string, err error, want, refusedWith string) {
	t.Helper()
	if refusedWith != "" {
		if out != "" || !keptRefused(err) || !strings.Contains(err.Error(), refusedWith) {
			t.Fatalf("%s: %q, %v; want a refused reply with %q", what, out, err, refusedWith)
		}
		return
	}
	if err != nil || out != want {
		t.Fatalf("%s: %q, %v; want %q", what, out, err, want)
	}
}

func wantKept(t *testing.T, what string, present bool, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if keptExists(p) != present {
			t.Errorf("%s: %s present=%v, want %v", what, p, keptExists(p), present)
		}
	}
}

// The debris sweep removes a folder a failed update left with no record but keeps the old copy beside it; a
// later delete then removes that copy, which a plain delete answered already_absent for.
func TestKeptDeleteRemovesAnOldCopyTheSweepLeft(t *testing.T) {
	g := newOldGenRig(t)
	ctx := context.Background()
	A := uuid.New()
	dir := g.c.keptDir(A)
	keptFolderWith(t, dir, nil)
	if err := os.Chtimes(dir, g.now.Add(-time.Hour), g.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	a1 := plantCopy(t, dir, A.String())
	out, err := g.d.DeleteKeptMachine(ctx, A, "erasure")
	wantReply(t, "a folder with no record", out, err, "", "has a folder but no record")
	wantKept(t, "the refused delete", true, filepath.Join(dir, "disk.img"), a1)
	if err := g.c.sweepKeptDebris(); err != nil {
		t.Fatal(err)
	}
	wantKept(t, "the sweep", false, dir)
	wantKept(t, "the sweep", true, a1)
	out, err = g.d.DeleteKeptMachine(ctx, A, "erasure")
	wantReply(t, "the delete after the sweep", out, err, runnerwire.KeptMachineDeleted, "")
	wantKept(t, "the delete after the sweep", false, a1, dir+".lock", dir+".update.lock")
}

// A delete takes only the copies whose own record names its machine, also when the folder is gone; a twin
// sharing the folder key keeps its own.
func TestKeptDeleteTakesOnlyItsOwnCopies(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (g *oldGenRig, A, B uuid.UUID, dir string) {
		g = newOldGenRig(t)
		A = uuid.New()
		B = twinOf(A)
		return g, A, B, g.c.keptDir(A)
	}
	t.Run("no folder", func(t *testing.T) {
		g, A, B, dir := setup(t)
		a1, b1 := plantCopy(t, dir, A.String()), plantCopy(t, dir, B.String())
		out, err := g.d.DeleteKeptMachine(ctx, A, "erasure")
		wantReply(t, "delete A", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "delete A", false, a1, dir+".lock", dir+".update.lock")
		wantKept(t, "delete A", true, filepath.Join(b1, "disk.img"))
		out, err = g.d.DeleteKeptMachine(ctx, B, "erasure")
		wantReply(t, "delete B", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "delete B", false, b1)
	})
	t.Run("its folder", func(t *testing.T) {
		g, A, B, dir := setup(t)
		adir := g.folder(t, A, false)
		b1, a1 := plantCopy(t, dir, B.String()), plantCopy(t, dir, A.String())
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete A", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "delete A", false, adir, a1)
		wantKept(t, "delete A", true, filepath.Join(b1, "disk.img"))
	})
	t.Run("a twin's folder", func(t *testing.T) {
		g, A, B, dir := setup(t)
		bdir := g.folder(t, B, false)
		a1, b1 := plantCopy(t, dir, A.String()), plantCopy(t, dir, B.String())
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete A", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "delete A", false, a1)
		wantKept(t, "delete A", true, filepath.Join(bdir, macvm.KeptFile), bdir+".lock", filepath.Join(b1, "disk.img"))
		out, err = g.d.DeleteKeptMachine(ctx, B, "owner")
		wantReply(t, "delete B", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "delete B", false, bdir, b1)
	})
	t.Run("a twin's folder and copy only", func(t *testing.T) {
		g, A, B, dir := setup(t)
		bdir := g.folder(t, B, false)
		b1 := plantCopy(t, dir, B.String())
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete A", out, err, runnerwire.KeptMachineAlreadyAbsent, "")
		wantKept(t, "delete A", true, filepath.Join(bdir, macvm.KeptFile), filepath.Join(b1, "disk.img"))
	})
}

// A tools update's staging copy is the machine's when its record names it, or, beside the machine's own
// folder, when it holds no record.
func TestKeptDeleteOfAStagingCopy(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (g *oldGenRig, A, B uuid.UUID, dir, st string) {
		g = newOldGenRig(t)
		A = uuid.New()
		dir = g.c.keptDir(A)
		return g, A, twinOf(A), dir, dir + ".update"
	}
	t.Run("its record, no folder", func(t *testing.T) {
		g, A, _, dir, st := setup(t)
		keptFolderWith(t, st, recordOf(t, A.String()))
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "delete", false, st, st+".lock", dir+".lock")
	})
	t.Run("a twin's record, no folder", func(t *testing.T) {
		g, A, B, _, st := setup(t)
		keptFolderWith(t, st, recordOf(t, B.String()))
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete", out, err, runnerwire.KeptMachineAlreadyAbsent, "")
		wantKept(t, "delete", true, filepath.Join(st, "disk.img"))
	})
	t.Run("no record, no folder", func(t *testing.T) {
		g, A, _, _, st := setup(t)
		keptFolderWith(t, st, nil)
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete", out, err, "", "does not show which machine")
		wantKept(t, "delete", true, filepath.Join(st, "disk.img"))
	})
	t.Run("no record, its folder", func(t *testing.T) {
		g, A, _, dir, st := setup(t)
		g.folder(t, A, false)
		keptFolderWith(t, st, nil)
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "delete", false, dir, st, st+".lock", dir+".lock")
	})
	t.Run("no record, a twin's folder", func(t *testing.T) {
		g, A, B, _, st := setup(t)
		bdir := g.folder(t, B, false)
		keptFolderWith(t, st, nil)
		out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
		wantReply(t, "delete", out, err, "", "does not show which machine")
		wantKept(t, "delete", true, filepath.Join(st, "disk.img"), filepath.Join(bdir, macvm.KeptFile))
	})
}

// A copy that does not show its machine stops the delete before it removes anything, this machine's own copy
// included.
func TestKeptDeleteRefusesACopyThatDoesNotShowItsMachine(t *testing.T) {
	ctx := context.Background()
	for name, plant := range map[string]func(t *testing.T, dir string, A uuid.UUID) (kept string){
		"no record": func(t *testing.T, dir string, A uuid.UUID) string {
			return filepath.Join(plantCopy(t, dir, ""), "disk.img")
		},
		"a record that is not JSON": func(t *testing.T, dir string, A uuid.UUID) string {
			return filepath.Join(plantCopy(t, dir, "bad"), "disk.img")
		},
		"another folder's record": func(t *testing.T, dir string, A uuid.UUID) string {
			return filepath.Join(plantCopy(t, dir, uuid.NewString()), "disk.img")
		},
		"a link to a copy": func(t *testing.T, dir string, A uuid.UUID) string {
			real := filepath.Join(t.TempDir(), "m")
			keptFolderWith(t, real, recordOf(t, A.String()))
			if err := os.Symlink(real, dir+".update.old-"+uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(real, "disk.img")
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newOldGenRig(t)
			A := uuid.New()
			dir := g.c.keptDir(A)
			a1 := plantCopy(t, dir, A.String())
			u := plant(t, dir, A)
			out, err := g.d.DeleteKeptMachine(ctx, A, "owner")
			wantReply(t, "delete", out, err, "", "does not show which machine")
			wantKept(t, "delete", true, filepath.Join(a1, "disk.img"), u)
		})
	}
}

// A delete or an expiry that finds a record that does not show its machine removes nothing and is refused,
// where it once answered already absent, failed unclearly, or followed a link.
func TestKeptDeleteAndExpiryRefuseARecordThatDoesNotShowItsMachine(t *testing.T) {
	ctx := context.Background()
	rows := []struct {
		name  string
		setup func(t *testing.T, dir string, A uuid.UUID, expired []byte) (kept string)
	}{
		{"an empty object", func(t *testing.T, dir string, A uuid.UUID, _ []byte) string {
			keptFolderWith(t, dir, []byte("{}"))
			return filepath.Join(dir, "disk.img")
		}},
		{"an id that is not a UUID", func(t *testing.T, dir string, A uuid.UUID, _ []byte) string {
			keptFolderWith(t, dir, []byte(`{"id":"not-a-uuid"}`))
			return filepath.Join(dir, "disk.img")
		}},
		{"a record that is not JSON", func(t *testing.T, dir string, A uuid.UUID, _ []byte) string {
			keptFolderWith(t, dir, recordOf(t, "bad"))
			return filepath.Join(dir, "disk.img")
		}},
		{"a record that is a link", func(t *testing.T, dir string, A uuid.UUID, _ []byte) string {
			keptFolderWith(t, dir, nil)
			target := filepath.Join(t.TempDir(), "record.json")
			if err := os.WriteFile(target, recordOf(t, A.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, macvm.KeptFile)); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(dir, "disk.img")
		}},
		{"another folder's record", func(t *testing.T, dir string, A uuid.UUID, _ []byte) string {
			keptFolderWith(t, dir, recordOf(t, uuid.NewString()))
			return filepath.Join(dir, "disk.img")
		}},
		{"a folder that is a link", func(t *testing.T, dir string, A uuid.UUID, expired []byte) string {
			real := filepath.Join(t.TempDir(), "m")
			keptFolderWith(t, real, expired)
			// dir's parent, the kept root, is made by the first folder written into it; here no folder is.
			if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, dir); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(real, "disk.img")
		}},
	}
	for _, row := range rows {
		for _, door := range []string{"delete", "expiry"} {
			t.Run(row.name+"/"+door, func(t *testing.T) {
				g := newOldGenRig(t)
				A := uuid.New()
				dir := g.c.keptDir(A)
				b, err := json.Marshal(macvm.KeptRecord{ID: A.String(), OwnerHash: keptOwnerHash, RunnerID: "runner-a", ExpiresAt: g.now.Add(-time.Hour)})
				if err != nil {
					t.Fatal(err)
				}
				disk := row.setup(t, dir, A, b)
				var out string
				if door == "delete" {
					out, err = g.d.DeleteKeptMachine(ctx, A, "owner")
				} else {
					out, err = g.d.DeleteExpiredKeptMachine(ctx, A, runnerwire.KeptMachineByExpiry)
				}
				wantReply(t, door, out, err, "", "does not show which machine")
				wantKept(t, door, true, disk, dir)
			})
		}
	}
	// Control: a record that names a twin is another machine's, so there is nothing of A's to remove.
	for _, door := range []string{"delete", "expiry"} {
		t.Run("a twin's record/"+door, func(t *testing.T) {
			g := newOldGenRig(t)
			A := uuid.New()
			dir := g.c.keptDir(A)
			keptFolderWith(t, dir, recordOf(t, twinOf(A).String()))
			var out string
			var err error
			if door == "delete" {
				out, err = g.d.DeleteKeptMachine(ctx, A, "owner")
			} else {
				out, err = g.d.DeleteExpiredKeptMachine(ctx, A, runnerwire.KeptMachineByExpiry)
			}
			wantReply(t, door, out, err, runnerwire.KeptMachineAlreadyAbsent, "")
			wantKept(t, door, true, filepath.Join(dir, "disk.img"))
		})
	}
}

// An expiry takes only its own copies, and never a copy once the folder is gone: that copy may be the person's
// only good disk, which only an explicit delete removes.
func TestKeptExpiryTakesOnlyItsOwnCopies(t *testing.T) {
	ctx := context.Background()
	const left = "a copy of it a tools update left is still here"
	expire := func(g *oldGenRig, A uuid.UUID) (string, error) {
		return g.d.DeleteExpiredKeptMachine(ctx, A, runnerwire.KeptMachineByExpiry)
	}
	t.Run("its expired folder", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		B := twinOf(A)
		dir := g.c.keptDir(A)
		adir := g.folder(t, A, true)
		a1, b1 := plantCopy(t, dir, A.String()), plantCopy(t, dir, B.String())
		out, err := expire(g, A)
		wantReply(t, "expiry", out, err, runnerwire.KeptMachineDeleted, "")
		wantKept(t, "expiry", false, adir, a1, dir+".lock")
		wantKept(t, "expiry", true, filepath.Join(b1, "disk.img"))
	})
	t.Run("no folder, its copy", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		dir := g.c.keptDir(A)
		a1 := plantCopy(t, dir, A.String())
		out, err := expire(g, A)
		wantReply(t, "expiry", out, err, "", left)
		wantKept(t, "expiry", true, filepath.Join(a1, "disk.img"))
		wantKept(t, "expiry", false, dir+".lock")
	})
	t.Run("no folder, a twin's copy", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		dir := g.c.keptDir(A)
		b1 := plantCopy(t, dir, twinOf(A).String())
		out, err := expire(g, A)
		wantReply(t, "expiry", out, err, runnerwire.KeptMachineAlreadyAbsent, "")
		wantKept(t, "expiry", true, filepath.Join(b1, "disk.img"))
	})
	t.Run("no folder, a copy that shows no machine", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		u := plantCopy(t, g.c.keptDir(A), "")
		out, err := expire(g, A)
		wantReply(t, "expiry", out, err, "", "does not show which machine")
		wantKept(t, "expiry", true, filepath.Join(u, "disk.img"))
	})
	t.Run("a twin's expired folder, its copy", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		dir := g.c.keptDir(A)
		bdir := g.folder(t, twinOf(A), true)
		a1 := plantCopy(t, dir, A.String())
		out, err := expire(g, A)
		wantReply(t, "expiry", out, err, "", left)
		wantKept(t, "expiry", true, filepath.Join(a1, "disk.img"), filepath.Join(bdir, macvm.KeptFile))
		if err := os.RemoveAll(a1); err != nil {
			t.Fatal(err)
		}
		out, err = expire(g, A)
		wantReply(t, "expiry once the copy is gone", out, err, runnerwire.KeptMachineAlreadyAbsent, "")
		wantKept(t, "expiry once the copy is gone", true, filepath.Join(bdir, macvm.KeptFile))
	})
	t.Run("a folder with no record, its copy", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		dir := g.c.keptDir(A)
		keptFolderWith(t, dir, nil)
		a1 := plantCopy(t, dir, A.String())
		out, err := expire(g, A)
		wantReply(t, "expiry", out, err, "", "has a folder but no record")
		wantKept(t, "expiry", true, filepath.Join(dir, "disk.img"), filepath.Join(a1, "disk.img"))
	})
}

// The sweep and an expired resume remove only their machine's own copies: a twin's staging copy and old copy stay.
func TestKeptSweepAndExpiredResumeLeaveATwinsCopy(t *testing.T) {
	t.Run("the sweep", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		dir := g.c.keptDir(A)
		adir := g.folder(t, A, true)
		a1, b1 := plantCopy(t, dir, A.String()), plantCopy(t, dir, twinOf(A).String())
		if err := g.d.SweepKeptMachines(); err != nil {
			t.Fatal(err)
		}
		wantKept(t, "the sweep", false, adir, a1)
		wantKept(t, "the sweep", true, filepath.Join(b1, "disk.img"))
	})
	t.Run("an expired resume", func(t *testing.T) {
		g := newOldGenRig(t)
		A := uuid.New()
		adir := g.folder(t, A, true)
		keptFolderWith(t, adir+".update", recordOf(t, twinOf(A).String()))
		err := g.c.keptCheckResume(keptSpec(A, macvm.KeptResume), adir)
		if err == nil || !strings.Contains(err.Error(), "so it was deleted") {
			t.Fatalf("an expired resume: %v; want the machine deleted", err)
		}
		wantKept(t, "the expired resume", false, adir)
		wantKept(t, "the expired resume", true, filepath.Join(adir+".update", "disk.img"))
	})
}

// A resume is refused as incomplete while an old copy of the machine's folder is beside it, and no tools update
// runs on the refused copy.
func TestKeptCheckResumeRefusesWhileAnOldCopyIsBeside(t *testing.T) {
	r, _ := newKeptRig(t)
	tools := &keptTools{}
	r.c.Tools = tools
	id := uuid.New()
	dir := keptMachine(t, r, id)
	old := plantCopy(t, dir, id.String())
	if _, err := r.d.CreateSandbox(context.Background(), keptSpec(id, macvm.KeptResume)); err == nil || err.Error() != keptSaidIncomplete {
		t.Fatalf("a resume with an old copy beside the folder: %v; want %q", err, keptSaidIncomplete)
	}
	if err := r.c.keptCheckResume(keptSpec(id, macvm.KeptResume), dir); err == nil || err.Error() != keptSaidIncomplete {
		t.Fatalf("keptCheckResume with an old copy beside the folder: %v; want %q", err, keptSaidIncomplete)
	}
	if len(tools.dirs) != 0 {
		t.Fatalf("a tools update ran on the refused copy: %v", tools.dirs)
	}
	wantKept(t, "the refused resume", true, filepath.Join(dir, macvm.DiskFile), filepath.Join(old, "disk.img"))
}

// The Mac's kept-disk limit counts an old copy a failed tools update left, though it is no machine.
func TestKeptLimitCountsAnOldCopy(t *testing.T) {
	r, _ := newKeptRig(t)
	man, err := r.d.refuseMacVMSpec(macSpec())
	if err != nil {
		t.Fatal(err)
	}
	r.c.LimitBytes = keptWorst(man) // room for one machine
	plantCopy(t, r.c.keptDir(uuid.New()), uuid.NewString())
	if _, err := r.c.reserveKept(keptSpec(uuid.New(), macvm.KeptNew), &man, &macvm.KeptRun{}); err == nil || !strings.HasPrefix(err.Error(), "This Mac keeps machines up to") {
		t.Fatalf("a new machine beside an old copy that fills the limit: %v; want the Mac-limit refusal", err)
	}
}

// The inventory counts an old copy in its totals and lists no machine for it.
func TestKeptInventoryCountsAnOldCopy(t *testing.T) {
	r, _ := newKeptRig(t)
	id := uuid.New()
	dir := keptMachine(t, r, id)
	before, err := r.d.KeptMachines()
	if err != nil || before == nil {
		t.Fatalf("KeptMachines = %+v, %v", before, err)
	}
	old := plantCopy(t, dir, id.String())
	if err := os.WriteFile(filepath.Join(old, "disk.img"), bytes.Repeat([]byte("x"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := r.d.KeptMachines()
	if err != nil || after == nil {
		t.Fatalf("KeptMachines = %+v, %v", after, err)
	}
	if want := keptWorstOf(old); want <= 0 || after.WorstBytes-before.WorstBytes != want {
		t.Errorf("WorstBytes grew by %d, want %d", after.WorstBytes-before.WorstBytes, want)
	}
	if got := after.AllocatedBytes - before.AllocatedBytes; got < 1<<20 {
		t.Errorf("AllocatedBytes grew by %d, want at least the old copy's 1 MiB disk", got)
	}
	if len(after.Machines) != 1 || after.Machines[0].ID != id.String() {
		t.Errorf("Machines = %+v, want only %s", after.Machines, id)
	}
}
