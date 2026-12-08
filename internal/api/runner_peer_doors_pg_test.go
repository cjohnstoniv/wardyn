// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The doors of a runner's run that the exec and attach tests do not cover, used on a replica that does not hold the
// runner's session: SSH, an app gateway connection, a desktop, a computer's folders and a revive. Each test places a
// run on the runner whose session replica A holds, uses the door on replica B, and checks two things: the runner
// served the call (it counts the frame), and B's answer is the one A gives for the same request. Guarded by
// WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// doorLoopbackConn is a display that sends back what is written to it.
type doorLoopbackConn struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func newDoorLoopbackConn() io.ReadWriteCloser {
	r, w := io.Pipe()
	return doorLoopbackConn{r: r, w: w}
}

func (c doorLoopbackConn) Read(b []byte) (int, error)  { return c.r.Read(b) }
func (c doorLoopbackConn) Write(b []byte) (int, error) { return c.w.Write(b) }
func (c doorLoopbackConn) Close() error                { _ = c.w.Close(); return c.r.Close() }

// DialDesktop makes the fake runner's substrate one that opens a display: the runner serves dial_desktop, and what
// a person writes to the display comes back.
func (s *stallingSub) DialDesktop(context.Context, string) (io.ReadWriteCloser, error) {
	return newDoorLoopbackConn(), nil
}

// doorRunner is a runner's process serving the folder calls the fake does not, counting every call it is given.
type doorRunner struct {
	mu   sync.Mutex
	n    map[string]int
	peer atomic.Pointer[runnerwire.Peer]
}

// calls is how many calls of method the runner has been given.
func (d *doorRunner) calls(method string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n[method]
}

// doorFolderList is the folders the fake runner lists.
var doorFolderList = runnerwire.FolderList{Path: "/srv/dev/work", Folders: []runnerwire.FolderEntry{
	{Name: "my-app", Path: "/srv/dev/work/my-app", Files: 2, Bytes: 18}}}

// serveDoors wraps the runner's call hook to count its calls and to serve list_folders, sync_folder and
// sync_folder_wait, then moves the runner to a new session, since a session takes its hooks when it opens. Every
// other call goes to the runner's own dispatcher, dial_desktop included (stallingSub.DialDesktop).
func (f *peerFixture) serveDoors(t *testing.T) *doorRunner {
	t.Helper()
	d := &doorRunner{n: map[string]int{}}
	h := f.hooks
	call, online := h.Call, h.Online
	h.Call = func(ctx context.Context, peer *runnerwire.Peer, id uint32, method string, args json.RawMessage) (any, error) {
		d.mu.Lock()
		d.n[method]++
		d.mu.Unlock()
		switch method {
		case runnerwire.MethodListFolders:
			return doorFolderList, nil
		case runnerwire.MethodSyncFolder:
			st, err := peer.Open(ctx, runnerwire.Open{Kind: runnerwire.KindFolder, Call: id})
			if err != nil {
				return nil, err
			}
			go func() { // the pass's stream sends back what it is given
				_, _ = io.Copy(st, st)
				_ = st.Close()
			}()
			return runnerwire.StreamResult{Stream: st.ID()}, nil
		case runnerwire.MethodSyncFolderWait:
			return runnerwire.FolderPass{Pushed: 1}, nil
		}
		return call(ctx, peer, id, method, args)
	}
	h.Online = func(peer *runnerwire.Peer, up bool) {
		d.peer.Store(peer)
		online(peer, up)
	}
	f.hooks = h
	f.moveSession(t)
	return d
}

// advertise sends the runner's caps again with edit applied, and waits until replica A reads them.
func (f *peerFixture) advertise(t *testing.T, d *doorRunner, edit func(*runnerwire.Caps), held func(runnerwire.Caps) bool) {
	t.Helper()
	support, err := f.fake.Classes(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	caps := runnerwire.Caps{Support: support, Version: "test", Retire: true, ProxyFence: true,
		Capacity: placement.Capacity{CPUMillisMax: types.RunnerPoolCPUMillisMax, MemoryMiBMax: types.RunnerPoolMemoryMiBMax}}
	edit(&caps)
	data, err := runnerwire.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	peer := d.peer.Load()
	if peer == nil {
		t.Fatal("the runner has no session to send its caps on")
	}
	if err := peer.EventAck(f.ctx, runnerwire.Event{Kind: runnerwire.EventCaps, Data: data}); err != nil {
		t.Fatal(err)
	}
	peerWithin(t, 10*time.Second, "replica A reads the caps the runner sent", func() bool {
		c, ok := f.srv.runnerEndpoint(f.rn.ID).sub.Caps()
		return ok && held(c)
	})
}

// doorsOnB is a run placed on the holder's runner and the other replica, which is online for that runner.
func (f *peerFixture) doorsOnB(t *testing.T, shape ...func(*Config)) (types.AgentRun, *Server) {
	t.Helper()
	f.waitHolder(t, f.session(t))
	run := f.placedOnHolder(t)
	b := f.replicaServer(t, shape...)
	if err := b.RegisterRunnerSubstrates(f.ctx); err != nil {
		t.Fatal(err)
	}
	peerWithin(t, 10*time.Second, "the other replica reads the runner online", func() bool { return b.RunnerOnline(f.rn.ID) })
	return run, b
}

// doorSSHExec is one command through srv's SSH exec channel, as the gateway runs it, with in as its input: what the
// channel carried back to the person.
func doorSSHExec(t *testing.T, srv *Server, run types.AgentRun, in string) string {
	t.Helper()
	ch := newFakeSSHChannel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.bridgeSSHExec(t.Context(), run.ID, run.CreatedBy, ch, "cat", nil)
	}()
	go func() {
		_, _ = io.WriteString(ch.inW, in)
		_ = ch.inW.Close()
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = ch.Close()
		t.Fatal("the SSH exec never ended")
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.out.String()
}

// An SSH exec on a replica that does not hold the runner's session reaches the runner through the holder, and
// returns what the holder's own SSH exec returns.
func TestSSHFromNonHolderReplica_PG(t *testing.T) {
	f := newPeerFixture(t)
	d := f.serveDoors(t)
	run, b := f.doorsOnB(t)
	const in = "ssh through the holder\n"
	before := d.calls(runnerwire.MethodExecStream)
	got := doorSSHExec(t, b, run, in)
	if got != in {
		t.Fatalf("the SSH exec's output at the other replica = %q, want the bytes the runner echoed", got)
	}
	if n := d.calls(runnerwire.MethodExecStream) - before; n != 1 {
		t.Fatalf("the runner was given %d exec_stream calls for the other replica's SSH exec, want 1", n)
	}
	if held := doorSSHExec(t, f.srv, run, in); held != got {
		t.Fatalf("the SSH exec at the holder = %q, at the other replica = %q; want the same", held, got)
	}
}

// doorDial is one connection of srv's app gateway to the run's app, with a message sent through it and read back.
func doorDial(t *testing.T, srv *Server, run types.AgentRun, msg string) {
	t.Helper()
	const app = "code"
	srv.markUIAppReady(run.ID.String() + "/" + app) // the launcher's probe is its own exec; the relay's is the one under test
	now := time.Now()
	sess := uiSession{Run: run.ID, App: app, Port: uiTestPort, Principal: run.CreatedBy,
		Expires: now.Add(time.Hour).Unix(), IssuedAt: now.Unix(), AuthorizedAt: now.Add(-time.Minute).Unix()}
	ctx := context.WithValue(t.Context(), uiSessionCtxKey{}, sess)
	conn, err := srv.uiDial(ctx, "tcp", run.ID.String()+":"+strconv.Itoa(uiTestPort))
	if err != nil {
		t.Fatalf("a gateway connection = %v, want it opened through the runner's exec lane", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, msg); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != msg {
		t.Fatalf("the bytes back through the gateway connection = %q, %v; want %q", buf, err, msg)
	}
}

// A UI relay connection through a replica that does not hold the runner's session reaches the runner's exec lane,
// and carries bytes both ways, as it does at the holder.
func TestAppGatewayFromNonHolderReplica_PG(t *testing.T) {
	f := newPeerFixture(t)
	d := f.serveDoors(t)
	run, b := f.doorsOnB(t)
	before := d.calls(runnerwire.MethodExecStream)
	doorDial(t, b, run, "app bytes through the holder\n")
	if n := d.calls(runnerwire.MethodExecStream) - before; n != 1 {
		t.Fatalf("the runner was given %d exec_stream calls for the other replica's gateway connection, want 1", n)
	}
	doorDial(t, f.srv, run, "app bytes through the holder\n")
}

// A desktop opened on a replica that does not hold the runner's session reaches dial_desktop on the runner and
// carries bytes both ways, as it does at the holder.
func TestDesktopFromNonHolderReplica_PG(t *testing.T) {
	f := newPeerFixture(t)
	d := f.serveDoors(t)
	f.advertise(t, d, func(c *runnerwire.Caps) { c.LinuxVM = &runnerwire.VMCaps{Desktop: true} },
		func(c runnerwire.Caps) bool { return c.LinuxVM != nil && c.LinuxVM.Desktop })
	run, b := f.doorsOnB(t)
	if _, ok := b.cfg.Runner.(runner.DesktopDialer); !ok {
		t.Fatal("the other replica's runner cannot open a desktop")
	}
	open := func(srv *Server) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		disp, err := srv.cfg.Runner.(runner.DesktopDialer).DialDesktop(ctx, run.SandboxRef)
		if err != nil {
			t.Fatalf("a desktop opened from a replica = %v, want it opened through the holder", err)
		}
		defer func() { _ = disp.Close() }()
		const msg = "RFB through the holder"
		if _, err := io.WriteString(disp, msg); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(disp, buf); err != nil || string(buf) != msg {
			t.Fatalf("the bytes back from the desktop = %q, %v; want %q", buf, err, msg)
		}
	}
	open(b)
	if n := d.calls(runnerwire.MethodDialDesktop); n != 1 {
		t.Fatalf("the runner was given %d dial_desktop calls for the other replica's desktop, want 1", n)
	}
	open(f.srv)
	if n := d.calls(runnerwire.MethodDialDesktop); n != 2 {
		t.Fatalf("the runner was given %d dial_desktop calls after the holder's own, want 2", n)
	}
}

// doorListFolders is GET /me/runners/{id}/folders on srv as the runner's owner.
func doorListFolders(t *testing.T, srv *Server, rn types.Runner) (int, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me/runners/"+rn.ID.String()+"/folders?path="+doorFolderList.Path, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", rn.ID.String())
	r = r.WithContext(context.WithValue(withOIDCHuman(r.Context(), rn.Owner), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	srv.handleListMyRunnerFolders(w, r)
	return w.Code, w.Body.String()
}

// A computer's folders listed on a replica that does not hold the runner's session reach the runner's list_folders,
// and a folder pass started there reaches sync_folder and carries its stream both ways.
func TestComputerFolderListAndSyncFromNonHolderReplica_PG(t *testing.T) {
	f := newPeerFixture(t, func(c *Config) { c.ComputerFolders = true })
	d := f.serveDoors(t)
	f.advertise(t, d, func(c *runnerwire.Caps) { c.Folders, c.FolderPassOnce = true, true },
		func(c runnerwire.Caps) bool { return c.Folders })
	_, b := f.doorsOnB(t)
	peerWithin(t, 10*time.Second, "the other replica reads the holder's folder caps", func() bool {
		c, ok := b.runnerEndpoint(f.rn.ID).sub.Caps()
		return ok && c.Folders
	})

	code, body := doorListFolders(t, b, f.rn)
	if code != http.StatusOK {
		t.Fatalf("GET /me/runners/{id}/folders at the other replica = %d %s, want 200", code, body)
	}
	var view computerFolderView
	if err := json.Unmarshal([]byte(body), &view); err != nil || len(view.Folders) != 1 || view.Folders[0].Name != "my-app" {
		t.Fatalf("the other replica's list = %s (%v), want the runner's one folder, my-app", body, err)
	}
	if n := d.calls(runnerwire.MethodListFolders); n != 1 {
		t.Fatalf("the runner was given %d list_folders calls for the other replica's list, want 1", n)
	}
	if hcode, hbody := doorListFolders(t, f.srv, f.rn); hcode != code || hbody != body {
		t.Fatalf("the holder's list = %d %s, the other replica's = %d %s; want the same", hcode, hbody, code, body)
	}

	for _, srv := range []*Server{b, f.srv} {
		sub, refusal := srv.folderRunner(f.ctx, f.rn.Owner, f.rn.ID)
		if refusal != nil {
			t.Fatalf("the replica refuses the runner's folders: %+v", refusal.body)
		}
		ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
		pass, err := sub.SyncFolder(ctx, runnerwire.SyncFolderArgs{RunID: uuid.New(), Path: "/srv/dev/work/my-app", RemoteDir: "/home/agent/work"})
		if err != nil {
			cancel()
			t.Fatalf("a folder pass started from a replica = %v, want it started through the holder", err)
		}
		const msg = "sftp through the holder"
		if _, err := io.WriteString(pass.Stream, msg); err != nil {
			cancel()
			t.Fatal(err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(pass.Stream, buf); err != nil || string(buf) != msg {
			cancel()
			t.Fatalf("the bytes back on the pass's stream = %q, %v; want %q", buf, err, msg)
		}
		res, err := pass.Wait(ctx)
		_ = pass.Stream.Close()
		cancel()
		if err != nil || res.Pushed != 1 {
			t.Fatalf("the pass's outcome = %+v, %v; want the runner's one pushed file", res, err)
		}
	}
	if n := d.calls(runnerwire.MethodSyncFolder); n != 2 {
		t.Fatalf("the runner was given %d sync_folder calls for the two replicas' passes, want 2", n)
	}
}

// A revive through a replica that does not hold the runner's session reaches the runner's calls (the proxy is
// replaced, the agent started), leaves the run RUNNING with its loss cleared, and answers as the holder's does.
func TestReviveFromNonHolderReplica_PG(t *testing.T) {
	f := newPeerFixture(t)
	run, b := f.doorsOnB(t)
	if err := f.srv.keepRunProxyConfig(f.ctx, run.ID, runner.ProxyConfig{RunToken: "old", ControlPlaneURL: "http://127.0.0.1:8081"}); err != nil {
		t.Fatal(err)
	}
	local := "fake-" + run.ID.String()
	revive := func(srv *Server) reviveResult {
		t.Helper()
		if lost, err := f.st.MarkRunLost(f.ctx, run.ID, types.LostReboot, time.Now(), 0); err != nil || !lost {
			t.Fatalf("mark lost = %v, %v", lost, err)
		}
		stored, err := f.st.GetRun(f.ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		res, rerr := srv.reviveRunProxy(f.ctx, stored, types.ActorSystem, "test", true)
		if rerr != nil {
			t.Fatalf("revive = %+v", rerr)
		}
		got, err := f.st.GetRun(f.ctx, run.ID)
		if err != nil || got.State != types.RunRunning || got.LostAt != nil {
			t.Fatalf("the run after the revive = %s, lost_at %v (%v); want RUNNING and not lost", got.State, got.LostAt, err)
		}
		return res
	}
	replaced := func() int {
		return len(slices.DeleteFunc(slices.Clone(f.fake.Calls), func(c string) bool {
			return !strings.HasPrefix(c, "replace_proxy ") || !strings.Contains(c, run.ID.String())
		}))
	}

	viaB := revive(b)
	if !viaB.AgentStarted || replaced() != 1 || f.startCalls(run.ID) != 1 || !f.fake.Called("start", local) {
		t.Fatalf("revive at the other replica = %+v, runner calls %v; want the proxy replaced and the agent started once", viaB, f.fake.Calls)
	}
	viaA := revive(f.srv)
	if viaA.AgentStarted != viaB.AgentStarted || !slices.Equal(viaA.DeniedAdded, viaB.DeniedAdded) {
		t.Fatalf("revive at the holder = %+v, at the other replica = %+v; want the same answer", viaA, viaB)
	}
	if replaced() != 2 || f.startCalls(run.ID) != 2 {
		t.Fatalf("after the holder's own revive: %d proxy replacements and %d starts, want 2 and 2: %v", replaced(), f.startCalls(run.ID), f.fake.Calls)
	}
}
