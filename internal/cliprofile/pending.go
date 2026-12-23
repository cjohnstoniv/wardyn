// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package cliprofile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// pendingName is the PendingSetup file, beside the profile: the one directory that is there before the
// runner has an identity and that wardyn-runnerd setup knows too.
const pendingName = "runner-setup.json"

// PendingSetup is a `wardyn runner setup` or `install` that has started on this computer and not finished:
// what of the things it was asked for is still to do, so that a later one can finish it. It holds no secret.
type PendingSetup struct {
	Org     string `json:"org"` // as Normalize writes it
	Pool    string `json:"pool,omitempty"`
	Default bool   `json:"default,omitempty"`
}

// WritePendingSetup records p in dir.
func WritePendingSetup(dir string, p PendingSetup) error {
	return storeJSON(dir, pendingName, p, 0o600)
}

// ReadPendingSetup is dir's unfinished setup, or nil when there is none.
func ReadPendingSetup(dir string) (*PendingSetup, error) {
	path := filepath.Join(dir, pendingName)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var p PendingSetup
	if err == nil {
		err = json.Unmarshal(raw, &p)
	}
	if err != nil {
		return nil, fmt.Errorf("%s, where an unfinished runner setup keeps the pool and default it was asked for, cannot be read: %w. Remove it to go on, then give --pool and --default again", path, err)
	}
	return &p, nil
}

// ClearPendingSetup says that dir's setup finished; one that is not there is no error.
func ClearPendingSetup(dir string) error {
	if err := os.Remove(filepath.Join(dir, pendingName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
