// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	pb "gvisor.dev/gvisor/pkg/sentry/seccheck/points/points_go_proto"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	gvContainer = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	gvOther     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// gvCorr maps containers to runs once known is set, as Docker announces a container after its create.
type gvCorr struct {
	mu    sync.Mutex
	known map[string]uuid.UUID
}

func (c *gvCorr) RunForContainer(id string) (uuid.UUID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.known[id]
	return r, ok
}

func (c *gvCorr) set(id string, run uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.known[id] = run
}

type gvHarness struct {
	r        *gvisorReceiver
	corr     *gvCorr
	socket   string
	mu       sync.Mutex
	events   []types.AuditEvent
	running  atomic.Bool
	unmapped atomic.Uint64
	full     atomic.Bool        // set: emit refuses, as a sink with a full buffer does
	cancel   context.CancelFunc // stops the receiver's serve context, as main's shutdown does
	// refusals is how many more rows of an action emit refuses before it queues them (guarded by mu).
	refusals map[string]int
}

// refuse makes emit refuse the next n rows of action.
func (h *gvHarness) refuse(action string, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refusals == nil {
		h.refusals = map[string]int{}
	}
	h.refusals[action] = n
}

// refusing is how many refusals of action are still to come.
func (h *gvHarness) refusing(action string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refusals[action]
}

func newGvHarness(t *testing.T) *gvHarness {
	t.Helper()
	h := &gvHarness{corr: &gvCorr{known: map[string]uuid.UUID{}}, socket: filepath.Join(t.TempDir(), "gvisor.sock")}
	h.r = &gvisorReceiver{
		corr: h.corr,
		emit: func(ev types.AuditEvent) bool {
			if h.full.Load() {
				return false // the sink's buffer is full
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.refusals[ev.Action] > 0 {
				h.refusals[ev.Action]--
				return false
			}
			h.events = append(h.events, ev)
			return true
		},
		unmapped: &h.unmapped,
		running:  func(context.Context, string) bool { return h.running.Load() },
		tick:     10 * time.Millisecond,
	}
	ln, err := listenGvisor(h.socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.cancel = cancel
	go h.r.serve(ctx, ln)
	return h
}

// dial connects as runsc's remote sink does and completes its handshake.
func (h *gvHarness) dial(t *testing.T) *net.UnixConn {
	t.Helper()
	conn, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.socket, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	hs, _ := proto.Marshal(&pb.Handshake{Version: 1})
	if _, err := conn.Write(hs); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := conn.Read(buf)
	var reply pb.Handshake
	if err != nil || proto.Unmarshal(buf[:n], &reply) != nil || reply.GetVersion() != 1 {
		t.Fatalf("handshake reply %v: %v", &reply, err)
	}
	return conn
}

func send(t *testing.T, conn *net.UnixConn, msgType pb.MessageType, dropped uint32, m proto.Message) {
	t.Helper()
	payload, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	hdr := make([]byte, 8)
	binary.LittleEndian.PutUint16(hdr[0:2], 8)
	binary.LittleEndian.PutUint16(hdr[2:4], uint16(msgType))
	binary.LittleEndian.PutUint32(hdr[4:8], dropped)
	if _, err := conn.Write(append(hdr, payload...)); err != nil {
		t.Fatal(err)
	}
}

func execOf(container, bin string) *pb.ExecveInfo {
	return &pb.ExecveInfo{ContextData: &pb.ContextData{ContainerId: container}, BinaryPath: bin, Argv: []string{bin}}
}

func startOf(container string) *pb.Start {
	return &pb.Start{ContextData: &pb.ContextData{ContainerId: container}, Id: container}
}

// waitFor polls the emitted rows until want holds or a deadline passes.
func (h *gvHarness) waitFor(t *testing.T, what string, want func([]types.AuditEvent) bool) []types.AuditEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		evs := append([]types.AuditEvent(nil), h.events...)
		h.mu.Unlock()
		if want(evs) {
			return evs
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: rows %s", what, actionsOf(evs))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func actionsOf(evs []types.AuditEvent) string {
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Action)
	}
	return strings.Join(out, ",")
}

func count(evs []types.AuditEvent, action string) int {
	n := 0
	for _, ev := range evs {
		if ev.Action == action {
			n++
		}
	}
	return n
}

func claimedOf(t *testing.T, ev types.AuditEvent) string {
	t.Helper()
	var d struct {
		Claimed     string `json:"claimed_container"`
		ContainerID string `json:"container_id"`
		Correlation string `json:"correlation"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.ContainerID != "" || d.Correlation != string(groundtruth.CorrelationUnmapped) {
		t.Errorf("stream row %s carries container_id %q and correlation %q", ev.Action, d.ContainerID, d.Correlation)
	}
	return d.Claimed
}

func bindingOf(t *testing.T, ev types.AuditEvent) string {
	t.Helper()
	var d struct {
		Binding string `json:"binding"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Binding
}

func coverageOf(t *testing.T, ev types.AuditEvent) (string, uint64) {
	t.Helper()
	var d struct {
		Coverage string `json:"coverage"`
		Dropped  uint64 `json:"dropped_total"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Coverage, d.Dropped
}

// live: a connection is bound to the run whose container its first point names, once Docker has announced that
// container ("mapped after start"); points held before the mapping are written on the run after it, live first.
func TestGvisorReceiver_LiveAfterMappingThenPoints(t *testing.T) {
	h := newGvHarness(t)
	run := uuid.New()
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/sh"))
	time.Sleep(50 * time.Millisecond)
	h.mu.Lock()
	n := len(h.events)
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d rows before the container was mapped", n)
	}
	h.corr.set(gvContainer, run) // the idle tick retries the binding
	evs := h.waitFor(t, "live then the held exec", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionProcessExec) == 1 })
	if evs[0].Action != groundtruth.ActionGvisorMonitorConnect || *evs[0].RunID != run {
		t.Fatalf("first row %+v, want live on the run", evs[0])
	}
	if cov, _ := coverageOf(t, evs[0]); cov != groundtruth.GvisorCoverageLive {
		t.Errorf("coverage %q", cov)
	}
	if ev := evs[1]; ev.RunID != nil || ev.Target != "" || claimedOf(t, ev) != gvContainer {
		t.Errorf("exec row %+v: want an operator-level row naming the claimed container", ev)
	}
	if b := bindingOf(t, evs[0]); b != groundtruth.GvisorBindingClaimed {
		t.Errorf("live row binding %q, want claimed", b)
	}
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/usr/bin/git"))
	h.waitFor(t, "a later exec", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionProcessExec) == 2 })
}

// A bound connection belongs to its one container: a point naming another container, or none, is dropped and
// counted, never written onto the other container's run.
func TestGvisorReceiver_ForeignContainerDropped(t *testing.T) {
	h := newGvHarness(t)
	run, other := uuid.New(), uuid.New()
	h.corr.set(gvContainer, run)
	h.corr.set(gvOther, other)
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/forged"))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf("", "/bin/anonymous"))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/real"))
	evs := h.waitFor(t, "the real exec", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionProcessExec) == 1 })
	for _, ev := range evs {
		if strings.Contains(string(ev.Data), "forged") || strings.Contains(string(ev.Data), "anonymous") || strings.Contains(string(ev.Data), "/bin") {
			t.Errorf("row %s carries a point's string: %s", ev.Action, ev.Data)
		}
		if ev.Action == groundtruth.ActionProcessExec && ev.RunID != nil {
			t.Errorf("a stream event is a row of run %v", ev.RunID)
		}
		if ev.Action == groundtruth.ActionGvisorMonitorConnect && *ev.RunID != run {
			t.Errorf("live on %v, want %v", ev.RunID, run)
		}
	}
	if h.unmapped.Load() != 2 {
		t.Errorf("unmapped = %d, want 2", h.unmapped.Load())
	}
}

// A container id that is not a full Docker id never binds, and a container that maps to no run writes nothing.
func TestGvisorReceiver_UnmappedWritesNothing(t *testing.T) {
	h := newGvHarness(t)
	h.corr.set(gvContainer[:12], uuid.New()) // a short id must not match by prefix
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer[:12], "/bin/sh"))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/sh"))
	time.Sleep(50 * time.Millisecond)
	_ = conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for h.unmapped.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.events) != 0 || h.unmapped.Load() != 2 {
		t.Errorf("rows %s, unmapped %d (want none and 2)", actionsOf(h.events), h.unmapped.Load())
	}
}

// partial: runsc's dropped count, from the message header, writes a partial row on the run; a close reports the
// last count even inside the rate limit.
func TestGvisorReceiver_PartialFromDroppedCount(t *testing.T) {
	h := newGvHarness(t)
	run := uuid.New()
	h.corr.set(gvContainer, run)
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 3, execOf(gvContainer, "/bin/sh"))
	evs := h.waitFor(t, "partial", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) == 1 })
	for _, ev := range evs {
		if ev.Action == groundtruth.ActionGvisorMonitorDrop {
			if cov, n := coverageOf(t, ev); cov != groundtruth.GvisorCoveragePartial || n != 3 || *ev.RunID != run || ev.Outcome != "failure" {
				t.Errorf("partial row %+v (coverage %s, dropped %d)", ev, cov, n)
			}
		}
	}
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 9, execOf(gvContainer, "/bin/sh"))
	time.Sleep(30 * time.Millisecond)
	_ = conn.Close()
	evs = h.waitFor(t, "the final partial", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) == 2 })
	last := evs[len(evs)-1]
	if _, n := coverageOf(t, last); n != 9 {
		t.Errorf("final partial carries %d, want 9", n)
	}
}

// The poll reads the same counter from runsc trace list when configured.
func TestGvisorReceiver_PartialFromRunscPoll(t *testing.T) {
	h := newGvHarness(t)
	h.r.dropped = func(context.Context, string) (uint64, bool) { return 4, true }
	run := uuid.New()
	h.corr.set(gvContainer, run)
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	evs := h.waitFor(t, "polled partial", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) == 1 })
	if _, n := coverageOf(t, evs[len(evs)-1]); n != 4 {
		t.Errorf("polled partial carries %d, want 4", n)
	}
}

// lost: the connection closed while Docker says the container is still running; a container that exited with its
// sandbox gets no lost row.
func TestGvisorReceiver_LostOnlyWhileRunning(t *testing.T) {
	for name, running := range map[string]bool{"still running": true, "exited": false} {
		t.Run(name, func(t *testing.T) {
			h := newGvHarness(t)
			h.running.Store(running)
			run := uuid.New()
			h.corr.set(gvContainer, run)
			conn := h.dial(t)
			send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
			h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
			_ = conn.Close()
			if running {
				evs := h.waitFor(t, "lost", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDisconnect) == 1 })
				if cov, _ := coverageOf(t, evs[len(evs)-1]); cov != groundtruth.GvisorCoverageLost {
					t.Errorf("coverage %q", cov)
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
			h.mu.Lock()
			defer h.mu.Unlock()
			if count(h.events, groundtruth.ActionGvisorMonitorDisconnect) != 0 {
				t.Errorf("lost written for an exited container: %s", actionsOf(h.events))
			}
		})
	}
}

// A sink below the handshake version is refused and writes nothing.
func TestGvisorReceiver_RefusesOldHandshake(t *testing.T) {
	h := newGvHarness(t)
	conn, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.socket, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	hs, _ := proto.Marshal(&pb.Handshake{Version: 0})
	_, _ = conn.Write(hs)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := conn.Read(make([]byte, 64)); err == nil && n > 0 {
		t.Fatalf("a version-0 sink got a reply of %d bytes", n)
	}
}

// The socket is the owner's only, a leftover socket is replaced, and any other file at the path is refused.
func TestListenGvisor_SocketOnly(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "s.sock")
	ln, err := listenGvisor(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v (%v), want 0600", fi.Mode().Perm(), err)
	}
	_ = ln.Close()
	_ = os.WriteFile(sock, nil, 0o600) // a closed unix listener removes its socket; leave a plain file instead
	if _, err := listenGvisor(sock); err == nil {
		t.Error("a plain file at the socket path was replaced")
	}
}

func TestParseTraceListDropped(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want uint64
		ok   bool
	}{
		"one sink":  {"SESSIONS (1)\n\"Default\"\n\tSink: \"remote\", dropped: 12\n", 12, true},
		"no sink":   {"SESSIONS (0)\n", 0, false},
		"two sinks": {"SESSIONS (1)\n\"Default\"\n\tSink: \"remote\", dropped: 1\n\tSink: \"remote\", dropped: 2\n", 3, true},
		"null sink": {"SESSIONS (1)\n\"Default\"\n\tSink: \"null\", dropped: 5\n", 0, false},
		"garbage":   {"\tSink: \"remote\", dropped: 99999999999999999999999\n", 0, false},
	} {
		if got, ok := parseTraceListDropped([]byte(tc.out)); got != tc.want || ok != tc.ok {
			t.Errorf("%s: %d, %v; want %d, %v", name, got, ok, tc.want, tc.ok)
		}
	}
}

// A receiver that stops writes lost for each connection it holds, once: runsc's sink never reconnects to the next
// receiver. A connection already decided (closed with its container exited) is not written again, and a stopped
// receiver binds no new connection.
func TestGvisorReceiver_LostAtShutdown(t *testing.T) {
	h := newGvHarness(t)
	open, done := uuid.New(), uuid.New()
	h.corr.set(gvContainer, open)
	h.corr.set(gvOther, done)
	a := h.dial(t)
	send(t, a, pb.MessageType_MESSAGE_CONTAINER_START, 3, startOf(gvContainer))
	b := h.dial(t)
	send(t, b, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvOther))
	h.waitFor(t, "two lives", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 2 })
	_ = b.Close() // exited: h.running is false, so no lost and the connection is let go
	h.waitFor(t, "b let go", func([]types.AuditEvent) bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		_, held := h.r.live[gvOther]
		return !held
	})

	h.r.shutdown()
	h.r.shutdown()
	h.mu.Lock()
	var lost []types.AuditEvent
	for _, ev := range h.events {
		if ev.Action == groundtruth.ActionGvisorMonitorDisconnect {
			lost = append(lost, ev)
		}
	}
	h.mu.Unlock()
	if len(lost) != 1 || lost[0].RunID == nil || *lost[0].RunID != open {
		t.Fatalf("lost rows %d (%v), want one on the open connection's run", len(lost), lost)
	}
	var d struct {
		Coverage     string `json:"coverage"`
		DroppedTotal uint64 `json:"dropped_total"`
	}
	if err := json.Unmarshal(lost[0].Data, &d); err != nil || d.Coverage != groundtruth.GvisorCoverageLost || d.DroppedTotal != 3 {
		t.Errorf("lost data %s (%v), want coverage lost, dropped_total 3", lost[0].Data, err)
	}

	h.corr.set(gvOther, uuid.New())
	c := h.dial(t)
	send(t, c, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvOther))
	time.Sleep(50 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.events, groundtruth.ActionGvisorMonitorConnect); n != 2 {
		t.Errorf("a stopped receiver wrote live: %d live rows", n)
	}
}

// At start, lost goes to each running runsc-trace container of a run that started before the receiver listened and
// holds no connection to it, and to nothing else.
func TestGvisorReceiver_StartupSweep(t *testing.T) {
	listened := time.Now()
	before, after := listened.Add(-time.Minute), listened.Add(time.Second)
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	runs := map[string]uuid.UUID{}
	corr := &gvCorr{known: map[string]uuid.UUID{}}
	for _, c := range "cdefg" {
		runs[id(byte(c))] = uuid.New()
		corr.set(id(byte(c)), runs[id(byte(c))])
	}
	var mu sync.Mutex
	var got []types.AuditEvent
	r := &gvisorReceiver{corr: corr, emit: func(ev types.AuditEvent) bool { mu.Lock(); got = append(got, ev); mu.Unlock(); return true },
		traced: func(context.Context) ([]tracedContainer, error) {
			return []tracedContainer{
				{ID: id('c'), Runtime: "runsc-trace", Running: true, StartedAt: before}, // lost
				{ID: id('d'), Runtime: "runsc", Running: true, StartedAt: before},       // not traced
				{ID: id('e'), Runtime: "runsc-trace", Running: true, StartedAt: after},  // reached this receiver
				{ID: id('f'), Runtime: "runsc-trace", Running: true, StartedAt: before}, // holds a connection
				{ID: id('g'), Runtime: "runsc-trace", Running: false, StartedAt: before},
				{ID: id('h'), Runtime: "runsc-trace", Running: true, StartedAt: before}, // no run
			}, nil
		}}
	if ok, _, _ := r.register(&gvisorLive{run: runs[id('f')], container: id('f')}, 0); !ok {
		t.Fatal("register refused")
	}
	r.sweep(context.Background(), listened)
	if len(got) != 1 || got[0].Action != groundtruth.ActionGvisorMonitorDisconnect || got[0].RunID == nil || *got[0].RunID != runs[id('c')] {
		t.Fatalf("sweep wrote %s, want one lost on c's run", actionsOf(got))
	}
}

func TestParseTracedInspect(t *testing.T) {
	out := gvContainer + " runsc-trace true 2026-12-03T10:00:00.123456789Z\n" +
		"short runsc true 2026-12-03T10:00:00Z\n" +
		gvOther + " runc false 0001-01-01T00:00:00Z\n" +
		gvOther + " runc true not-a-time\n"
	cs := parseTracedInspect([]byte(out))
	if len(cs) != 2 || cs[0].ID != gvContainer || cs[0].Runtime != "runsc-trace" || !cs[0].Running || cs[0].StartedAt.Year() != 2026 ||
		cs[1].ID != gvOther || cs[1].Running {
		t.Fatalf("parsed %+v", cs)
	}
}

// The socket path is taken as given, never resolved against the working directory.
func TestListenGvisor_AbsoluteCleanPathOnly(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"rel.sock", dir + "/x/../s.sock", dir + "//s.sock"} {
		if ln, err := listenGvisor(p); err == nil {
			_ = ln.Close()
			t.Errorf("%q was accepted", p)
		}
	}
}

// The sweep retries a failed list (Docker not up yet) until one succeeds, then writes its lost.
func TestGvisorReceiver_StartupSweepRetriesList(t *testing.T) {
	listened := time.Now()
	run := uuid.New()
	corr := &gvCorr{known: map[string]uuid.UUID{gvContainer: run}}
	var calls atomic.Int32
	var mu sync.Mutex
	var got []types.AuditEvent
	r := &gvisorReceiver{corr: corr, tick: time.Millisecond,
		emit: func(ev types.AuditEvent) bool { mu.Lock(); got = append(got, ev); mu.Unlock(); return true },
		traced: func(context.Context) ([]tracedContainer, error) {
			if calls.Add(1) < 3 {
				return nil, os.ErrNotExist
			}
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: listened.Add(-time.Minute)}}, nil
		}}
	r.sweep(context.Background(), listened)
	if calls.Load() != 3 || len(got) != 1 || got[0].Action != groundtruth.ActionGvisorMonitorDisconnect {
		t.Fatalf("calls %d, rows %s; want 3 calls and one lost", calls.Load(), actionsOf(got))
	}
}

// An inspect that exits non-zero because a container is gone ("No such object") keeps the lines it printed and
// succeeds. A failure that is not that (a daemon that cannot be reached, an empty stderr, a failure to start docker)
// is an error, returned with the lines that were printed.
func TestInspectedTraced_GoneVersusFailed(t *testing.T) {
	exit := func(stderr string) error {
		_, err := exec.Command("sh", "-c", "echo '"+stderr+"' >&2; exit 1").Output()
		return err
	}
	out := []byte(gvContainer + " runsc-trace true 2026-12-03T10:00:00Z\n")
	cs, err := inspectedTraced(context.Background(), out, exit("Error: No such object: "+gvOther))
	if err != nil || len(cs) != 1 || cs[0].ID != gvContainer {
		t.Fatalf("gone: %+v, %v", cs, err)
	}
	for name, e := range map[string]error{
		"service failure": exit("Cannot connect to the Docker daemon at unix:///var/run/docker.sock"),
		"mixed":           exit("Error: No such object: x\nCannot connect to the Docker daemon"),
		"no message":      exit(""),
		"not an exit":     os.ErrNotExist,
	} {
		cs, err := inspectedTraced(context.Background(), out, e)
		if err == nil || len(cs) != 1 {
			t.Errorf("%s: %+v, %v; want the printed line kept and an error", name, cs, err)
		}
	}
	// Nothing printed and every container gone is an empty answer, not a failure.
	if cs, err := inspectedTraced(context.Background(), nil, exit("Error: No such object: x")); err != nil || len(cs) != 0 {
		t.Errorf("all gone: %+v, %v", cs, err)
	}
	// The state lookup after a close tells the same two apart.
	if running, failed := inspectedRunning(nil, exit("Error: No such object: x")); running || failed != nil {
		t.Errorf("gone: running %v, failed %v", running, failed)
	}
	if _, failed := inspectedRunning(nil, exit("Cannot connect to the Docker daemon")); failed == nil {
		t.Error("a service failure read as an answer")
	}
	if running, failed := inspectedRunning([]byte("true\n"), nil); !running || failed != nil {
		t.Errorf("running: %v, %v", running, failed)
	}
}

// A failed list that still returned containers keeps them (lost is written for the mapped one at once), and a
// container Docker has not yet mapped to a run is looked at again until it is; each is written once.
func TestGvisorReceiver_SweepKeepsPartialAndRetriesUnmapped(t *testing.T) {
	listened := time.Now()
	runA, runB := uuid.New(), uuid.New()
	corr := &gvCorr{known: map[string]uuid.UUID{gvContainer: runA}}
	var calls atomic.Int32
	var mu sync.Mutex
	var got []types.AuditEvent
	list := []tracedContainer{
		{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: listened.Add(-time.Minute)},
		{ID: gvOther, Runtime: "runsc-trace", Running: true, StartedAt: listened.Add(-time.Minute)},
	}
	r := &gvisorReceiver{corr: corr, tick: time.Millisecond,
		emit: func(ev types.AuditEvent) bool { mu.Lock(); got = append(got, ev); mu.Unlock(); return true },
		traced: func(context.Context) ([]tracedContainer, error) {
			switch calls.Add(1) {
			case 1:
				return list, os.ErrDeadlineExceeded // a partial list
			case 2:
				return list, nil // complete, but gvOther still maps to no run
			}
			corr.set(gvOther, runB)
			return list, nil
		}}
	r.sweep(context.Background(), listened)
	if calls.Load() != 3 {
		t.Errorf("list calls %d, want 3 (partial, unmapped, mapping appears)", calls.Load())
	}
	runs := map[uuid.UUID]int{}
	for _, ev := range got {
		if ev.Action == groundtruth.ActionGvisorMonitorDisconnect {
			runs[*ev.RunID]++
		}
	}
	if len(got) != 2 || runs[runA] != 1 || runs[runB] != 1 {
		t.Fatalf("rows %s, per run %v; want one lost on each run", actionsOf(got), runs)
	}
}

// A container that never maps does not hold the sweep forever: it gives up after its bound and writes nothing for it.
func TestGvisorReceiver_SweepGivesUpOnUnmapped(t *testing.T) {
	listened := time.Now()
	var calls atomic.Int32
	r := &gvisorReceiver{corr: &gvCorr{known: map[string]uuid.UUID{}}, tick: time.Millisecond, sweepMax: 4,
		emit: func(types.AuditEvent) bool { t.Error("a row for a container with no run"); return true },
		traced: func(context.Context) ([]tracedContainer, error) {
			calls.Add(1)
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: listened.Add(-time.Minute)}}, nil
		}}
	r.sweep(context.Background(), listened)
	if calls.Load() != 4 {
		t.Errorf("list calls %d, want 4", calls.Load())
	}
}

// partialOf finds the last partial row and its dropped and unattributed counts.
func partialOf(t *testing.T, evs []types.AuditEvent) (found bool, dropped, unattributed uint64) {
	t.Helper()
	for _, ev := range evs {
		if ev.Action != groundtruth.ActionGvisorMonitorDrop {
			continue
		}
		var d struct {
			Dropped      uint64 `json:"dropped_total"`
			Unattributed uint64 `json:"unattributed_total"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		found, dropped, unattributed = true, d.Dropped, d.Unattributed
	}
	return
}

// Points the receiver cannot write on the run (another container's id, none, an undecodable message) make the run's
// coverage partial with their count: a bound connection that lost points never reads as fully covered.
func TestGvisorReceiver_UnattributedPointsMakeCoveragePartial(t *testing.T) {
	h := newGvHarness(t)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/forged"))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf("", "/bin/anonymous"))
	if _, err := conn.Write([]byte{1, 2, 3}); err != nil { // shorter than a header
		t.Fatal(err)
	}
	h.waitFor(t, "the connection took the points", func([]types.AuditEvent) bool { return h.unmapped.Load() == 3 })
	_ = conn.Close()
	h.running.Store(true)
	evs := h.waitFor(t, "partial counting all three", func(evs []types.AuditEvent) bool {
		ok, _, n := partialOf(t, evs)
		return ok && n == 3
	})
	if count(evs, groundtruth.ActionProcessExec) != 0 {
		t.Errorf("a forged point was written: %s", actionsOf(evs))
	}
}

// A point lost before the run is mapped (first event before the map) is carried onto the run's partial row once it
// binds, and the points held until then are written after live.
func TestGvisorReceiver_EarlyLossReachesTheRun(t *testing.T) {
	h := newGvHarness(t)
	run := uuid.New()
	conn := h.dial(t)
	if _, err := conn.Write([]byte{9}); err != nil {
		t.Fatal(err)
	}
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/early"))
	h.waitFor(t, "the loss counted", func([]types.AuditEvent) bool { return h.unmapped.Load() == 1 })
	h.mu.Lock()
	if len(h.events) != 0 {
		t.Errorf("rows before the map: %s", actionsOf(h.events))
	}
	h.mu.Unlock()
	h.corr.set(gvContainer, run)
	evs := h.waitFor(t, "live, the early exec and the partial", func(evs []types.AuditEvent) bool {
		ok, _, n := partialOf(t, evs)
		return ok && n == 1 && count(evs, groundtruth.ActionProcessExec) == 1
	})
	if evs[0].Action != groundtruth.ActionGvisorMonitorConnect {
		t.Errorf("first row %s, want live", evs[0].Action)
	}
}

// Two sandboxes' streams stay apart: each binds to its own container, an event goes only on its own run, and a
// second stream that names a container the first holds is refused for good, never written, and marks the held run
// partial. It stays refused after the first closes.
func TestGvisorReceiver_TwoSandboxesAndAClaimedContainer(t *testing.T) {
	h := newGvHarness(t)
	runA, runB := uuid.New(), uuid.New()
	h.corr.set(gvContainer, runA)
	h.corr.set(gvOther, runB)
	a, b := h.dial(t), h.dial(t)
	send(t, a, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, b, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvOther))
	h.waitFor(t, "two lives", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 2 })
	send(t, a, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/a"))
	send(t, b, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/b"))
	evs := h.waitFor(t, "both execs", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionProcessExec) == 2 })
	claims := map[string]int{}
	for _, ev := range evs {
		if ev.Action != groundtruth.ActionProcessExec {
			continue
		}
		claims[claimedOf(t, ev)]++
		if ev.RunID != nil || ev.Target != "" {
			t.Errorf("exec: run %v, target %q; want an operator-level row", ev.RunID, ev.Target)
		}
	}

	if claims[gvContainer] != 1 || claims[gvOther] != 1 {
		t.Errorf("claimed containers %v, want each once", claims)
	}
	liar := h.dial(t) // claims container A, which a holds
	send(t, liar, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, liar, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/liar"))
	h.waitFor(t, "the held run marked partial", func(evs []types.AuditEvent) bool {
		ok, _, n := partialOf(t, evs)
		return ok && n >= 1
	})
	_ = a.Close()
	h.running.Store(false) // a's container exited with its sink: it is let go
	h.waitFor(t, "a let go", func([]types.AuditEvent) bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		return h.r.live[gvContainer] == nil
	})
	send(t, liar, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/liar2"))
	time.Sleep(100 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.events, groundtruth.ActionGvisorMonitorConnect); n != 2 {
		t.Errorf("live rows %d, want 2: the refused stream became live", n)
	}
	if n := count(h.events, groundtruth.ActionProcessExec); n != 2 {
		t.Errorf("exec rows %d, want 2: a refused stream's point was written", n)
	}
}

// No stream event is ever a row of a run: every exec, connect and file write is operator-level with the claimed
// container id, and every coverage row of a stream (live, partial, lost) says binding claimed. A sweep row, which has
// no stream, says docker.
func TestGvisorReceiver_StreamEventsAreOperatorLevelAndCoverageIsClaimed(t *testing.T) {
	h := newGvHarness(t)
	h.running.Store(true)
	run := uuid.New()
	h.corr.set(gvContainer, run)
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 2, startOf(gvContainer))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 2, execOf(gvContainer, "/bin/sh"))
	h.waitFor(t, "live, partial and the exec", func(evs []types.AuditEvent) bool {
		return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 && count(evs, groundtruth.ActionGvisorMonitorDrop) == 1 &&
			count(evs, groundtruth.ActionProcessExec) == 1
	})
	_ = conn.Close()
	evs := h.waitFor(t, "lost", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDisconnect) == 1 })
	for _, ev := range evs {
		switch ev.Action {
		case groundtruth.ActionProcessExec, groundtruth.ActionNetworkConnect, groundtruth.ActionFileWrite:
			if ev.RunID != nil || claimedOf(t, ev) != gvContainer {
				t.Errorf("%s: run %v, claimed %q", ev.Action, ev.RunID, claimedOf(t, ev))
			}
		default:
			if ev.RunID == nil || *ev.RunID != run || bindingOf(t, ev) != groundtruth.GvisorBindingClaimed {
				t.Errorf("%s: run %v, binding %q; want the run and binding claimed", ev.Action, ev.RunID, bindingOf(t, ev))
			}
		}
	}
	// The sweep's lost has no stream behind it.
	listened := time.Now()
	var got []types.AuditEvent
	r := &gvisorReceiver{corr: h.corr, tick: time.Millisecond, emit: func(ev types.AuditEvent) bool { got = append(got, ev); return true },
		traced: func(context.Context) ([]tracedContainer, error) {
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: listened.Add(-time.Minute)}}, nil
		}}
	r.sweep(context.Background(), listened)
	if len(got) != 1 || bindingOf(t, got[0]) != groundtruth.GvisorBindingDocker {
		t.Errorf("sweep rows %s, binding %q", actionsOf(got), bindingOf(t, got[len(got)-1]))
	}
}

// A coverage or point row the sink's buffer refused is not marked as written. A point that is refused counts against
// the run's coverage, and the partial row that says so is written again until the sink takes it, with every count.
func TestGvisorReceiver_FullSinkLeavesPartialToBeRewritten(t *testing.T) {
	h := newGvHarness(t)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })

	h.full.Store(true)
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 3, execOf(gvContainer, "/bin/sh")) // the point and the partial are both refused
	h.waitFor(t, "the connection took the point", func([]types.AuditEvent) bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		l := h.r.live[gvContainer]
		return l != nil && l.unattributed.Load() == 1 && l.dropped.Load() == 3
	})
	h.mu.Lock()
	if found, _, _ := partialOf(t, h.events); found || count(h.events, groundtruth.ActionProcessExec) != 0 {
		t.Errorf("a refused row was recorded: %s", actionsOf(h.events))
	}
	h.mu.Unlock()

	h.full.Store(false)
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 3, execOf(gvContainer, "/bin/sh"))
	evs := h.waitFor(t, "the partial, written once the sink takes rows", func(evs []types.AuditEvent) bool {
		ok, _, _ := partialOf(t, evs)
		return ok
	})
	if _, dropped, unattr := partialOf(t, evs); dropped != 3 || unattr != 1 {
		t.Errorf("partial carries dropped %d, unattributed %d; want 3 and 1", dropped, unattr)
	}
}

// A lost row the sink's buffer refused is written again, a grace later, with the connection's counts, and only once.
func TestGvisorReceiver_FullSinkLostRowIsRetried(t *testing.T) {
	h := newGvHarness(t)
	h.r.grace = 10 * time.Millisecond
	h.running.Store(true)
	h.refuse(groundtruth.ActionGvisorMonitorDisconnect, 2)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/forged")) // one unattributed point
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	h.waitFor(t, "partial", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) == 1 })
	_ = conn.Close()
	evs := h.waitFor(t, "lost after two refusals", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDisconnect) == 1 })
	last := evs[len(evs)-1]
	if cov, _ := coverageOf(t, last); cov != groundtruth.GvisorCoverageLost {
		t.Errorf("coverage %q, want lost", cov)
	}
	if n := unattributedOf(t, last); n != 1 {
		t.Errorf("lost row carries unattributed_total %d, want 1", n)
	}
	h.settle(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.events, groundtruth.ActionGvisorMonitorDisconnect); n != 1 {
		t.Errorf("%d lost rows, want 1", n)
	}
}

// settle waits until the receiver holds no connection (every handler that was closing has finished).
func (h *gvHarness) settle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.r.mu.Lock()
		n := len(h.r.live)
		h.r.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the receiver still holds %d connection(s)", n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func unattributedOf(t *testing.T, ev types.AuditEvent) uint64 {
	t.Helper()
	var d struct {
		Unattributed uint64 `json:"unattributed_total"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Unattributed
}

// A lost row that never gets queued leaves the connection registered and owed, so the receiver's shutdown writes it.
func TestGvisorReceiver_FullSinkLostRowLeftToShutdown(t *testing.T) {
	h := newGvHarness(t)
	h.r.grace = 10 * time.Millisecond
	h.running.Store(true)
	h.refuse(groundtruth.ActionGvisorMonitorDisconnect, gvisorLostAttempts)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	_ = conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for h.refusing(groundtruth.ActionGvisorMonitorDisconnect) > 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	h.r.mu.Lock()
	held := len(h.r.live)
	h.r.mu.Unlock()
	h.mu.Lock()
	n := count(h.events, groundtruth.ActionGvisorMonitorDisconnect)
	h.mu.Unlock()
	if n != 0 || held != 1 || h.refusing(groundtruth.ActionGvisorMonitorDisconnect) != 0 {
		t.Fatalf("after %d attempts: %d lost rows, %d connections held, %d refusals left; want none written, one held, every attempt made",
			gvisorLostAttempts, n, held, h.refusing(groundtruth.ActionGvisorMonitorDisconnect))
	}
	h.r.shutdown()
	h.waitFor(t, "lost written at shutdown", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDisconnect) == 1 })
}

// A packet handler still accounting for a point it read when the receiver stops is counted in the lost row: shutdown
// waits for the step in flight before it takes the totals, instead of publishing totals one point short.
func TestGvisorReceiver_ShutdownCountsAPointBeingAccountedFor(t *testing.T) {
	h := newGvHarness(t)
	h.corr.set(gvContainer, uuid.New())
	var gate atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	emit := h.r.emit
	h.r.emit = func(ev types.AuditEvent) bool {
		if gate.Load() && !strings.HasPrefix(ev.Action, "kernel.gvisor_monitor.") {
			once.Do(func() { close(entered) })
			<-release
			return false // the sink's buffer is full: the point is counted as one the run did not get
		}
		return emit(ev)
	}
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	gate.Store(true)
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/ls"))
	awaitGv(t, entered, "the handler never reached the point's emit")
	assertInAccountingStep(t, h.r, "the point's forwarding")
	stopped := make(chan struct{})
	go func() { h.r.shutdown(); close(stopped) }()
	released.Do(func() { close(release) })
	awaitGv(t, stopped, "shutdown never returned")
	evs := h.waitFor(t, "lost", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDisconnect) == 1 })
	if n := unattributedOf(t, evs[len(evs)-1]); n != 1 {
		t.Errorf("lost row carries unattributed_total %d, want 1: the point the handler was accounting for", n)
	}
}

// awaitGv waits for ch to close; what names the step that never came.
func awaitGv(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// assertInAccountingStep fails unless a handler holds r's accounting lock, as a step admitted before a stop does:
// shutdown cannot take the totals until what is named has been counted.
func assertInAccountingStep(t *testing.T, r *gvisorReceiver, what string) {
	t.Helper()
	if r.acct.TryLock() {
		r.acct.Unlock()
		t.Fatalf("%s runs outside an accounting step: a stop now would take the totals before it is counted", what)
	}
}

// waitGv polls cond until it holds or a deadline passes.
func waitGv(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// corrFunc is a correlator answered by a function.
type corrFunc func(id string) (uuid.UUID, bool)

func (f corrFunc) RunForContainer(id string) (uuid.UUID, bool) { return f(id) }

// An idle tick that binds a connection registers it, writes live and forwards the points it held in one accounting
// step: a stop between the registration and the forwarding waits for it, so the lost row counts the held point the
// full sink refused.
func TestGvisorReceiver_IdleBindForwardsHeldPointsInOneAccountingStep(t *testing.T) {
	h := newGvHarness(t)
	run := uuid.New()
	var lookups atomic.Int32
	h.r.corr = corrFunc(func(string) (uuid.UUID, bool) {
		if lookups.Add(1) == 1 {
			return uuid.Nil, false // the message's own lookup: Docker has not announced the container, so the point is held
		}
		return run, true // the idle tick's
	})
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	emit := h.r.emit
	h.r.emit = func(ev types.AuditEvent) bool {
		if !strings.HasPrefix(ev.Action, "kernel.gvisor_monitor.") { // the one held point, forwarded by the bind
			close(entered)
			<-release
			return false // the sink's buffer is full: the run did not get the point
		}
		return emit(ev)
	}
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/ls"))
	awaitGv(t, entered, "the idle bind never forwarded the held point")
	if n := lookups.Load(); n != 2 {
		t.Fatalf("run lookups = %d, want 2: the message's, then the idle tick's that bound", n)
	}
	assertInAccountingStep(t, h.r, "the idle bind's forwarding of its held points")
	stopped := make(chan struct{})
	go func() { h.r.shutdown(); close(stopped) }()
	once.Do(func() { close(release) })
	awaitGv(t, stopped, "shutdown never returned")
	evs := h.waitFor(t, "live, then lost", func(evs []types.AuditEvent) bool {
		return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 && count(evs, groundtruth.ActionGvisorMonitorDisconnect) == 1
	})
	if n := unattributedOf(t, evs[len(evs)-1]); n != 1 {
		t.Errorf("lost row carries unattributed_total %d, want 1: the held point the sink refused", n)
	}
}

// A packet that reaches the accounting boundary while shutdown is writing the lost row changes no total of the
// connection it holds: admission closed with the stop, so the row's totals stay final, and the packet is counted only
// in dropped_unmapped.
func TestGvisorReceiver_WorkReachingTheBoundaryDuringShutdownChangesNoTotal(t *testing.T) {
	h := newGvHarness(t)
	h.corr.set(gvContainer, uuid.New())
	var gate atomic.Bool
	writing, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	emit := h.r.emit
	h.r.emit = func(ev types.AuditEvent) bool {
		if gate.Load() && ev.Action == groundtruth.ActionGvisorMonitorDisconnect { // the one lost row
			close(writing)
			<-release
		}
		return emit(ev)
	}
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	h.r.mu.Lock()
	held := h.r.live[gvContainer]
	h.r.mu.Unlock()
	gate.Store(true)
	stopped := make(chan struct{})
	go func() { h.r.shutdown(); close(stopped) }()
	awaitGv(t, writing, "shutdown never wrote the lost row")
	if _, err := conn.Write(make([]byte, gvisorMaxMessage+16)); err != nil { // read as an oversize packet: one lost point
		t.Fatal(err)
	}
	waitGv(t, "the packet read during shutdown was never counted", func() bool { return h.unmapped.Load() == 1 })
	if n := held.unattributed.Load(); n != 0 {
		t.Errorf("the stopped connection's unattributed total rose to %d after the stop, want 0: work admitted after the lost row's totals were taken", n)
	}
	once.Do(func() { close(release) })
	awaitGv(t, stopped, "shutdown never returned")
	// The handler reads one packet at a time, so once the second is counted the first's accounting has ended too.
	if _, err := conn.Write(make([]byte, gvisorMaxMessage+16)); err != nil {
		t.Fatal(err)
	}
	waitGv(t, "the packet read after shutdown was never counted", func() bool { return h.unmapped.Load() == 2 })
	if n := held.unattributed.Load(); n != 0 {
		t.Errorf("the stopped connection's unattributed total is %d after two packets read past the stop, want 0", n)
	}
	evs := h.waitFor(t, "lost", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDisconnect) == 1 })
	if n := unattributedOf(t, evs[len(evs)-1]); n != 0 {
		t.Errorf("lost row carries unattributed_total %d, want 0", n)
	}
}

// A run lookup that waits on Docker (the correlator's on-miss refresh may take dockerRefreshTimeout) runs outside the
// accounting step, so a stop does not wait for it; the message it was for, accounted after the stop, binds nothing
// and is counted only in dropped_unmapped.
func TestGvisorReceiver_SlowRunLookupDoesNotDelayShutdown(t *testing.T) {
	h := newGvHarness(t)
	looking, release := make(chan struct{}), make(chan struct{})
	var asked, released sync.Once
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	h.r.corr = corrFunc(func(string) (uuid.UUID, bool) {
		asked.Do(func() { close(looking) })
		<-release
		return uuid.New(), true
	})
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/ls"))
	awaitGv(t, looking, "the message's run lookup never started")
	stopped := make(chan struct{})
	go func() { h.r.shutdown(); close(stopped) }()
	awaitGv(t, stopped, "shutdown waited for a run lookup in flight")
	released.Do(func() { close(release) })
	waitGv(t, "the message looked up during shutdown was never counted", func() bool { return h.unmapped.Load() == 1 })
	h.mu.Lock()
	evs := append([]types.AuditEvent(nil), h.events...)
	h.mu.Unlock()
	if got := actionsOf(evs); got != "" {
		t.Errorf("rows %s after the stop, want none: a connection that looked its run up across a stop does not bind", got)
	}
}

// Shutdown writes a lost row the sink refuses again, a tick apart, and does not lose it to the first refusal.
func TestGvisorReceiver_ShutdownRetriesARefusedLost(t *testing.T) {
	h := newGvHarness(t)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	h.refuse(groundtruth.ActionGvisorMonitorDisconnect, gvisorLostAttempts-1)
	h.r.shutdown()
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.events, groundtruth.ActionGvisorMonitorDisconnect); n != 1 {
		t.Errorf("%d lost rows after shutdown with %d refusals, want 1", n, gvisorLostAttempts-1)
	}
}

// A live row the sink refused is written again on the connection's next tick, and lost never precedes it.
func TestGvisorReceiver_FullSinkLiveRowIsRetried(t *testing.T) {
	h := newGvHarness(t)
	h.refuse(groundtruth.ActionGvisorMonitorConnect, 2)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live after two refusals", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	h.mu.Lock()
	defer h.mu.Unlock()
	if left := h.refusals[groundtruth.ActionGvisorMonitorConnect]; left != 0 {
		t.Errorf("%d refusals left, want both consumed before the row was queued", left)
	}
}

// The final partial row, which a clean close leaves no next message or tick to write, is written again while the
// sink refuses it, and an exited container still gets it: a run that lost a point never reads as fully covered.
func TestGvisorReceiver_FullSinkFinalPartialIsRetried(t *testing.T) {
	h := newGvHarness(t)
	h.r.grace = 5 * time.Millisecond
	h.r.tick = time.Minute // no idle tick writes the partial: only the stream and the close do
	h.running.Store(false) // the container exited with its sink
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	h.refuse(groundtruth.ActionGvisorMonitorDrop, 3) // the in-stream attempt and two of the close's
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/forged"))
	h.waitFor(t, "the in-stream partial refused", func([]types.AuditEvent) bool { return h.refusing(groundtruth.ActionGvisorMonitorDrop) == 2 })
	_ = conn.Close()
	evs := h.waitFor(t, "the partial, after the refusals", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) == 1 })
	if n := unattributedOf(t, evs[len(evs)-1]); n != 1 {
		t.Errorf("final partial carries unattributed_total %d, want 1", n)
	}
	h.settle(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.events, groundtruth.ActionGvisorMonitorDisconnect); n != 0 {
		t.Errorf("lost written for an exited container: %s", actionsOf(h.events))
	}
}

// A container's sink closes and a new connection naming the same container binds while the old handler's Docker
// inspection is still outstanding: the old connection's lost is not written after the new one's live, so the
// container's last coverage row is live. The inspection is held until the new stream is registered, and the old
// handler is awaited to the end.
func TestGvisorReceiver_RestartDuringInspectionWritesNoLost(t *testing.T) {
	h := newGvHarness(t)
	inspecting, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.r.running = func(context.Context, string) bool {
		first := false
		once.Do(func() { first = true })
		if first {
			close(inspecting)
			<-release
		}
		return true
	}
	h.corr.set(gvContainer, uuid.New())
	old := h.dial(t)
	send(t, old, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	h.r.mu.Lock()
	oldLive := h.r.live[gvContainer]
	h.r.mu.Unlock()
	_ = old.Close()
	select {
	case <-inspecting: // the old handler is closing and asking Docker
	case <-time.After(5 * time.Second):
		t.Fatal("the old connection never reached its Docker inspection")
	}
	if !oldLive.closing.Load() {
		t.Fatal("the old connection is not marked closing while it inspects")
	}
	fresh := h.dial(t)
	send(t, fresh, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "the new stream's live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 2 })
	close(release)
	_ = fresh.Close() // the new stream's own close writes the one lost row; both handlers are then awaited
	finished := make(chan struct{})
	go func() { h.r.handlers.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("a connection handler never finished")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if got := actionsOf(h.events); got != strings.Join([]string{
		groundtruth.ActionGvisorMonitorConnect, groundtruth.ActionGvisorMonitorConnect, groundtruth.ActionGvisorMonitorDisconnect}, ",") {
		t.Errorf("rows %s, want the old stream's live, the new stream's live, then one lost (the new stream's own)", got)
	}
}

// The startup sweep keeps a lost row the sink refused owed: it is not counted or decided, and the next attempt writes it.
func TestGvisorReceiver_SweepRetriesARefusedLost(t *testing.T) {
	corr := &gvCorr{known: map[string]uuid.UUID{gvContainer: uuid.New()}}
	var mu sync.Mutex
	var got []types.AuditEvent
	refuse := 2
	r := &gvisorReceiver{corr: corr, tick: time.Millisecond,
		emit: func(ev types.AuditEvent) bool {
			mu.Lock()
			defer mu.Unlock()
			if refuse > 0 {
				refuse--
				return false
			}
			got = append(got, ev)
			return true
		},
		traced: func(context.Context) ([]tracedContainer, error) {
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: time.Now().Add(-time.Hour)}}, nil
		}}
	r.sweep(context.Background(), time.Now())
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].Action != groundtruth.ActionGvisorMonitorDisconnect || refuse != 0 {
		t.Fatalf("sweep wrote %s with %d refusals left, want one lost after both refusals", actionsOf(got), refuse)
	}
}

// awaitHandlers waits until every connection handler the receiver started has returned.
func (h *gvHarness) awaitHandlers(t *testing.T) {
	t.Helper()
	finished := make(chan struct{})
	go func() { h.r.handlers.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("a connection handler never finished")
	}
}

// holdFirstInspection makes the first Docker inspection block until release is closed (or the receiver stops),
// signalling inspecting once it is under way, and answers running afterwards.
func (h *gvHarness) holdFirstInspection() (inspecting, release chan struct{}) {
	inspecting, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.r.running = func(ctx context.Context, _ string) bool {
		first := false
		once.Do(func() { first = true })
		if first {
			close(inspecting)
			select {
			case <-release:
			case <-ctx.Done():
				return false // as dockerRunning does when its backoff is canceled
			}
		}
		return true
	}
	return inspecting, release
}

// A live row the sink refused is written again by the next message of an active stream, not only on a read timeout
// or at close, and no partial is written before it: the run's rows read live, then partial.
func TestGvisorReceiver_LiveRetriedByTrafficAndBeforeAnyPartial(t *testing.T) {
	h := newGvHarness(t)
	h.r.tick = time.Minute // no idle tick: only the stream's own messages retry
	h.refuse(groundtruth.ActionGvisorMonitorConnect, 4)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer)) // the bind and its message: three refused attempts
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/forged"))
	h.waitFor(t, "the live row refused a fourth time", func([]types.AuditEvent) bool {
		return h.refusing(groundtruth.ActionGvisorMonitorConnect) == 0
	})
	h.mu.Lock()
	if len(h.events) != 0 {
		t.Errorf("rows %s before live was queued", actionsOf(h.events))
	}
	h.mu.Unlock()
	send(t, conn, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvOther, "/bin/forged"))
	evs := h.waitFor(t, "live, then the partial", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) == 1 })
	if got := actionsOf(evs); got != groundtruth.ActionGvisorMonitorConnect+","+groundtruth.ActionGvisorMonitorDrop {
		t.Errorf("rows %s, want live then partial", got)
	}
	if n := unattributedOf(t, evs[len(evs)-1]); n != 2 {
		t.Errorf("partial carries unattributed_total %d, want 2", n)
	}
}

// syncBuffer is a log sink the handler goroutines and the test share.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A live row the sink keeps refusing is retried at close, a grace apart and a bounded number of times, even with no
// loss to report and an exited container: the run's missing live is named in the log, not dropped without a trace.
func TestGvisorReceiver_ExitedContainerWithRefusedLiveIsRetriedAndNamed(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	h := newGvHarness(t)
	h.r.grace = 5 * time.Millisecond
	h.r.tick = time.Minute
	h.running.Store(false)
	const refusals = 100
	h.refuse(groundtruth.ActionGvisorMonitorConnect, refusals)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "the bind's attempts", func([]types.AuditEvent) bool { return h.refusing(groundtruth.ActionGvisorMonitorConnect) < refusals })
	_ = conn.Close()
	h.settle(t)
	h.awaitHandlers(t)
	if left := h.refusing(groundtruth.ActionGvisorMonitorConnect); refusals-left < gvisorLostAttempts+1 {
		t.Errorf("only %d live attempts, want the bind's and %d at close", refusals-left, gvisorLostAttempts)
	}
	if out := logs.String(); !strings.Contains(out, "coverage row not queued") || !strings.Contains(out, "live_queued=false") {
		t.Errorf("no exhaustion diagnostic in the log:\n%s", out)
	}
}

// A stream that takes a container over from one whose final partial the sink refused carries that stream's totals on:
// the run's next partial after the new live reports them, rather than starting from zero.
func TestGvisorReceiver_TakeoverCarriesTheOldStreamsTotals(t *testing.T) {
	h := newGvHarness(t)
	h.r.tick = time.Minute
	inspecting, release := h.holdFirstInspection()
	h.refuse(groundtruth.ActionGvisorMonitorDrop, 1+gvisorLostAttempts) // the stream's own attempt and every one at close
	h.corr.set(gvContainer, uuid.New())
	old := h.dial(t)
	send(t, old, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, old, pb.MessageType_MESSAGE_SENTRY_EXEC, 3, execOf(gvOther, "/bin/forged")) // dropped 3, one unattributed point
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	_ = old.Close()
	select {
	case <-inspecting: // every refused attempt is behind it: the old stream's totals never reached a row
	case <-time.After(5 * time.Second):
		t.Fatal("the old connection never reached its Docker inspection")
	}
	if left := h.refusing(groundtruth.ActionGvisorMonitorDrop); left != 0 {
		t.Fatalf("%d partial refusals left, want the old stream to have used them all", left)
	}
	fresh := h.dial(t)
	send(t, fresh, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	evs := h.waitFor(t, "the new stream's live and its carried partial", func(evs []types.AuditEvent) bool {
		return count(evs, groundtruth.ActionGvisorMonitorConnect) == 2 && count(evs, groundtruth.ActionGvisorMonitorDrop) == 1
	})
	for _, ev := range evs {
		if ev.Action == groundtruth.ActionGvisorMonitorDrop {
			if _, dropped := coverageOf(t, ev); dropped != 3 || unattributedOf(t, ev) != 1 {
				t.Errorf("carried partial: dropped_total %d, unattributed_total %d; want 3 and 1", dropped, unattributedOf(t, ev))
			}
		}
	}
	close(release)
	_ = fresh.Close()
	h.awaitHandlers(t)
}

// A lost row the sink refused at the startup sweep is the run's loss as observed: it stays owed across Docker
// listings, and a container that is gone from the next listing still gets it.
func TestGvisorReceiver_SweepKeepsAnObservedLossAcrossListings(t *testing.T) {
	run := uuid.New()
	corr := &gvCorr{known: map[string]uuid.UUID{gvContainer: run}}
	var mu sync.Mutex
	var got []types.AuditEvent
	refuse, lists := 1, 0
	r := &gvisorReceiver{corr: corr, tick: time.Millisecond,
		emit: func(ev types.AuditEvent) bool {
			mu.Lock()
			defer mu.Unlock()
			if refuse > 0 {
				refuse--
				return false
			}
			got = append(got, ev)
			return true
		},
		traced: func(context.Context) ([]tracedContainer, error) {
			lists++
			if lists > 1 {
				return nil, nil // the container exited before the next listing
			}
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: time.Now().Add(-time.Hour)}}, nil
		}}
	r.sweep(context.Background(), time.Now())
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].Action != groundtruth.ActionGvisorMonitorDisconnect || got[0].RunID == nil || *got[0].RunID != run {
		t.Fatalf("sweep wrote %s after %d listings, want one lost on the run", actionsOf(got), lists)
	}
}

// An inspection canceled in flight is not an exit: the holder stays registered and shutdown writes its lost row.
func TestGvisorReceiver_CanceledInspectionLeavesTheHolderToShutdown(t *testing.T) {
	h := newGvHarness(t)
	inspecting, _ := h.holdFirstInspection()
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	h.waitFor(t, "live", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorConnect) == 1 })
	_ = conn.Close()
	select {
	case <-inspecting:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection never reached its Docker inspection")
	}
	h.cancel() // the receiver stops while the inspection is in flight
	h.awaitHandlers(t)
	h.r.shutdown()
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.events, groundtruth.ActionGvisorMonitorDisconnect); n != 1 {
		t.Errorf("%d lost rows after a canceled inspection and shutdown, want 1: %s", n, actionsOf(h.events))
	}
}

// Three streams of one container in turn, with runsc's own dropped count at 3, 0 and 0 (repeated header samples
// included): the run's total stays 3 on every partial and on the final lost, each takeover handing the old
// cumulative total over exactly once, and the unattributed point is carried once too.
func TestGvisorReceiver_ThreeStreamChainKeepsTheTotalOnce(t *testing.T) {
	h := newGvHarness(t)
	h.r.tick = time.Minute
	var calls atomic.Int32
	inspecting, release := make(chan int, 3), make(chan struct{})
	h.r.running = func(ctx context.Context, _ string) bool {
		i := int(calls.Add(1))
		inspecting <- i
		if i <= 2 { // the first two streams are still closing when the next one binds
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return true
	}
	h.corr.set(gvContainer, uuid.New())
	awaitInspection := func(want int) {
		t.Helper()
		select {
		case got := <-inspecting:
			if got != want {
				t.Fatalf("inspection %d, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("inspection %d never started", want)
		}
	}
	a := h.dial(t)
	send(t, a, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, a, pb.MessageType_MESSAGE_SENTRY_EXEC, 3, execOf(gvOther, "/bin/forged")) // dropped 3, one unattributed point
	h.waitFor(t, "the first stream's partial", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) == 1 })
	_ = a.Close()
	awaitInspection(1)
	b := h.dial(t)
	send(t, b, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, b, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/sh"))
	send(t, b, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/sh"))
	h.waitFor(t, "the second stream's live and carried partial", func(evs []types.AuditEvent) bool {
		return count(evs, groundtruth.ActionGvisorMonitorConnect) == 2 && count(evs, groundtruth.ActionGvisorMonitorDrop) == 2
	})
	_ = b.Close()
	awaitInspection(2)
	c := h.dial(t)
	send(t, c, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer))
	send(t, c, pb.MessageType_MESSAGE_SENTRY_EXEC, 0, execOf(gvContainer, "/bin/sh"))
	h.waitFor(t, "the third stream's live and carried partial", func(evs []types.AuditEvent) bool {
		return count(evs, groundtruth.ActionGvisorMonitorConnect) == 3 && count(evs, groundtruth.ActionGvisorMonitorDrop) == 3
	})
	close(release)
	_ = c.Close()
	awaitInspection(3)
	h.awaitHandlers(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.events, groundtruth.ActionGvisorMonitorDisconnect); n != 1 {
		t.Fatalf("%d lost rows, want the last stream's one: %s", n, actionsOf(h.events))
	}
	for _, ev := range h.events {
		if ev.Action == groundtruth.ActionGvisorMonitorDrop || ev.Action == groundtruth.ActionGvisorMonitorDisconnect {
			if _, dropped := coverageOf(t, ev); dropped != 3 || unattributedOf(t, ev) != 1 {
				t.Errorf("%s: dropped_total %d, unattributed_total %d; want 3 and 1", ev.Action, dropped, unattributedOf(t, ev))
			}
		}
	}
}

// A bound stream whose every read is a full-buffer (possibly cut short) packet still retries the live row and reports
// its growing unattributed count: those reads take the same coverage bookkeeping as any other message.
func TestGvisorReceiver_OversizePacketsOnlyStillReportCoverage(t *testing.T) {
	h := newGvHarness(t)
	h.r.tick = time.Minute // no idle tick
	h.refuse(groundtruth.ActionGvisorMonitorConnect, 4)
	h.corr.set(gvContainer, uuid.New())
	conn := h.dial(t)
	send(t, conn, pb.MessageType_MESSAGE_CONTAINER_START, 0, startOf(gvContainer)) // three refused attempts
	big := make([]byte, gvisorMaxMessage+16)
	for i := 0; i < 2; i++ { // from here on every read is an oversize packet
		if _, err := conn.Write(big); err != nil {
			t.Fatal(err)
		}
	}
	evs := h.waitFor(t, "live, then the partial", func(evs []types.AuditEvent) bool { return count(evs, groundtruth.ActionGvisorMonitorDrop) >= 1 })
	if got := actionsOf(evs); !strings.HasPrefix(got, groundtruth.ActionGvisorMonitorConnect+","+groundtruth.ActionGvisorMonitorDrop) {
		t.Errorf("rows %s, want live first, then a partial", got)
	}
	if n := unattributedOf(t, evs[len(evs)-1]); n != 2 {
		t.Errorf("partial carries unattributed_total %d, want 2", n)
	}
}

// A receiver that is stopping writes no partial for a connection whose live was never queued: shutdown writes its
// lost, and a partial with no live before it would misstate the run's rows.
func TestGvisorReceiver_StoppedReceiverWritesNoPartialWithoutLive(t *testing.T) {
	var rows []types.AuditEvent
	r := &gvisorReceiver{emit: func(ev types.AuditEvent) bool { rows = append(rows, ev); return true }, stopped: true}
	l := &gvisorLive{run: uuid.New(), container: gvContainer}
	l.unattributed.Store(1)
	r.live = map[string]*gvisorLive{gvContainer: l}
	c := &gvisorConn{r: r, bound: true, run: l.run, container: gvContainer, live: l}
	if !c.reportDrop(true) {
		t.Error("a discontinued live reads as still owed")
	}
	if len(rows) != 0 {
		t.Fatalf("rows %s written by a stopped receiver with no live queued", actionsOf(rows))
	}
}

// A startup sweep stopped while a lost row is still owed names each run and container in the log.
func TestGvisorReceiver_SweepStoppedWithOwedLossIsLogged(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	run := uuid.New()
	corr := &gvCorr{known: map[string]uuid.UUID{gvContainer: run}}
	// The deadline is the test's own, so a sweep that never emits fails here in seconds instead of waiting out tick.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The container is looked up and its lost row refused, so it is owed; the receiver then stops while the sweep
	// waits to look again. Stopping before the lookup would leave the container not looked up, with no run to name.
	r := &gvisorReceiver{corr: corr, tick: time.Hour,
		emit: func(types.AuditEvent) bool { cancel(); return false },
		traced: func(context.Context) ([]tracedContainer, error) {
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: time.Now().Add(-time.Hour)}}, nil
		}}
	r.sweep(ctx, time.Now())
	if err := ctx.Err(); err != context.Canceled {
		t.Fatalf("ctx.Err() = %v, want Canceled from emit, not the fixture's own deadline", err)
	}
	if out := logs.String(); !strings.Contains(out, run.String()) || !strings.Contains(out, gvContainer) || !strings.Contains(out, "stopped before its lost row") {
		t.Errorf("the owed loss is not in the log:\n%s", out)
	}
}

// A refused connection's unattributed points are charged to the holder under the lock that names it the holder, so a
// takeover that follows copies them: they are never added to a holder that has already been replaced.
func TestGvisorReceiver_RefusedClaimIsChargedToTheHolderUnderTheLock(t *testing.T) {
	r := &gvisorReceiver{}
	holder := &gvisorLive{run: uuid.New(), container: gvContainer}
	if ok, _, _ := r.register(holder, 0); !ok {
		t.Fatal("the first connection was refused")
	}
	if ok, _, held := r.register(&gvisorLive{run: uuid.New(), container: gvContainer}, 3); ok || held != holder {
		t.Fatalf("a second claim: ok %v, held %p, want it refused with the holder returned", ok, held)
	}
	if n := holder.unattributed.Load(); n != 3 {
		t.Fatalf("holder unattributed %d, want the refused claim's 3 charged by register", n)
	}
	holder.closing.Store(true)
	next := &gvisorLive{run: holder.run, container: gvContainer}
	if ok, _, _ := r.register(next, 5); !ok {
		t.Fatal("a closing holder was not taken over")
	}
	if n := next.unattributed.Load(); n != 3 {
		t.Errorf("the new holder carries %d, want the old holder's 3 and no charge of its own (taken over, not refused)", n)
	}
}

// Coverage rows go through the receiver's coverage path, events through emit.
func TestGvisorReceiver_CoverageRowsUseTheCoveragePath(t *testing.T) {
	var events, cover []types.AuditEvent
	r := &gvisorReceiver{
		emit:  func(ev types.AuditEvent) bool { events = append(events, ev); return true },
		cover: func(ev types.AuditEvent) bool { cover = append(cover, ev); return true },
	}
	l := &gvisorLive{run: uuid.New(), container: gvContainer}
	r.live = map[string]*gvisorLive{gvContainer: l}
	if queued, owed := r.writeLive(l); !queued || owed {
		t.Fatalf("writeLive = %v, %v", queued, owed)
	}
	if !r.lost(l) {
		t.Fatal("lost refused")
	}
	if len(events) != 0 || len(cover) != 2 {
		t.Errorf("events %s, coverage %s; want the live and lost rows on the coverage path", actionsOf(events), actionsOf(cover))
	}
}

// A sweep whose receiver stops while it looks at Docker again still names a lost row it already owed: stopped is not
// settled, so the entry is not dropped before the log sees it. The context is never canceled here.
func TestGvisorReceiver_SweepStoppedDuringTheNextListingNamesTheOwedLoss(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	run := uuid.New()
	corr := &gvCorr{known: map[string]uuid.UUID{gvContainer: run}}
	inSecond, release := make(chan struct{}), make(chan struct{})
	lists := 0
	r := &gvisorReceiver{corr: corr, tick: time.Millisecond,
		emit: func(types.AuditEvent) bool { return false },
		traced: func(context.Context) ([]tracedContainer, error) {
			lists++
			if lists == 2 {
				close(inSecond)
				<-release
			}
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: time.Now().Add(-time.Hour)}}, nil
		}}
	done := make(chan struct{})
	go func() { defer close(done); r.sweep(context.Background(), time.Now()) }()
	select {
	case <-inSecond:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep never reached its second listing")
	}
	r.shutdown() // the receiver stops during the listing
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep never ended")
	}
	if out := logs.String(); !strings.Contains(out, run.String()) || !strings.Contains(out, gvContainer) || !strings.Contains(out, "stopped before its lost row") {
		t.Errorf("the owed loss is not in the log:\n%s", out)
	}
}

// The stop that start answers waits for the sweep: a sweep ended while it waits on Docker has logged what it owed by
// the time stop returns.
func TestGvisorReceiver_StopWaitsForTheSweepsAccounting(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	run := uuid.New()
	corr := &gvCorr{known: map[string]uuid.UUID{gvContainer: run}}
	inSecond := make(chan struct{})
	lists := 0
	r := &gvisorReceiver{corr: corr, tick: time.Millisecond,
		emit: func(types.AuditEvent) bool { return false },
		traced: func(ctx context.Context) ([]tracedContainer, error) {
			lists++
			if lists == 2 {
				close(inSecond)
				<-ctx.Done() // Docker, still answering, until the sweep is ended
				return nil, ctx.Err()
			}
			return []tracedContainer{{ID: gvContainer, Runtime: "runsc-trace", Running: true, StartedAt: time.Now().Add(-time.Hour)}}, nil
		}}
	ln, err := listenGvisor(filepath.Join(t.TempDir(), "gv.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := r.start(ctx, ln, time.Now())
	select {
	case <-inSecond:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep never reached its second listing")
	}
	stop()
	if out := logs.String(); !strings.Contains(out, run.String()) || !strings.Contains(out, "stopped before its lost row") {
		t.Errorf("stop returned before the sweep logged its owed loss:\n%s", out)
	}
}

// blockingLister answers every docker query by waiting for the query's context and failing, counting the queries.
type blockingLister struct {
	calls   atomic.Int32
	started chan struct{}
}

func (b *blockingLister) managedContainers(ctx context.Context) ([]managedContainer, error) {
	if b.calls.Add(1) == 1 {
		close(b.started)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// The receiver stops while the startup sweep is inside the first of several unmapped-container lookups: that lookup
// stops waiting when the sweep's context ends, no second Docker query starts for the containers after it, the loss the sweep already
// owed is logged, and stop returns at once, so the sink's flush that follows it is not held for Docker timeouts.
func TestGvisorReceiver_StopDuringTheFirstOfSeveralLookupsStartsNoSecond(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	known := strings.Repeat("a", 64)
	run := uuid.New()
	lister := &blockingLister{started: make(chan struct{})}
	dc := newDockerCorrelator(lister, nil, time.Hour)
	dc.add(managedContainer{ID: known, RunID: run})
	var ids []tracedContainer
	for _, c := range []string{known, strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)} {
		ids = append(ids, tracedContainer{ID: c, Runtime: "runsc-trace", Running: true, StartedAt: time.Now().Add(-time.Hour)})
	}
	r := &gvisorReceiver{corr: dc, tick: time.Millisecond,
		emit:   func(types.AuditEvent) bool { return false }, // the known container's lost row is owed
		traced: func(context.Context) ([]tracedContainer, error) { return ids, nil }}
	ln, err := listenGvisor(filepath.Join(t.TempDir(), "gv.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := r.start(ctx, ln, time.Now())
	select {
	case <-lister.started: // the first unmapped container's lookup is in flight
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep never started a lookup")
	}
	began := time.Now()
	stop()
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("stop took %s: the sweep kept waiting for the lookup in flight past its context", took)
	}
	if n := lister.calls.Load(); n != 1 {
		t.Errorf("%d Docker queries, want the one in flight and no second", n)
	}
	if out := logs.String(); !strings.Contains(out, run.String()) || !strings.Contains(out, known) || !strings.Contains(out, "stopped before its lost row") {
		t.Errorf("the known owed loss is not in the log:\n%s", out)
	}
}
