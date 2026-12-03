// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package movepack_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/movepack"
)

// TestMoveScan_RefusedFileReachesNoDestination: the relay re-emits a scanned stream onto the destination's writer.
// A file the scan refuses, by its stored bytes, by a git object it decodes, or by where a .git pointer points, and
// whether it is held in memory or in a temporary file, sends none of its bytes and not its header to the
// destination; the clean file before it does arrive. The marker bytes are synthetic.
func TestMoveScan_RefusedFileReachesNoDestination(t *testing.T) {
	const g = "home/agent/work/.git"
	const o = g + "/objects"
	id := strings.Repeat("cd", 19)
	big := strings.Repeat("m", 5<<20) + "marker-spooled-" + secret
	loose := looseObject(t, 300+len(secret), []byte(strings.Repeat("a", 300)+secret))
	pointer := "gitdir: /home/agent/elsewhere-marker-7d41/.git\n"
	clean := reg("home/agent/work/-clean.txt", "clean-marker-0b9e")
	rows := []struct {
		name    string
		files   []file
		refused string // the refused file's path
		stored  string // its stored bytes
		want    error
	}{
		{"a value in a small file", []file{dir("home/agent/work"), clean, reg("home/agent/work/a.env", "marker-held-"+secret)},
			"home/agent/work/a.env", "marker-held-" + secret, movepack.ErrValueFound},
		{"a value at the end of a spooled file", []file{dir("home/agent/work"), clean, reg("home/agent/work/big.bin", big)},
			"home/agent/work/big.bin", big, movepack.ErrValueFound},
		{"a value in a git object", []file{dir("home/agent/work"), clean, dir(g), reg(g+"/HEAD", "ref: refs/heads/main\n"), dir(o), dir(o + "/cd"),
			reg(o+"/cd/"+id, loose)}, o + "/cd/" + id, loose, movepack.ErrValueFound},
		{"a .git pointer outside the roots", []file{dir("home/agent/work"), clean, dir("home/agent/work/sub"), reg("home/agent/work/sub/.git", pointer)},
			"home/agent/work/sub/.git", pointer, movepack.ErrGitOutsideRoots},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			stream, _ := pack(t, row.files...)
			spoolDir := t.TempDir()
			opts := scanning(movepack.Limits{})
			opts.SpoolDir = spoolDir
			r, err := movepack.NewReader(bytes.NewReader(stream), opts)
			if err != nil {
				t.Fatal(err)
			}
			var dst bytes.Buffer
			w, err := movepack.NewWriter(&dst, set)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := movepack.Copy(w, r); !errors.Is(err, row.want) {
				t.Fatalf("copy = %v; want %v", err, row.want)
			}
			r.Close()
			got := dst.Bytes()
			if bytes.Contains(got, []byte(row.stored)) || bytes.Contains(got, []byte(row.refused)) {
				t.Fatalf("the destination received the refused file %q (%d bytes sent)", row.refused, len(got))
			}
			if !bytes.Contains(got, []byte(clean.content)) {
				t.Errorf("the clean file before the refused one did not reach the destination")
			}
			if left, err := os.ReadDir(spoolDir); err != nil || len(left) != 0 {
				t.Errorf("spool directory after the refusal holds %d files (%v), want none", len(left), err)
			}
		})
	}
}

// TestMoveScan_SpooledFileRoundTrips: a clean file larger than the in-memory bound is judged from its temporary
// file and re-emitted whole, the digest agreeing, and the temporary file is gone once the stream ends.
func TestMoveScan_SpooledFileRoundTrips(t *testing.T) {
	content := strings.Repeat("0123456789abcdef", (5<<20)/16+3)
	stream, m := pack(t, dir("home/agent/work"), reg("home/agent/work/big.bin", content), reg("home/agent/work/zafter.txt", "after"))
	spoolDir := t.TempDir()
	opts := scanning(movepack.Limits{})
	opts.SpoolDir = spoolDir
	r, err := movepack.NewReader(bytes.NewReader(stream), opts)
	if err != nil {
		t.Fatal(err)
	}
	var dst bytes.Buffer
	w, err := movepack.NewWriter(&dst, set)
	if err != nil {
		t.Fatal(err)
	}
	got, err := movepack.Copy(w, r)
	if err != nil || got.Digest != m.Digest {
		t.Fatalf("copy = %v, %v; want digest %s", got.Digest, err, m.Digest)
	}
	if !bytes.Equal(dst.Bytes(), stream) {
		t.Error("the re-emitted stream differs from the one read")
	}
	if left, err := os.ReadDir(spoolDir); err != nil || len(left) != 0 {
		t.Errorf("spool directory after the stream holds %d files (%v), want none", len(left), err)
	}
}

// diskWatch reads a stream for the relay and, every so often while it is read, opens every file the process holds
// in dir, unlinked ones included, through /proc/self/fd: a spool's bytes on disk are seen while it exists.
type diskWatch struct {
	t        *testing.T
	src      io.Reader
	dir      string
	marker   []byte
	reads    int
	seen     int
	plainHit bool
}

func (d *diskWatch) Read(p []byte) (int, error) {
	n, err := d.src.Read(p)
	if d.reads++; d.reads%16 == 0 {
		d.look()
	}
	return n, err
}

func (d *diskWatch) look() {
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		d.t.Skipf("no /proc/self/fd: %v", err)
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil || !strings.HasPrefix(target, d.dir+string(filepath.Separator)) {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil {
			continue
		}
		d.seen++
		if bytes.Contains(b, d.marker) {
			d.plainHit = true
		}
	}
}

// TestMoveScan_SpoolHoldsNoPlaintext: a file over the in-memory bound, clean or refused, waits for its verdict in a
// temporary file that holds none of its plaintext while it exists, and the file is gone once the stream ends.
func TestMoveScan_SpoolHoldsNoPlaintext(t *testing.T) {
	marker := "plain-marker-5c2e-"
	body := strings.Repeat(marker, (5<<20)/len(marker)+1)
	for _, refused := range []bool{false, true} {
		content := body
		var want error
		if refused {
			content, want = body+secret, movepack.ErrValueFound
		}
		stream, _ := pack(t, dir("home/agent/work"), reg("home/agent/work/big.bin", content))
		spoolDir := t.TempDir()
		opts := scanning(movepack.Limits{})
		opts.SpoolDir = spoolDir
		watch := &diskWatch{t: t, src: bytes.NewReader(stream), dir: spoolDir, marker: []byte(marker)}
		r, err := movepack.NewReader(watch, opts)
		if err != nil {
			t.Fatal(err)
		}
		w, err := movepack.NewWriter(io.Discard, set)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := movepack.Copy(w, r); !errors.Is(err, want) {
			t.Fatalf("refused=%v: copy = %v; want %v", refused, err, want)
		}
		r.Close()
		if watch.seen == 0 {
			t.Fatalf("refused=%v: no spool file was seen on disk; the test proves nothing", refused)
		}
		if watch.plainHit {
			t.Errorf("refused=%v: a spool file on disk held the file's plaintext", refused)
		}
		if left, err := os.ReadDir(spoolDir); err != nil || len(left) != 0 {
			t.Errorf("refused=%v: spool directory holds %d files (%v), want none", refused, len(left), err)
		}
	}
}
