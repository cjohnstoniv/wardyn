// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The gVisor runtime-monitoring receiver (-gvisor-socket): runsc's remote sink, configured by the operator's
// runsc-trace pod-init-config, connects to this Unix socket once per sandbox (SOCK_SEQPACKET) and streams trace
// points. Points map to the existing kernel.* rows (internal/groundtruth/gvisor.go) as operator-level rows with no
// run: the container the connection names is the sink's own claim (claimed_container), and nothing independent binds
// the stream to a sandbox, so no point is written as a row of a run. The per-run coverage rows say binding claimed.
// Coverage comes from upstream signals only, never a heartbeat of Wardyn's own:
//   - live: the sink connection is open and bound to a run's container;
//   - partial: runsc's dropped count for the sink rose (carried on every message header, and polled with
//     `runsc trace list` when -gvisor-runsc-root is set: the same counter), or the receiver counted points of the
//     connection it could not attribute (oversize, undecodable, naming another container, held past the bound);
//   - lost: the connection closed while the container was still running. runsc's sink never reconnects, so a
//     receiver that stops writes lost for every connection it holds, and one that starts writes lost for every
//     running runsc-trace Wardyn container started before it listened (sweep): none of them can reach it.

const (
	// gvisorMaxMessage bounds one sink message; a longer one is dropped whole (the Sentry is untrusted).
	gvisorMaxMessage = 64 << 10
	// gvisorMaxPending bounds the points an unbound connection holds until its container is mapped.
	gvisorMaxPending = 256
	// gvisorTick is how often an idle connection retries its binding and polls runsc's dropped count.
	gvisorTick = time.Second
	// gvisorHandshakeTimeout bounds the wait for the sink's handshake.
	gvisorHandshakeTimeout = 10 * time.Second
	// gvisorPartialEvery rate-limits partial rows per connection; a close reports any count not yet reported.
	gvisorPartialEvery = time.Minute
	// gvisorLostGrace is how long after a close the container must still be running to be lost: a sandbox that
	// exits closes its sink a moment before Docker records the exit.
	// ponytail: fixed grace; the container's own exit event would replace it if the race shows in practice.
	gvisorLostGrace = 3 * time.Second
	// gvisorPollEvery is how often a bound connection polls runsc for its dropped count.
	gvisorPollEvery = 30 * time.Second
	// gvisorSweepAttempts bounds the startup sweep's retries (a failed list, or a container Docker has not announced
	// yet); at the backoff's cap that is about eight minutes.
	gvisorSweepAttempts = 20
	// gvisorLostAttempts bounds how often a lost row the sink's full buffer refused is written again, a grace apart.
	gvisorLostAttempts = 5
	// gvisorInspectAttempts bounds the state lookup after a sink closed when Docker fails to answer.
	gvisorInspectAttempts = 3
	// gvisorTracedRuntime is the operator's traced runtime, by its exact registered name.
	gvisorTracedRuntime = "runsc-trace"
)

// dockerContainerID is a full Docker container id. A shorter id from the Sentry is never prefix-matched.
var dockerContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

type gvisorReceiver struct {
	corr     groundtruth.Correlator
	emit     func(types.AuditEvent) bool // reports whether the row was queued; the sink's buffer may be full
	cover    func(types.AuditEvent) bool // emit for coverage rows, whose refusal is retried and so is no drop; nil uses emit
	unmapped *atomic.Uint64              // the heartbeat's dropped_unmapped
	running  func(ctx context.Context, containerID string) bool
	dropped  func(ctx context.Context, containerID string) (uint64, bool) // nil when -gvisor-runsc-root is unset
	tick     time.Duration
	grace    time.Duration
	sweepMax int                                                  // the sweep's attempt bound; zero is gvisorSweepAttempts
	traced   func(ctx context.Context) ([]tracedContainer, error) // the startup sweep's list; nil skips the sweep

	handlers sync.WaitGroup // the connection handlers serve started, so a test can await the last one

	// acct is read-held by a handler for each step that changes a connection's totals (a message, its binding, a
	// runsc count), and taken by shutdown, with nothing else held, to close admission: a step already admitted ends
	// before shutdown takes the totals for the lost rows, and none is admitted after (step). No step waits on Docker
	// or the socket while it holds acct: the run is looked up before it. Lock order: acct, then mu, then
	// gvisorLive.mu.
	acct sync.RWMutex

	mu   sync.Mutex
	live map[string]*gvisorLive // container id -> its bound connection, until the connection ends
	// stopped is set once, by shutdown, with both acct and mu held, so either lock reads it.
	stopped bool
}

// gvisorLive is a bound connection as the receiver's shutdown sees it. Its coverage rows are owed until queued: mu
// serialises them, so a row is never written twice, never after lost or after a later connection took the container
// over, and never marked written when the sink refused it. Lock order: gvisorReceiver.mu, then mu.
type gvisorLive struct {
	run       uuid.UUID
	container string
	dropped   atomic.Uint64 // carryDropped plus runsc's count for this stream
	// unattributed counts points of the connection that were not written on the run; the connection reports it.
	unattributed atomic.Uint64
	// mu guards done and the writes of liveQueued and lostQueued, and is held across the nonblocking emit of the
	// connection's live, partial and lost rows.
	mu         sync.Mutex
	liveQueued atomic.Bool // the live row is in the sink's queue
	lostQueued atomic.Bool // the lost row is in the sink's queue
	// carryDropped is the cumulative dropped total of the streams this one took the container over from, taken once
	// from the stream it replaced; dropped includes it.
	carryDropped uint64
	// done is set when nothing more is owed without a lost row: the container exited with its sink, or a later
	// connection took it over.
	done bool
	// closing is set once the sink closed, so a later connection naming the same container (a restart) can take over.
	closing atomic.Bool
}

// tracedContainer is one running Wardyn container as Docker reports it, for the startup sweep.
type tracedContainer struct {
	ID        string
	Runtime   string
	Running   bool
	StartedAt time.Time
}

// coverage queues a coverage row (live, partial or lost). A refused one stays owed and is written again, so the
// sink does not count it as a dropped event when cover is set.
func (r *gvisorReceiver) coverage(ev types.AuditEvent) bool {
	if r.cover != nil {
		return r.cover(ev)
	}
	return r.emit(ev)
}

// register records a bound connection. It refuses once the receiver stopped (stopped), and when another open
// connection already holds the container (held, which is returned): a second stream naming the same container
// cannot be told from the first, so neither is guessed to be the sandbox. A refused connection's unattributed points
// (charge) are added to the holder's count under the same lock that names it the holder, so a takeover cannot copy
// the holder's total between the decision and the charge.
func (r *gvisorReceiver) register(l *gvisorLive, charge uint64) (ok, stopped bool, held *gvisorLive) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return false, true, nil
	}
	if cur := r.live[l.container]; cur != nil {
		if !cur.closing.Load() {
			cur.unattributed.Add(charge)
			return false, false, cur
		}
		// The container's stream closed and a new one names it (a restart inside the grace): the new one reports it
		// from here, so nothing more is owed for the old one, decided under the lock that makes the new one current.
		cur.mu.Lock()
		cur.done = true
		cur.mu.Unlock()
		// Its totals (runsc's dropped count and the points it did not write on the run) may not have reached a row yet:
		// the run's coverage carries them on, so a restart never reads as fewer lost points than the stream before it.
		l.carryDropped = cur.dropped.Load() // already cumulative: it includes what cur carried from the streams before it
		l.dropped.Store(l.carryDropped + l.dropped.Load())
		l.unattributed.Add(cur.unattributed.Load())
	}
	if r.live == nil {
		r.live = map[string]*gvisorLive{}
	}
	r.live[l.container] = l
	return true, false, nil
}

func (r *gvisorReceiver) unregister(l *gvisorLive) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live[l.container] == l {
		delete(r.live, l.container)
	}
}

// writeLive queues l's live row while it is still owed: l holds its container, the receiver runs and nothing later is
// decided for l. queued says the live row is in the sink's queue. owed says it still is wanted but the sink refused
// it, so a later call writes it. Neither: the obligation was discontinued (a lost, a takeover, an exit or a stopped
// receiver), and no row of l's but lost may follow, a partial included. Ownership is checked and the row queued
// under one lock, so a row can never follow a later connection's live or l's own lost.
func (r *gvisorReceiver) writeLive(l *gvisorLive) (queued, owed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.liveQueued.Load() {
		return true, false
	}
	if l.done || l.lostQueued.Load() || r.stopped || r.live[l.container] != l {
		return false, false
	}
	if !r.coverage(groundtruth.GvisorCoverageEvent(l.run, l.container, groundtruth.GvisorCoverageLive, 0)) {
		return false, true
	}
	l.liveQueued.Store(true)
	return true, false
}

// lost queues lost for l, carrying the connection's dropped and unattributed counts, while it is still owed. It
// reports whether nothing is owed any more: queued, or already queued, or l was taken over or ended without loss.
// False means the sink refused the row; l stays owed and a later call writes it. The ownership check and the queueing
// are one step under the receiver's lock, so a slow Docker answer taken beforehand cannot place lost after a later
// connection's live.
func (r *gvisorReceiver) lost(l *gvisorLive) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lostQueued.Load() || l.done {
		return true
	}
	if r.live[l.container] != l {
		l.done = true // taken over: the later connection reports the container
		return true
	}
	if !r.coverage(groundtruth.GvisorCoverageEventUnattributed(l.run, l.container, groundtruth.GvisorCoverageLost,
		l.dropped.Load(), l.unattributed.Load(), groundtruth.GvisorBindingClaimed)) {
		return false
	}
	l.lostQueued.Store(true)
	return true
}

// finish ends l with no lost row (its container exited with its sink) and lets the container's next connection bind.
func (r *gvisorReceiver) finish(l *gvisorLive) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l.mu.Lock()
	l.done = true
	l.mu.Unlock()
	if r.live[l.container] == l {
		delete(r.live, l.container)
	}
}

// shutdown writes lost for every connection the receiver still holds (runsc's sink does not reconnect to the
// next receiver) and binds no more. main runs it before the event sink closes. A lost row the sink refuses is tried
// again, a tick apart, up to gvisorLostAttempts times; each connection still unwritten after that is named in the
// log, since its last recorded status stays as it was.
func (r *gvisorReceiver) shutdown() {
	// Stop under acct: the handler steps already admitted (each is short, never waits on the sink, Docker or the
	// socket) end first, and step admits none after, so the totals the lost rows below take are final while they are
	// written, however long the sink's retries take.
	r.acct.Lock()
	r.mu.Lock()
	r.stopped = true
	held := make([]*gvisorLive, 0, len(r.live))
	for _, l := range r.live {
		held = append(held, l)
	}
	r.mu.Unlock()
	r.acct.Unlock()
	for attempt := 1; len(held) > 0; attempt++ {
		owed := held[:0]
		for _, l := range held {
			if !r.lost(l) {
				owed = append(owed, l)
			}
		}
		held = owed
		if len(held) == 0 {
			return
		}
		if attempt >= gvisorLostAttempts {
			for _, l := range held {
				slog.Error("wardyn-tetragon-ingest: gvisor lost row not queued at shutdown; the run's last coverage row stays as it was",
					slog.String("run_id", l.run.String()), slog.String("container_id", l.container))
			}
			return
		}
		time.Sleep(r.tick)
	}
}

// sweep writes lost, once at start, for each running runsc-trace container that maps to a run, started before the
// receiver listened, and holds no connection to it: its sandbox's sink was set up against an earlier receiver
// (or none) and never reconnects. It waits the grace first, so the container index has caught up. A failed list
// (Docker may not be up yet) keeps the containers it did return, and a container Docker has not yet mapped to a run
// is looked at again: both retry with backoff (from tick, doubling, at most gvisorPollEvery) up to
// gvisorSweepAttempts times, each container decided at most once. One still unmapped after that is named in the log.
func (r *gvisorReceiver) sweep(ctx context.Context, listened time.Time) {
	if r.traced == nil || sleepCtx(ctx, r.grace) {
		return
	}
	decided := map[string]bool{}
	n := 0
	var unresolved []string
	owed := map[string]uuid.UUID{} // observed running and unprotected, lost refused by the sink: owed across listings, exited or not
	wait := r.tick
	for attempt := 1; ; attempt++ {
		cs, err := r.traced(ctx)
		unresolved = unresolved[:0]
		// A lost row the sink refused is the run's loss as observed at start, so it is written again whether or not
		// the container is listed now. Only a connection holding the container settles it otherwise; a stopped
		// receiver leaves it owed, and it is logged as the sweep ends.
		stopped := false
		var skipped []string // listed and running, not looked up because the sweep is stopping
		for id, run := range owed {
			switch r.sweepLost(run, id) {
			case sweepQueued:
				n++
				fallthrough
			case sweepHeld:
				delete(owed, id)
				decided[id] = true
			case sweepStopped:
				stopped = true
			}
		}
		for _, c := range cs {
			if _, isOwed := owed[c.ID]; isOwed || decided[c.ID] || c.Runtime != gvisorTracedRuntime || !c.Running || !c.StartedAt.Before(listened) {
				continue
			}
			if ctx.Err() != nil || r.isStopped() {
				stopped = true // no new Docker lookup once stopping; the one in flight observed ctx
				skipped = append(skipped, c.ID)
				continue
			}
			run, ok := r.runFor(ctx, c.ID)
			if !ok {
				unresolved = append(unresolved, c.ID)
				continue
			}
			// Held settles it: a connection writes that container's row. A stopped receiver leaves it owed, logged as
			// the sweep ends. Otherwise the lost row is owed until the sink queues it, and the container is looked at
			// again on the next attempt.
			switch r.sweepLost(run, c.ID) {
			case sweepQueued:
				n++
				decided[c.ID] = true
			case sweepHeld:
				decided[c.ID] = true
			case sweepRefused:
				owed[c.ID] = run
			case sweepStopped:
				owed[c.ID] = run
				stopped = true
			}
		}
		if stopped {
			logOwedSweep(ctx, owed)
			if len(skipped) > 0 || len(unresolved) > 0 {
				slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor startup sweep stopped before it looked at these containers; their coverage stays unknown",
					slog.Any("not_looked_up", skipped), slog.Any("unmapped_containers", unresolved))
			}
			return
		}
		if err == nil && len(unresolved) == 0 && len(owed) == 0 {
			break
		}
		if attempt >= cmp.Or(r.sweepMax, gvisorSweepAttempts) {
			slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor startup sweep gave up; those containers' coverage stays unknown",
				slog.Any("err", err), slog.Any("unmapped_containers", unresolved), slog.Any("lost_not_queued", slices.Sorted(maps.Keys(owed))))
			break
		}
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor startup sweep incomplete; retrying",
			slog.Any("err", err), slog.Int("unmapped", len(unresolved)), slog.Int("not_queued", len(owed)), slog.Duration("in", wait))
		if sleepCtx(ctx, wait) {
			logOwedSweep(ctx, owed)
			return
		}
		wait = min(2*wait, gvisorPollEvery)
	}
	slog.InfoContext(ctx, "wardyn-tetragon-ingest: gvisor startup sweep", slog.Int("lost", n))
}

// ctxCorrelator is a Correlator whose lookup can be bounded by a context, as the Docker one's on-miss refresh is.
type ctxCorrelator interface {
	RunForContainerCtx(ctx context.Context, containerID string) (uuid.UUID, bool)
}

// runFor is the run of a container, looked up under ctx where the correlator supports it.
func (r *gvisorReceiver) runFor(ctx context.Context, id string) (uuid.UUID, bool) {
	if cc, ok := r.corr.(ctxCorrelator); ok {
		return cc.RunForContainerCtx(ctx, id)
	}
	return r.corr.RunForContainer(id)
}

func (r *gvisorReceiver) isStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// sweepResult is what sweepLost decided for one container.
type sweepResult int

const (
	sweepQueued  sweepResult = iota // the lost row is in the sink's queue
	sweepHeld                       // a connection holds the container: it writes the row, nothing is owed here
	sweepRefused                    // the sink refused the row: owed, tried again
	sweepStopped                    // the receiver stopped with the row unwritten: owed, and named in the log
)

// logOwedSweep names each run and container whose startup lost row is still owed as the sweep stops: the receiver holds
// no connection for them, so nothing else writes them, and the loss is on record where the row could not be.
func logOwedSweep(ctx context.Context, owed map[string]uuid.UUID) {
	for id, run := range owed {
		slog.ErrorContext(ctx, "wardyn-tetragon-ingest: gvisor startup sweep stopped before its lost row was queued; the run's coverage stays unrecorded",
			slog.String("run_id", run.String()), slog.String("container_id", id))
	}
}

// sweepLost queues the startup sweep's lost row for container id of run unless a connection holds the container,
// checked and queued as one step under the receiver's lock. A stopped receiver writes nothing and settles nothing:
// shutdown only writes lost for the connections it holds, so the sweep names these itself.
func (r *gvisorReceiver) sweepLost(run uuid.UUID, id string) sweepResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, held := r.live[id]; held {
		return sweepHeld
	}
	if r.stopped {
		return sweepStopped
	}
	if !r.coverage(groundtruth.GvisorCoverageEventUnattributed(run, id, groundtruth.GvisorCoverageLost, 0, 0, groundtruth.GvisorBindingDocker)) {
		return sweepRefused
	}
	return sweepQueued
}

// listenGvisor listens on path, an absolute clean path, for runsc's sinks. A socket an earlier run left there is
// replaced; any other file is refused. The socket is created owner-only (umask 0177 around the bind, so it is never
// wider, even for a moment): whoever can connect can write points.
func listenGvisor(path string) (*net.UnixListener, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("gvisor socket %q must be an absolute, clean path", path)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&fs.ModeSocket == 0 {
			return nil, fmt.Errorf("gvisor socket %s exists and is not a socket", path)
		}
		// Gone already is fine: a receiver's listener unlinks its socket as it closes, and a restart in the same
		// process can stat the file just before that close removes it.
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	// The umask is the process's: set at start, before the receiver serves, for the one bind.
	old := syscall.Umask(0o177)
	ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("gvisor socket %s: %w", path, err)
	}
	return ln, nil
}

// serve accepts sink connections until ctx is done.
func (r *gvisorReceiver) serve(ctx context.Context, ln *net.UnixListener) {
	go func() { <-ctx.Done(); _ = ln.Close() }()
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor accept failed", slog.Any("err", err))
			}
			return
		}
		r.handlers.Add(1)
		go func() {
			defer r.handlers.Done()
			r.handle(ctx, conn)
		}()
	}
}

// gvisorConn is one sandbox's sink connection.
type gvisorConn struct {
	r         *gvisorReceiver
	candidate string // the first full container id the connection named: its own claim, never trusted before Docker maps it
	bound     bool
	refused   bool   // another open connection holds the claimed container: this one never binds
	early     uint64 // points lost before the bind, written on the run once bound
	run       uuid.UUID
	container string
	pending   []groundtruth.GvisorPoint
	live      *gvisorLive // set once bound
	dropped   uint64      // the highest dropped count runsc reported
	reported  uint64
	repUnattr uint64 // the unattributed count last reported
	lastDrop  time.Time
	lastPoll  time.Time
}

// handle reads one connection: the handshake, then a message per read until the sink closes.
func (r *gvisorReceiver) handle(ctx context.Context, conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()
	buf := make([]byte, gvisorMaxMessage)
	_ = conn.SetReadDeadline(time.Now().Add(gvisorHandshakeTimeout))
	n, err := conn.Read(buf)
	if err != nil || n == len(buf) {
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor handshake not read", slog.Any("err", err))
		return
	}
	reply, err := groundtruth.GvisorHandshake(buf[:n])
	if err == nil {
		_, err = conn.Write(reply)
	}
	if err != nil {
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor handshake refused", slog.Any("err", err))
		return
	}
	c := &gvisorConn{r: r}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(r.tick))
		n, err := conn.Read(buf)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			if ctx.Err() != nil {
				return
			}
			c.idle(ctx)
			continue
		}
		if err != nil || n == 0 {
			break // the sink closed the connection (or the receiver is stopping)
		}
		if n == len(buf) {
			c.dropUnadmitted(c.step(func() {
				c.lose() // possibly cut short: never decoded
				c.reportDrop(false)
			}))
			continue
		}
		c.receive(ctx, buf[:n])
	}
	// On a stop the connection stays registered: shutdown writes its lost.
	if ctx.Err() == nil {
		c.closed(ctx)
	}
}

// step runs f, a handler step that changes the connection's totals, unless the receiver has stopped, and reports
// whether it ran. It holds acct while f runs, so shutdown, which closes admission under acct, waits for a step admitted
// before the stop and takes the totals it leaves; a step that reaches acct after the stop changes nothing, so no total
// moves after the lost row is taken. f never waits on Docker, the socket or a full sink.
func (c *gvisorConn) step(f func()) bool {
	c.r.acct.RLock()
	defer c.r.acct.RUnlock()
	if c.r.stopped {
		return false
	}
	f()
	return true
}

// message accounts for one decoded sink message and emits its row, or holds it until the connection is bound; run
// and found are the candidate's run as lookup found it.
func (c *gvisorConn) message(m gvisorMessage, run uuid.UUID, found bool) {
	if !m.header {
		c.lose()
		return
	}
	c.noteDropped(m.dropped)
	if m.unknown {
		return
	}
	if !m.decoded {
		c.lose()
		return
	}
	p := m.point
	if c.refused {
		if p.Maps() {
			c.lose()
		}
		return
	}
	if !c.bound {
		c.bind(run, found)
	}
	if !c.bound {
		if p.Maps() {
			if len(c.pending) < gvisorMaxPending {
				c.pending = append(c.pending, p)
			} else {
				c.lose()
			}
		}
		return
	}
	c.forward(p)
}

// forward emits a point of the bound container as an operator-level row (no run; the id it named is a claim). A
// point naming any other container, or none, is dropped and counted against the run's coverage.
func (c *gvisorConn) forward(p groundtruth.GvisorPoint) {
	if !p.Maps() {
		return
	}
	if p.ContainerID != c.container {
		c.lose()
		return
	}
	// Not counted in the heartbeat's observed_total: that is the host sensor's own, which /healthz reads.
	if !c.r.emit(p.Event()) && c.live != nil {
		// The sink's buffer was full: the point is gone, so the run's coverage says it lost one (the sink counts the
		// drop in its own total, which the heartbeat reports, not in this connection's).
		c.live.unattributed.Add(1)
	}
}

// lose counts one point the receiver will not write (oversize, undecodable, naming another container, or held past
// the bound): in the heartbeat's dropped_unmapped, and in the connection's unattributed count, which the next partial
// row carries so a run with lost points never reads as fully covered. Before the bind the count is held and joins the run's at the bind.
func (c *gvisorConn) lose() {
	c.r.unmapped.Add(1)
	if c.live != nil {
		c.live.unattributed.Add(1)
		return
	}
	c.early++
}

// bind maps the candidate container to run, which lookup found once Docker announced it ("mapped after start"),
// writes live and forwards the points held. It runs inside a step, so registering the binding and counting the held
// points' fate are one step to shutdown.
func (c *gvisorConn) bind(run uuid.UUID, found bool) {
	if c.bound || c.refused || !found {
		return
	}
	live := &gvisorLive{run: run, container: c.candidate}
	live.dropped.Store(c.dropped)
	live.unattributed.Store(c.early)
	ok, stopped, _ := c.r.register(live, 1+uint64(len(c.pending))+c.early)
	if stopped {
		return // the receiver is stopping: it writes no live it could not follow with lost
	}
	if !ok {
		// Two open streams claim one container: this one's claim cannot be told from the first's. It is refused for
		// good and its points are never written, and the held run is marked incomplete, since a stream that is not
		// the run's sandbox just spoke for it.
		c.refused = true
		// register charged the holder's count, under the lock that named it the holder.
		c.r.unmapped.Add(1 + uint64(len(c.pending)))
		c.pending, c.early = nil, 0
		slog.Warn("wardyn-tetragon-ingest: gvisor connection claims a container another connection holds; refused",
			slog.String("container_id", c.candidate))
		return
	}
	c.early = 0
	c.bound, c.run, c.container, c.live = true, run, c.candidate, live
	c.r.writeLive(live) // refused: the next message, tick or close writes it (reportDrop)
	pending := c.pending
	c.pending = nil
	for _, p := range pending {
		c.forward(p)
	}
	c.reportDrop(false)
}

// idle runs on a read timeout: retry the binding, and poll runsc's dropped count when configured. The run lookup and
// the runsc poll run outside the accounting steps.
func (c *gvisorConn) idle(ctx context.Context) {
	run, found := c.lookup(ctx, "")
	if !c.step(func() { c.bind(run, found) }) {
		return
	}
	if c.bound && c.r.dropped != nil && time.Since(c.lastPoll) >= gvisorPollEvery {
		c.lastPoll = time.Now()
		if n, ok := c.r.dropped(ctx, c.container); ok {
			c.step(func() { c.noteDropped(n) })
		}
	}
	c.reportDrop(false)
}

func (c *gvisorConn) noteDropped(n uint64) {
	if n > c.dropped {
		c.dropped = n
		if c.live != nil {
			c.live.dropped.Store(c.live.carryDropped + n)
		}
	}
}

// reportDrop is the connection's coverage bookkeeping: it queues the live row while it is owed, then writes partial
// when the dropped count (runsc's, plus what an earlier stream of the container carried) or the unattributed count rose
// since the last report, at most once per gvisorPartialEvery unless final. The live row always comes first: while it is
// refused, no partial is written, so the run never sees a partial before its live. It reports whether nothing is owed:
// false means the sink refused a row, and nothing is marked reported, so the next call (a message, a tick or the close)
// writes it. A partial is not written once lost is queued or the connection was taken over.
func (c *gvisorConn) reportDrop(final bool) bool {
	if !c.bound {
		return true
	}
	l := c.live
	queued, owed := l.liveQueued.Load(), false
	if !queued {
		queued, owed = c.r.writeLive(l)
	}
	dropped, unattr := l.dropped.Load(), l.unattributed.Load()
	if dropped <= c.reported && unattr <= c.repUnattr {
		return !owed
	}
	if !queued {
		return !owed // refused: retried; discontinued: no partial without a live, and nothing is owed
	}
	if !final && !c.lastDrop.IsZero() && time.Since(c.lastDrop) < gvisorPartialEvery {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lostQueued.Load() || l.done || !l.liveQueued.Load() {
		return true
	}
	if !c.r.coverage(groundtruth.GvisorCoverageEventUnattributed(c.run, c.container, groundtruth.GvisorCoveragePartial, dropped, unattr, groundtruth.GvisorBindingClaimed)) {
		return false
	}
	c.reported, c.repUnattr, c.lastDrop = dropped, unattr, time.Now()
	return true
}

// closed runs when the sink closed the connection. Everything it owes stays owed until the sink queues it, a grace
// apart and a bounded number of times: the live row if it never got out, the final partial row (the run's last
// totals), then, when Docker says the container is still running after the grace, lost. A row still refused after the
// bound is named in the log, and an unwritten lost is left to the receiver's shutdown. Docker is asked outside every
// lock; the lost row's ownership is checked when it is queued (lost), so a connection that took the container over in
// the meantime is not followed by this one's lost. A canceled inspection is not an answer: the receiver is stopping,
// and the holder stays registered for shutdown to write lost.
func (c *gvisorConn) closed(ctx context.Context) {
	if !c.bound {
		c.r.unmapped.Add(uint64(len(c.pending)))
		slog.InfoContext(ctx, "wardyn-tetragon-ingest: gvisor connection closed before it named a Wardyn run",
			slog.String("container_id", c.candidate), slog.Int("held_points", len(c.pending)))
		return
	}
	l := c.live
	l.closing.Store(true)
	for attempt := 1; !c.reportDrop(true); attempt++ {
		if attempt >= gvisorLostAttempts {
			slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor coverage row not queued; the run's coverage stays at its last row",
				slog.String("run_id", c.run.String()), slog.String("container_id", c.container),
				slog.Bool("live_queued", l.liveQueued.Load()),
				slog.Uint64("dropped_total", l.dropped.Load()), slog.Uint64("unattributed_total", l.unattributed.Load()))
			break
		}
		if sleepCtx(ctx, c.r.grace) {
			return // stopping: shutdown writes lost
		}
	}
	if sleepCtx(ctx, c.r.grace) {
		return // stopping: shutdown writes lost
	}
	if !c.r.running(ctx, c.container) {
		if ctx.Err() != nil {
			return // canceled, not exited: the holder stays for shutdown's lost
		}
		c.r.finish(l) // the container exited with its sink: no loss
		return
	}
	for attempt := 1; ; attempt++ {
		if c.r.lost(l) {
			c.r.unregister(l)
			return
		}
		if attempt >= gvisorLostAttempts {
			slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor lost row not queued; the receiver's shutdown writes it",
				slog.String("run_id", c.run.String()), slog.String("container_id", c.container))
			return
		}
		if sleepCtx(ctx, c.r.grace) {
			return // stopping: shutdown writes lost
		}
	}
}

// dockerRunning asks Docker whether the container is still running after its sink closed. A container Docker no
// longer has (or one that has stopped) is not running, so no lost is written. A lookup that fails otherwise (the
// daemon is down or slow) is retried with backoff and, still unanswered, reads as running: the container's coverage
// cannot be asserted, and a lost row says so where a silent live row would not.
func dockerRunning(ctx context.Context, containerID string) bool {
	wait := time.Second
	for attempt := 1; ; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, dockerRefreshTimeout)
		cmd := exec.CommandContext(cctx, "docker", "inspect", "--format", "{{.State.Running}}", containerID)
		out, err := cmd.Output()
		cancel()
		running, failed := inspectedRunning(out, err)
		if failed == nil {
			return running
		}
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor container state unknown after its sink closed",
			slog.String("container_id", containerID), slog.Any("err", failed), slog.Int("attempt", attempt))
		if attempt >= gvisorInspectAttempts {
			return true
		}
		if sleepCtx(ctx, wait) {
			return false // stopping: shutdown writes lost for the connections it holds
		}
		wait *= 2
	}
}

// inspectedRunning reads `docker inspect --format {{.State.Running}}`: the state, or a failure when Docker did not
// say. A container that does not exist is an answer (not running), not a failure.
func inspectedRunning(out []byte, err error) (running bool, failed error) {
	if err == nil {
		return strings.TrimSpace(string(out)) == "true", nil
	}
	if inspectGone(err) {
		return false, nil
	}
	return false, err
}

// inspectGone reports whether a docker inspect failure only says the named objects do not exist: an exit error
// whose stderr is nothing but "No such object" / "No such container" lines. An empty stderr, a daemon that cannot be
// reached, a timeout or a failure to start docker is not "gone": the answer is unknown.
func inspectGone(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	lines := 0
	for _, l := range strings.Split(string(ee.Stderr), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if !strings.Contains(l, "No such object") && !strings.Contains(l, "No such container") {
			return false
		}
		lines++
	}
	return lines > 0
}

// runscDropped polls `runsc --root <root> trace list <id>` for the remote sink's dropped count.
func runscDropped(root string) func(context.Context, string) (uint64, bool) {
	return func(ctx context.Context, containerID string) (uint64, bool) {
		ctx, cancel := context.WithTimeout(ctx, dockerRefreshTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, "runsc", "--root", root, "trace", "list", containerID).Output()
		if err != nil {
			slog.WarnContext(ctx, "wardyn-tetragon-ingest: runsc trace list failed", slog.String("container_id", containerID), slog.Any("err", err))
			return 0, false
		}
		return parseTraceListDropped(out)
	}
}

// traceListSink matches a sink line of `runsc trace list` at the pinned runsc: `Sink: "remote", dropped: N`.
var traceListSink = regexp.MustCompile(`^\s*Sink: "remote", dropped: (\d+)\s*$`)

// parseTraceListDropped sums the remote sinks' dropped counts; false when no remote sink line is present.
func parseTraceListDropped(out []byte) (uint64, bool) {
	var total uint64
	found := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if m := traceListSink.FindStringSubmatch(sc.Text()); m != nil {
			n, err := strconv.ParseUint(m[1], 10, 64)
			if err != nil {
				return 0, false
			}
			total, found = total+n, true
		}
	}
	return total, found
}

// dockerTraced lists the running Wardyn-managed containers with their runtime and start time. When the inspect
// fails for a reason other than a container being gone, the containers it did print are returned beside the error.
func dockerTraced(ctx context.Context) ([]tracedContainer, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerRefreshTimeout)
	defer cancel()
	ids, err := exec.CommandContext(ctx, "docker", "ps", "-q", "--no-trunc", "--filter", "label=wardyn.managed=true").Output()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	if len(bytes.TrimSpace(ids)) == 0 {
		return nil, nil
	}
	args := append([]string{"inspect", "--format", "{{.Id}} {{.HostConfig.Runtime}} {{.State.Running}} {{.State.StartedAt}}"},
		strings.Fields(string(ids))...)
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	return inspectedTraced(ctx, out, err)
}

// inspectedTraced reads docker inspect's answer. A container that exited between the list and the inspect makes
// inspect exit non-zero (stderr "No such object") while it still prints the others: the lines it printed are kept
// and the run is a success. Any other failure (an unreachable daemon, a timeout, an exit with no such-object
// message) is an error, returned with the lines that were printed so the caller keeps its partial results.
func inspectedTraced(ctx context.Context, out []byte, err error) ([]tracedContainer, error) {
	cs := parseTracedInspect(out)
	if err == nil {
		return cs, nil
	}
	if inspectGone(err) {
		slog.InfoContext(ctx, "wardyn-tetragon-ingest: docker inspect skipped a container that is gone", slog.Any("err", err))
		return cs, nil
	}
	return cs, fmt.Errorf("docker inspect: %w", err)
}

// parseTracedInspect reads dockerTraced's inspect lines; a line that does not parse is skipped.
func parseTracedInspect(out []byte) []tracedContainer {
	var cs []tracedContainer
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 4 || !dockerContainerID.MatchString(f[0]) {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, f[3])
		if err != nil {
			continue
		}
		cs = append(cs, tracedContainer{ID: f[0], Runtime: f[1], Running: f[2] == "true", StartedAt: at})
	}
	return cs
}

// startGvisorReceiver listens on socket and serves sinks in the background, beside the Tetragon tail. The stop it
// answers writes lost for the connections still held; main runs it before the event sink closes.
func startGvisorReceiver(ctx context.Context, socket, runscRoot string, corr groundtruth.Correlator, sink *eventSink, unmapped *atomic.Uint64) (func(), error) {
	ln, err := listenGvisor(socket)
	if err != nil {
		return nil, err
	}
	listened := time.Now()
	r := &gvisorReceiver{corr: corr, emit: sink.emit, cover: sink.emitCoverage, unmapped: unmapped,
		running: dockerRunning, tick: gvisorTick, grace: gvisorLostGrace, traced: dockerTraced}
	if runscRoot != "" {
		r.dropped = runscDropped(runscRoot)
	}
	slog.InfoContext(ctx, "wardyn-tetragon-ingest: gvisor runtime monitoring receiver listening",
		slog.String("socket", socket), slog.Bool("polls_runsc", r.dropped != nil))
	return r.start(ctx, ln, listened), nil
}

// start serves ln and runs the startup sweep in the background. The stop it answers writes lost for the connections
// held, then ends the sweep and waits for it: a sweep stopped with lost rows still owed names them in the log before
// the process goes on to close the sink.
func (r *gvisorReceiver) start(ctx context.Context, ln *net.UnixListener, listened time.Time) (stop func()) {
	sweepCtx, endSweep := context.WithCancel(ctx)
	swept := make(chan struct{})
	go r.serve(ctx, ln)
	go func() {
		defer close(swept)
		r.sweep(sweepCtx, listened)
	}()
	return func() {
		r.shutdown()
		endSweep()
		<-swept
	}
}
