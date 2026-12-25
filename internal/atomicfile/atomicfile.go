// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package atomicfile replaces a file whole: written aside, synced, then renamed over the old one. A reader, a crash
// or a power loss sees the old file or the new one, never part of it.
package atomicfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Write replaces path with data, at exactly mode whatever the umask.
func Write(path string, data []byte, mode os.FileMode) error {
	return WriteFrom(path, mode, func(w io.Writer) error { _, err := w.Write(data); return err })
}

// WriteFrom is Write with the content write writes. Its temporary file is ".<name>.<random>" beside path, 0600 until
// it is whole, and is removed on an error.
func WriteFrom(path string, mode os.FileMode, write func(io.Writer) error) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	if err = errors.Join(write(f), f.Chmod(mode)); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = Commit(f, func() error { return os.Rename(f.Name(), path) }); err != nil {
		return err
	}
	// Best effort: the new file is in place, and not every system or filesystem can sync a directory.
	if d, derr := os.Open(filepath.Dir(path)); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Commit syncs and closes f, then renames it: for a caller that makes and renames its file through a directory it holds
// open. The caller removes the file on an error. The directory is not synced: after a power loss the old file may be back.
func Commit(f *os.File, rename func() error) error {
	if err := errors.Join(syncFile(f), f.Close()); err != nil {
		return err
	}
	return rename()
}

// syncFile is Commit's file sync; a variable so a test can fail it.
var syncFile = (*os.File).Sync
