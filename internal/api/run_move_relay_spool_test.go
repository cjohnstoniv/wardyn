// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/movepack"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
)

// relayDiskWatch feeds the relay and, while it does, opens every file this process holds in dir, unlinked ones
// included, through /proc/self/fd, so a spool's bytes on disk are seen while the spool exists.
type relayDiskWatch struct {
	t      *testing.T
	src    io.Reader
	dir    string
	marker []byte
	reads  int
	seen   int
	hit    bool
}

func (d *relayDiskWatch) Read(p []byte) (int, error) {
	n, err := d.src.Read(p)
	if d.reads++; d.reads%16 == 0 {
		fds, rerr := os.ReadDir("/proc/self/fd")
		if rerr != nil {
			d.t.Skipf("no /proc/self/fd: %v", rerr)
		}
		for _, fd := range fds {
			target, lerr := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
			if lerr != nil || !strings.HasPrefix(target, d.dir+string(filepath.Separator)) {
				continue
			}
			if b, ferr := os.ReadFile(filepath.Join("/proc/self/fd", fd.Name())); ferr == nil {
				d.seen++
				d.hit = d.hit || bytes.Contains(b, d.marker)
			}
		}
	}
	return n, err
}

// TestMoveRelay_LargeRefusedFileLeavesNoPlaintextOnDisk: the production relay, given a carried file over the
// in-memory bound that holds one of the run's secret values at its end, refuses it as a scan hit, sends the import
// none of it, and while the file waited for its verdict in the temporary directory no plaintext of it was on disk.
func TestMoveRelay_LargeRefusedFileLeavesNoPlaintextOnDisk(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	const value = "wdn-relay-spool-value-41c9e7"
	marker := "relay-plain-marker-9a1f-"
	set := runner.CarriedSet{Roots: []string{"/home/agent/work"}}
	var stream bytes.Buffer
	w, err := movepack.NewWriter(&stream, set)
	if err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat(marker, (5<<20)/len(marker)+1) + value
	if err := w.Add(movepack.Header{Path: "home/agent/work", Type: movepack.TypeDir, Mode: 0o755}, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Add(movepack.Header{Path: "home/agent/work/big.bin", Type: movepack.TypeFile, Mode: 0o644, Size: int64(len(content))},
		strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
	watch := &relayDiskWatch{t: t, src: &stream, dir: tmp, marker: []byte(marker)}
	var dst bytes.Buffer
	_, err = moveRelay(watch, &dst, set, movepack.DefaultMaxBytes, secretmask.NewMasker([][]byte{[]byte(value)}))
	if !errors.Is(err, movepack.ErrValueFound) || moveRelayReason(err) != reasonMoveScanHit {
		t.Fatalf("relay = %v (reason %s); want a scan hit", err, moveRelayReason(err))
	}
	if watch.seen == 0 {
		t.Fatal("no spool file was seen in the temporary directory; the test proves nothing")
	}
	if watch.hit {
		t.Error("a spool file on disk held the carried file's plaintext")
	}
	if bytes.Contains(dst.Bytes(), []byte(marker)) || bytes.Contains(dst.Bytes(), []byte("big.bin")) {
		t.Error("the import received the refused file")
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("the temporary directory holds %d files (%v) after the relay, want none", len(left), err)
	}
}
