// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func openLockFile(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// A shared lock held for far longer than the old three tries (100 ms) and then released is waited out.
func TestFlockExclusive_WaitsOutSharedLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.lock")
	// The descriptor is read here, not in the timer: the race detector sees no order between the timer's read of
	// the *os.File and the cleanup's Close, since the lock that orders them is the kernel's.
	probe := int(openLockFile(t, path).Fd())
	if err := unix.Flock(probe, unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(400*time.Millisecond, func() { _ = unix.Flock(probe, unix.LOCK_UN) })
	if err := flockExclusive(openLockFile(t, path)); err != nil {
		t.Fatalf("flockExclusive beside a short shared lock: %v", err)
	}
}

// An exclusive lock that is never released refuses the second taker after the window, not at once and not never.
func TestFlockExclusive_RefusesHeldLockAfterWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.lock")
	if err := flockExclusive(openLockFile(t, path)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := flockExclusive(openLockFile(t, path)); err == nil {
		t.Fatal("second flockExclusive succeeded while the first held the lock")
	}
	if d := time.Since(start); d < lockWindow || d > lockWindow+time.Second {
		t.Fatalf("refused after %v, want about %v", d, lockWindow)
	}
}

// A second serve on the same state directory is refused with the lifecycle message while the first serves.
func TestNew_RefusesSecondServeWhileFirstServes(t *testing.T) {
	m, sub, _, _ := managerFixture(t)
	second, err := New(m.dir, m.runnerID, sub, uuid.UUID.String, noOutput, noErase)
	if err == nil {
		second.Close()
		t.Fatal("a second serve started beside the first")
	}
	if !strings.Contains(err.Error(), "already active") {
		t.Fatalf("second serve refused with %q, want the already-active message", err)
	}
}
