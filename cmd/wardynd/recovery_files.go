// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/recoveryset"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Recordings and drive bytes of the recovery set (recovery-set.md §2.1, §6). They reach the set as plain
// directories the operator copies in: recordings/ under the fs store, drives/<drive id>/<home>/ for each
// drive object. The manifest records each tree's digest; the rehearsal compares.

const (
	treeStaged   = "staged"
	treeNotInSet = "not_in_set"

	recordingsDir = "recordings"
	drivesDir     = "drives"
)

// recoveryTree is one staged directory's entry: staged with its digest, or not_in_set.
type recoveryTree struct {
	State      string `json:"state"`
	Entries    int    `json:"entries,omitempty"`
	TreeSHA256 string `json:"tree_sha256,omitempty"`
}

// recoveryRecordings is the recordings entry: the store kind, and under fs the staged tree.
type recoveryRecordings struct {
	Store string        `json:"store"`
	Tree  *recoveryTree `json:"tree,omitempty"`
}

// recoveryDrive is one drive object: the drive and home it belongs to, its backend and substrate object
// name, and its staged tree. A drive with no staged home has Home and Object empty and State not_in_set.
// Object is the volume or claim the home's bytes live in, never the staging directory: a portal's folder
// is DrivePortalObjectName's, and a home whose object cannot be named for certain has Object empty and
// ObjectUnknown saying why.
// It carries no subject field, but a home can still name the person: a managed home is a hash, while a
// host_path home built from the sub or email_local template is the person's claim.
type recoveryDrive struct {
	DriveID string `json:"drive_id"`
	Home    string `json:"home,omitempty"`
	Backend string `json:"backend,omitempty"`
	Object  string `json:"object,omitempty"`
	// ObjectUnknown is set, with Object empty, when the staged home's object cannot be named for certain.
	ObjectUnknown string `json:"object_unknown,omitempty"`
	recoveryTree
}

// recoveryObjectUnknown is ObjectUnknown for a staged home of a drive that can hold portal folders, shaped
// like a portal's folder, that no portal allocation of the drive names: a removed portal's folder lives in
// its own object, so it is not guessed.
const recoveryObjectUnknown = "the home has a portal folder's shape, but no portal allocation of the drive names it, so its volume or claim is not known"

// portalHomeShape is the shape of types.DrivePortalHome: p- and 20 lowercase hex characters.
var portalHomeShape = regexp.MustCompile(`^p-[0-9a-f]{20}$`)

// drivePortalCapable reports whether d can hold a portal's folder: the rule portalResolvedDrive
// (internal/api/run_drives_portal.go) mounts one by, a team drive on docker_volume or k8s_pvc_static with
// no second place. Every other drive's home is a drive object of its own, host_path's <host_root>/<home>
// among them, whatever its name looks like: a sub or email_local home may be p- and 20 hex characters.
func drivePortalCapable(d types.UserDrive) bool {
	return d.Team && d.AltBackend == "" &&
		(d.Backend == types.DriveBackendDockerVolume || d.Backend == types.DriveBackendK8sPVCStatic)
}

// portalHomes reads the folder (types.DrivePortalHome) of every portal allocation, by drive.
func portalHomes(drives []types.UserDriveListItem, grants []types.UserDriveGrant) map[uuid.UUID]map[string]bool {
	byID := map[uuid.UUID]types.UserDrive{}
	for _, d := range drives {
		byID[d.ID] = d.UserDrive
	}
	out := map[uuid.UUID]map[string]bool{}
	for _, g := range grants {
		d, ok := byID[g.DriveID]
		if !ok || g.SubjectType != types.DriveSubjectPortal {
			continue
		}
		portal, err := uuid.Parse(g.Subject)
		if err != nil {
			continue
		}
		if out[g.DriveID] == nil {
			out[g.DriveID] = map[string]bool{}
		}
		out[g.DriveID][types.DrivePortalHome(d, portal)] = true
	}
	return out
}

// stagedDriveObject names the object a staged home's bytes came from, as the run resolved it. On a drive
// that can hold portal folders, a portal allocation's folder is types.DrivePortalObjectName's, and a home of
// that shape no portal allocation names is unknown. Every other home is types.DriveObjectName's.
func stagedDriveObject(d types.UserDrive, home string, portal map[string]bool) (object, unknown string) {
	if drivePortalCapable(d) {
		switch {
		case portal[home]:
			return types.DrivePortalObjectName(d, home), ""
		case portalHomeShape.MatchString(home):
			return "", recoveryObjectUnknown
		}
	}
	return types.DriveObjectName(d, home), ""
}

// treeOf digests the staged directory rel inside the set; an absent one is not_in_set. The last component
// must be a directory and not a symlink, and every component resolves inside the set root.
func treeOf(root *os.Root, rel string) (recoveryTree, error) {
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return recoveryTree{State: treeNotInSet}, nil
	}
	if err != nil {
		return recoveryTree{}, err
	}
	if !info.IsDir() {
		return recoveryTree{}, fmt.Errorf("%s in the set is not a directory", rel)
	}
	d, err := recoveryset.TreeDigestIn(root, rel)
	if err != nil {
		return recoveryTree{}, fmt.Errorf("digest %s: %w", rel, err)
	}
	return recoveryTree{State: treeStaged, Entries: d.Entries, TreeSHA256: d.SHA256}, nil
}

// stageFiles records the recordings and drive entries for the set behind root. unread says, in fixed words, which of
// drive_object_holds and the team drives switch could not be read, "" when both were: the drive entries may then
// leave out a home an allocation or a run hold names (heldDriveObjects, teamDrivesOn). The errors themselves, which
// can name a role or a host, go to stderr only.
func stageFiles(ctx context.Context, pool *pgxpool.Pool, root *os.Root, recordingStore string) (rec recoveryRecordings, out []recoveryDrive, unread string, err error) {
	rec = recoveryRecordings{Store: recordingStore}
	if recordingStore != "pg" && recordingStore != "fs" && recordingStore != "off" {
		return rec, nil, "", fmt.Errorf("WARDYN_RECORDING_STORE is %q; it must be pg, fs or off", recordingStore)
	}
	if recordingStore == "fs" {
		t, err := treeOf(root, recordingsDir)
		if err != nil {
			return rec, nil, "", err
		}
		rec.Tree = &t
	}
	drives, err := store.PG{Pool: pool}.ListUserDrives(ctx)
	if err != nil {
		return rec, nil, "", fmt.Errorf("list drives: %w", err)
	}
	grants, err := store.PG{Pool: pool}.ListUserDriveGrants(ctx)
	if err != nil {
		return rec, nil, "", fmt.Errorf("list drive allocations: %w", err)
	}
	var reasons []string
	unreadable := func(reason string, err error) {
		reasons = append(reasons, reason)
		fmt.Fprintf(os.Stderr, "wardynd: the manifest does not name every drive home (%s: %v); a rehearsal of this set will be incomplete\n", reason, err)
	}
	held, herr := heldDriveObjects(ctx, pool)
	if herr != nil {
		unreadable(holdsUnread, herr)
	}
	team, terr := teamDrivesOn(ctx, pool)
	if terr != nil {
		unreadable(teamSwitchUnread, terr)
	}
	out, err = stageDrives(root, drives, grants, held, team)
	return rec, out, strings.Join(reasons, "; "), err
}

// The manifest's fixed words for a drive_object_holds or team drives switch read that failed (DriveHomesUnread).
const (
	holdsUnread      = "drive_object_holds could not be read"
	teamSwitchUnread = "the team drives switch could not be read"
)

// heldDriveObjects lists, as {backend, object}, every drive object a run recorded a hold on when it was dispatched
// with it (drive_object_holds). An error is recorded in the manifest (DriveHomesUnread), and the rehearsal cannot pass.
// Nothing clears a hold but its run's delete, and a reclaim that finished leaves no row, so an object reclaimed after a
// run held it stays expected until that run is pruned.
func heldDriveObjects(ctx context.Context, pool *pgxpool.Pool) ([][2]string, error) {
	rows, err := pool.Query(ctx, `SELECT DISTINCT backend, object_name FROM drive_object_holds ORDER BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("read drive_object_holds: %w", err)
	}
	held, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
		var h [2]string
		err := r.Scan(&h[0], &h[1])
		return h, err
	})
	if err != nil {
		return nil, fmt.Errorf("read drive_object_holds: %w", err)
	}
	return held, nil
}

// expectedHomes is, by drive id, every home the database names: each portal allocation's folder on a drive that can
// hold one, the team folder of a team drive allocated to a group while team drives are on, a person's allocation's home
// override, a member drive's own home, and the home of each object a run held (heldDriveObjects). It is not every home
// the backend holds: a home derived from a person's claims or a group's membership is named only by a hold, and a
// removed allocation or a pruned run leaves no row, so the drives check reports backend coverage unknown.
func expectedHomes(drives []types.UserDriveListItem, grants []types.UserDriveGrant, held [][2]string, teamDrives bool) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	add := func(d types.UserDrive, home string) {
		id := d.ID.String()
		if out[id] == nil {
			out[id] = map[string]bool{}
		}
		out[id][home] = true
	}
	byID := map[uuid.UUID]types.UserDrive{}
	for _, item := range drives {
		d := item.UserDrive
		byID[d.ID] = d
		if d.OwnerSubject == "" {
			continue
		}
		if d.Team {
			add(d, types.DriveTeamHome(d))
		} else if home, err := types.DriveHomeName(d, d.OwnerSubject, ""); err == nil {
			add(d, home)
		}
	}
	for driveID, homes := range portalHomes(drives, grants) {
		if d := byID[driveID]; drivePortalCapable(d) {
			for home := range homes {
				add(d, home)
			}
		}
	}
	for _, g := range grants {
		d, ok := byID[g.DriveID]
		if !ok || g.SubjectType == types.DriveSubjectPortal {
			continue
		}
		switch {
		case d.Team && teamDrives:
			if g.SubjectType == types.CapabilitySubjectGroup {
				add(d, types.DriveTeamHome(d))
			}
		case g.SubjectType == types.CapabilitySubjectUser && strings.TrimSpace(g.HomeOverride) != "":
			if home, err := types.DriveHomeName(d, "", g.HomeOverride); err == nil {
				add(d, home)
			}
		}
	}
	// A held object belongs to the drive whose prefix is longest: a slug-scheme drive "data" also matches the object
	// of "data-archive", whose prefix extends its own.
	type heldHome struct {
		d    types.UserDrive
		home string
	}
	for _, hold := range held {
		var best []heldHome
		bestLen := 0
		for _, d := range byID {
			if string(d.Backend) != hold[0] || !types.DriveObjectNamedByWardyn(d.Backend) {
				continue
			}
			prefixes := []string{types.DriveObjectName(d, "")}
			if drivePortalCapable(d) {
				prefixes = append(prefixes, types.DrivePortalObjectName(d, ""))
			}
			for _, p := range prefixes {
				home, found := strings.CutPrefix(hold[1], p)
				if !found || !validSegment(home) || len(p) < bestLen {
					continue
				}
				if len(p) > bestLen {
					best, bestLen = nil, len(p)
				}
				best = append(best, heldHome{d, home})
			}
		}
		for _, b := range best {
			add(b.d, b.home)
		}
	}
	return out
}

// teamDrivesOn reads the site's team drives switch (storage.user_drive.team_drives); unset is off. A site config that
// cannot be read is an error, recorded in the manifest (DriveHomesUnread) so the rehearsal cannot pass, never off: a
// team drive's folder is named only while the switch is on.
func teamDrivesOn(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	sc, err := store.PG{Pool: pool}.GetSiteConfig(ctx)
	if err != nil {
		return false, fmt.Errorf("read the team drives switch: %w", err)
	}
	if sc.WorkspaceProviders == nil || sc.WorkspaceProviders.Storage == nil || sc.WorkspaceProviders.Storage.UserDrive == nil {
		return false, nil
	}
	return sc.WorkspaceProviders.Storage.UserDrive.TeamDrives, nil
}

// stageDrives digests every drives/<drive id>/<home> directory in the set, and names each home's object
// from the drive and its allocations (stagedDriveObject). Each home the database names (expectedHomes) that has
// no directory in the set is recorded not_in_set by its home, and a drive with no home either way is recorded
// not_in_set as a whole, so the rehearsal cannot pass without saying so.
func stageDrives(root *os.Root, drives []types.UserDriveListItem, grants []types.UserDriveGrant, held [][2]string, teamDrives bool) ([]recoveryDrive, error) {
	byID := map[string]types.UserDrive{}
	for _, d := range drives {
		byID[d.ID.String()] = d.UserDrive
	}
	portals := portalHomes(drives, grants)
	objects, err := stagedObjects(root)
	if err != nil {
		return nil, err
	}
	expected := expectedHomes(drives, grants, held, teamDrives)
	var out []recoveryDrive
	staged := map[string]bool{}
	stagedHome := map[[2]string]bool{}
	for _, o := range objects {
		id, home := o[0], o[1]
		t, err := treeOf(root, path.Join(drivesDir, id, home))
		if err != nil {
			return nil, err
		}
		e := recoveryDrive{DriveID: id, Home: home, recoveryTree: t}
		if d, ok := byID[id]; ok {
			e.Backend = string(d.Backend)
			e.Object, e.ObjectUnknown = stagedDriveObject(d, home, portals[d.ID])
		}
		out = append(out, e)
		staged[id] = true
		stagedHome[o] = true
	}
	for _, d := range drives {
		id := d.ID.String()
		missing := slices.Sorted(maps.Keys(expected[id]))
		missing = slices.DeleteFunc(missing, func(home string) bool { return stagedHome[[2]string{id, home}] })
		for _, home := range missing {
			e := recoveryDrive{DriveID: id, Home: home, Backend: string(d.Backend), recoveryTree: recoveryTree{State: treeNotInSet}}
			e.Object, e.ObjectUnknown = stagedDriveObject(d.UserDrive, home, portals[d.ID])
			out = append(out, e)
		}
		if !staged[id] && len(expected[id]) == 0 {
			out = append(out, recoveryDrive{DriveID: id, Backend: string(d.Backend), recoveryTree: recoveryTree{State: treeNotInSet}})
		}
	}
	return out, nil
}

// stagedObjects lists every drives/<drive id>/<home> directory in the set as {id, home}, sorted. A drive
// directory that is not named by a uuid, or anything on the way that is not a plain directory, is an error.
func stagedObjects(root *os.Root) ([][2]string, error) {
	ids, err := subdirs(root, drivesDir)
	if err != nil {
		return nil, err
	}
	var out [][2]string
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil {
			return nil, fmt.Errorf("%s/%s in the set is not a drive id", drivesDir, id)
		}
		homes, err := subdirs(root, path.Join(drivesDir, id))
		if err != nil {
			return nil, err
		}
		for _, home := range homes {
			out = append(out, [2]string{id, home})
		}
	}
	return out, nil
}

// subdirs lists the directories directly under rel in the set, sorted. A missing rel has none. Anything
// that is not a directory (a file, or a symlink, which is never followed) is refused by name.
func subdirs(root *os.Root, rel string) ([]string, error) {
	entries, err := fs.ReadDir(root.FS(), rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			return nil, fmt.Errorf("%s/%s in the set is not a directory", rel, e.Name())
		}
		out = append(out, e.Name())
	}
	return out, nil
}

// fileChecks are the rehearsal's recordings, drives and VM snapshots checks.
func (s *rehearseSession) fileChecks(ctx context.Context, set rehearseSet, root *os.Root) ([]rehearseCheck, error) {
	rec, err := s.recordingsCheck(ctx, set, root)
	if err != nil {
		return nil, err
	}
	return []rehearseCheck{rec, drivesCheck(set, root), vmSnapshotsCheck(set, s.restoredVMSnapshots(ctx))}, nil
}

// readyVMSnapshots counts the machine_snapshots rows in state ready, nil when they cannot be read: the manifest then
// says it does not know (vmSnapshotsCheck). The error, which can name a role, goes to stderr only.
func readyVMSnapshots(ctx context.Context, pool *pgxpool.Pool) *int {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM machine_snapshots WHERE state = 'ready'`).Scan(&n); err != nil {
		fmt.Fprintf(os.Stderr, "wardynd: the manifest does not count the ready VM snapshots (%v); a rehearsal of this set will be incomplete\n", err)
		return nil
	}
	return &n
}

// restoredVMSnapshots counts the ready machine_snapshots rows in the restored database the rehearsal reads, nil when
// they cannot be read. The manifest's count is the source's at the time it was taken; this is the restore's.
func (s *rehearseSession) restoredVMSnapshots(ctx context.Context) *int {
	tx, err := s.readTx(ctx, pgx.RepeatableRead)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wardynd: the restored database's ready VM snapshots could not be counted (%v)\n", err)
		return nil
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM machine_snapshots WHERE state = 'ready'`).Scan(&n); err != nil {
		fmt.Fprintf(os.Stderr, "wardynd: the restored database's ready VM snapshots could not be counted (%v)\n", err)
		return nil
	}
	return &n
}

// vmSnapshotsCheck is incomplete while the manifest or the restored database has a ready VM snapshot, or either count
// is unknown or negative. It counts rows and proves nothing about files: a ready snapshot's converted base and layer file
// live on the runner that made it, and the check reads neither that runner nor the set's trees for them, so a ready row
// is never counted as covered. The restored count matters apart from the manifest's: the manifest's is the source's when
// it was taken, and the restored database may hold a row it did not.
func vmSnapshotsCheck(set rehearseSet, restored *int) rehearseCheck {
	c := rehearseCheck{Name: "vm_snapshots", Result: resultPass}
	switch {
	case set.VMSnapshotsReady == nil:
		c.Result, c.Detail = resultIncomplete, "the manifest does not count the ready VM snapshots (an older release took it, or machine_snapshots could not be read); take the manifest again with this release"
	case *set.VMSnapshotsReady < 0:
		c.Result, c.Detail = resultIncomplete, "the manifest's ready VM snapshot count is negative, so it cannot be trusted; take the manifest again with this release"
	case restored == nil:
		c.Result, c.Detail = resultIncomplete, "the ready VM snapshots in the restored database could not be counted, so the runner files they name are not known to be covered"
	case *set.VMSnapshotsReady > 0 || *restored > 0:
		c.Counts = map[string]int{"ready": *restored, "manifest_ready": *set.VMSnapshotsReady}
		c.Result, c.Detail = resultIncomplete, fmt.Sprintf("%d ready VM snapshot rows in the restored database (%d in the manifest): each one's converted base and layer file are on the runner that made it, not in the set, and this rehearsal does not check them", *restored, *set.VMSnapshotsReady)
	}
	return c
}

func (s *rehearseSession) recordingsCheck(ctx context.Context, set rehearseSet, root *os.Root) (rehearseCheck, error) {
	c := rehearseCheck{Name: "recordings", Result: resultPass}
	switch set.Recordings.Store {
	case "off":
		c.Detail = "recordings are off in this deployment"
	case "pg":
		return s.pgRecordings(ctx)
	case "fs":
		return fsRecordings(ctx, set, root), nil
	default:
		c.Result, c.Detail = resultFail, "the manifest records no recordings store; take the manifest again with this release"
	}
	return c, nil
}

// pgRecordings opens every stored cast over the one target backend and parses it through.
func (s *rehearseSession) pgRecordings(ctx context.Context) (rehearseCheck, error) {
	c := rehearseCheck{Name: "recordings", Result: resultPass, Counts: map[string]int{"checked": 0}}
	tx, err := s.readTx(ctx, pgx.RepeatableRead)
	if err != nil {
		return c, fmt.Errorf("begin the recordings check: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT cast_key, payload FROM recordings ORDER BY cast_key`)
	if err != nil {
		return c, fmt.Errorf("read the recordings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var payload []byte
		if err := rows.Scan(&key, &payload); err != nil {
			return c, fmt.Errorf("read the recordings: %w", err)
		}
		c.Counts["checked"]++
		plain, err := checkCast(ctx, bytes.NewReader(payload))
		if err != nil {
			c.Failing = append(c.Failing, "cast "+key+": "+castProblem(err))
		}
		if plain {
			c.Counts["plain_log"]++
		}
	}
	if err := rows.Err(); err != nil {
		return c, fmt.Errorf("read the recordings: %w", err)
	}
	return finish(c), nil
}

// checkCast parses one stored recording and reports whether it was a plain log. A non-empty body that does
// not begin like an asciicast is a plain log: an image without asciinema stores its log as the cast (the
// upload path tells the two apart the same way, by this prefix), and it has no structure to check. An empty
// body, or one that starts with a NUL byte, is damage, not a log, and fails.
func checkCast(ctx context.Context, r io.Reader) (plain bool, err error) {
	br := bufio.NewReaderSize(r, 4096)
	head, err := br.Peek(len(castHeadPrefix))
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return false, err
	}
	if len(head) == 0 || head[0] == 0 {
		return false, recording.ErrInvalidCast
	}
	if !bytes.HasPrefix(head, []byte(castHeadPrefix)) {
		return true, nil
	}
	return false, recording.CopyOutput(ctx, io.Discard, br)
}

// castHeadPrefix opens every asciicast v2 header (the same test internal/api's upload path applies).
const castHeadPrefix = `{"version"`

// castProblem is a cast's parse error without any of its content: the recording package never puts
// sandbox-controlled bytes in ErrInvalidCast, and anything else is reduced to the sentinel.
func castProblem(err error) string {
	if errors.Is(err, recording.ErrInvalidCast) {
		return err.Error()
	}
	return "could not be read"
}

func finish(c rehearseCheck) rehearseCheck {
	if len(c.Failing) > 0 {
		c.Result = resultFail
	}
	return c
}

// fsRecordings compares the staged recordings tree with the manifest's, then parses every cast in it.
// A tree that differs from the manifest is not parsed: it is already a failure, and nothing in it is
// opened.
func fsRecordings(ctx context.Context, set rehearseSet, root *os.Root) rehearseCheck {
	c := rehearseCheck{Name: "recordings", Result: resultPass, Counts: map[string]int{"checked": 0}}
	want := set.Recordings.Tree
	if want == nil {
		c.Result, c.Detail = resultFail, "the manifest records the fs store with no recordings tree; take the manifest again"
		return c
	}
	if want.State == treeNotInSet {
		c.Result, c.Detail = resultIncomplete, "recordings/ was not in the set when the manifest was taken"
		return c
	}
	if f := compareTree(recordingsDir, root, recordingsDir, *want); f != "" {
		c.Failing = append(c.Failing, f)
		return finish(c)
	}
	casts, err := parseCasts(ctx, root)
	c.Counts["checked"] = casts.checked
	if casts.plain > 0 {
		c.Counts["plain_log"] = casts.plain
	}
	c.Failing = append(c.Failing, casts.failing...)
	if err != nil {
		c.Failing = append(c.Failing, "recordings/ could not be read")
	}
	return finish(c)
}

type castRun struct {
	checked int
	plain   int // recordings that are plain logs, passed unparsed
	failing []string
}

// parseCasts parses every .cast file under recordings/ in the set. It opens only regular files, without
// blocking: anything else named .cast is a failure by name and is never opened.
func parseCasts(ctx context.Context, root *os.Root) (castRun, error) {
	var run castRun
	sub, err := root.OpenRoot(recordingsDir)
	if err != nil {
		return run, err
	}
	defer sub.Close()
	err = fs.WalkDir(sub.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// A dot-directory is the store's own bookkeeping: .erased/ holds the
		// empty fence markers that keep an erasure durable, not recordings.
		if d.IsDir() {
			if p != "." && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".cast") {
			return nil
		}
		run.checked++
		if !d.Type().IsRegular() {
			run.failing = append(run.failing, "cast "+p+": is not a regular file")
			return nil
		}
		f, err := sub.OpenFile(p, os.O_RDONLY|unix.O_NONBLOCK, 0)
		if err != nil {
			run.failing = append(run.failing, "cast "+p+": could not be opened")
			return nil
		}
		defer f.Close()
		if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
			run.failing = append(run.failing, "cast "+p+": is not a regular file")
			return nil
		}
		plain, err := checkCast(ctx, f)
		if err != nil {
			run.failing = append(run.failing, "cast "+p+": "+castProblem(err))
		}
		if plain {
			run.plain++
		}
		return nil
	})
	return run, err
}

// compareTree digests rel in the set and returns what differs from want, "" when nothing does. It names
// the tree, never an entry's content.
func compareTree(name string, root *os.Root, rel string, want recoveryTree) string {
	got, err := treeOf(root, rel)
	switch {
	case err != nil:
		return name + " could not be digested"
	case got.State != treeStaged:
		return name + " is in the manifest but not in the set"
	case got.TreeSHA256 != want.TreeSHA256:
		return fmt.Sprintf("%s differs from the manifest (%d entries, manifest %d)", name, got.Entries, want.Entries)
	}
	return ""
}

// macImageStaged reports whether d's directory holds its disk image, a regular file with bytes in it. A mac_disk
// drive is that one file (macvm.Layout.DriveImage), so a directory without it restores nothing.
func macImageStaged(root *os.Root, d recoveryDrive) bool {
	info, err := root.Lstat(path.Join(drivesDir, d.DriveID, d.Home, d.Object+".img"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// warnMacImagesMissing names, as the manifest is taken, each mac_disk home staged without its image, which the
// rehearsal reports incomplete (drivesCheck).
func warnMacImagesMissing(w io.Writer, root *os.Root, drives []recoveryDrive) {
	for _, d := range drives {
		if d.State == treeStaged && d.Backend == string(types.DriveBackendMacDisk) && !macImageStaged(root, d) {
			fmt.Fprintf(w, "wardynd: drive %s home %s is staged without its image %s.img; a rehearsal of this set will be incomplete\n", d.DriveID, d.Home, d.Object)
		}
	}
}

// drivesCheck compares each staged drive object's tree with the manifest's, and fails on any drive object
// in the set that the manifest has no entry for. An object that was not in the set when the manifest was
// taken, a mac_disk home staged without its image, or a manifest that does not say it lists every home the database names (DriveHomesNamed), makes the
// check incomplete, never a pass. Its backend coverage is always unknown (backendCoverageUnknown).
func drivesCheck(set rehearseSet, root *os.Root) rehearseCheck {
	c := rehearseCheck{Name: "drives", Result: resultPass, Counts: map[string]int{"staged": 0, "not_in_set": 0},
		BackendCoverage: backendCoverageUnknown, BackendCoverageNote: backendCoverageUnknownNote}
	var missing []string
	known := map[[2]string]bool{}
	for _, d := range set.Drives {
		if d.State == treeNotInSet {
			c.Counts["not_in_set"]++
			ref := "drive " + d.DriveID
			if d.Home != "" {
				ref += " home " + d.Home
			}
			missing = append(missing, ref)
			continue
		}
		c.Counts["staged"]++
		known[[2]string{d.DriveID, d.Home}] = true
		ref := "drive " + d.DriveID + " home " + d.Home
		if !validSegment(d.DriveID) || !validSegment(d.Home) {
			c.Failing = append(c.Failing, ref+": the manifest names no usable directory")
			continue
		}
		if f := compareTree(ref, root, path.Join(drivesDir, d.DriveID, d.Home), d.recoveryTree); f != "" {
			c.Failing = append(c.Failing, f)
		} else if d.Backend == string(types.DriveBackendMacDisk) && !macImageStaged(root, d) {
			missing = append(missing, ref+" image "+d.Object+".img")
		}
	}
	c.Failing = append(c.Failing, unlistedObjects(root, known)...)
	slices.Sort(missing)
	switch {
	case len(c.Failing) > 0:
		c.Result = resultFail
	case len(missing) > 0:
		c.Result, c.Detail = resultIncomplete, "not in the set: "+strings.Join(missing, ", ")
		if d := driveHomesNotNamedDetail(set); d != "" {
			c.Detail += "; " + d
		}
	case driveHomesNotNamedDetail(set) != "":
		c.Result, c.Detail = resultIncomplete, driveHomesNotNamedDetail(set)
	}
	return c
}

// driveHomesNotNamed is the drives check's detail for a manifest an older release took, which does not say it lists
// every drive home the database names.
const driveHomesNotNamed = "the manifest does not say it lists every drive home its allocations and run holds name (an older release took it); take the manifest again with this release"

// driveHomesNotNamedDetail is why the manifest may leave out a home the database names, "" when it says it does not.
func driveHomesNotNamedDetail(set rehearseSet) string {
	switch {
	case set.DriveHomesUnread != "":
		d := "the drive homes could not all be read when the manifest was taken (" + set.DriveHomesUnread + "), so a home its allocations and run holds name may be left out; "
		if strings.Contains(set.DriveHomesUnread, holdsUnread) {
			return d + "grant the manifest's role SELECT on drive_object_holds if it lacks it, then take the manifest again"
		}
		return d + "take the manifest again"
	case !set.DriveHomesNamed:
		return driveHomesNotNamed
	}
	return ""
}

// The drives check verifies the homes the database names, never every home the backend holds: a backend inventory
// is not part of this release, so its coverage is always unknown, beside whatever result it has.
const (
	backendCoverageUnknown     = "unknown"
	backendCoverageUnknownNote = "homes that no allocation or run hold names are not checked: a home derived from claims or a group's membership (named only by a hold on a Docker volume or k8s_pvc claim, until its run is pruned), one left by a removed or re-pointed allocation, or by a team drive used while team drives were off"
)

// unlistedObjects names every drives/<drive id>/<home> directory in the set that the manifest has no entry
// for: bytes that were added, or moved in, after the manifest was taken.
func unlistedObjects(root *os.Root, known map[[2]string]bool) []string {
	objects, err := stagedObjects(root)
	var out []string
	for _, o := range objects {
		if !known[o] {
			out = append(out, "drive "+o[0]+" home "+o[1]+": in the set but not in the manifest")
		}
	}
	if err != nil {
		out = append(out, drivesDir+"/ could not be listed: "+err.Error())
	}
	return out
}

// validSegment is true for one plain directory name, which is all the manifest may name.
func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && filepath.Base(s) == s && !strings.ContainsAny(s, `/\`)
}
