// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A failed tools update leaves the copy it refused in the machine's folder and moves the person's old copy aside.
// Neither a resume nor a fresh start boots that folder while the old copy is beside it: the start is refused as
// incomplete and names the old copy.
func TestKeptResumeRefusedWhileAnOldCopyIsBeside(t *testing.T) {
	for _, mode := range []string{KeptResume, KeptFresh} {
		t.Run(mode, func(t *testing.T) {
			id := uuid.New()
			dir := filepath.Join(t.TempDir(), RunKey(id.String()))
			if err := WriteKept(dir, KeptRecord{ID: id.String(), OwnerHash: "owner-hash", RunnerID: "runner-1"}); err != nil {
				t.Fatal(err)
			}
			cfg := RunConfig{RunID: uuid.NewString(), BaseDir: t.TempDir(), Identity: IdentityTravel,
				Kept: &KeptRun{ID: id.String(), Mode: mode, OwnerHash: "owner-hash", RunnerID: "runner-1", IdleDays: 30}}
			old := dir + ".update.old-x"
			if err := os.MkdirAll(old, 0o700); err != nil {
				t.Fatal(err)
			}
			_, _, release, err := openKept(nil, cfg, dir, time.Now())
			if err == nil {
				release()
				t.Fatal("openKept booted a folder with an old copy beside it")
			}
			if !errors.Is(err, ErrKeptIncomplete) || !strings.Contains(err.Error(), old) {
				t.Fatalf("openKept = %v; want ErrKeptIncomplete naming %s", err, old)
			}
			// With the copy gone the same call gets past the check: whatever it says is not about the old copy.
			if err := os.Remove(old); err != nil {
				t.Fatal(err)
			}
			_, _, release, err = openKept(nil, cfg, dir, time.Now())
			if err == nil {
				release()
			} else if strings.Contains(err.Error(), "old copy") {
				t.Fatalf("openKept with no old copy = %v; want an error that is not about the old copy", err)
			}
		})
	}
}
