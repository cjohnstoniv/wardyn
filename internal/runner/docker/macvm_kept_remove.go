// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
)

// The removal of a kept machine's files: its folder, its update staging, and the old generations a failed tools
// update moved aside. A folder key is the id's first 12 hex digits, so two machines can share one: a delete takes
// only what names its own full id (removeKeptOf), and only a revoked runner's erase takes everything
// (removeKeptAll).

// keptUpdateSuffix names a tools update's staging beside a kept machine's folder (<key>.update), and with
// ".lock" its lock.
const keptUpdateSuffix = ".update"

// errKeptOldGenerationLeft is an expiry-driven delete of a machine whose folder is gone, or another machine's,
// while an old copy of it a failed tools update moved aside is still on this Mac: the person's old disk, which only
// an explicit delete removes.
var errKeptOldGenerationLeft = errors.New("docker: an old copy of the kept machine is still on this Mac")

// removeKeptAll deletes everything at a kept machine's folder key, holding its lock throughout, waiting up to wait:
// every old generation an update moved aside, whoever's it is, the staging and its lock, the folder, then the
// folder's lock file. EraseKeptMachines alone uses it. ErrKeptLocked while a boot or an update still holds it;
// false with no error when there was no folder.
func removeKeptAll(dir string, wait time.Duration) (bool, error) {
	unlock, err := macvm.LockKeptWait(dir, wait)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := macvm.RemoveOldGenerations(dir); err != nil {
		return false, err
	}
	return removeKeptFolderHeld(dir)
}

// removeKeptByID is removeKeptOf for a caller that does not hold dir's lock: it takes it, waiting up to wait.
func removeKeptByID(dir string, id uuid.UUID, wait time.Duration) (bool, error) {
	unlock, err := macvm.LockKeptWait(dir, wait)
	if err != nil {
		return false, err
	}
	defer unlock()
	return removeKeptOf(dir, id)
}

// removeKeptOf deletes what is id's at dir's folder key, holding dir's lock (the caller's) and the staging's: the
// folder when its record names id, and the staging copy and each old generation when the copy's own record names
// id (keptCopiesOf). Another machine's folder or copy is left. It decides before it removes anything: a folder with
// no record (errKeptRecordMissing), a record that names no machine of this folder (macvm.ErrKeptRecordInvalid) or a
// copy that does not show its machine (macvm.ErrKeptOwnerUnknown) removes nothing. Lock files go last, each only
// once what it locks is gone. True when it removed the folder or a copy, a staging copy alone included.
func removeKeptOf(dir string, id uuid.UUID) (bool, error) {
	_, state, err := keptFolderIs(dir, id)
	if err != nil {
		return false, err
	}
	ours := state == keptFolderOurs
	staging := dir + keptUpdateSuffix
	unlockStaging, err := macvm.LockKept(staging)
	if err != nil {
		return false, err
	}
	defer unlockStaging()
	mine, err := keptCopiesOf(dir, id, ours)
	if err != nil {
		return false, err
	}
	gone := false
	for _, p := range mine {
		if err := os.RemoveAll(p); err != nil {
			return gone, err
		}
		gone = true
	}
	if ours {
		if err := os.RemoveAll(dir); err != nil {
			return gone, err
		}
		gone = true
	}
	for _, p := range []string{staging, dir} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			continue // still there (another machine's folder or copy): its lock stays
		}
		if err := os.Remove(p + ".lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return gone, err
		}
	}
	return gone, nil
}

// keptFolderState is what dir's folder is to the id a delete names.
type keptFolderState int

const (
	keptFolderNone keptFolderState = iota // no folder
	keptFolderOurs                        // its record names the id
	keptFolderTwin                        // its record names another machine of the same folder key
)

// keptFolderIs reads dir's record (macvm.ReadKeptRecord) and says whose folder it is to id. A twin's is one whose
// record names a machine of this folder key; a record that names a machine of another key proves nothing, as one
// that names none does: macvm.ErrKeptRecordInvalid. A folder with no record is errKeptRecordMissing. Neither can be
// shown to be anyone's.
func keptFolderIs(dir string, id uuid.UUID) (macvm.KeptRecord, keptFolderState, error) {
	rec, err := macvm.ReadKeptRecord(dir)
	switch {
	case err == nil && rec.ID == id.String():
		return rec, keptFolderOurs, nil
	case err == nil && macvm.RunKey(rec.ID) == filepath.Base(dir):
		return rec, keptFolderTwin, nil
	case err == nil:
		return macvm.KeptRecord{}, keptFolderNone, fmt.Errorf("%w: %s holds %q, a machine of another folder", macvm.ErrKeptRecordInvalid, dir, rec.ID)
	case !errors.Is(err, fs.ErrNotExist):
		return macvm.KeptRecord{}, keptFolderNone, err
	}
	switch _, serr := keptLstat(dir); {
	case errors.Is(serr, fs.ErrNotExist):
		return macvm.KeptRecord{}, keptFolderNone, nil
	case serr != nil:
		return macvm.KeptRecord{}, keptFolderNone, serr
	}
	return macvm.KeptRecord{}, keptFolderNone, errKeptRecordMissing
}

// keptCopiesOf lists the copies at dir's folder key that are id's: the staging copy and each old generation whose
// own record names id (macvm.KeptCopyOwner), and, when dir's record names id (folderOurs), a staging copy that holds
// no record (keptScratch): an update's clone from before it wrote the machine's record, beside the folder that still
// holds the original. Another machine's copy is left out; one that does not show its machine is
// macvm.ErrKeptOwnerUnknown.
func keptCopiesOf(dir string, id uuid.UUID, folderOurs bool) ([]string, error) {
	staging := dir + keptUpdateSuffix
	olds, err := macvm.OldGenerations(dir)
	if err != nil {
		return nil, err
	}
	var mine []string
	for _, p := range append([]string{staging}, olds...) {
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		if folderOurs && p == staging && keptScratch(p) {
			mine = append(mine, p)
			continue
		}
		owner, err := macvm.KeptCopyOwner(p)
		if err != nil {
			return nil, err
		}
		if owner == id {
			mine = append(mine, p)
		}
	}
	return mine, nil
}

// keptScratch reports whether p is a directory, not a link to one, that holds no kept.json.
func keptScratch(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil || !fi.IsDir() {
		return false
	}
	_, err = os.Lstat(filepath.Join(p, macvm.KeptFile))
	return errors.Is(err, fs.ErrNotExist)
}

// removeKeptFolderHeld is removeKeptAll that leaves the old generations an update moved aside. The sweep
// of a folder with no record uses it: an update whose new copy has no record, and whose swap back failed,
// leaves such a folder with the person's old disk moved aside beside it.
func removeKeptFolderHeld(dir string) (bool, error) {
	if err := removeKeptUpdate(dir); err != nil {
		return false, err
	}
	_, serr := os.Lstat(dir)
	if err := os.RemoveAll(dir); err != nil {
		return false, err
	}
	if err := os.Remove(dir + ".lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return true, err
	}
	return serr == nil, nil
}

// removeKeptUpdate deletes dir's tools update staging and its lock, holding that lock too; the caller holds
// dir's lock, so the staging is one a finished or crashed update left. ErrKeptLocked while an update has it.
func removeKeptUpdate(dir string) error {
	staging := dir + keptUpdateSuffix
	unlock, err := macvm.LockKept(staging)
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := os.Remove(staging + ".lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
