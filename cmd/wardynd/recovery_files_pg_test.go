// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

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
	if c.Result != resultIncomplete || !strings.Contains(c.Detail, teamSwitchUnread) || len(c.Failing) != 0 {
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

// limitedRoleDSN makes a role that can read every table but drive_object_holds, and returns dsn reached as it. A
// role belongs to the cluster, not the database, so it is dropped when the test ends (its grants first) over the
// connection that made it, and a failure to drop fails the test. The test skips only where the server refuses the
// role for want of privilege (SQLSTATE 42501); any other CREATE ROLE error fails it.
func limitedRoleDSN(t *testing.T, dsn string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	role := "manifest_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	password := "pw-" + uuid.NewString()
	if _, err := admin.Exec(ctx, `CREATE ROLE `+role+` LOGIN PASSWORD '`+password+`'`); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42501" {
			t.Skipf("the server refuses to create a role: %v", err)
		}
		t.Fatalf("create the role: %v", err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			if _, err := admin.Exec(context.Background(), stmt); err != nil {
				t.Errorf("%s: %v", stmt, err)
			}
		}
	})
	for _, stmt := range []string{
		`GRANT SELECT ON ALL TABLES IN SCHEMA public TO ` + role,
		`REVOKE ALL ON drive_object_holds FROM ` + role,
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	return u.String()
}

// TestRecoveryManifest_AHoldsTableTheRoleCannotReadIsRecordedAndNamesTheGrant takes the drive entries twice over a
// drive a run held a home of: as the owner, which reads the hold and names the home, and as a role with no SELECT on
// drive_object_holds, which cannot, so the manifest records the fixed words for it and the rehearsal detail built from
// them names the grant. Mutation: read the failure as no holds, and the unread words are empty.
func TestRecoveryManifest_AHoldsTableTheRoleCannotReadIsRecordedAndNamesTheGrant(t *testing.T) {
	dsn := migratedDatabase(t)
	ctx := context.Background()
	pool := connect(t, dsn)
	d, err := store.PG{Pool: pool}.UpsertUserDrive(ctx, types.UserDrive{
		Name: "held-drive", Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash,
		ObjectScheme: types.DriveObjectSchemeID, Reclaim: types.DriveReclaimRetain,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	const home = "d-0123456789abcdef"
	run := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO agent_runs(id, created_by, agent, repo, confinement_class, state, spiffe_id, runner_target)
		VALUES($1, 'alice', 'claude-code', 'https://example.invalid/repo', 'CC2', 'STARTING', 'spiffe://test/run', 'docker')`, run); err != nil {
		t.Fatal(err)
	}
	if err := (store.PG{Pool: pool}).HoldDriveObject(ctx, d.Backend, types.DriveObjectName(d, home), run); err != nil {
		t.Fatal(err)
	}
	named := func(out []recoveryDrive) bool {
		for _, e := range out {
			if e.DriveID == d.ID.String() && e.Home == home && e.State == treeNotInSet {
				return true
			}
		}
		return false
	}
	take := func(p *pgxpool.Pool) ([]recoveryDrive, string) {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		_, out, unread, err := stageFiles(ctx, p, root, "pg")
		if err != nil {
			t.Fatalf("stageFiles: %v", err)
		}
		return out, unread
	}
	if out, unread := take(pool); unread != "" || !named(out) {
		t.Fatalf("as the owner: unread %q, held home named %v; want none unread and the home named", unread, named(out))
	}
	limited := connect(t, limitedRoleDSN(t, dsn))
	if _, err := heldDriveObjects(ctx, limited); err == nil {
		t.Fatal("heldDriveObjects as a role without SELECT succeeded")
	}
	out, unread := take(limited)
	if unread != holdsUnread || named(out) {
		t.Fatalf("as the limited role: unread %q, held home named %v; want %q and the home not named", unread, named(out), holdsUnread)
	}
	if detail := driveHomesNotNamedDetail(rehearseSet{DriveHomesUnread: unread}); !strings.Contains(detail, "grant the manifest's role SELECT on drive_object_holds") {
		t.Errorf("detail = %q; want the grant named", detail)
	}
}

// TestRecoveryManifest_ATeamDriveAllocatedToAGroupIsNamedOnlyWhileTeamDrivesAreOn: teamDrivesOn reads the site
// config switch, and a team drive's team folder is a home the manifest names, not in the set, only when it is on.
func TestRecoveryManifest_ATeamDriveAllocatedToAGroupIsNamedOnlyWhileTeamDrivesAreOn(t *testing.T) {
	ctx := context.Background()
	pool := connect(t, migratedDatabase(t))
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
	staged := func() []recoveryDrive {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		_, out, unread, err := stageFiles(ctx, pool, root, "pg")
		if err != nil || unread != "" {
			t.Fatalf("stageFiles = %v, unread %q", err, unread)
		}
		return out
	}
	named := func(out []recoveryDrive) bool {
		for _, e := range out {
			if e.DriveID == d.ID.String() && e.Home == types.DriveTeamHome(d) && e.State == treeNotInSet {
				return true
			}
		}
		return false
	}
	if on, err := teamDrivesOn(ctx, pool); err != nil || on {
		t.Fatalf("teamDrivesOn with no site config = %v, %v; want off", on, err)
	}
	if named(staged()) {
		t.Error("the team folder is named while team drives are off")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO site_config (config) VALUES ('{"workspace_providers": {"storage": {"user_drive": {"team_drives": true}}}}'::jsonb)
		ON CONFLICT (singleton) DO UPDATE SET config = EXCLUDED.config`); err != nil {
		t.Fatal(err)
	}
	if on, err := teamDrivesOn(ctx, pool); err != nil || !on {
		t.Fatalf("teamDrivesOn with the switch set = %v, %v; want on", on, err)
	}
	if !named(staged()) {
		t.Error("the team folder is not named, not in the set, while team drives are on")
	}
}

// addReadySnapshot inserts a runner and a ready VM snapshot row of it into the rig's target database.
func (rg *rehearseRig) addReadySnapshot() {
	rg.t.Helper()
	ctx := context.Background()
	pool, err := db.Connect(ctx, rg.targetDSN)
	if err != nil {
		rg.t.Fatal(err)
	}
	defer pool.Close() // the rehearsal refuses a target that has another client
	runner := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runners (id, owner, public_key, key_fingerprint, state, max_runs)
		VALUES ($1, 'sub-a', decode(repeat('ab', 32), 'hex'), $2, 'claimed', 2)`, runner, runner.String()); err != nil {
		rg.t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO machine_snapshots (id, owner_subject, runner_id, machine_kind, image_ref, image_id, vm_machine, layer_name, state)
		VALUES ($1, 'sub-a', $2, 'linux_vm', 'example.invalid/img:1', 'img-1', '{}'::jsonb, 'layer-1', 'ready')`, uuid.New(), runner); err != nil {
		rg.t.Fatal(err)
	}
}

// TestRecoveryFiles_AReadyVMSnapshotTheManifestCountsLeavesTheRehearsalIncomplete: the manifest is taken over a database
// with one ready snapshot row, so it records one (not unknown), and the rehearsal ends incomplete, exit five, naming
// the count on both sides.
func TestRecoveryFiles_AReadyVMSnapshotTheManifestCountsLeavesTheRehearsalIncomplete(t *testing.T) {
	rg := newRehearseRig(t)
	rg.addReadySnapshot()
	dir := rg.stagedSet()
	m, err := readRecoveryManifest(dir, "verify the set")
	if err != nil {
		t.Fatal(err)
	}
	if m.VMSnapshotsReady == nil || *m.VMSnapshotsReady != 1 {
		t.Fatalf("manifest vm_snapshots_ready = %v; want a recorded 1", m.VMSnapshotsReady)
	}
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseIncomplete)
	if c, _ := r.check("vm_snapshots"); c.Result != resultIncomplete || c.Counts["ready"] != 1 || c.Counts["manifest_ready"] != 1 {
		t.Errorf("vm_snapshots = %+v; want incomplete counting 1 on both sides", c)
	}
}

// TestRecoveryFiles_AReadyVMSnapshotOnlyTheRestoreHoldsLeavesTheRehearsalIncomplete: the manifest, taken before the
// snapshot row existed, records zero, and the restored database the rehearsal reads has a ready row. The manifest's
// zero does not excuse it: the check is incomplete, naming one in the restore and none in the manifest.
func TestRecoveryFiles_AReadyVMSnapshotOnlyTheRestoreHoldsLeavesTheRehearsalIncomplete(t *testing.T) {
	rg := newRehearseRig(t)
	dir := rg.stagedSet()
	m, err := readRecoveryManifest(dir, "verify the set")
	if err != nil {
		t.Fatal(err)
	}
	if m.VMSnapshotsReady == nil || *m.VMSnapshotsReady != 0 {
		t.Fatalf("manifest vm_snapshots_ready = %v; want a recorded zero", m.VMSnapshotsReady)
	}
	rg.addReadySnapshot()
	r := rg.runSet(dir)
	requireExit(t, r.err, exitRehearseIncomplete)
	c, _ := r.check("vm_snapshots")
	if c.Result != resultIncomplete || c.Counts["ready"] != 1 || c.Counts["manifest_ready"] != 0 {
		t.Errorf("vm_snapshots = %+v; want incomplete counting 1 in the restore and 0 in the manifest", c)
	}
}
