// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package sinks provides production audit.Sink implementations (syslog, webhook, file) plus a Fanout
// multiplexer and config wiring. Stdlib-only: no third-party logging or HTTP clients.
//
// Constraint: sinks must never block the caller's goroutine beyond a buffered channel send or a local
// syscall. Overflow increments and logs a drop counter; events are never silently discarded.
package sinks

import (
	"context"
	"fmt"
	"log/slog"
	"log/syslog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// syslogBufferSize: log/syslog.Writer exposes no SetWriteDeadline, so writes run on a background goroutine
// fed by this bounded buffer and Emit only ever does a non-blocking send. Overflow drops+counts, never
// silently discards (Drops() exposes the count). Applies to every transport, remote and local socket alike.
const syslogBufferSize = 1024

// syslogWriteTimeoutNS bounds a single blocked write; past it the event counts as dropped so the writer
// moves on. An atomic.Int64 (not a const) only so a test can shrink it without racing writeLoop's reads.
var syslogWriteTimeoutNS = func() *atomic.Int64 {
	var v atomic.Int64
	v.Store(int64(2 * time.Second))
	return &v
}()

func syslogWriteTimeout() time.Duration {
	return time.Duration(syslogWriteTimeoutNS.Load())
}

func setSyslogWriteTimeout(d time.Duration) (prev time.Duration) {
	return time.Duration(syslogWriteTimeoutNS.Swap(int64(d)))
}

// syslogWriter is the minimal write surface a SyslogSink needs; *syslog.Writer satisfies it. Exists so
// tests can inject a wedged writer to prove Emit never blocks (a real syslog.Writer is otherwise un-fakeable).
type syslogWriter interface {
	Info(string) error
	Close() error
}

// SyslogSink emits audit events to the system syslog daemon as RFC 5424-ish messages via Go's log/syslog,
// with the JSON-serialised AuditEvent as the message body.
//
// Every transport (local socket or remote tcp/udp) routes through a bounded async buffer drained by a
// single background writer, so a wedged daemon/collector can never block the calling request handler.
type SyslogSink struct {
	Network string // syslog transport: "tcp", "udp", or "" for local socket
	Addr    string // syslog endpoint, e.g. "host:514"; ignored when Network is ""

	w syslogWriter
	// redactor drops or hashes fields of every event before it is serialised; nil sends them all.
	redactor *redactor
	// pending is a write that outlived its timeout and has not returned yet, nil when there is none. Only
	// writeLoop touches it, so it needs no lock.
	pending chan error

	queue   chan []byte    // bounded buffer of pre-marshalled JSON messages
	drops   atomic.Int64   // events dropped due to overflow or write timeout
	wg      sync.WaitGroup // tracks the background writer goroutine
	stop    chan struct{}  // closed by Close to drain+terminate the writer
	abandon chan struct{}  // closed when Close gives up waiting; the writer stops draining
	// closeOnce runs the bounded shutdown once; closeErr is its result, shared by every Close.
	closeOnce sync.Once
	closeErr  error

	// overflowWarned is when the last queue-overflow warning was logged (unix nanoseconds).
	overflowWarned atomic.Int64
}

// NewSyslogSink dials the syslog connection and starts the background writer goroutine that keeps Emit
// non-blocking even if the daemon/collector stalls; Close shuts it down.
func NewSyslogSink(network, addr string) (*SyslogSink, error) {
	w, err := syslog.Dial(network, addr, syslog.LOG_INFO|syslog.LOG_DAEMON, "wardyn")
	if err != nil {
		return nil, fmt.Errorf("sinks.syslog: dial: %w", err)
	}
	return newSyslogSinkWith(w, network, addr), nil
}

// newSyslogSinkWith wraps an already-open writer; test seam for a wedged fake writer, no real syslog dial.
func newSyslogSinkWith(w syslogWriter, network, addr string) *SyslogSink {
	s := &SyslogSink{
		Network: network,
		Addr:    addr,
		w:       w,
		queue:   make(chan []byte, syslogBufferSize),
		stop:    make(chan struct{}),
		abandon: make(chan struct{}),
	}
	s.wg.Add(1)
	go s.writeLoop()
	return s
}

// Name implements audit.Sink.
func (s *SyslogSink) Name() string { return "syslog" }

// Emit serialises ev to JSON and hands it to the background writer as an INFO syslog entry. A cancelled
// context skips the write without error and counts a drop. Emit NEVER blocks: a full buffer drops+counts
// instead.
func (s *SyslogSink) Emit(ctx context.Context, ev types.AuditEvent) error {
	select {
	case <-ctx.Done():
		s.drops.Add(1)
		return nil
	default:
	}
	ev, _ = s.redactor.apply(ev)
	b, err := marshalEvent(ev)
	if err != nil {
		return fmt.Errorf("sinks.syslog: marshal: %w", err)
	}

	// Non-blocking enqueue; overflow drops + counts.
	select {
	case s.queue <- b:
	default:
		s.drops.Add(1)
		if overflowWarnDue(&s.overflowWarned) {
			slog.WarnContext(ctx, "sinks.syslog: queue overflow (daemon/collector slow/hung)",
				slog.String("network", s.Network),
				slog.String("addr", s.Addr),
				slog.Int64("drops", s.drops.Load()))
		}
	}
	return nil
}

// writeLoop drains the buffer, bounding each event with syslogWriteTimeout so a stalled collector wedges
// at most one in-flight write (dropped) rather than filling the buffer forever.
func (s *SyslogSink) writeLoop() {
	defer s.wg.Done()
	for {
		select {
		case b := <-s.queue:
			s.timedWrite(b)
		case <-s.stop:
			// Best-effort drain of anything already queued, still bounded; Close
			// abandons it (and counts what is left) once its own bound passes.
			for {
				select {
				case <-s.abandon:
					return
				case b := <-s.queue:
					s.timedWrite(b)
				default:
					return
				}
			}
		}
	}
}

// timedWrite bounds one event with syslogWriteTimeout by racing its write in its own goroutine against a
// timer, since log/syslog.Writer has no write deadline; on timeout the event counts as dropped and its write
// stays pending. While a write is pending no other starts: log/syslog would queue each one on its lock with
// its message, so the next event waits out its own timeout for the pending write and is dropped if it is
// still stuck.
func (s *SyslogSink) timedWrite(b []byte) {
	timeout := syslogWriteTimeout()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	if s.pending != nil {
		select {
		case <-s.pending: // its event was counted when it timed out
			s.pending = nil
		case <-timer.C:
			s.drops.Add(1)
			slog.Error("sinks.syslog: an earlier write to the collector is still blocked; dropping the event",
				slog.String("network", s.Network),
				slog.String("addr", s.Addr),
				slog.Duration("timeout", timeout),
				slog.Int64("drops", s.drops.Load()))
			return
		}
	}

	done := make(chan error, 1)
	go func() { done <- s.w.Info(string(b)) }()

	select {
	case err := <-done:
		if err != nil {
			s.drops.Add(1)
			slog.Error("sinks.syslog: write error",
				slog.Int64("drops", s.drops.Load()),
				slog.Any("err", err))
		}
	case <-timer.C:
		s.pending = done
		s.drops.Add(1)
		slog.Error("sinks.syslog: write to collector timed out",
			slog.String("network", s.Network),
			slog.String("addr", s.Addr),
			slog.Duration("timeout", timeout),
			slog.Int64("drops", s.drops.Load()))
	}
}

// Drops returns events dropped by overflow or write timeout, matching WebhookSink.Drops.
func (s *SyslogSink) Drops() int64 { return s.drops.Load() }

// SyslogCloseTimeout bounds SyslogSink.Close: the final drain plus closing the
// connection. A collector that has stopped reading would otherwise hold Close for
// as long as the queue takes to time out write by write, and with it every sink
// closed after this one. wardynd's shutdown grace is sized on it (internal/api
// TestShutdownGraceCoversTheBudget).
const SyslogCloseTimeout = 10 * time.Second

// syslogCloseTimeoutNS lets a test shrink the bound, as syslogWriteTimeoutNS does.
var syslogCloseTimeoutNS = func() *atomic.Int64 {
	var v atomic.Int64
	v.Store(int64(SyslogCloseTimeout))
	return &v
}()

// abandonQueued takes every event still queued and counts it as dropped. Taking each off the queue, rather
// than counting its length, gives every event one owner: one the writer already took counts itself if its
// write fails, and one the writer takes after this is never counted here as well as delivered.
func (s *SyslogSink) abandonQueued() int {
	n := 0
	for {
		select {
		case <-s.queue:
			n++
		default:
			s.drops.Add(int64(n))
			return n
		}
	}
}

// Close signals the background writer to drain and stop, then closes the syslog connection, all within
// SyslogCloseTimeout. Past it, whatever is still queued counts as dropped and the connection is closed without
// waiting for a write that holds the writer's lock; the abandoned write ends when the collector answers or the
// process exits. The shutdown runs once: concurrent and later calls wait for it and return its result.
func (s *SyslogSink) Close() error {
	s.closeOnce.Do(func() { s.closeErr = s.shutdown() })
	return s.closeErr
}

func (s *SyslogSink) shutdown() error {
	close(s.stop)
	// Nine tenths of the bound for the drain, the rest for the connection close.
	budget := time.Duration(syslogCloseTimeoutNS.Load())
	drainTimer := time.NewTimer(budget * 9 / 10)
	defer drainTimer.Stop()
	drained := make(chan struct{})
	go func() { s.wg.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-drainTimer.C:
		close(s.abandon)
		dropped := s.abandonQueued()
		slog.Error("sinks.syslog: close timed out draining to the collector; dropping the rest",
			slog.Int("dropped", dropped), slog.Int64("drops", s.drops.Load()))
	}
	closeTimer := time.NewTimer(budget / 10)
	defer closeTimer.Stop()
	closed := make(chan error, 1)
	go func() { closed <- s.w.Close() }()
	select {
	case err := <-closed:
		return err
	case <-closeTimer.C:
		return fmt.Errorf("sinks.syslog: close: connection busy with a stalled write; abandoned after %s", SyslogCloseTimeout)
	}
}
