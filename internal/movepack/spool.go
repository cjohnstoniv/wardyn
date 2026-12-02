// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package movepack

// The spool a scanned file waits in for its verdict. A file up to spoolMemBytes is held in memory. A larger one is
// written to an unlinked temporary file sealed with AES-256-GCM under a key made for that file alone and held only in
// memory, in chunks of spoolChunk bytes, each sealed with its index as the nonce and whether it is the last as its
// additional data: no plaintext of a carried file reaches the disk, and a spool cut, reordered or changed is refused
// as it is read back. The temporary files of every Reader in the process together hold at most spoolBudget bytes,
// counted as written, tags included. A file that alone would pass the budget is refused with ErrCarriedTooLarge; a
// file past only what is left now is refused with ErrSpoolBusy.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
)

const (
	// spoolMemBytes is the largest scanned file a Reader holds in memory while it judges it.
	spoolMemBytes = 4 << 20
	// spoolChunk is the plaintext bytes in each sealed chunk of a temporary spool.
	spoolChunk = 64 << 10
	// spoolTag is the bytes AES-GCM adds to each sealed chunk.
	spoolTag = 16
	// DefaultSpoolBudget is spoolBudget's bound, the size of the largest default stream.
	DefaultSpoolBudget = DefaultMaxBytes
)

// ErrSpoolBusy refuses a scanned file larger than what the process's spool budget has left now.
var ErrSpoolBusy = errors.New("movepack: the spool for files awaiting their scan is full")

// spoolBudget is the bytes every Reader's temporary spools hold at once, at most max.
var spoolBudget = struct {
	mu        sync.Mutex
	used, max int64
}{max: DefaultSpoolBudget}

// spoolDiskBytes is what a temporary spool of size plaintext bytes (0 or more) takes on disk: each chunk carries a
// tag. A total past math.MaxInt64 reads as math.MaxInt64.
func spoolDiskBytes(size int64) int64 {
	chunks := size / spoolChunk
	if size%spoolChunk != 0 || size == 0 {
		chunks++
	}
	tags := chunks * spoolTag // chunks is at most MaxInt64/spoolChunk + 1, so this does not overflow
	if tags > math.MaxInt64-size {
		return math.MaxInt64
	}
	return size + tags
}

// reserveSpool takes from the budget what a spool of size plaintext bytes takes on disk, and returns it:
// ErrCarriedTooLarge where that is over the whole budget, ErrSpoolBusy where it is over only what is left. A size
// declared past the budget is refused before any arithmetic on it, and a reservation never lowers what is used.
func reserveSpool(size int64) (int64, error) {
	spoolBudget.mu.Lock()
	defer spoolBudget.mu.Unlock()
	if size < 0 || size > spoolBudget.max {
		return 0, ErrCarriedTooLarge
	}
	need := spoolDiskBytes(size)
	if need > spoolBudget.max {
		return 0, ErrCarriedTooLarge
	}
	if need > spoolBudget.max-spoolBudget.used {
		return 0, ErrSpoolBusy
	}
	spoolBudget.used += need
	return need, nil
}

func releaseSpool(n int64) {
	spoolBudget.mu.Lock()
	spoolBudget.used -= n
	spoolBudget.mu.Unlock()
}

// spool is one scanned file's bytes, judged, as the caller reads them: in memory, or sealed in a temporary file.
type spool struct {
	r        *Reader
	src      io.Reader
	file     *os.File
	name     string // the file's name while it could not be removed at once
	reserved int64
}

func (s *spool) Read(p []byte) (int, error) {
	if s.r.err != nil {
		return 0, s.r.err
	}
	return s.src.Read(p)
}

// spoolEntry reads e whole into a spool through finish, so it is judged before the caller reads it.
func (r *Reader) spoolEntry(e *entry) (*spool, error) {
	if e.h.Size <= spoolMemBytes {
		buf := bytes.NewBuffer(make([]byte, 0, e.h.Size))
		if err := r.finish(e, buf); err != nil {
			return nil, err
		}
		return &spool{r: r, src: buf}, nil
	}
	refuse := func(err error) (*spool, error) {
		if e.git != nil {
			_ = e.git.pw.CloseWithError(err)
		}
		return nil, err
	}
	need, err := reserveSpool(e.h.Size)
	if err != nil {
		return refuse(fmt.Errorf("%w: file %q (%d bytes) awaiting its scan", err, e.h.Path, e.h.Size))
	}
	sp := &spool{r: r, reserved: need}
	r.spool = sp
	f, err := os.CreateTemp(r.o.SpoolDir, "wardyn-movepack-*")
	if err != nil {
		return refuse(fmt.Errorf("%w: spooling file %q: %v", ErrArchiveRefused, e.h.Path, err))
	}
	sp.file = f
	// Removed at once where the system allows an open file to be (its handle keeps the bytes), else when dropped.
	if os.Remove(f.Name()) != nil {
		sp.name = f.Name()
	}
	w, err := newSealWriter(f)
	if err != nil {
		return refuse(fmt.Errorf("%w: spooling file %q: %v", ErrArchiveRefused, e.h.Path, err))
	}
	if err := r.finish(e, w); err != nil {
		return nil, err
	}
	if err := w.close(); err != nil {
		return nil, fmt.Errorf("%w: spooling file %q: %v", ErrArchiveRefused, e.h.Path, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("%w: spooling file %q: %v", ErrArchiveRefused, e.h.Path, err)
	}
	sp.src = &openReader{src: f, aead: w.aead, size: e.h.Size, path: e.h.Path}
	return sp, nil
}

// dropSpool closes and removes the previous file's temporary spool, if any, and gives back its budget.
func (r *Reader) dropSpool() {
	sp := r.spool
	if sp == nil {
		return
	}
	r.spool = nil
	if sp.file != nil {
		_ = sp.file.Close()
	}
	if sp.name != "" {
		_ = os.Remove(sp.name)
	}
	releaseSpool(sp.reserved)
}

// spoolNonce is chunk i's nonce: a key seals one file, so the index never repeats under it.
func spoolNonce(aead cipher.AEAD, i uint64) []byte {
	n := make([]byte, aead.NonceSize())
	binary.BigEndian.PutUint64(n[len(n)-8:], i)
	return n
}

// spoolLast is a chunk's additional data: 1 for the file's last chunk, 0 before it.
func spoolLast(last bool) []byte {
	if last {
		return []byte{1}
	}
	return []byte{0}
}

// sealWriter seals what is written to it onto w in chunks of spoolChunk bytes.
type sealWriter struct {
	w    io.Writer
	aead cipher.AEAD
	buf  []byte
	i    uint64
}

func newSealWriter(w io.Writer) (*sealWriter, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &sealWriter{w: w, aead: aead, buf: make([]byte, 0, spoolChunk)}, nil
}

// Write seals a full chunk only once more bytes follow it, so the file's last bytes are always in the chunk marked
// last: a reader of exactly the file's size opens that chunk, and a spool cut after any whole chunk is refused.
func (s *sealWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		if len(s.buf) == spoolChunk {
			if err := s.seal(false); err != nil {
				return n - len(p), err
			}
		}
		k := min(spoolChunk-len(s.buf), len(p))
		s.buf = append(s.buf, p[:k]...)
		p = p[k:]
	}
	return n, nil
}

func (s *sealWriter) seal(last bool) error {
	ct := s.aead.Seal(nil, spoolNonce(s.aead, s.i), s.buf, spoolLast(last))
	s.i++
	s.buf = s.buf[:0]
	_, err := s.w.Write(ct)
	return err
}

// close seals the last chunk: the file's last bytes, or nothing for an empty file.
func (s *sealWriter) close() error { return s.seal(true) }

// openReader reads a sealed spool of size plaintext bytes back, chunk by chunk.
type openReader struct {
	src   io.Reader
	aead  cipher.AEAD
	size  int64
	path  string
	i     uint64
	plain []byte
	done  bool
}

func (o *openReader) Read(p []byte) (int, error) {
	for len(o.plain) == 0 {
		if o.done {
			return 0, io.EOF
		}
		if err := o.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, o.plain)
	o.plain = o.plain[n:]
	return n, nil
}

// next opens chunk i. Its plaintext length follows from size: whole chunks, then the last with the rest, 1 to
// spoolChunk bytes (0 only for an empty file).
func (o *openReader) next() error {
	last := uint64(max(0, o.size-1) / spoolChunk)
	n := int64(spoolChunk)
	if o.i == last {
		n = o.size - int64(last)*spoolChunk
	}
	ct := make([]byte, int(n)+o.aead.Overhead())
	if _, err := io.ReadFull(o.src, ct); err != nil {
		return fmt.Errorf("%w: the spool of file %q is cut short: %v", ErrArchiveRefused, o.path, err)
	}
	plain, err := o.aead.Open(ct[:0], spoolNonce(o.aead, o.i), ct, spoolLast(o.i == last))
	if err != nil {
		return fmt.Errorf("%w: the spool of file %q does not open", ErrArchiveRefused, o.path)
	}
	o.plain, o.done = plain, o.i == last
	o.i++
	return nil
}
