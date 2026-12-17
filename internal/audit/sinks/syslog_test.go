// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// This file uses package sinks (white-box) so it can access unexported helpers.
package sinks

import (
	"context"
	"fmt"
	"log/syslog"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// syslogAvailable reports whether a local syslog socket exists, so the tests
// below skip rather than fail on a platform without one (CI containers, macOS
// without syslogd). It lives here, beside its only two callers, not in
// syslog.go where it would ship inside wardynd.
//
// One arm, not one per GOOS: the linux and darwin dials of the local socket
// are byte-identical, and every other platform has none to find.
func syslogAvailable() bool {
	switch runtime.GOOS {
	case "linux", "darwin":
		w, err := syslog.Dial("", "", syslog.LOG_INFO|syslog.LOG_DAEMON, "wardyn-test")
		if err != nil {
			return false
		}
		_ = w.Close()
		return true
	default:
		return false
	}
}

// TestSyslogSink_Construction verifies that NewSyslogSink can connect to the
// local syslog daemon when one is available. The test is skipped gracefully on
// systems without a local syslog socket (CI containers, macOS without syslogd).
func TestSyslogSink_Construction(t *testing.T) {
	if !syslogAvailable() {
		t.Skip("local syslog socket not available on this platform")
	}

	s, err := NewSyslogSink("", "")
	if err != nil {
		t.Fatalf("NewSyslogSink (local): %v", err)
	}
	if s.Name() != "syslog" {
		t.Errorf("Name(): got %q, want %q", s.Name(), "syslog")
	}
	_ = s.Close()
}

// TestSyslogSink_Emit verifies that Emit writes an event without error when
// local syslog is available.
func TestSyslogSink_Emit(t *testing.T) {
	if !syslogAvailable() {
		t.Skip("local syslog socket not available on this platform")
	}

	s, err := NewSyslogSink("", "")
	if err != nil {
		t.Fatalf("NewSyslogSink: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		ActorType: types.ActorSystem,
		Actor:     "test",
		Action:    "syslog.test",
		Outcome:   "success",
	}
	if err := s.Emit(context.Background(), ev); err != nil {
		t.Errorf("Emit: %v", err)
	}
}

// TestSyslogSink_RemoteEmitDoesNotBlockOnHungCollector: a remote (tcp) syslog
// collector that accepts the
// connection but never reads must NOT be able to block the Emit caller. Emit is
// reached synchronously from request handlers via Fanout.Emit, so blocking here
// stalls the API request path.
//
// Setup: a TCP listener that accepts the dial then never reads from the socket.
// The background writer's first write may succeed into the kernel send buffer,
// but once that fills (or the write times out) the bounded queue backs up. The
// test floods Emit with far more events than the buffer can hold and asserts
// that every Emit returns within a tight bound and that the drop/timeout
// counter advances — proving the caller is never parked on the hung collector.
//
// An Emit that called s.w.Info directly (no buffer, no timeout) would block on
// the TCP write once the collector's socket buffer filled, and this test would
// hang (and never increment a drop counter).
func TestSyslogSink_RemoteEmitDoesNotBlockOnHungCollector(t *testing.T) {
	// Listener that accepts connections but never reads — simulates a hung
	// remote collector. We hold the accepted conns open (without reading) so the
	// peer's send buffer eventually fills and writes block.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	stallDone := make(chan struct{})
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			// Never read; just hold the connection open until the test ends.
			go func(c net.Conn) {
				<-stallDone
				_ = c.Close()
			}(conn)
		}
	}()
	release := sync.OnceFunc(func() { close(stallDone) })
	t.Cleanup(release)

	s, err := NewSyslogSink("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("NewSyslogSink (tcp, hung collector): %v", err)
	}
	t.Cleanup(func() {
		// Release the collector before closing: a Close that drains into a
		// collector that never reads waits out the 5s bound below, which is
		// teardown, not the property this test asserts.
		release()
		// Close in a goroutine with a timeout so a wedged drain can't hang the
		// test process; Drops() is already asserted below.
		closed := make(chan struct{})
		go func() { _ = s.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
		}
	})

	// Flood Emit with many more events than the bounded buffer can hold while
	// the background writer is stalled on the hung collector. Each Emit must
	// return promptly (non-blocking enqueue / drop on overflow).
	const events = syslogBufferSize * 4
	perEmitBudget := 200 * time.Millisecond
	overall := time.Now()
	for i := 0; i < events; i++ {
		start := time.Now()
		if err := s.Emit(context.Background(), makeSyslogEvent("syslog.hung")); err != nil {
			t.Fatalf("Emit returned error: %v", err)
		}
		if elapsed := time.Since(start); elapsed > perEmitBudget {
			t.Fatalf("Emit blocked for %s on hung collector (want < %s): request path not bounded",
				elapsed, perEmitBudget)
		}
	}
	if total := time.Since(overall); total > 10*time.Second {
		t.Fatalf("flooding %d Emits took %s; caller is being blocked by hung collector", events, total)
	}

	// With a hung collector and an overflowing buffer, events must be dropped or
	// time out and counted — never silently discarded and never blocking.
	deadline := time.Now().Add(3 * time.Second)
	for s.Drops() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if drops := s.Drops(); drops == 0 {
		t.Errorf("expected non-zero drop/timeout counter with hung collector; got 0")
	}
}

// TestSyslogSink_RemoteWriteTimeoutCounts verifies the single-write timeout
// path: even with a generous buffer, a write that the collector never drains
// must be bounded by syslogWriteTimeout and counted as a drop, so the writer
// cannot wedge permanently on one TCP write.
func TestSyslogSink_RemoteWriteTimeoutCounts(t *testing.T) {
	// Shrink the wait: the property under test is "a blocked write is counted
	// as a drop", not the exact production timeout (restored after — see
	// TestSyslogWriteTimeout_ProductionValueUnchanged).
	prevTimeout := setSyslogWriteTimeout(50 * time.Millisecond)
	t.Cleanup(func() { setSyslogWriteTimeout(prevTimeout) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	stallDone := make(chan struct{})
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				<-stallDone
				_ = c.Close()
			}(conn)
		}
	}()
	release := sync.OnceFunc(func() { close(stallDone) })
	t.Cleanup(release)

	s, err := NewSyslogSink("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("NewSyslogSink: %v", err)
	}
	t.Cleanup(func() {
		release() // as above: teardown need not wait out a collector that never reads
		closed := make(chan struct{})
		go func() { _ = s.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
		}
	})

	// Send enough events to fill the kernel send buffer and force at least one
	// write to block past syslogWriteTimeout, which must be counted.
	for i := 0; i < syslogBufferSize*4; i++ {
		_ = s.Emit(context.Background(), makeSyslogEvent("syslog.timeout"))
	}

	// The write timeout is syslogWriteTimeout; wait a bit longer than that for a
	// timeout to register.
	deadline := time.Now().Add(syslogWriteTimeout() + 3*time.Second)
	for s.Drops() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if s.Drops() == 0 {
		t.Errorf("expected drops from overflow/write-timeout on hung collector; got 0")
	}
}

// wedgedWriter is a syslogWriter whose Info blocks until released, simulating a
// wedged local syslog daemon / a full /dev/log datagram peer buffer.
type wedgedWriter struct{ release chan struct{} }

func (w *wedgedWriter) Info(string) error { <-w.release; return nil }
func (w *wedgedWriter) Close() error      { return nil }

// TestSyslogSink_LocalSocketEmitDoesNotBlockOnWedgedDaemon: the local-socket
// path (Network=="") must not block Emit when the syslog daemon wedges. Emit
// is reached synchronously from request handlers via Fanout.Emit, so a blocked
// local write stalls the API request path (and the kill cascade) even after
// the PG write already succeeded.
//
// A local path that called s.w.Info directly with no buffer/timeout would
// block on the write once the daemon wedged, and this test would hang; the
// local socket goes through the same bounded async buffer as the remote path.
func TestSyslogSink_LocalSocketEmitDoesNotBlockOnWedgedDaemon(t *testing.T) {
	// Shrink the wait: the property under test is "a wedged write is counted
	// as a drop", not the exact production timeout (restored after — see
	// TestSyslogWriteTimeout_ProductionValueUnchanged).
	prevTimeout := setSyslogWriteTimeout(50 * time.Millisecond)
	t.Cleanup(func() { setSyslogWriteTimeout(prevTimeout) })

	ww := &wedgedWriter{release: make(chan struct{})}
	// Network=="" is the local /dev/log transport — the path that was synchronous.
	s := newSyslogSinkWith(ww, "", "")
	t.Cleanup(func() {
		close(ww.release) // unblock parked write goroutines so drain/Close is fast
		done := make(chan struct{})
		go func() { _ = s.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	const events = syslogBufferSize * 2
	perEmitBudget := 200 * time.Millisecond
	for i := 0; i < events; i++ {
		start := time.Now()
		if err := s.Emit(context.Background(), makeSyslogEvent("syslog.local.wedged")); err != nil {
			t.Fatalf("Emit returned error: %v", err)
		}
		if elapsed := time.Since(start); elapsed > perEmitBudget {
			t.Fatalf("local-socket Emit blocked for %s on wedged daemon (want < %s)", elapsed, perEmitBudget)
		}
	}

	// The wedged write parks the writer; the bounded buffer fills and overflow is
	// dropped + counted — never silently discarded, never blocking the caller.
	deadline := time.Now().Add(syslogWriteTimeout() + 3*time.Second)
	for s.Drops() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if s.Drops() == 0 {
		t.Errorf("expected non-zero drop counter with a wedged local daemon; got 0")
	}
}

// syslogPadActor is an oversized Actor value (~4 KiB) used purely to grow each
// serialised event so the collector's TCP send buffer fills quickly. Without a
// large payload the kernel send buffer can absorb thousands of small writes
// before a synchronous write blocks; with it, the unbounded (vulnerable) Emit
// blocks within a couple of writes — which is what makes the "does not hang"
// assertion below a true RED-first signal.
var syslogPadActor = func() string {
	b := make([]byte, 4096)
	for i := range b {
		b[i] = 'x'
	}
	return string(b)
}()

// makeSyslogEvent returns an AuditEvent with a unique ID and a large payload so
// that a stalled collector blocks writes deterministically.
func makeSyslogEvent(action string) types.AuditEvent {
	return types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		ActorType: types.ActorSystem,
		Actor:     syslogPadActor,
		Action:    action,
		Outcome:   "success",
	}
}

// TestSyslogWriteTimeout_ProductionValueUnchanged pins the production
// default of syslogWriteTimeout. It does not check that a shrinking test restored it —
// that test's own t.Cleanup does.
func TestSyslogWriteTimeout_ProductionValueUnchanged(t *testing.T) {
	if got := syslogWriteTimeout(); got != 2*time.Second {
		t.Fatalf("syslogWriteTimeout() = %v, want the production 2s default", got)
	}
}

// TestWebhookConfig_TimeoutDefaultUnchanged guards the production default:
// a test may shrink WebhookConfig.Timeout (see cmd/wardynd's
// TestAuditFanoutCloseIsBoundedAgainstAWedgedCollector), but omitting it must
// still give the real 15s client timeout. It lives here, not in
// webhook_test.go, because withDefaults is unexported and that file is the
// external sinks_test package.
func TestWebhookConfig_TimeoutDefaultUnchanged(t *testing.T) {
	cfg := &WebhookConfig{URL: "https://example.invalid/ingest"}
	got := cfg.withDefaults()
	if got.Timeout != "15s" {
		t.Fatalf("WebhookConfig{}.withDefaults().Timeout = %q, want the production 15s default", got.Timeout)
	}
}

// stuckCloseWriter is a syslogWriter whose Info and Close both wait for release:
// log/syslog.Writer closes under the mutex a blocked write holds.
type stuckCloseWriter struct{ release chan struct{} }

func (w *stuckCloseWriter) Info(string) error { <-w.release; return nil }
func (w *stuckCloseWriter) Close() error      { <-w.release; return nil }

// A collector that stopped reading used to hold Close for as long as the queue
// took to time out write by write, and then on the writer's lock, so wardynd's
// shutdown never reached the sinks closed after it.
func TestSyslogSink_CloseIsBoundedAgainstAStalledCollector(t *testing.T) {
	prevWrite := setSyslogWriteTimeout(20 * time.Millisecond)
	prevClose := syslogCloseTimeoutNS.Swap(int64(300 * time.Millisecond))
	t.Cleanup(func() { setSyslogWriteTimeout(prevWrite); syslogCloseTimeoutNS.Store(prevClose) })

	w := &stuckCloseWriter{release: make(chan struct{})}
	s := newSyslogSinkWith(w, "tcp", "collector.invalid:514")
	t.Cleanup(func() { close(w.release) })
	for i := 0; i < 100; i++ {
		if err := s.Emit(context.Background(), makeSyslogEvent("syslog.close.stalled")); err != nil {
			t.Fatalf("Emit: %v", err)
		}
	}

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err == nil {
			t.Error("Close returned nil although the connection never closed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close was still waiting on the stalled collector after 3s; it must give up at its bound")
	}
	if s.Drops() == 0 {
		t.Error("the events Close gave up on were not counted as drops")
	}
	// A second Close, after the bound was hit, must not panic.
	go func() { closed <- s.Close() }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("a second Close did not return")
	}
}

// gatedWriter holds every write until gate closes, then delivers it, counting deliveries.
type gatedWriter struct {
	gate      chan struct{}
	inflight  chan struct{}
	once      sync.Once
	delivered atomic.Int64
}

func (w *gatedWriter) Info(string) error {
	w.once.Do(func() { close(w.inflight) })
	<-w.gate
	w.delivered.Add(1)
	return nil
}
func (w *gatedWriter) Close() error { return nil }

// Close abandoning a stalled drain counts each event exactly once: the one in flight is the writer's, and
// an event Close counted as dropped is never also delivered once the collector recovers. Repeated because
// the writer's pick between a queued event and the abandon signal was random.
func TestSyslogSink_CloseDropCountIsExactWithAnEventInFlight(t *testing.T) {
	prevWrite := setSyslogWriteTimeout(10 * time.Second)
	prevClose := syslogCloseTimeoutNS.Swap(int64(60 * time.Millisecond))
	t.Cleanup(func() { setSyslogWriteTimeout(prevWrite); syslogCloseTimeoutNS.Store(prevClose) })

	const emitted = 4
	for round := 0; round < 20; round++ {
		w := &gatedWriter{gate: make(chan struct{}), inflight: make(chan struct{})}
		s := newSyslogSinkWith(w, "tcp", "collector.invalid:514")
		if err := s.Emit(context.Background(), makeSyslogEvent("syslog.close.exact")); err != nil {
			t.Fatalf("Emit: %v", err)
		}
		<-w.inflight
		for i := 1; i < emitted; i++ {
			if err := s.Emit(context.Background(), makeSyslogEvent("syslog.close.exact")); err != nil {
				t.Fatalf("Emit: %v", err)
			}
		}
		// Close's result is not this test's property: the connection close gets a tenth of the 60ms bound,
		// which a loaded -race run can miss and report as busy. The counts below are what it pins.
		_ = s.Close()
		close(w.gate)
		s.wg.Wait()
		if got := s.Drops() + w.delivered.Load(); got != emitted {
			t.Fatalf("round %d: %d dropped + %d delivered = %d, want each of the %d events counted once",
				round, s.Drops(), w.delivered.Load(), got, emitted)
		}
	}
}

func TestSyslogCloseTimeout_ProductionValueUnchanged(t *testing.T) {
	if got := time.Duration(syslogCloseTimeoutNS.Load()); got != SyslogCloseTimeout {
		t.Fatalf("syslog close bound = %v, want %v", got, SyslogCloseTimeout)
	}
}

// An event whose context is already cancelled is counted as a drop, not
// discarded silently (#2310).
func TestSyslogSink_CancelledContextCountsADrop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	s, err := NewSyslogSink("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("NewSyslogSink: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Emit(ctx, types.AuditEvent{ID: uuid.New(), Action: "syslog.test"}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if got := s.Drops(); got != 1 {
		t.Errorf("Drops() = %d, want 1: the cancelled event vanished uncounted", got)
	}
}

// blockedWriter counts the writes that reach it and holds each until release closes.
type blockedWriter struct {
	release chan struct{}
	calls   atomic.Int64
}

func (w *blockedWriter) Info(string) error { w.calls.Add(1); <-w.release; return nil }
func (w *blockedWriter) Close() error      { return nil }

// A collector that stopped reading keeps one write blocked under log/syslog's lock. Each later timeout used
// to start another write, which queued on that lock holding its message, so an outage kept one blocked write
// per event however small the queue. Now one write stays pending, the events behind it are counted as drops
// without being started, and the events after the collector recovers are written.
func TestSyslogSink_OneWriteInFlightAgainstABlockedCollector(t *testing.T) {
	prev := setSyslogWriteTimeout(10 * time.Millisecond)
	t.Cleanup(func() { setSyslogWriteTimeout(prev) })

	w := &blockedWriter{release: make(chan struct{})}
	s := newSyslogSinkWith(w, "tcp", "collector.invalid:514")
	const events = 20
	for i := 0; i < events; i++ {
		if err := s.Emit(context.Background(), makeSyslogEvent("syslog.blocked")); err != nil {
			t.Fatalf("Emit: %v", err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.Drops() < events && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := s.Drops(); got != events {
		t.Fatalf("Drops() = %d, want all %d events counted while the collector is blocked", got, events)
	}
	if got := w.calls.Load(); got != 1 {
		t.Fatalf("%d writes reached the blocked collector, want 1: a timeout must not start another", got)
	}

	// The collector recovers. A long bound, so a slow scheduler cannot turn this write into a timeout.
	setSyslogWriteTimeout(10 * time.Second)
	close(w.release)
	for i := 0; i < 2; i++ {
		if err := s.Emit(context.Background(), makeSyslogEvent("syslog.recovered")); err != nil {
			t.Fatalf("Emit: %v", err)
		}
	}
	deadline = time.Now().Add(5 * time.Second)
	for w.calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := w.calls.Load(); got != 3 {
		t.Fatalf("%d writes reached the collector, want 3: the events after it recovered were not both written", got)
	}
	if got := s.Drops(); got != events {
		t.Errorf("Drops() = %d after recovery, want still %d", got, events)
	}
}

// closeCountingWriter numbers each Close and returns that number in its error, so a test sees both how
// many times the connection was closed and which result each caller got.
type closeCountingWriter struct{ closes atomic.Int64 }

func (w *closeCountingWriter) Info(string) error { return nil }
func (w *closeCountingWriter) Close() error {
	return fmt.Errorf("closed #%d", w.closes.Add(1))
}

// Simultaneous and later Closes run one shutdown: the connection closes once and every caller gets its result.
func TestSyslogSink_ConcurrentCloseRunsOneShutdown(t *testing.T) {
	w := &closeCountingWriter{}
	s := newSyslogSinkWith(w, "tcp", "collector.invalid:514")

	const callers = 8
	start := make(chan struct{})
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() { <-start; errs <- s.Close() }()
	}
	close(start)
	errs2 := make([]error, 0, callers+1)
	for i := 0; i < callers; i++ {
		select {
		case err := <-errs:
			errs2 = append(errs2, err)
		case <-time.After(3 * time.Second):
			t.Fatal("a concurrent Close did not return")
		}
	}
	errs2 = append(errs2, s.Close())

	if n := w.closes.Load(); n != 1 {
		t.Errorf("the connection was closed %d times, want 1", n)
	}
	for i, err := range errs2 {
		if err == nil || err.Error() != "closed #1" {
			t.Errorf("Close call %d returned %v, want the one shutdown's result \"closed #1\"", i, err)
		}
	}
}
