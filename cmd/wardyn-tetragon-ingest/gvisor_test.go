// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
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
}

func newGvHarness(t *testing.T) *gvHarness {
	t.Helper()
	h := &gvHarness{corr: &gvCorr{known: map[string]uuid.UUID{}}, socket: filepath.Join(t.TempDir(), "gvisor.sock")}
	h.r = &gvisorReceiver{
		corr: h.corr,
		emit: func(ev types.AuditEvent) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.events = append(h.events, ev)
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
	if ev := evs[1]; *ev.RunID != run || ev.Target != "/bin/sh" {
		t.Errorf("exec row %+v", ev)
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
		if *ev.RunID != run || ev.Target == "/bin/forged" || ev.Target == "/bin/anonymous" {
			t.Errorf("row %s %s on %v", ev.Action, ev.Target, ev.RunID)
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
	r := &gvisorReceiver{corr: corr, emit: func(ev types.AuditEvent) { mu.Lock(); got = append(got, ev); mu.Unlock() },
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
	if !r.register(&gvisorLive{run: runs[id('f')], container: id('f')}) {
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
		emit: func(ev types.AuditEvent) { mu.Lock(); got = append(got, ev); mu.Unlock() },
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

// An inspect that exits non-zero (a container gone between list and inspect) keeps the lines it printed; an error
// that is not an exit is the list's failure.
func TestInspectedTraced_KeepsLinesOnExitError(t *testing.T) {
	exitErr := exec.Command("sh", "-c", "exit 1").Run()
	out := []byte(gvContainer + " runsc-trace true 2026-12-03T10:00:00Z\n")
	cs, err := inspectedTraced(context.Background(), out, exitErr)
	if err != nil || len(cs) != 1 || cs[0].ID != gvContainer {
		t.Fatalf("exit error: %+v, %v", cs, err)
	}
	if _, err := inspectedTraced(context.Background(), out, os.ErrNotExist); err == nil {
		t.Fatal("a non-exit error was ignored")
	}
}
