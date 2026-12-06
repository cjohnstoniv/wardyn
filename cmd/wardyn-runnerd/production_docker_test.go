// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runneridentity"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestLocalRuntimeRequiresLeaseAndPersistsCreation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := runneridentity.Identity{RunnerID: uuid.New(), PrivateKey: key}
	stateDir := t.TempDir()
	sub := runnertest.NewFake()
	ref := func(id uuid.UUID) string { return "fake-" + id.String() }
	runtime, err := runnerRuntimeWith(ctx, identity, stateDir, sub, ref, newLocalRelay(ctx), unsized, runtimeExtras{})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.close()
	const orgURL = "https://org.example"
	row := types.Runner{ID: identity.RunnerID, PublicKey: pub, State: types.RunnerClaimed, OrgURLSHA256: federation.OrgURLSHA256(orgURL)}
	link := &remote.Link{}
	remoteSub := remote.New(row.ID.String(), link, remote.Options{})
	hub := remote.NewHub(ctx, remote.HubConfig{OrgURL: orgURL,
		Lookup: func(context.Context, uuid.UUID) (types.Runner, error) { return row, nil },
		Admit: func(context.Context, types.Runner) (remote.Admission, error) {
			return remote.Admission{Substrate: remoteSub, Link: link,
				Pending:        func(context.Context) ([]runnerwire.PendingAction, error) { return nil, nil },
				BeginInventory: func(context.Context, string) error { return nil },
				StatePage:      func(context.Context, string, runnerwire.StatePage) error { return nil },
				Event:          func(context.Context, runnerwire.Event) error { return nil },
			}, nil
		},
	})
	defer hub.Close()
	client, err := runnerwire.NewClient(runnerwire.ClientConfig{OrgURL: orgURL, RunnerID: row.ID.String(), PrivateKey: key, Hooks: runtime.hooks,
		Dial: func(context.Context) (runnerwire.Conn, error) {
			org, local := runnerwire.Loopback()
			go func() { _ = hub.Serve(ctx, org, row.ID) }()
			return local, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var serviceErr error
	go func() { defer close(done); serviceErr = runRunnerServices(ctx, client.Run, runtime.run) }()
	defer func() { cancel(); <-done }()
	for !link.Online() {
		select {
		case <-done:
			t.Fatal("composed runtime stopped before READY", serviceErr)
		case <-ctx.Done():
			t.Fatal("composed runtime did not reach READY", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	run := uuid.New()
	spec := runner.SandboxSpec{RunID: run, RunnerID: row.ID.String(), ConfinementClass: types.CC1}
	if _, err := remoteSub.CreateSandbox(ctx, spec); err == nil {
		t.Fatal("production lifecycle hooks permitted create without an initial lease")
	}
	if _, err := sub.Status(ctx, ref(run)); !errors.Is(err, runner.ErrSandboxGone) {
		t.Fatalf("missing-lease create reached substrate: %v", err)
	}
	lease, _ := runnerwire.Marshal(runnerwire.Lease{RunID: run, TokenRenewedAt: time.Now(), EndsAt: time.Now().Add(time.Hour)})
	if err := link.Send(ctx, runnerwire.Frame{Type: runnerwire.TypeLease, Payload: lease}); err != nil {
		t.Fatal(err)
	}
	created, err := remoteSub.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remoteSub.CreateSandbox(ctx, spec); err == nil {
		t.Fatal("production lifecycle hooks permitted ambiguous create retry")
	}
	exec, err := remoteSub.ExecStream(ctx, created.Ref, runner.ExecSpec{Argv: []string{"cat"}})
	if err != nil {
		t.Fatalf("exec into the created sandbox: %v", err)
	}
	_ = exec.Close()
	unheld, err := sub.CreateSandbox(ctx, runner.SandboxSpec{RunID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	if exec, err := remoteSub.ExecStream(ctx, placement.RunnerRefPrefix(row.ID.String())+unheld.Ref, runner.ExecSpec{Argv: []string{"cat"}}); err == nil {
		_ = exec.Close()
		t.Fatal("exec reached a sandbox the runner did not create")
	}
	cancel()
	// Both services stop before the lifecycle lock is released for restart.
	<-done
	if err := runtime.close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := runnerRuntimeWith(context.Background(), identity, stateDir, sub, ref, newLocalRelay(context.Background()), unsized, runtimeExtras{})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.close()
	if sub.Called("stop_proxy", ref(run)) {
		t.Fatal("daemon restart stopped a created run's proxy before its saved lapse time")
	}
	// The inventory is emitted only while execution admission is closed.
	var state []runnerwire.RunState
	err = restarted.hooks.StatePages(context.Background(), func(page runnerwire.StatePage) error {
		state = append(state, page.Runs...)
		return nil
	})
	if err != nil || len(state) != 1 || state[0].RunID != run || !state[0].SandboxPresent {
		t.Fatalf("actual durable lifecycle state missing: %#v %v", state, err)
	}
}

// TestRelay_RunnerNeverOpensTowardTheOrg: a relay is opened by the runner,
// outbound, and never accepted the other way. The production hooks refuse
// every stream the org opens, a relay included, so the org cannot make a
// runner dial anything.
func TestRelay_RunnerNeverOpensTowardTheOrg(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := runnerRuntimeWith(ctx, runneridentity.Identity{RunnerID: uuid.New(), PrivateKey: key}, t.TempDir(), runnertest.NewFake(),
		func(id uuid.UUID) string { return "fake-" + id.String() }, newLocalRelay(ctx), unsized, runtimeExtras{})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.close()
	for _, kind := range []string{runnerwire.KindRelay, runnerwire.KindPTY, runnerwire.KindExec, runnerwire.KindOutput} {
		if err := runtime.hooks.Open(nil, nil, runnerwire.Open{Kind: kind}); err == nil {
			t.Errorf("the runner accepted an org-opened %s stream", kind)
		}
	}
}

// unsized is a runtime's capacity read for a runner with no engine to ask: unreported.
func unsized(context.Context) placement.Capacity { return placement.Capacity{} }

// fakeEngine answers the Docker API serve reads at startup: the engine's
// operating system and name, its default bridge (whose interface, iface, may
// or may not be on this host), and whether the named network and the proxy
// image exist.
type fakeEngine struct {
	os, name   string
	arch       string // the engine's reported Architecture; "" omits it
	iface      string // the default bridge's interface; "" is one no host has
	network    bool
	createCode int
	created    []string // bodies of each network create
	image      bool     // the proxy image is on the engine
	pullCode   int      // what a pull answers; 0 pulls the image
}

func (f *fakeEngine) start(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := regexp.MustCompile(`^/v[0-9.]+`).ReplaceAllString(r.URL.Path, "")
		switch {
		case path == "/_ping":
			w.Header().Set("Api-Version", "1.44")
		case path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"OperatingSystem": f.os, "Name": f.name, "Architecture": f.arch})
		case path == "/networks/bridge":
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": "bridge", "Id": "b", "Driver": "bridge",
				"IPAM":    map[string]any{"Config": []map[string]string{{"Subnet": "172.17.0.0/16", "Gateway": "172.17.0.1"}}},
				"Options": map[string]string{"com.docker.network.bridge.name": cmp.Or(f.iface, "wardyn-test-nobr")}})
		case path == "/networks/create" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			f.created = append(f.created, string(body))
			w.WriteHeader(cmp.Or(f.createCode, http.StatusCreated))
			_, _ = io.WriteString(w, `{"Id":"n1","message":"create"}`)
		case path == "/networks/wardyn-internal" && f.network:
			_, _ = io.WriteString(w, `{"Name":"wardyn-internal","Id":"n1","Driver":"bridge"}`)
		case path == "/images/json":
			if f.image {
				_, _ = io.WriteString(w, `[{"Id":"sha256:1","RepoTags":["wardyn-proxy:test"]}]`)
			} else {
				_, _ = io.WriteString(w, `[]`)
			}
		case path == "/images/create":
			if f.pullCode != 0 {
				w.WriteHeader(f.pullCode)
				_, _ = io.WriteString(w, `{"message":"pull access denied"}`)
				return
			}
			f.image = true
			_, _ = io.WriteString(w, `{"status":"pulled"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"no such object"}`)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
}

// rancherLima answers as Rancher Desktop's macOS VM did in a reported docker
// info (RD 1.19.3): its bridge lives in the VM, not on this host.
func rancherLima() *fakeEngine {
	return &fakeEngine{os: "Alpine Linux v3.21", name: "lima-rancher-desktop", network: true, image: true}
}

// rancherLimaV324Arm64 is the same VM on an Apple-silicon Mac with the newer
// Alpine base: a different OperatingSystem string, still not Docker Desktop.
func rancherLimaV324Arm64() *fakeEngine {
	return &fakeEngine{os: "Alpine Linux v3.24", name: "lima-rancher-desktop", arch: "aarch64", network: true, image: true}
}

// serveWith runs productionRunnerHooks against engine. A proxy image it cannot pull is waited for, as a
// started runner waits: the first wait stops the runner, as a stop would, so the call returns. It fails
// the test, rather than hanging the package, if the call does not return within a minute.
func serveWith(t *testing.T, engine *fakeEngine, relayListen, hostTarget string) error {
	t.Helper()
	if engine == nil {
		t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1") // nothing listens there; a freed port could be taken by another process
	} else {
		engine.start(t)
	}
	opts := serveOptions{proxyImage: "wardyn-proxy:test", relayListen: relayListen, relayHostTarget: hostTarget, network: "wardyn-internal", recording: "off"}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	was := proxyImageSleep
	proxyImageSleep = func(ctx context.Context, _ time.Duration) error { stop(); return ctx.Err() }
	t.Cleanup(func() { proxyImageSleep = was })
	stateDir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		runtime, err := productionRunnerHooks(ctx, runneridentity.Identity{RunnerID: uuid.New()}, stateDir, opts)
		if runtime.close != nil {
			_ = runtime.close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		t.Fatal("productionRunnerHooks did not return within a minute")
		return nil
	}
}

// A runner whose relay or Docker engine cannot serve runs refuses to start,
// so it never shows online and then refuses every run at create. A proxy image
// it cannot pull is waited for until a stop, which serveWith sends.
func TestServeFailsFastWhenRunsCannotStart(t *testing.T) {
	for _, tc := range []struct {
		name, relayListen, hostTarget, want string
		engine                              *fakeEngine // nil: nothing answers at DOCKER_HOST
	}{
		{"engine down", "", "", "docker engine not reachable", nil},
		{"every interface", "0.0.0.0", "", "refusing to listen on 0.0.0.0", &fakeEngine{os: "Docker Desktop"}},
		{"not an address", "localhost", "", "--relay-listen", &fakeEngine{os: "Docker Desktop"}},
		{"network create refused", "127.0.0.1", "", "create docker network wardyn-internal", &fakeEngine{os: "Docker Desktop", createCode: http.StatusForbidden}},
		{"host target not an address", "", "localhost", "--relay-host-target", &fakeEngine{os: "Docker Desktop"}},
		{"host target loopback", "", "127.0.0.1", "--relay-host-target", &fakeEngine{os: "Docker Desktop"}},
		{"image absent, pull refused", "", "", "the proxy image wardyn-proxy:test is not on this engine and could not be pulled (a registry that needs a login: docker pull",
			&fakeEngine{os: "Docker Desktop", network: true, pullCode: http.StatusForbidden}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := serveWith(t, tc.engine, tc.relayListen, tc.hostTarget)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("productionRunnerHooks = %v, want an error naming %q", err, tc.want)
			}
			if strings.Contains(tc.want, "the proxy image") && !strings.Contains(err.Error(), "stopped while waiting for the proxy image") {
				t.Errorf("productionRunnerHooks = %v, want the wait for the proxy image to have been ended by the stop", err)
			}
			if tc.engine != nil && strings.Contains(tc.want, "relay") && len(tc.engine.created) != 0 {
				t.Errorf("a refused relay flag still created a network: %q", tc.engine.created)
			}
		})
	}
}

// inspectEngine tells native from VM-backed before any relay address is
// judged: a bridge not on this host is a fact, never an error, and Docker
// Desktop is told by its OperatingSystem without the bridge test.
func TestInspectEngine(t *testing.T) {
	gw := netip.MustParseAddr("172.17.0.1")
	for _, tc := range []struct {
		name   string
		engine *fakeEngine
		native bool
		why    string
	}{
		{"native", &fakeEngine{os: "Ubuntu 24.04 LTS", name: "laptop", iface: "lo"}, true, ""},
		{"Docker Desktop beside a host bridge", &fakeEngine{os: "Docker Desktop", name: "docker-desktop", iface: "lo"}, false, "Docker Desktop"},
		{"VM-backed", rancherLima(), false, "its bridge interface is not on this host"},
		{"VM-backed, Alpine v3.24 on arm64", rancherLimaV324Arm64(), false, "its bridge interface is not on this host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.engine.start(t)
			cli, err := client.New(client.FromEnv)
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			eng, err := inspectEngine(context.Background(), cli, "unreachable")
			if err != nil {
				t.Fatalf("inspectEngine: %v", err)
			}
			if eng.native != tc.native || !strings.HasPrefix(eng.why, tc.why) || eng.native != (eng.gateway == gw) || eng.native != slices.Contains(eng.bridge, relayLoopback) {
				t.Fatalf("engine = %+v, want native=%v why %q", eng, tc.native, tc.why)
			}
		})
	}
}

// An engine that takes the connection and never answers fails readyEngine at engineCheckBound, so
// serve exits with a reason the service manager logs instead of waiting, silent, through every restart.
func TestReadyEngineGivesUpOnAnEngineThatNeverAnswers(t *testing.T) {
	prev := engineCheckBound
	engineCheckBound = 100 * time.Millisecond
	t.Cleanup(func() { engineCheckBound = prev })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	done := make(chan error, 1)
	go func() {
		_, err := readyEngine(context.Background(), cli, "unreachable", "wardyn-internal", relayPair{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "deadline exceeded") {
			t.Fatalf("readyEngine = %v, want the engine check deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readyEngine still waits on an engine that never answers")
	}
}

// readyEngine creates a missing proxy-sidecar bridge as the installer does,
// leaves an existing one alone, and creates nothing for a refused bind.
func TestReadyEngineCreatesTheMissingNetwork(t *testing.T) {
	ctx := context.Background()
	ready := func(t *testing.T, f *fakeEngine, bind string) error {
		t.Helper()
		f.start(t)
		cli, err := client.New(client.FromEnv)
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()
		_, err = readyEngine(ctx, cli, "unreachable", "wardyn-internal", relayPair{bind: netip.MustParseAddr(bind)})
		return err
	}
	missing := &fakeEngine{os: "Docker Desktop"}
	if err := ready(t, missing, "127.0.0.1"); err != nil || len(missing.created) != 1 || !strings.Contains(missing.created[0], `"Name":"wardyn-internal"`) || !strings.Contains(missing.created[0], `"Driver":"bridge"`) {
		t.Fatalf("err=%v creates=%q, want one bridge named wardyn-internal", err, missing.created)
	}
	present := &fakeEngine{os: "Docker Desktop", network: true}
	if err := ready(t, present, "127.0.0.1"); err != nil || len(present.created) != 0 {
		t.Fatalf("existing network: err=%v creates=%q", err, present.created)
	}
	// The reported case: --relay-listen 127.0.0.1 on an engine whose bridge is not on this host.
	if err := ready(t, rancherLima(), "127.0.0.1"); err != nil {
		t.Fatalf("an explicit loopback on a VM-backed engine: %v", err)
	}
	refused := &fakeEngine{os: "Docker Desktop"}
	if err := ready(t, refused, "192.168.1.20"); err == nil || len(refused.created) != 0 {
		t.Fatalf("a refused bind still touched the engine's networks: err=%v creates=%q", err, refused.created)
	}
}

// After a restart the decision sink listens where it did before as soon as it is built, ahead of the
// runtime's startup containment, so a run's proxy still running reaches it again and delivers what it
// holds; new proxies are pointed at the same port.
func TestDockerSinkListensWhereItDidBeforeARestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	lo := netip.MustParseAddr("127.0.0.1")
	first, err := newDockerSink(ctx, dir, dockerEngine{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.use(lo); err != nil {
		t.Fatal(err)
	}
	url := first.proxyURL()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := newDockerSink(ctx, dir, dockerEngine{})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strings.TrimPrefix(url, "tls://host.docker.internal:")))
	if err != nil {
		t.Fatalf("nothing listens where the sink did before the restart (%s): %v", url, err)
	}
	_ = c.Close()
	if err := again.use(lo); err != nil || again.proxyURL() != url {
		t.Fatalf("after the restart new proxies get %q (%v), want %q", again.proxyURL(), err, url)
	}
}

// TestEvidenceForwarderBeforeTheManagerHoldsNoRecord: before the manager exists, the only proxies the
// driver stops are an earlier registration's (SetAsidePrevious), so a read finds no record and the stop
// settles nothing, while a write is still refused.
func TestEvidenceForwarderBeforeTheManagerHoldsNoRecord(t *testing.T) {
	var ev evidenceForwarder
	if b, err := ev.LoadEvidence(uuid.New()); err != nil || b != nil {
		t.Fatalf("read before the manager = %q, %v; want no record and no error", b, err)
	}
	if err := ev.SaveEvidence(uuid.New(), []byte("{}")); err == nil {
		t.Fatal("a write before the manager was accepted")
	}
}

// A kept address the relay may not listen on, here every interface, is never listened on at a restart:
// the sink waits for use, on the relay's own address.
func TestDockerSinkNeverListensOnAKeptAddressTheRelayMayNotUse(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if err := os.WriteFile(filepath.Join(dir, sinkAddrFile), []byte("0.0.0.0:"+strconv.Itoa(port)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := newDockerSink(t.Context(), dir, dockerEngine{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.addrMu.Lock()
	defer d.addrMu.Unlock()
	if len(d.bound) != 0 {
		t.Fatalf("the restarted sink listens on %v from a kept 0.0.0.0 address", d.bound)
	}
}

// Settling a run the sink no longer holds (sealed, erased, or retired before a restart) is nothing to do
// for the Docker driver, so a later stop of that run, such as the orphan sweep's, still succeeds.
func TestDockerSinkSettlesARunItNoLongerHoldsAsDone(t *testing.T) {
	h := newSinkHarness(t)
	gone := uuid.New()
	if _, err := h.sink.ProducerGone(t.Context(), gone, h.hash); !errors.Is(err, errSinkRunUnknown) {
		t.Fatalf("the sink's own answer = %v, want %v", err, errSinkRunUnknown)
	}
	if err := (sinkAdapter{s: h.sink}).ProducerGone(t.Context(), gone, h.hash); err != nil {
		t.Fatalf("the driver's settle of a run the sink no longer holds = %v, want nothing to do", err)
	}
}

// The driver logs a drain that fails (drainSink). A second drain once the run is settled, as a teardown after
// EndSandbox or the orphan sweep makes, has nothing to drain: the adapter answers nil, so nothing is logged. A drain
// whose producer another path settled while it waited, unanswered, fails, and so does one whose bound ended with no
// session.
func TestDockerSinkDrainAfterTheSettlementIsNoFailure(t *testing.T) {
	ctx := t.Context()
	h := newSinkHarness(t)
	a := sinkAdapter{s: h.sink}
	c := h.dial(h.key, inst)
	gen := proxyAccept(t, c).Gen
	go func() {
		if f, err := read(t, c); err == nil && f.T == proxy.FrameDrain {
			_ = proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen})
		}
	}()
	if err := a.Drain(ctx, h.id, h.hash); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := a.ProducerGone(ctx, h.id, h.hash); err != nil {
		t.Fatal(err)
	}
	if err := a.Drain(ctx, h.id, h.hash); err != nil {
		t.Fatalf("the second drain = %v, want nothing to log", err)
	}
	if err := a.Drain(ctx, uuid.New(), anyProducer); err != nil {
		t.Fatalf("a drain of a run the sink does not hold = %v, want nothing to log", err)
	}
	unanswered := newSinkHarness(t)
	pinned := drainSees(t, func(*sinkSession) bool { return true })
	errc := make(chan error, 1)
	go func() { errc <- (sinkAdapter{s: unanswered.sink}).Drain(ctx, unanswered.id, unanswered.hash) }()
	waitClosed(t, pinned, "the drain's first look at the run")
	if _, err := unanswered.gone(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; !errors.Is(err, errDrainUnanswered) {
		t.Fatalf("a drain whose producer was settled while it waited = %v, want %v", err, errDrainUnanswered)
	}
	old := sinkDrainTimeout
	sinkDrainTimeout = 200 * time.Millisecond
	t.Cleanup(func() { sinkDrainTimeout = old })
	waiting := newSinkHarness(t)
	if err := (sinkAdapter{s: waiting.sink}).Drain(ctx, waiting.id, waiting.hash); !errors.Is(err, errNoSinkSession) {
		t.Fatalf("a drain with no session = %v, want %v", err, errNoSinkSession)
	}
}

// TestParseDriveRoots: a drive root is an absolute, cleaned folder below /.
func TestParseDriveRoots(t *testing.T) {
	if got, err := parseDriveRoots([]string{"/Volumes/team-share", "/srv/x"}); err != nil || len(got) != 2 {
		t.Fatalf("parseDriveRoots = %v, %v", got, err)
	}
	for _, bad := range []string{"Volumes", "/a/../b", "/", "/a/"} {
		if _, err := parseDriveRoots([]string{bad}); err == nil {
			t.Errorf("parseDriveRoots(%q) passed", bad)
		}
	}
}
