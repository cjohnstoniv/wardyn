// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
)

// keptUpdateSuffix names a tools update's staging beside a kept machine's folder (<key>.update), and with
// ".lock" its lock.
const keptUpdateSuffix = ".update"

// removeKept deletes a kept machine, holding its lock throughout as macvm.RemoveKept does (removeKeptHeld),
// waiting up to wait for it. ErrKeptLocked while a boot or an update still holds it; false with no error
// when there was no folder.
func removeKept(dir string, wait time.Duration) (bool, error) {
	unlock, err := macvm.LockKeptWait(dir, wait)
	if err != nil {
		return false, err
	}
	defer unlock()
	return removeKeptHeld(dir)
}

// removeKeptHeld deletes a kept machine whose lock the caller holds, and with it a tools update's staging
// the update left (no update runs while the lock is held): the old generations an update moved aside
// (macvm.RemoveOldGenerations), the staging and its lock, the folder, then the folder's lock file.
func removeKeptHeld(dir string) (bool, error) {
	if err := macvm.RemoveOldGenerations(dir); err != nil {
		return false, err
	}
	return removeKeptFolderHeld(dir)
}

// removeKeptFolderHeld is removeKeptHeld that leaves the old generations an update moved aside. The sweep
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
