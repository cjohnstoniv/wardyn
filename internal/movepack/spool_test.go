// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package movepack

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// A sealed spool reads back exactly what was written, for sizes at and around the chunk bound, and refuses a spool
// with a changed byte, a missing tail, or chunks swapped.
func TestSpool_SealedRoundTripAndTamper(t *testing.T) {
	for _, size := range []int{0, 1, spoolChunk - 1, spoolChunk, spoolChunk + 1, 3*spoolChunk + 7} {
		plain := bytes.Repeat([]byte("p"), size)
		var sealed bytes.Buffer
		w, err := newSealWriter(&sealed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(w, bytes.NewReader(plain)); err != nil {
			t.Fatal(err)
		}
		if err := w.close(); err != nil {
			t.Fatal(err)
		}
		if size > 0 && bytes.Contains(sealed.Bytes(), plain[:min(size, 64)]) {
			t.Fatalf("size %d: the spool holds plaintext", size)
		}
		open := func(b []byte) ([]byte, error) {
			return io.ReadAll(&openReader{src: bytes.NewReader(b), aead: w.aead, size: int64(size), path: "f"})
		}
		got, err := open(sealed.Bytes())
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("size %d: read back %d bytes, %v; want the %d written", size, len(got), err, size)
		}
		changed := bytes.Clone(sealed.Bytes())
		changed[len(changed)/2] ^= 1
		if _, err := open(changed); !errors.Is(err, ErrArchiveRefused) {
			t.Errorf("size %d: a changed spool read %v; want refused", size, err)
		}
		if _, err := open(sealed.Bytes()[:sealed.Len()-1]); !errors.Is(err, ErrArchiveRefused) {
			t.Errorf("size %d: a cut spool read %v; want refused", size, err)
		}
		if size > 2*spoolChunk {
			c := spoolChunk + w.aead.Overhead()
			b := sealed.Bytes()
			swapped := append(append(append([]byte{}, b[c:2*c]...), b[:c]...), b[2*c:]...)
			if _, err := open(swapped); !errors.Is(err, ErrArchiveRefused) {
				t.Errorf("size %d: swapped chunks read %v; want refused", size, err)
			}
		}
	}
}

// A file larger than what the spool budget has left is refused with ErrSpoolBusy, and every spooled byte is given
// back once the stream ends, refused or not.
func TestSpool_BudgetBoundsAndReturns(t *testing.T) {
	saved := spoolBudget.max
	t.Cleanup(func() { spoolBudget.mu.Lock(); spoolBudget.max = saved; spoolBudget.mu.Unlock() })
	spoolBudget.mu.Lock()
	spoolBudget.max = spoolMemBytes + 10
	spoolBudget.mu.Unlock()
	set := Set{Roots: []string{"/home/agent/work"}}
	stream := func(size int) []byte {
		var b bytes.Buffer
		w, err := NewWriter(&b, set)
		if err != nil {
			t.Fatal(err)
		}
		_ = w.Add(Header{Path: "home/agent/work", Type: TypeDir, Mode: 0o755}, nil)
		_ = w.Add(Header{Path: "home/agent/work/f", Type: TypeFile, Mode: 0o644, Size: int64(size)}, strings.NewReader(strings.Repeat("x", size)))
		if _, err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	read := func(b []byte) error {
		r, err := NewReader(bytes.NewReader(b), Options{Set: set, Detect: func() Detector { return nopDetector{} }, SpoolDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		for {
			_, c, err := r.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if c != nil {
				if _, err := io.Copy(io.Discard, c); err != nil {
					return err
				}
			}
		}
	}
	if err := read(stream(spoolMemBytes + 5)); err != nil {
		t.Fatalf("a file within the budget: %v", err)
	}
	if err := read(stream(spoolMemBytes + 11)); !errors.Is(err, ErrSpoolBusy) {
		t.Fatalf("a file past the budget: %v; want ErrSpoolBusy", err)
	}
	spoolBudget.mu.Lock()
	used := spoolBudget.used
	spoolBudget.mu.Unlock()
	if used != 0 {
		t.Fatalf("the budget holds %d bytes after both streams ended, want 0", used)
	}
}

type nopDetector struct{}

func (nopDetector) Write(p []byte) (int, error) { return len(p), nil }
func (nopDetector) Found() bool                 { return false }
