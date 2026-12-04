// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/recoveryset"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	goodCast      = "{\"version\":2,\"width\":80,\"height\":24}\n[0.1,\"o\",\"hi\"]\n"
	truncatedCast = "{\"version\":2,\"width\":80,\"height\":24}\n[0.1,\"o\",\"h"
)

// addDrive registers a drive in the rig's target database, as the dump carries it.
func (rg *rehearseRig) addDrive() types.UserDrive {
	rg.t.Helper()
	pool, err := db.Connect(context.Background(), rg.targetDSN)
	if err != nil {
		rg.t.Fatal(err)
	}
	defer pool.Close() // the rehearsal refuses a target that has another client
	d, err := store.PG{Pool: pool}.UpsertUserDrive(context.Background(), types.UserDrive{
		Name: "team-share", Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash,
		ObjectScheme: types.DriveObjectSchemeID, Reclaim: types.DriveReclaimRetain,
	}, false)
	if err != nil {
		rg.t.Fatal(err)
	}
	return d
}

// holdDriveObject records that a run in the rig's target database was dispatched with object of backend.
func (rg *rehearseRig) holdDriveObject(backend types.DriveBackend, object string) {
	rg.t.Helper()
	ctx := context.Background()
	pool, err := db.Connect(ctx, rg.targetDSN)
	if err != nil {
		rg.t.Fatal(err)
	}
	defer pool.Close()
	run := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO agent_runs(id, created_by, agent, repo, confinement_class, state, spiffe_id, runner_target)
		VALUES($1, 'alice', 'claude-code', 'https://example.invalid/repo', 'CC2', 'STARTING', 'spiffe://test/run', 'docker')`, run); err != nil {
		rg.t.Fatal(err)
	}
	if err := (store.PG{Pool: pool}).HoldDriveObject(ctx, backend, object, run); err != nil {
		rg.t.Fatal(err)
	}
}

// addCasts stores recordings in the rig's target database.
func (rg *rehearseRig) addCasts(casts map[string]string) {
	rg.t.Helper()
	pool, err := db.Connect(context.Background(), rg.targetDSN)
	if err != nil {
		rg.t.Fatal(err)
	}
	defer pool.Close()
	for key, body := range casts {
		if _, err := pool.Exec(context.Background(), `INSERT INTO recordings (cast_key, payload) VALUES ($1, $2)`, key, []byte(body)); err != nil {
			rg.t.Fatal(err)
		}
	}
}

// runSet rehearses the set at dir with the rig's key, reading the set from its manifest as main does.
func (rg *rehearseRig) runSet(dir string) rehearsal {
	rg.t.Helper()
	m, err := readRecoveryManifest(dir, "verify the set")
	if err != nil {
		rg.t.Fatal(err)
	}
	return rg.runWith(rg.flags(rg.id.String()), rehearseSetOf(dir, m), rg.targetDSN)
}

func stage(t *testing.T, dir, rel, body string) {
	t.Helper()
	write := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(write), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(write, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// readOnly makes the tree under dir unwritable, as a mounted backup is, and restores it for cleanup.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	chmodTree := func(file, d os.FileMode) {
		_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if e.IsDir() {
				return os.Chmod(p, d)
			}
			return os.Chmod(p, file)
		})
	}
	chmodTree(0o444, 0o555)
	t.Cleanup(func() { chmodTree(0o644, 0o755) })
}

func TestRecoveryFiles_PGRecordingsParseAndATruncatedCastFailsNamingIt(t *testing.T) {
	rg := newRehearseRig(t)
	rg.addCasts(map[string]string{"run-good": goodCast, "run-cut": truncatedCast})
	r := rg.runSet(rg.stagedSet())
	requireExit(t, r.err, exitRehearseFail)
	c, _ := r.check("recordings")
	if c.Result != resultFail || c.Counts["checked"] != 2 || !strings.Contains(strings.Join(c.Failing, "\n"), "run-cut") || strings.Contains(strings.Join(c.Failing, "\n"), "run-good") {
		t.Errorf("recordings = %+v; want 2 checked and only run-cut failing", c)
	}
}

func TestRecoveryFiles_GoodPGAndFSRecordingsPass(t *testing.T) {
	rg := newRehearseRig(t)
	rg.addCasts(map[string]string{"run-good": goodCast})
	r := rg.runSet(rg.stagedSet())
	if r.err != nil {
		t.Fatalf("pg store: %v\n%s", r.err, r.out)
	}
	if c, _ := r.check("recordings"); c.Result != resultPass || c.Counts["checked"] != 1 {
		t.Errorf("pg recordings = %+v", c)
	}

	dir := rg.stagedSetWith("fs", func(dir string) {
		stage(t, dir, "recordings/run-a.cast", goodCast)
		readOnly(t, filepath.Join(dir, "recordings")) // staged from a read-only mount, as the digest records it
	})
	r = rg.runSet(dir)
	if r.err != nil {
		t.Fatalf("fs store: %v\n%s", r.err, r.out)
	}
	if c, _ := r.check("recordings"); c.Result != resultPass || c.Counts["checked"] != 1 {
		t.Errorf("fs recordings = %+v", c)
	}
}

// An image without asciinema stores its plain log as the cast, and an erasure leaves an empty fence
// marker under .erased/: neither is a damaged recording, and neither may fail an intact set.
func TestRecoveryFiles_PlainLogsAndErasureFencesDoNotFailAnIntactSet(t *testing.T) {
	rg := newRehearseRig(t)
	rg.addCasts(map[string]string{"run-good": goodCast, "run-plain": "plain log, no asciinema\n"})
	r := rg.runSet(rg.stagedSet())
	if r.err != nil {
		t.Fatalf("pg store: %v\n%s", r.err, r.out)
	}
	if c, _ := r.check("recordings"); c.Result != resultPass || c.Counts["checked"] != 2 || c.Counts["plain_log"] != 1 {
		t.Errorf("pg recordings = %+v; want both checked and passing, one counted as a plain log", c)
	}

	dir := rg.stagedSetWith("fs", func(dir string) {
		stage(t, dir, "recordings/run-a.cast", goodCast)
		stage(t, dir, "recordings/run-plain.cast", "plain log, no asciinema\n")
		stage(t, dir, "recordings/.erased/"+uuid.NewString()+".cast", "")
	})
	r = rg.runSet(dir)
	if r.err != nil {
		t.Fatalf("fs store: %v\n%s", r.err, r.out)
	}
	if c, _ := r.check("recordings"); c.Result != resultPass || c.Counts["checked"] != 2 || c.Counts["plain_log"] != 1 {
		t.Errorf("fs recordings = %+v; want the two recordings checked (one a plain log) and the fence marker left out", c)
	}
}

// The plain-log allowance is not a way past damage: an empty body, or one that starts with a NUL
// byte, still fails in both stores.
func TestRecoveryFiles_EmptyAndNulCastsStillFail(t *testing.T) {
	rg := newRehearseRig(t)
	rg.addCasts(map[string]string{"run-good": goodCast, "run-empty": "", "run-nul": "\x00\x00garbage"})
	r := rg.runSet(rg.stagedSet())
	requireExit(t, r.err, exitRehearseFail)
	c, _ := r.check("recordings")
	got := strings.Join(c.Failing, "\n")
	if c.Result != resultFail || !strings.Contains(got, "run-empty") || !strings.Contains(got, "run-nul") || strings.Contains(got, "run-good") {
		t.Errorf("pg recordings = %+v; want the empty and NUL casts failing", c)
	}

	dir := rg.stagedSetWith("fs", func(dir string) {
		stage(t, dir, "recordings/run-a.cast", goodCast)
		stage(t, dir, "recordings/run-empty.cast", "")
		stage(t, dir, "recordings/run-nul.cast", "\x00\x00garbage")
	})
	r = rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	c, _ = r.check("recordings")
	got = strings.Join(c.Failing, "\n")
	if c.Result != resultFail || !strings.Contains(got, "run-empty") || !strings.Contains(got, "run-nul") {
		t.Errorf("fs recordings = %+v; want the empty and NUL casts failing", c)
	}
}

func TestRecoveryFiles_ATruncatedFSCastFailsNamingIt(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSetWith("fs", func(dir string) {
		stage(t, dir, "recordings/run-good.cast", goodCast)
		stage(t, dir, "recordings/run-cut.cast", truncatedCast)
	})
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	c, _ := r.check("recordings")
	if got := strings.Join(c.Failing, "\n"); !strings.Contains(got, "run-cut.cast") || strings.Contains(got, "run-good") {
		t.Errorf("failing = %v; want only run-cut.cast", c.Failing)
	}
}

func TestRecoveryFiles_AnFSRecordingChangedAfterTheManifestFailsOnItsDigest(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSetWith("fs", func(dir string) { stage(t, dir, "recordings/run-a.cast", goodCast) })
	stage(t, dir, "recordings/run-a.cast", strings.Replace(goodCast, "hi", "ho", 1)) // still a valid cast
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	c, _ := r.check("recordings")
	if !strings.Contains(strings.Join(c.Failing, "\n"), "differs from the manifest") {
		t.Errorf("recordings = %+v; want the digest difference named", c)
	}
}

func TestRecoveryFiles_ADriveOneByteFlipFailsNamingTheDriveAndHome(t *testing.T) {
	rg := newRehearseRig(t)
	d := rg.addDrive()
	home := "d-0123456789abcdef"
	rel := filepath.Join("drives", d.ID.String(), home, "notes.txt")
	dir := rg.stagedSetWith("pg", func(dir string) { stage(t, dir, rel, "hello world") })
	if r := rg.runSet(dir); r.err != nil {
		t.Fatalf("an intact drive: %v\n%s", r.err, r.out)
	}
	stage(t, dir, rel, "hello worle") // one byte, same size, same entry count
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	c, _ := r.check("drives")
	if got := strings.Join(c.Failing, "\n"); c.Result != resultFail || !strings.Contains(got, d.ID.String()) || !strings.Contains(got, home) {
		t.Errorf("drives = %+v; want the drive and home named", c)
	}
}

func TestRecoveryFiles_ADriveMissingFromTheSetGivesIncompleteExitFive(t *testing.T) {
	rg := newRehearseRig(t)
	d := rg.addDrive()
	dir := rg.stagedSet()
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseIncomplete)
	c, _ := r.check("drives")
	if c.Result != resultIncomplete || !strings.Contains(c.Detail, d.ID.String()) {
		t.Errorf("drives = %+v; want incomplete naming the drive", c)
	}
	if r.report.Verdict != resultIncomplete {
		t.Errorf("verdict = %q", r.report.Verdict)
	}
}

// TestRecoveryFiles_AHomeARunHeldMissingFromTheSetGivesIncompleteNamingIt reads drive_object_holds through the
// manifest: a run held one home of the drive and another home is staged, so the held one is named not in the set.
// The report shows backend coverage unknown on the drives check and beside the verdict.
func TestRecoveryFiles_AHomeARunHeldMissingFromTheSetGivesIncompleteNamingIt(t *testing.T) {
	rg := newRehearseRig(t)
	d := rg.addDrive()
	staged, held := "d-0123456789abcdef", "d-fedcba9876543210"
	rg.holdDriveObject(d.Backend, types.DriveObjectName(d, held))
	dir := rg.stagedSetWith("pg", func(dir string) { stage(t, dir, filepath.Join("drives", d.ID.String(), staged, "f"), "x") })
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseIncomplete)
	c, _ := r.check("drives")
	if ref := "drive " + d.ID.String() + " home " + held; c.Result != resultIncomplete || !strings.Contains(c.Detail, ref) || c.BackendCoverage != backendCoverageUnknown {
		t.Errorf("drives = %+v; want incomplete naming %q with backend coverage unknown", c, ref)
	}
	if r.report.BackendCoverage != backendCoverageUnknown {
		t.Errorf("report backend_coverage = %q, want %q", r.report.BackendCoverage, backendCoverageUnknown)
	}
}

// TestRecoveryFiles_AnUnreadableTeamDrivesSwitchGivesIncompleteQuotingIt takes the manifest while the site config
// cannot be read, with a team drive allocated to a group and another of its homes staged. The team folder would be
// named only while team drives are on, so the manifest records why it could not tell, and the rehearsal, run once the
// site config reads again, is incomplete quoting it. Mutation: read the failure as team drives off, and the staged
// home alone passes.
func TestRecoveryFiles_AnUnreadableTeamDrivesSwitchGivesIncompleteQuotingIt(t *testing.T) {
	rg := newRehearseRig(t)
	ctx := context.Background()
	pool, err := db.Connect(ctx, rg.targetDSN)
	if err != nil {
		t.Fatal(err)
	}
	pg := store.PG{Pool: pool}
	d, err := pg.UpsertUserDrive(ctx, types.UserDrive{
		Name: "team-folder", Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash,
		ObjectScheme: types.DriveObjectSchemeID, Reclaim: types.DriveReclaimRetain, Team: true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.AddUserDriveGrant(ctx, types.UserDriveGrant{DriveID: d.ID, SubjectType: types.CapabilitySubjectGroup, Subject: "eng", Enabled: true}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO site_config (config) VALUES ('{"workspace_providers": "unreadable"}'::jsonb)
		ON CONFLICT (singleton) DO UPDATE SET config = EXCLUDED.config`); err != nil {
		t.Fatal(err)
	}
	pool.Close() // the rehearsal refuses a target that has another client
	dir := rg.stagedSetWith("pg", func(dir string) {
		stage(t, dir, filepath.Join("drives", d.ID.String(), "d-0123456789abcdef", "f"), "x")
	})
	pool, err = db.Connect(ctx, rg.targetDSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM site_config`); err != nil {
		t.Fatal(err)
	}
	pool.Close()
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseIncomplete)
	c, _ := r.check("drives")
	if c.Result != resultIncomplete || !strings.Contains(c.Detail, "read the team drives switch") || len(c.Failing) != 0 {
		t.Errorf("drives = %+v; want incomplete quoting the unreadable team drives switch", c)
	}
}

func TestRecoveryFiles_AStagedDriveHomeRemovedAfterTheManifestFails(t *testing.T) {
	rg := newRehearseRig(t)
	d := rg.addDrive()
	rel := filepath.Join("drives", d.ID.String(), "d-0123456789abcdef", "f")
	dir := rg.stagedSetWith("pg", func(dir string) { stage(t, dir, rel, "x") })
	if err := os.RemoveAll(filepath.Join(dir, "drives")); err != nil {
		t.Fatal(err)
	}
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	if c, _ := r.check("drives"); !strings.Contains(strings.Join(c.Failing, "\n"), "not in the set") {
		t.Errorf("drives = %+v", c)
	}
}

func TestRecoveryFiles_AManifestNamingADirectoryOutsideTheSetFails(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSet()
	stage(t, dir, "x/f", "outside the drives tree") // what drives/../x would read
	d, err := recoveryset.TreeDigest(filepath.Join(dir, "x"))
	if err != nil {
		t.Fatal(err)
	}
	rg.editManifest(dir, func(m *recoveryManifest) {
		m.Drives = []recoveryDrive{{DriveID: "..", Home: "x", recoveryTree: recoveryTree{State: treeStaged, Entries: d.Entries, TreeSHA256: d.SHA256}}}
	})
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	if c, _ := r.check("drives"); !strings.Contains(strings.Join(c.Failing, "\n"), "no usable directory") {
		t.Errorf("drives = %+v; want the unusable directory named", c)
	}
}

func TestRecoveryFiles_AManifestWithNoRecordingsStoreFails(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSet()
	rg.editManifest(dir, func(m *recoveryManifest) { m.Recordings = recoveryRecordings{} })
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
}

func TestRecoveryFiles_StagingRefusesWhatIsNotAPlainTree(t *testing.T) {
	rg := newRehearseRig(t)
	for name, fill := range map[string]func(dir string){
		"a file where a drive id belongs": func(dir string) { stage(t, dir, "drives/loose-file", "x") },
		"a directory that is no drive id": func(dir string) { stage(t, dir, "drives/not-a-uuid/home/f", "x") },
		"a symlinked recordings dir": func(dir string) {
			if err := os.Symlink(t.TempDir(), filepath.Join(dir, "recordings")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "audit"), 0o700); err != nil {
			t.Fatal(err)
		}
		fill(dir)
		recStore := "pg"
		if strings.Contains(name, "recordings") {
			recStore = "fs"
		}
		err := createRecoveryManifest(context.Background(), manifestSources{DSN: rg.targetDSN, Set: dir, SpoolBase: "spool.jsonl", KEKMode: "local", RecordingStore: recStore})
		if err == nil {
			t.Errorf("%s: the manifest was written", name)
		}
		if _, statErr := os.Stat(filepath.Join(dir, recoveryManifestFile)); statErr == nil {
			t.Errorf("%s: a manifest exists after the refusal", name)
		}
	}
}

// within fails the test, and unblocks nothing else, when fn is still running after d: a read that waits
// on a FIFO never returns on its own.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

// mkfifo makes a FIFO at path and, at cleanup, opens it for writing so a reader stuck on it is let go.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skip("no FIFO here:", err)
	}
	t.Cleanup(func() {
		if f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})
}

func TestRecoveryFiles_ADriveHomeStagedAfterTheManifestFails(t *testing.T) {
	rg := newRehearseRig(t)
	d := rg.addDrive()
	home := filepath.Join("drives", d.ID.String(), "d-0123456789abcdef")
	dir := rg.stagedSetWith("pg", func(dir string) { stage(t, dir, filepath.Join(home, "f"), "x") })
	if r := rg.runSet(dir); r.err != nil {
		t.Fatalf("an intact set: %v\n%s", r.err, r.out)
	}
	stage(t, dir, filepath.Join("drives", d.ID.String(), "d-fedcba9876543210", "extra"), "added later")
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	c, _ := r.check("drives")
	if got := strings.Join(c.Failing, "\n"); !strings.Contains(got, "d-fedcba9876543210") || !strings.Contains(got, "not in the manifest") {
		t.Errorf("drives = %+v; want the unlisted home named", c)
	}

	stage(t, dir, filepath.Join("drives", uuid.NewString(), "home", "extra"), "a drive the manifest never saw")
	r = rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
}

func TestRecoveryFiles_AnIntermediateSymlinkLeadingOutsideTheSetIsNotRead(t *testing.T) {
	rg := newRehearseRig(t)
	d := rg.addDrive()
	rel := filepath.Join("drives", d.ID.String(), "d-0123456789abcdef", "notes.txt")
	dir := rg.stagedSetWith("pg", func(dir string) { stage(t, dir, rel, "hello world") })
	// An identical copy outside the set, reached through drives/<id>: a read that follows it digests the same.
	outside := t.TempDir()
	stage(t, outside, filepath.Join("d-0123456789abcdef", "notes.txt"), "hello world")
	driveDir := filepath.Join(dir, "drives", d.ID.String())
	if err := os.RemoveAll(driveDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, driveDir); err != nil {
		t.Fatal(err)
	}
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseFail)
	if c, _ := r.check("drives"); c.Result != resultFail {
		t.Errorf("drives = %+v; want a failure, not a read through the link", c)
	}
}

func TestRecoveryRehearseMode_ASpoolSidecarSymlinkedOutsideTheSetRefuses(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSet()
	outside := filepath.Join(t.TempDir(), "consumed")
	writeFixtureFile(t, outside, "9\n") // the bytes the manifest recorded, held outside the set
	consumed := filepath.Join(dir, "audit", "spool.jsonl.consumed")
	if err := os.Remove(consumed); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, consumed); err != nil {
		t.Fatal(err)
	}
	requireExit(t, rg.runMode(rg.id.String(), dir, rg.targetDSN), exitMigrateRefused, "spool.jsonl.consumed")
	if rows := rg.auditRows(); len(rows) != 0 {
		t.Errorf("a refused pairing wrote audit rows %v", rows)
	}
}

func TestRecoveryRehearseMode_AManifestSymlinkedOutsideTheSetIsNotRead(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSet()
	body, err := os.ReadFile(filepath.Join(dir, recoveryManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "manifest.json")
	writeFixtureFile(t, outside, string(body))
	if err := os.Remove(filepath.Join(dir, recoveryManifestFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, recoveryManifestFile)); err != nil {
		t.Fatal(err)
	}
	if err := rg.runMode(rg.id.String(), dir, rg.targetDSN); err == nil {
		t.Error("a manifest outside the set was read")
	}
}

func TestParseCasts_NeverOpensANonRegularFile(t *testing.T) {
	dir := t.TempDir()
	stage(t, dir, "recordings/good.cast", goodCast)
	mkfifo(t, filepath.Join(dir, "recordings", "pipe.cast"))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var run castRun
	within(t, 10*time.Second, "parseCasts", func() { run, _ = parseCasts(context.Background(), root) })
	if got := strings.Join(run.failing, "\n"); run.checked != 2 || !strings.Contains(got, "pipe.cast") || strings.Contains(got, "good.cast") {
		t.Errorf("run = %+v; want the FIFO named and the good cast untouched", run)
	}
}

func TestRecoveryFiles_AFIFOCastAddedAfterTheManifestFailsWithoutHanging(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSetWith("fs", func(dir string) { stage(t, dir, "recordings/run-a.cast", goodCast) })
	mkfifo(t, filepath.Join(dir, "recordings", "pipe.cast"))
	var r rehearsal
	within(t, 30*time.Second, "the rehearsal", func() { r = rg.runSet(dir) })
	requireExit(t, r.err, exitRehearseFail)
	if c, _ := r.check("recordings"); c.Result != resultFail {
		t.Errorf("recordings = %+v", c)
	}
}

func TestRecoveryRehearseMode_AFIFOSpoolRefusesWithoutHanging(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSet()
	spool := filepath.Join(dir, "audit", "spool.jsonl")
	if err := os.Remove(spool); err != nil {
		t.Fatal(err)
	}
	mkfifo(t, spool)
	var err error
	within(t, 30*time.Second, "the rehearsal", func() { err = rg.runMode(rg.id.String(), dir, rg.targetDSN) })
	requireExit(t, err, exitMigrateRefused, "spool.jsonl")
}
