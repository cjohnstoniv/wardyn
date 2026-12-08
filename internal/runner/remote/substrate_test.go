// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const rid = "11111111-2222-3333-4444-555555555555"

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func create(t *testing.T, rig *runnertest.Rig, mut func(*runner.SandboxSpec)) (runner.Sandbox, runner.SandboxSpec) {
	t.Helper()
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	if mut != nil {
		mut(&spec)
	}
	sb, err := rig.Sub.CreateSandbox(ctxT(t), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	return sb, spec
}

func TestNameAndClassesServedFromCaps(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	if got := rig.Sub.Name(); got != "runner:"+rid || !substrate.IsRemote(rig.Sub) {
		t.Fatalf("Name = %q", got)
	}
	cs, err := rig.Sub.Classes(ctxT(t))
	if err != nil || len(cs.Classes) != 2 || cs.Classes[0] != types.CC1 {
		t.Fatalf("Classes = %+v, %v", cs, err)
	}
	caps, _ := rig.Sub.Caps()
	if caps.CPUMillisMax != 4000 || caps.MemoryMiBMax != 8192 || caps.AllowedRoots[0] != "/work" || caps.Version != "test" {
		t.Fatalf("caps = %+v", caps)
	}
}

// A runner that says its substrate cannot keep an ended sandbox (a Kubernetes runner) advertises no keep;
// one that says nothing (older than 0.9.4) keeps, as before.
func TestAdvertisedKeepFollowsTheRunnerWord(t *testing.T) {
	for _, c := range []struct {
		name string
		caps string
		keep bool
	}{
		{"unkept", `{"support":{"Classes":["CC1"]},"version":"0.9.4","ends_unkept":true}`, false},
		{"older runner", `{"support":{"Classes":["CC1"]},"version":"0.9.3"}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: []byte(c.caps)})
			f, ok := rig.Sub.Advertised()
			if !ok || f.KeepsEnded != c.keep {
				t.Fatalf("Advertised = %+v, %v; want KeepsEnded %v", f, ok, c.keep)
			}
		})
	}
}

// A runner's advertised facts carry its own disk word and drive support, and the remote substrate keeps
// an ended sandbox.
func TestAdvertisedCarriesDiskWordKeepAndDrives(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	data, err := json.Marshal(runnerwire.Caps{Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1},
		EphemeralDiskEnforcement: types.StorageEnforcementEviction, UserDrives: true}})
	if err != nil {
		t.Fatal(err)
	}
	rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	f, ok := rig.Sub.Advertised()
	if !ok || f.EphemeralDiskEnforcement != types.StorageEnforcementEviction || !f.KeepsEnded || !f.UserDrives {
		t.Fatalf("Advertised = %+v, %v", f, ok)
	}
}

// A runner that does not advertise extra containers (every runner older than 0.11) is refused a spec carrying
// them before anything is sent; one that does is not refused.
func TestCreateSandboxRefusesExtraContainersWithoutTheCap(t *testing.T) {
	for _, c := range []struct {
		name   string
		extras bool
	}{
		{"caps without the flag", false},
		{"caps with the flag", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			data, err := json.Marshal(runnerwire.Caps{Support: substrate.ClassSupport{
				Classes: []types.ConfinementClass{types.CC1}, ExtraContainers: c.extras}})
			if err != nil {
				t.Fatal(err)
			}
			rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
			spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1,
				Containers: []runner.ExtraContainer{{Name: "db", Image: "db@sha256:abc", CPUMillis: 100, MemoryMiB: 64}}}
			_, err = rig.Sub.CreateSandbox(ctxT(t), spec)
			if got := errors.Is(err, runner.ErrExtraContainersUnsupported); got == c.extras {
				t.Fatalf("errors.Is(ErrExtraContainersUnsupported) = %v with extras=%v; err = %v", got, c.extras, err)
			}
		})
	}
}

// A registered runner never hosts a proxied extra: it would run it in the agent's pod, shared. The refusal comes
// before anything is sent, whatever the runner advertises.
func TestCreateSandboxRefusesProxiedExtraContainers(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	data, err := json.Marshal(runnerwire.Caps{Support: substrate.ClassSupport{
		Classes: []types.ConfinementClass{types.CC1}, ExtraContainers: true, ProxiedExtraContainers: true}})
	if err != nil {
		t.Fatal(err)
	}
	rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1,
		Containers: []runner.ExtraContainer{{Name: "db", Image: "db@sha256:abc", CPUMillis: 100, MemoryMiB: 64, Network: types.ExtraNetworkProxied}}}
	if _, err = rig.Sub.CreateSandbox(ctxT(t), spec); !errors.Is(err, runner.ErrExtraContainersUnsupported) {
		t.Fatalf("a proxied extra: err = %v, want ErrExtraContainersUnsupported", err)
	}
}

// A k8s runner's runs namespaces reach the placement facts, in the order it advertised them; an older
// runner says none.
func TestAdvertisedCarriesTheRunsNamespaces(t *testing.T) {
	for _, c := range []struct {
		name string
		caps string
		want []string
	}{
		{"two namespaces", `{"support":{"Classes":["CC1"]},"runs_namespaces":["wardyn-runs","team-a"]}`, []string{"wardyn-runs", "team-a"}},
		{"older runner", `{"support":{"Classes":["CC1"]},"version":"0.9.3"}`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: []byte(c.caps)})
			f, ok := rig.Sub.Advertised()
			if !ok || !slices.Equal(f.RunsNamespaces, c.want) {
				t.Fatalf("Advertised = %+v, %v; want RunsNamespaces %v", f, ok, c.want)
			}
		})
	}
}

func TestCreateSandboxRoundTripWaitingEventsBeforeReturn(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	var details []string
	sb, spec := create(t, rig, func(s *runner.SandboxSpec) {
		s.OnWaiting = func(d string) { details = append(details, d) } // unsynchronised: the caller's goroutine, under -race
		s.Labels = map[string]string{"k": "v"}
		s.Resources = runner.Resources{CPUMillis: 1500}
		s.SecretEnv = map[string]string{"TOKEN": placement.ResidentPlaceholder(uuid.New())}
	})
	if !strings.HasPrefix(sb.Ref, "runner:"+rid+"/") {
		t.Fatalf("ref %q is not prefixed with the runner", sb.Ref)
	}
	if len(details) != 2 || details[0] != "pulling image" || details[1] != "starting sandbox" {
		t.Fatalf("waiting reports = %v", details)
	}
	got := rig.Fake.Created[0]
	if got.RunID != spec.RunID || got.Labels["k"] != "v" || got.Resources.CPUMillis != 1500 || got.SecretEnv["TOKEN"] != spec.SecretEnv["TOKEN"] {
		t.Fatalf("the spec did not round-trip: %+v", got)
	}
}

func TestCreateSandboxRefusesAClassTheRunnerDoesNotOffer(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	_, err := rig.Sub.CreateSandbox(ctxT(t), runner.SandboxSpec{RunID: uuid.New(), ConfinementClass: types.CC3})
	if err == nil || len(rig.Fake.Created) != 0 {
		t.Fatalf("CC3 create = %v, created %d", err, len(rig.Fake.Created))
	}
}

func TestExecWaitStatusRoundTripAndTypedErrors(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	rig.Fake.ExitCode = 42
	sb, _ := create(t, rig, nil)
	ctx := ctxT(t)

	if _, err := rig.Sub.Wait(ctx, sb.Ref); !errors.Is(err, runner.ErrExecNeverStarted) {
		t.Fatalf("Wait before Exec = %v, want ErrExecNeverStarted", err)
	}
	id, err := rig.Sub.Exec(ctx, sb.Ref, []string{"agent"})
	if err != nil || !strings.HasPrefix(id, "exec-") {
		t.Fatalf("Exec = %q, %v", id, err)
	}
	if code, err := rig.Sub.Wait(ctx, sb.Ref); err != nil || code != 42 {
		t.Fatalf("Wait = %d, %v", code, err)
	}
	st, err := rig.Sub.Status(ctx, sb.Ref)
	if err != nil || st.State != types.RunRunning {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	if st, err = rig.Sub.AgentStatus(ctx, sb.Ref, id); err != nil || st.State != types.RunRunning {
		t.Fatalf("AgentStatus = %+v, %v", st, err)
	}
	if err := rig.Sub.KillSandbox(ctx, sb.Ref); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if _, err := rig.Sub.Status(ctx, sb.Ref); !errors.Is(err, runner.ErrSandboxGone) {
		t.Fatalf("Status after kill = %v, want ErrSandboxGone", err)
	}
}

func TestAttachRoundTrip(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	sess, err := rig.Sub.Attach(ctxT(t), sb.Ref, runner.AttachOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Write([]byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	n, err := io.ReadAtLeast(sess, buf, 3)
	if err != nil || string(buf[:n]) != "ls\n" {
		t.Fatalf("pty echo = %q, %v", buf[:n], err)
	}
	if err := sess.Resize(ctxT(t), 120, 40); err != nil {
		t.Fatal(err)
	}
	if len(rig.Fake.Resizes) != 1 || rig.Fake.Resizes[0] != [2]uint16{120, 40} {
		t.Fatalf("resizes = %v", rig.Fake.Resizes)
	}
	// Close resets the stream only: the sandbox is still there.
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.Sub.Status(ctxT(t), sb.Ref); err != nil {
		t.Fatalf("the sandbox did not survive the session's Close: %v", err)
	}
	if _, err := rig.Sub.Attach(ctxT(t), "runner:other/x", runner.AttachOptions{}); !errors.Is(err, remote.ErrForeignRef) {
		t.Fatalf("a foreign ref = %v", err)
	}
}

// A stream's controls stay on the session that opened it: once a reconnect replaces that session, a
// resize on the old pty or the old exec fails and reaches nothing on the new session, whose streams
// may reuse the old ids, while the new session's own streams work.
func TestStreamControlsStayOnTheirSession(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	oldPty, err := rig.Sub.Attach(ctxT(t), sb.Ref, runner.AttachOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	oldExec, err := rig.Sub.ExecStream(ctxT(t), sb.Ref, runner.ExecSpec{Argv: []string{"sh"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	rig.Connect(t)
	curPty, err := rig.Sub.Attach(ctxT(t), sb.Ref, runner.AttachOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	curExec, err := rig.Sub.ExecStream(ctxT(t), sb.Ref, runner.ExecSpec{Argv: []string{"sh"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := oldPty.Resize(ctxT(t), 120, 40); err == nil {
		t.Error("a resize on the replaced session's pty succeeded")
	}
	if err := oldExec.Resize(130, 50); err == nil {
		t.Error("a resize on the replaced session's exec succeeded")
	}
	if err := curPty.Resize(ctxT(t), 100, 30); err != nil {
		t.Fatal(err)
	}
	if err := curExec.Resize(90, 20); err != nil {
		t.Fatal(err)
	}
	if got := rig.Fake.Resizes; len(got) != 2 || got[0] != [2]uint16{100, 30} || got[1] != [2]uint16{90, 20} {
		t.Fatalf("resizes = %v, want only the current session's two", got)
	}
	_ = oldExec.Close()
	if err := curExec.Resize(91, 21); err != nil {
		t.Fatalf("the current exec after the old one closed: %v", err)
	}
	_ = oldPty.Close()
	_ = curPty.Close()
	_ = curExec.Close()
}

func TestExecStreamRoundTrip(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	rig.Fake.ExitCode = 3
	sb, _ := create(t, rig, nil)
	es, err := rig.Sub.ExecStream(ctxT(t), sb.Ref, runner.ExecSpec{Argv: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); io.Copy(&stderr, es.Stderr) }() // drained concurrently, as ExecSession requires
	if _, err := es.Stdin.Write([]byte("hello stream")); err != nil {
		t.Fatal(err)
	}
	if err := es.Stdin.Close(); err != nil { // half-close: stdout must stay readable
		t.Fatal(err)
	}
	out, err := io.ReadAll(es.Stdout)
	if err != nil || string(out) != "hello stream" {
		t.Fatalf("stdout = %q, %v", out, err)
	}
	if code, err := es.Wait(); err != nil || code != 3 {
		t.Fatalf("Wait = %d, %v", code, err)
	}
	wg.Wait()
	if stderr.String() != "argv:cat\n" {
		t.Fatalf("stderr = %q", stderr.String())
	}
	if err := es.Resize(10, 20); err != nil {
		t.Fatal(err)
	}
	_ = es.Close()
}

func TestExecStreamTTYHasNoStderrStream(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	es, err := rig.Sub.ExecStream(ctxT(t), sb.Ref, runner.ExecSpec{Argv: []string{"sh"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close()
	if es.Stderr != nil {
		t.Fatal("a TTY exec has one merged stream")
	}
}

type lockedBuf struct {
	mu   sync.Mutex
	b    bytes.Buffer
	done chan struct{}
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) BeginDrain()    {}
func (l *lockedBuf) EndDrain(error) { close(l.done) }

func TestExecOutputStreamsIntoTheCallersWriter(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	w := &lockedBuf{done: make(chan struct{})}
	sb, _ := create(t, rig, func(s *runner.SandboxSpec) { s.ExecOutput = w })
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the output drain never ended")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.b.String() != "agent output of fake-"+strings.TrimPrefix(sb.Ref, "runner:"+rid+"/fake-")+"\n" {
		t.Fatalf("output = %q", w.b.String())
	}
}

func TestOptionalVerbsRoundTrip(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	ctx := ctxT(t)
	local := strings.TrimPrefix(sb.Ref, "runner:"+rid+"/")
	for name, err := range map[string]error{
		"end":        rig.Sub.EndSandbox(ctx, sb.Ref),
		"stop_proxy": rig.Sub.StopProxy(ctx, sb.Ref),
		"can":        rig.Sub.CanReplaceProxy(ctx, sb.Ref),
		"replace":    rig.Sub.ReplaceProxy(ctx, sb.Ref, []byte(`{"stripped":true}`)),
		"ensure":     rig.Sub.EnsureProxyImage(ctx),
		"start":      rig.Sub.StartSandbox(ctx, sb.Ref),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, verb := range []string{"end", "stop_proxy", "can_replace", `replace_proxy {"stripped":true}`, "start"} {
		if !rig.Fake.Called(verb, local) {
			t.Errorf("the runner never saw %q", verb)
		}
	}
	if !rig.Fake.Called("ensure_proxy_image", "") {
		t.Error("the runner never saw ensure_proxy_image")
	}
	if got := rig.Sub.ProbeSubstrate(ctx); got != runner.SubstrateOK {
		t.Errorf("ProbeSubstrate = %q", got)
	}
	p, err := rig.Sub.ProbeDrive(ctx, types.DriveMount{})
	if err != nil || p.Result != runner.DriveProbeReadable {
		t.Errorf("ProbeDrive = %+v, %v", p, err)
	}
	var out bytes.Buffer
	if err := rig.Sub.RecoverOutput(ctx, sb.Ref, &out); err != nil || out.String() != "recovered "+local {
		t.Errorf("RecoverOutput = %q, %v", out.String(), err)
	}
	if err := rig.Sub.StopSandbox(ctx, sb.Ref); err != nil {
		t.Errorf("Stop: %v", err)
	}
}

func TestSweepIsTwoCallsBecauseAFuncCannotCrossTheWire(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	keep, drop := uuid.New(), uuid.New()
	rig.Fake.Orphans = []uuid.UUID{keep, drop}
	n, err := rig.Sub.SweepOrphanedSandboxes(ctxT(t), time.Minute, func(id uuid.UUID) bool { return id == drop })
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v", n, err)
	}
	if len(rig.Fake.Orphans) != 1 || rig.Fake.Orphans[0] != keep {
		t.Fatalf("the runner removed the wrong runs: %v", rig.Fake.Orphans)
	}
}

func TestTeardownWhileOfflineIsQueuedNotFailed(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	rig.Org.Drop()
	waitOffline(t, rig)
	ctx := ctxT(t)

	if err := rig.Sub.KillSandbox(ctx, sb.Ref); !errors.Is(err, runner.ErrPendingOnRunner) {
		t.Fatalf("offline Kill = %v, want ErrPendingOnRunner", err)
	}
	if err := rig.Sub.StopSandbox(ctx, sb.Ref); !errors.Is(err, runner.ErrPendingOnRunner) {
		t.Fatalf("offline Stop = %v, want ErrPendingOnRunner", err)
	}
	if err := rig.Sub.StopProxy(ctx, sb.Ref); !errors.Is(err, runner.ErrPendingOnRunner) {
		t.Fatalf("offline StopProxy = %v, want ErrPendingOnRunner", err)
	}
	want := []string{"kill " + sb.Ref, "end " + sb.Ref, "stop_proxy " + sb.Ref}
	if got := rig.Queued(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("queued = %v, want %v", got, want)
	}
	// Reads never guess: offline is offline.
	if _, err := rig.Sub.Status(ctx, sb.Ref); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("offline Status = %v", err)
	}
	if _, err := rig.Sub.Classes(ctx); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("offline Classes = %v", err)
	}
	if _, err := rig.Sub.CreateSandbox(ctx, runner.SandboxSpec{RunID: uuid.New()}); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("offline create = %v", err)
	}
	if got := rig.Sub.ProbeSubstrate(ctx); got != runner.SubstrateUnreachable {
		t.Fatalf("offline ProbeSubstrate = %q", got)
	}
	// Reconnect: calls work again on a fresh session.
	rig.Connect(t)
	if _, err := rig.Sub.Status(ctx, sb.Ref); err != nil {
		t.Fatalf("Status after reconnect: %v", err)
	}
}

// A runner that said it cannot keep an ended sandbox (a Kubernetes runner) is never queued an end it can
// only refuse: offline, a stop is queued as a kill, and an end answers ErrEndUnsupported, queuing nothing.
func TestTeardownWhileOfflineQueuesNoEndForARunnerThatCannotKeep(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: []byte(`{"support":{"Classes":["CC1"]},"version":"0.10.0","ends_unkept":true}`)})
	rig.Org.Drop()
	waitOffline(t, rig)
	ctx := ctxT(t)

	if err := rig.Sub.EndSandbox(ctx, sb.Ref); !errors.Is(err, runner.ErrEndUnsupported) {
		t.Fatalf("offline End = %v, want ErrEndUnsupported", err)
	}
	if err := rig.Sub.StopSandbox(ctx, sb.Ref); !errors.Is(err, runner.ErrPendingOnRunner) {
		t.Fatalf("offline Stop = %v, want ErrPendingOnRunner", err)
	}
	want := []string{"kill " + sb.Ref}
	if got := rig.Queued(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("queued = %v, want %v", got, want)
	}
}

func TestWaitAcrossALinkDropIsRunnerOffline(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	if _, err := rig.Sub.Exec(ctxT(t), sb.Ref, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	rig.Org.SetDelay(200 * time.Millisecond)
	errc := make(chan error, 1)
	go func() { _, err := rig.Sub.Wait(ctxT(t), sb.Ref); errc <- err }()
	time.Sleep(50 * time.Millisecond)
	rig.Org.Drop()
	if err := <-errc; !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("Wait across a drop = %v, want ErrRunnerOffline", err)
	}
}

func waitOffline(t *testing.T, rig *runnertest.Rig) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for rig.Link.Online() {
		if time.Now().After(deadline) {
			t.Fatal("the link never went offline")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// DeliverResident is the only road for a resident value; a CreateSandbox that
// would carry one is refused before anything is sent.
func TestCreateSandboxNeverCarriesAResidentValue(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	run, grant := uuid.New(), uuid.New()
	const secret = "s3cr3t-resident-value"
	if err := rig.Sub.DeliverResident(ctxT(t), runnerwire.DeliverResidentArgs{RunID: run, GrantID: grant, Kind: "env_secret", Value: secret, NotAfter: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := rig.Server.Resident[run]; len(got) != 1 || got[0].Value != secret || got[0].GrantID != grant {
		t.Fatalf("the runner's keystore did not receive the value: %+v", got)
	}

	// The spec names the grant by placeholder: sent.
	ok := runner.SandboxSpec{RunID: run, Image: "img", ConfinementClass: types.CC1, SecretEnv: map[string]string{"TOKEN": placement.ResidentPlaceholder(grant)}}
	sb, err := rig.Sub.CreateSandbox(ctxT(t), ok)
	if err != nil {
		t.Fatalf("a placeholder spec was refused: %v", err)
	}
	if blob := marshalSent(t, rig, run); strings.Contains(blob, secret) {
		t.Fatalf("the CreateSandbox payload carries the resident value: %s", blob)
	}
	_ = sb

	// A spec that carries the value itself is refused; no create reaches the runner.
	before := len(rig.Fake.Created)
	leak := ok
	leak.RunID = run
	leak.SecretEnv = map[string]string{"TOKEN": secret}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), leak); !errors.Is(err, remote.ErrResidentLeak) {
		t.Fatalf("a spec carrying the resident value = %v, want ErrResidentLeak", err)
	}
	if len(rig.Fake.Created) != before {
		t.Fatal("the leaking create reached the runner")
	}

	if err := rig.Sub.EraseResident(ctxT(t), run); err != nil {
		t.Fatal(err)
	}
	if len(rig.Server.Erased) != 1 || len(rig.Server.Resident[run]) != 0 {
		t.Fatal("the runner did not erase the run's resident values")
	}
}

// marshalSent is the CreateSandbox spec the runner received, re-marshalled: what crossed the wire.
func marshalSent(t *testing.T, rig *runnertest.Rig, run uuid.UUID) string {
	t.Helper()
	for _, s := range rig.Fake.Created {
		if s.RunID == run {
			b, err := runnerwire.Marshal(runnerwire.CreateSandboxArgs{Spec: s})
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
	}
	t.Fatal("no create seen")
	return ""
}

// The optional-interface list is closed (design §3.4): anything not implemented
// is refused by the capability intersection, never half-served.
func TestOptionalInterfaceListIsPinned(t *testing.T) {
	var s any = remote.New(rid, &remote.Link{}, remote.Options{})
	implemented := map[string]bool{
		"SandboxEnder":    asserts[runner.SandboxEnder](s),
		"ProxyStopper":    asserts[runner.ProxyStopper](s),
		"ProxyReviver":    asserts[runner.ProxyReviver](s),
		"SandboxStarter":  asserts[runner.SandboxStarter](s),
		"SubstrateProber": asserts[runner.SubstrateProber](s),
		"DriveProber":     asserts[runner.DriveProber](s),
		"OutputRecoverer": asserts[runner.OutputRecoverer](s),
		"Sweeper": asserts[interface {
			SweepOrphanedSandboxes(context.Context, time.Duration, func(uuid.UUID) bool) (int, error)
		}](s),
	}
	unsupported := map[string]bool{
		"Freezer":         asserts[runner.Freezer](s),
		"ActivitySampler": asserts[runner.ActivitySampler](s),
		"ImageChecker":    asserts[runner.ImageChecker](s),
		"ImageRemover":    asserts[runner.ImageRemover](s),
		"DriveReclaimer":  asserts[runner.DriveReclaimer](s),
		"FitChecker":      asserts[runner.FitChecker](s),
	}
	for name, has := range implemented {
		if !has {
			t.Errorf("%s is on the 0.9 list and not implemented", name)
		}
	}
	for name, has := range unsupported {
		if has {
			t.Errorf("%s must stay unsupported in 0.9 (design §3.4)", name)
		}
	}
	if len(implemented) != 8 || len(unsupported) != 6 {
		t.Fatal("the design lists eight implemented and six unsupported")
	}
}

func asserts[T any](v any) bool { _, ok := v.(T); return ok }

func deliver(t *testing.T, rig *runnertest.Rig, run uuid.UUID, value string) {
	t.Helper()
	if err := rig.Sub.DeliverResident(ctxT(t), runnerwire.DeliverResidentArgs{RunID: run, GrantID: uuid.New(), Kind: "file_secret", Value: value, NotAfter: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
}

// A file_secret resident value rides ManagedFile.Content, a []byte that marshals as base64:
// the guard compares leaves, so the encoding hides nothing.
func TestResidentGuardSeesManagedFileContent(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	run := uuid.New()
	const secret = "file-secret-value"
	deliver(t, rig, run, secret)
	spec := runner.SandboxSpec{RunID: run, Image: "img", ConfinementClass: types.CC1,
		ManagedFiles: []runner.ManagedFile{{Path: "/etc/x", Content: []byte(secret)}}}
	before := len(rig.Fake.Created)
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); !errors.Is(err, remote.ErrResidentLeak) {
		t.Fatalf("a spec carrying the value as file content = %v, want ErrResidentLeak", err)
	}
	if len(rig.Fake.Created) != before {
		t.Fatal("the leaking create reached the runner")
	}
	// A value inside a map and one with a trailing newline are caught too.
	for name, mut := range map[string]func(*runner.SandboxSpec){
		"map value": func(s *runner.SandboxSpec) { s.Env = map[string]string{"K": secret} },
		"trailing nl": func(s *runner.SandboxSpec) {
			s.ManagedFiles = []runner.ManagedFile{{Path: "/x", Content: []byte(secret + "\n")}}
		},
		"nested label":   func(s *runner.SandboxSpec) { s.Labels = map[string]string{"a": secret} },
		"proxy injected": func(s *runner.SandboxSpec) { s.ProxyConfig.RunToken = secret },
	} {
		sp := runner.SandboxSpec{RunID: run, Image: "img", ConfinementClass: types.CC1}
		mut(&sp)
		if _, err := rig.Sub.CreateSandbox(ctxT(t), sp); !errors.Is(err, remote.ErrResidentLeak) {
			t.Errorf("%s: %v, want ErrResidentLeak", name, err)
		}
	}
}

// A short value must not refuse an innocent spec: leaves are compared whole, never as substrings.
func TestResidentGuardHasNoSubstringFalsePositive(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	run := uuid.New()
	deliver(t, rig, run, "img")
	spec := runner.SandboxSpec{RunID: run, Image: "registry.example/image:1", ConfinementClass: types.CC1,
		Labels: map[string]string{"wardyn.img": "imgs"}}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("a spec merely containing the short value was refused: %v", err)
	}
}

func TestEraseResidentForgetsTheDigests(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	run := uuid.New()
	deliver(t, rig, run, "gone-after-erase")
	if err := rig.Sub.EraseResident(ctxT(t), run); err != nil {
		t.Fatal(err)
	}
	spec := runner.SandboxSpec{RunID: run, Image: "gone-after-erase", ConfinementClass: types.CC1}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("after erase the guard still holds the value: %v", err)
	}
}

// WorkloadStatus reaches the runner as sent; a status outside the wire's bounds is refused before any call.
func TestWorkloadStatusReachesTheRunner(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	a := runnerwire.WorkloadStatusArgs{Namespace: "team-a", Name: "web", UID: "uid-web", ObservedGeneration: 3, Phase: runnerwire.WorkloadPhaseRunning, RunID: uuid.NewString()}
	if err := rig.Sub.WorkloadStatus(ctxT(t), a); err != nil {
		t.Fatal(err)
	}
	if got := rig.Fake.WorkloadStatuses(); len(got) != 1 || got[0] != a {
		t.Fatalf("runner saw %+v, want [%+v]", got, a)
	}
	bad := a
	bad.Phase = "Sleeping"
	if err := rig.Sub.WorkloadStatus(ctxT(t), bad); !errors.Is(err, runnerwire.ErrBadFrame) {
		t.Fatalf("unknown phase = %v, want ErrBadFrame", err)
	}
	if got := rig.Fake.WorkloadStatuses(); len(got) != 1 {
		t.Fatalf("a refused status reached the runner: %+v", got)
	}
}

func waitStreams(t *testing.T, rig *runnertest.Rig, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		org, run := rig.Streams()
		if org == want && run == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("streams org=%d runner=%d, want %d on both", org, run, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// N1: a finished output stream is released on both peers. Without it every run
// leaks one, and past MaxStreams the session refuses every OPEN.
func TestFinishedOutputStreamsAreReleasedOnBothPeers(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	for range runnerwire.MaxStreams + 40 {
		w := &lockedBuf{done: make(chan struct{})}
		create(t, rig, func(s *runner.SandboxSpec) { s.ExecOutput = w })
		select {
		case <-w.done:
		case <-time.After(5 * time.Second):
			t.Fatal("the output drain never ended")
		}
	}
	waitStreams(t, rig, 0)
	// The session still opens streams: nothing is counting the finished ones.
	sb, _ := create(t, rig, nil)
	sess, err := rig.Sub.Attach(ctxT(t), sb.Ref, runner.AttachOptions{})
	if err != nil {
		t.Fatalf("Attach after %d output streams: %v", runnerwire.MaxStreams+40, err)
	}
	_ = sess.Close()
}

// A caps event with no capacity in it (as a runner that cannot read its engine sends) or a zero one is a
// capacity the runner did not report: unknown, so a sized run is never held to a bound of nothing, while
// a reported capacity still bounds it.
func TestAdvertisedCapacityIsUnknownUntilBothSizesAreReported(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	for _, c := range []placement.Capacity{{}, {CPUMillisMax: 4000}, {MemoryMiBMax: 8192}} {
		data, err := json.Marshal(runnerwire.Caps{Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}}, Capacity: c})
		if err != nil {
			t.Fatal(err)
		}
		rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
		if f, ok := rig.Sub.Advertised(); !ok || f.CapacityAdvertised {
			t.Fatalf("caps capacity %+v = advertised %+v, %v; want facts with the capacity unknown", c, f, ok)
		}
	}
	data, _ := json.Marshal(runnerwire.Caps{Capacity: placement.Capacity{CPUMillisMax: 4000, MemoryMiBMax: 8192}})
	rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	if f, _ := rig.Sub.Advertised(); !f.CapacityAdvertised || f.CPUMillisMax != 4000 || f.MemoryMiBMax != 8192 {
		t.Fatalf("a reported capacity = %+v, want it advertised", f)
	}
}

// A recovery copy from a runner that never ends its side stops with the caller's context, instead of
// holding its goroutine and stream slot until the runner's copy ends.
func TestRecoverOutputEndsWithTheCallersContext(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	rig.Fake.RecoverHold = make(chan struct{})
	t.Cleanup(func() { close(rig.Fake.RecoverHold) })
	ctx, cancel := context.WithTimeout(ctxT(t), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rig.Sub.RecoverOutput(ctx, sb.Ref, io.Discard) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RecoverOutput = %v, want the context's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RecoverOutput outlived its context")
	}
}
