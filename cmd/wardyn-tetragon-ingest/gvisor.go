// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The gVisor runtime-monitoring receiver (-gvisor-socket): runsc's remote sink, configured by the operator's
// runsc-trace pod-init-config, connects to this Unix socket once per sandbox (SOCK_SEQPACKET) and streams trace
// points. Points map to the existing kernel.* rows (internal/groundtruth/gvisor.go) on the run whose container the
// connection names. Coverage comes from upstream signals only, never a heartbeat of Wardyn's own:
//   - live: the sink connection is open and bound to a run's container;
//   - partial: runsc's dropped count for the sink rose (carried on every message header, and polled with
//     `runsc trace list` when -gvisor-runsc-root is set: the same counter);
//   - lost: the connection closed while the container was still running.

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
)

// dockerContainerID is a full Docker container id. A shorter id from the Sentry is never prefix-matched.
var dockerContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

type gvisorReceiver struct {
	corr     groundtruth.Correlator
	emit     func(types.AuditEvent)
	unmapped *atomic.Uint64 // the heartbeat's dropped_unmapped
	running  func(ctx context.Context, containerID string) bool
	dropped  func(ctx context.Context, containerID string) (uint64, bool) // nil when -gvisor-runsc-root is unset
	tick     time.Duration
	grace    time.Duration
}

// listenGvisor listens on path for runsc's sinks. A socket an earlier run left there is replaced; any other file
// is refused. The socket is the owner's only: whoever can connect can write points.
func listenGvisor(path string) (*net.UnixListener, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&fs.ModeSocket == 0 {
			return nil, fmt.Errorf("gvisor socket %s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		return nil, fmt.Errorf("gvisor socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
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
		go r.handle(ctx, conn)
	}
}

// gvisorConn is one sandbox's sink connection.
type gvisorConn struct {
	r         *gvisorReceiver
	candidate string // the first full container id the connection named
	bound     bool
	run       uuid.UUID
	container string
	pending   []groundtruth.GvisorPoint
	dropped   uint64 // the highest dropped count runsc reported
	reported  uint64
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
			r.unmapped.Add(1) // possibly cut short: never decoded
			continue
		}
		c.message(buf[:n])
		c.reportDrop(false)
	}
	if ctx.Err() == nil {
		c.closed(ctx)
	}
}

// message decodes one sink message and emits its row, or holds it until the connection is bound.
func (c *gvisorConn) message(msg []byte) {
	hdr, payload, err := groundtruth.ParseGvisorMessage(msg)
	if err != nil {
		c.r.unmapped.Add(1)
		return
	}
	c.noteDropped(uint64(hdr.Dropped))
	p, err := groundtruth.DecodeGvisorPoint(hdr.MessageType, payload)
	if groundtruth.IsGvisorUnknown(err) {
		return
	}
	if err != nil {
		c.r.unmapped.Add(1)
		return
	}
	if !c.bound {
		if c.candidate == "" && dockerContainerID.MatchString(p.ContainerID) {
			c.candidate = p.ContainerID
		}
		c.bind()
	}
	if !c.bound {
		if p.Maps() {
			if len(c.pending) < gvisorMaxPending {
				c.pending = append(c.pending, p)
			} else {
				c.r.unmapped.Add(1)
			}
		}
		return
	}
	c.forward(p)
}

// forward emits a point of the bound container. A point naming any other container, or none, is dropped: the
// connection belongs to the one sandbox it first named, so a Sentry cannot write onto another run.
func (c *gvisorConn) forward(p groundtruth.GvisorPoint) {
	if !p.Maps() {
		return
	}
	if p.ContainerID != c.container {
		c.r.unmapped.Add(1)
		return
	}
	// Not counted in the heartbeat's observed_total: that is the host sensor's own, which /healthz reads.
	c.r.emit(p.Event(&c.run))
}

// bind maps the candidate container to its run, after Docker announced it ("mapped after start"), and writes live.
func (c *gvisorConn) bind() {
	if c.bound || c.candidate == "" {
		return
	}
	run, ok := c.r.corr.RunForContainer(c.candidate)
	if !ok {
		return
	}
	c.bound, c.run, c.container = true, run, c.candidate
	c.r.emit(groundtruth.GvisorCoverageEvent(run, c.container, groundtruth.GvisorCoverageLive, 0))
	pending := c.pending
	c.pending = nil
	for _, p := range pending {
		c.forward(p)
	}
	c.reportDrop(false)
}

// idle runs on a read timeout: retry the binding, and poll runsc's dropped count when configured.
func (c *gvisorConn) idle(ctx context.Context) {
	c.bind()
	if c.bound && c.r.dropped != nil && time.Since(c.lastPoll) >= gvisorPollEvery {
		c.lastPoll = time.Now()
		if n, ok := c.r.dropped(ctx, c.container); ok {
			c.noteDropped(n)
		}
	}
	c.reportDrop(false)
}

func (c *gvisorConn) noteDropped(n uint64) {
	if n > c.dropped {
		c.dropped = n
	}
}

// reportDrop writes partial when runsc's dropped count rose since the last report, at most once per
// gvisorPartialEvery unless final.
func (c *gvisorConn) reportDrop(final bool) {
	if !c.bound || c.dropped <= c.reported || (!final && !c.lastDrop.IsZero() && time.Since(c.lastDrop) < gvisorPartialEvery) {
		return
	}
	c.reported, c.lastDrop = c.dropped, time.Now()
	c.r.emit(groundtruth.GvisorCoverageEvent(c.run, c.container, groundtruth.GvisorCoveragePartial, c.dropped))
}

// closed runs when the sink closed the connection: the last dropped count, then lost when the container is still
// running after the grace.
func (c *gvisorConn) closed(ctx context.Context) {
	if !c.bound {
		c.r.unmapped.Add(uint64(len(c.pending)))
		slog.InfoContext(ctx, "wardyn-tetragon-ingest: gvisor connection closed before it named a Wardyn run",
			slog.String("container_id", c.candidate), slog.Int("held_points", len(c.pending)))
		return
	}
	c.reportDrop(true)
	if sleepCtx(ctx, c.r.grace) {
		return
	}
	if c.r.running(ctx, c.container) {
		c.r.emit(groundtruth.GvisorCoverageEvent(c.run, c.container, groundtruth.GvisorCoverageLost, c.dropped))
	}
}

// dockerRunning asks Docker whether the container is still running. An error reads as not running: lost is
// written only for a container Docker says is up.
func dockerRunning(ctx context.Context, containerID string) bool {
	ctx, cancel := context.WithTimeout(ctx, dockerRefreshTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}}", containerID).Output()
	if err != nil {
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: gvisor container state unknown after its sink closed",
			slog.String("container_id", containerID), slog.Any("err", err))
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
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

// startGvisorReceiver listens on socket and serves sinks in the background, beside the Tetragon tail.
func startGvisorReceiver(ctx context.Context, socket, runscRoot string, corr groundtruth.Correlator, sink *eventSink, unmapped *atomic.Uint64) error {
	ln, err := listenGvisor(socket)
	if err != nil {
		return err
	}
	r := &gvisorReceiver{corr: corr, emit: sink.emit, unmapped: unmapped,
		running: dockerRunning, tick: gvisorTick, grace: gvisorLostGrace}
	if runscRoot != "" {
		r.dropped = runscDropped(runscRoot)
	}
	slog.InfoContext(ctx, "wardyn-tetragon-ingest: gvisor runtime monitoring receiver listening",
		slog.String("socket", socket), slog.Bool("polls_runsc", r.dropped != nil))
	go r.serve(ctx, ln)
	return nil
}
