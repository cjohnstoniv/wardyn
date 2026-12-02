// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package movepack

import (
	"bytes"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
)

// A sealed spool reads back exactly what was written, for sizes at and around the chunk bound, and refuses a spool
// with a changed byte, a missing tail, or chunks swapped. A reader of exactly the file's size, as Writer.Add reads,
// refuses a spool missing its last tag or its last chunk, at exact multiples of the chunk too.
func TestSpool_SealedRoundTripAndTamper(t *testing.T) {
	for _, size := range []int{0, 1, spoolChunk - 1, spoolChunk, spoolChunk + 1, 3 * spoolChunk, 3*spoolChunk + 7} {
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
		// Only from 16 bytes: a 1-byte plaintext shows up in random ciphertext by chance about one run in sixteen.
		if size >= 16 && bytes.Contains(sealed.Bytes(), plain[:min(size, 64)]) {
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
		if int64(sealed.Len()) != spoolDiskBytes(int64(size)) {
			t.Errorf("size %d: the spool is %d bytes, the budget counts %d", size, sealed.Len(), spoolDiskBytes(int64(size)))
		}
		for _, cut := range []int{w.aead.Overhead(), min(sealed.Len(), (size-1)%spoolChunk+1+w.aead.Overhead())} {
			if size == 0 {
				break
			}
			o := &openReader{src: bytes.NewReader(sealed.Bytes()[:sealed.Len()-cut]), aead: w.aead, size: int64(size), path: "f"}
			if _, err := io.CopyN(io.Discard, o, int64(size)); !errors.Is(err, ErrArchiveRefused) {
				t.Errorf("size %d: a spool missing its last %d bytes read to its size %v; want refused", size, cut, err)
			}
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

// A file that alone passes the spool budget, tags counted, is refused with ErrCarriedTooLarge however idle the
// budget; one past only what another spool leaves is refused with ErrSpoolBusy and fits once that spool is gone.
// Every spooled byte is given back once the stream ends, refused or not.
func TestSpool_BudgetBoundsAndReturns(t *testing.T) {
	saved := spoolBudget.max
	t.Cleanup(func() { spoolBudget.mu.Lock(); spoolBudget.max = saved; spoolBudget.mu.Unlock() })
	spoolBudget.mu.Lock()
	spoolBudget.max = spoolDiskBytes(spoolMemBytes + 5)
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
	// Its plaintext is within the budget; with its tags it is not.
	if err := read(stream(spoolMemBytes + 6)); !errors.Is(err, ErrCarriedTooLarge) || errors.Is(err, ErrSpoolBusy) {
		t.Fatalf("a file past the whole budget: %v; want ErrCarriedTooLarge", err)
	}
	held, err := reserveSpool(1)
	if err != nil {
		t.Fatal(err)
	}
	err = read(stream(spoolMemBytes + 5))
	releaseSpool(held)
	if !errors.Is(err, ErrSpoolBusy) || errors.Is(err, ErrCarriedTooLarge) {
		t.Fatalf("a file past what another spool leaves: %v; want ErrSpoolBusy", err)
	}
	if err := read(stream(spoolMemBytes + 5)); err != nil {
		t.Fatalf("the same file once the other spool is gone: %v", err)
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

// A declared size at or past the budget is refused as too large, whatever its size, math.MaxInt64 included, and
// leaves what is used as it was: no reservation wraps negative. The largest size that fits is taken whole.
func TestSpool_OversizedDeclarationsLeaveTheBudget(t *testing.T) {
	spoolBudget.mu.Lock()
	savedMax, savedUsed := spoolBudget.max, spoolBudget.used
	spoolBudget.mu.Unlock()
	t.Cleanup(func() {
		spoolBudget.mu.Lock()
		spoolBudget.max, spoolBudget.used = savedMax, savedUsed
		spoolBudget.mu.Unlock()
	})
	const ceiling = 10 * spoolChunk
	spoolBudget.mu.Lock()
	spoolBudget.max, spoolBudget.used = ceiling, 0
	spoolBudget.mu.Unlock()
	used := func() int64 {
		spoolBudget.mu.Lock()
		defer spoolBudget.mu.Unlock()
		return spoolBudget.used
	}
	if got := spoolDiskBytes(math.MaxInt64); got != math.MaxInt64 {
		t.Errorf("spoolDiskBytes(MaxInt64) = %d, want it held at MaxInt64", got)
	}
	for _, size := range []int64{math.MaxInt64, math.MaxInt64 - spoolChunk + 1, ceiling + 1, ceiling} {
		need, err := reserveSpool(size)
		if !errors.Is(err, ErrCarriedTooLarge) || need != 0 {
			t.Errorf("a declared %d bytes reserved %d, %v; want ErrCarriedTooLarge", size, need, err)
		}
		if u := used(); u != 0 {
			t.Fatalf("after refusing %d bytes the budget holds %d, want 0", size, u)
		}
	}
	// The largest that fits: nine whole chunks and the rest of the tenth, after ten tags.
	fits := int64(ceiling - 10*spoolTag)
	need, err := reserveSpool(fits)
	if err != nil || need != ceiling || used() != ceiling {
		t.Fatalf("a declared %d bytes reserved %d, %v, holding %d; want the whole %d", fits, need, err, used(), ceiling)
	}
	releaseSpool(need)
	if need, err := reserveSpool(fits + 1); !errors.Is(err, ErrCarriedTooLarge) || used() != 0 {
		t.Fatalf("a declared %d bytes reserved %d, %v, holding %d; want ErrCarriedTooLarge and 0", fits+1, need, err, used())
	}
}
