// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

// maxLLMScanBody bounds how much of an LLM body the proxy buffers to inspect; oversize
// forwards unscanned (or refuses under block+on_scanner_error=block) rather than
// truncating, which would corrupt the request.
var maxLLMScanBody = 32 << 20 // 32 MiB

// scanOverhead is what a scan is charged beside its body's bytes against its engine's scan
// budget, which is one largest body's bytes (maxLLMScanBody): a memory bound, not throughput.
// Extraction re-materializes a body ~5.3x live heap against the sidecar's hard 256 MiB cgroup
// cap (one 30 MiB body peaks ~158 MiB; two would OOM-kill the sidecar and its run's only
// network path). A small body costs more per byte: at 1 MiB, about 1.5x a 30 MiB body's peak per
// byte (measured). So each scan is charged its body plus 1 MiB, and scans run side by side while
// their charges fit one largest body: four 1 MiB bodies at once, a 30 MiB one alone, never more
// than 32. Waiting rather than skipping keeps a queued request fully inspected, bounded by
// scanQueueWait instead.
const scanOverhead = 1 << 20

// maxRetainedScanBytes bounds the request bytes inspection holds live per engine, from
// before the read until the caller is done with the buffer: N slow or stalled requests
// would otherwise retain N x maxLLMScanBody. 64 MiB leaves room beside one in-flight
// extraction under the 256 MiB cap.
var maxRetainedScanBytes = 64 << 20 // 64 MiB

// scanBudget is one engine's inspection bounds: the scan budget (scanOverhead) and the
// retained-bytes budget (maxRetainedScanBytes). Each Proxy has its own, so a via_org engine
// inside wardynd bounds only its own run; a sidecar runs one Proxy, so there it is the
// process's bound. The zero value is ready.
type scanBudget struct {
	once      sync.Once
	scanning  *semaphore.Weighted
	scanLimit int64
	retained  *semaphore.Weighted
	limit     int64
}

func (b *scanBudget) init() *scanBudget {
	b.once.Do(func() {
		b.scanLimit = int64(maxLLMScanBody)
		b.scanning = semaphore.NewWeighted(b.scanLimit)
		b.limit = int64(maxRetainedScanBytes)
		b.retained = semaphore.NewWeighted(b.limit)
	})
	return b
}

// errScanBusy means the retained budget had no room within scanQueueWait; the caller FAILS
// CLOSED, same as an expired scan-slot wait.
var errScanBusy = errors.New("timed out waiting for inspection memory")

// readBody buffers at most limit+1 bytes of body before any scan slot is taken, so a body that
// arrives slowly holds no slot. The bytes are charged to the retained budget before the read:
// the declared length when there is one, else limit+1, and never more than the whole budget,
// so an oversize body waits only for an empty one. What the read did not use is handed back at
// once. A wait for room is bounded by scanQueueWait and fails with errScanBusy; TryAcquire goes
// first since Acquire refuses an already-expired ctx even with room. The returned release gives
// the rest back; it is idempotent and non-nil.
func (b *scanBudget) readBody(ctx context.Context, body io.Reader, declared, limit int64) ([]byte, func(), error) {
	b.init()
	var charged int64
	charge := func(n int64) bool {
		if n = min(n, b.limit-charged); n <= 0 {
			return true
		}
		if !b.acquire(ctx, n) {
			return false
		}
		charged += n
		return true
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if charged > 0 {
				b.retained.Release(charged)
			}
		})
	}
	want := limit + 1
	if declared >= 0 {
		want = min(want, declared)
	}
	if !charge(want) {
		return nil, func() {}, errScanBusy
	}
	buf, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		release()
		return nil, func() {}, err
	}
	if n := int64(len(buf)); n < charged {
		b.retained.Release(charged - n)
		charged = n
	} else if !charge(n - charged) {
		release()
		return nil, func() {}, errScanBusy
	}
	return buf, release, nil
}

// acquire takes n bytes of the retained budget, waiting for room at most scanQueueWait.
func (b *scanBudget) acquire(ctx context.Context, n int64) bool {
	if b.retained.TryAcquire(n) {
		return true
	}
	wctx, cancel := context.WithTimeout(ctx, scanQueueWait)
	defer cancel()
	return b.retained.Acquire(wctx, n) == nil
}

// chargeMore charges n more bytes to a request already holding had from readBody, never taking
// it past the whole budget, so it cannot wait on its own bytes. It fails with errScanBusy as
// readBody does; the returned release is idempotent and non-nil.
func (b *scanBudget) chargeMore(ctx context.Context, had, n int64) (func(), error) {
	b.init()
	if n = min(n, b.limit-min(had, b.limit)); n <= 0 {
		return func() {}, nil
	}
	if !b.acquire(ctx, n) {
		return func() {}, errScanBusy
	}
	var once sync.Once
	return func() { once.Do(func() { b.retained.Release(n) }) }, nil
}

// chargedBodyKey marks a request whose body a door already holds charged by readBody (a *chargedBody):
// scanBufferedBody scans those bytes instead of reading them again, since a second charge
// would wait on the request's own bytes until scanQueueWait.
type chargedBodyKey struct{}

// holdChargedBody makes buf, read by the caller and charged until release, r's body. The caller ends it (end)
// when r is done.
func holdChargedBody(r *http.Request, buf []byte, release func()) *chargedBody {
	b := &chargedBody{buf: buf, release: release}
	r.Body, r.ContentLength = b.reader(), int64(len(buf))
	*r = *r.WithContext(context.WithValue(r.Context(), chargedBodyKey{}, b))
	return b
}

// heldBodyOf is the body holdChargedBody keeps on ctx's request; ok is false for none, or one already let go.
func heldBodyOf(ctx context.Context) (buf []byte, ok bool) {
	b, _ := ctx.Value(chargedBodyKey{}).(*chargedBody)
	if b == nil {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf, !b.freed
}

// chargedBody is a body held charged. The upstream's request, its context and its answer point here and not at
// the bytes, so the bytes go with their charge whatever still holds those: when the door returns (end), or
// while the answer still streams for a door that calls answer.
type chargedBody struct {
	mu       sync.Mutex
	buf      []byte
	release  func() // gives the charge back
	sending  int    // the readers that have not handed out every byte or been closed
	answered bool
	freed    bool
}

// newForwardRequest is http.NewRequestWithContext, which knows a *bytes.Reader's length and sends it again with
// GetBody, doing the same for a charged body the door has checked whole.
func newForwardRequest(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	c, ok := body.(*chargedBodyReader)
	if err != nil || !ok || !c.whole {
		return req, err
	}
	if req.ContentLength = c.size; c.size == 0 {
		_ = c.Close()
		req.Body, req.GetBody = http.NoBody, func() (io.ReadCloser, error) { return http.NoBody, nil }
		return req, nil
	}
	req.GetBody = func() (io.ReadCloser, error) { return c.b.reader(), nil }
	return req, nil
}

// checked is a reader of a body the door has checked whole (newForwardRequest).
func (b *chargedBody) checked() *chargedBodyReader {
	r := b.reader()
	r.whole, r.size = true, int64(len(b.buf))
	return r
}

func (b *chargedBody) reader() *chargedBodyReader {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed {
		return &chargedBodyReader{b: b, closed: true}
	}
	b.sending++
	return &chargedBodyReader{b: b}
}

// answer says the upstream has answered and the meter has read the body: nothing reads it from its start again.
func (b *chargedBody) answer() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answered = true
	b.freeUnused()
}

// end gives the bytes and their charge back whoever still holds a reader, whose next read fails. A transport may
// still be sending when the door returns (an early answer, a cancelled send), and a refused send never closes its body.
func (b *chargedBody) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answered, b.sending = true, 0
	b.freeUnused()
}

// freeUnused runs under mu.
func (b *chargedBody) freeUnused() {
	if b.answered && b.sending == 0 && !b.freed {
		b.buf, b.freed = nil, true
		b.release()
	}
}

// chargedBodyReader reads a chargedBody. It is done with the bytes at the last one, not at Close, which an
// HTTP/2 transport calls only when the answer has ended.
type chargedBodyReader struct {
	b            *chargedBody
	off          int
	done, closed bool
	whole        bool // from checked, with the body's size
	size         int64
}

func (c *chargedBodyReader) Read(p []byte) (int, error) {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	if c.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	if c.done {
		return 0, io.EOF
	}
	if c.b.freed { // by end, with this reader still open
		return 0, http.ErrBodyReadAfterClose
	}
	n := copy(p, c.b.buf[c.off:])
	if c.off += n; c.off == len(c.b.buf) {
		c.finish()
		return n, io.EOF
	}
	return n, nil
}

func (c *chargedBodyReader) Close() error {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.finish()
	}
	return nil
}

// finish runs under b.mu.
func (c *chargedBodyReader) finish() {
	if !c.done {
		c.done = true
		c.b.sending--
		c.b.freeUnused()
	}
}

// takeSlot waits, bounded by ctx and scanQueueWait, for room in b's scan budget to extract a
// body of n bytes, charged n plus scanOverhead and at most the whole budget. An inspection whose
// heap does not follow its input's size passes math.MaxInt64 and runs alone. Waiters are served
// in order, so a large body is not passed over by smaller ones. An error means the caller FAILS
// CLOSED; otherwise the caller defers free.
func (b *scanBudget) takeSlot(ctx context.Context, n int64) (free func(), err error) {
	b.init()
	n = min(n, b.scanLimit-scanOverhead) + scanOverhead
	if !b.scanning.TryAcquire(n) {
		ctx, cancel := context.WithTimeout(ctx, scanQueueWait)
		defer cancel()
		if err := b.scanning.Acquire(ctx, n); err != nil {
			return nil, err
		}
	}
	return func() { b.scanning.Release(n) }, nil
}

// scanQueueWait bounds how long a request waits for a scan slot or for inspection memory;
// must be bounded HERE since the agent-facing listener has no ReadTimeout (streaming/CONNECT
// need it), so a request whose bytes stay charged would otherwise park every other one forever.
// Expiring fails CLOSED (Deny + 502) — generous relative to a healthy scan, short relative
// to a hung one, so it fires on abuse not load.
const scanQueueWait = 30 * time.Second
