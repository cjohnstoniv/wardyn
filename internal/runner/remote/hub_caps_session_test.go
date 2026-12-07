// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// capsRig is a hub and a Substrate that runner clients connect to over loopback; event is the admission check's
// last step (Admission.Event), where a test can hold one session's callback.
type capsRig struct {
	ctx     context.Context
	hub     *Hub
	link    *Link
	sub     *Substrate
	row     types.Runner
	key     ed25519.PrivateKey
	hubDone chan error
	serving *sync.WaitGroup
}

func newCapsRig(t *testing.T, event func(context.Context, runnerwire.Event) error) *capsRig {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var serving sync.WaitGroup
	t.Cleanup(func() { cancel(); serving.Wait() })
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := &capsRig{ctx: ctx, key: key, hubDone: make(chan error, 8), link: &Link{},
		row: types.Runner{ID: uuid.New(), PublicKey: pub, OrgURLSHA256: federation.OrgURLSHA256("https://org.example"), State: types.RunnerClaimed}}
	r.sub = New(r.row.ID.String(), r.link, Options{})
	r.hub = NewHub(ctx, HubConfig{OrgURL: "https://org.example", Lookup: func(context.Context, uuid.UUID) (types.Runner, error) { return r.row, nil },
		Admit: func(context.Context, types.Runner) (Admission, error) {
			return Admission{Substrate: r.sub, Link: r.link,
				Pending:        func(context.Context) ([]runnerwire.PendingAction, error) { return nil, nil },
				BeginInventory: func(context.Context, string) error { return nil },
				StatePage:      func(context.Context, string, runnerwire.StatePage) error { return nil },
				Event:          event,
			}, nil
		},
	})
	t.Cleanup(r.hub.Close)
	r.serving = &serving
	return r
}

// capsClient is one runner client of the rig: a new client has no session to resume, so its first connect is fresh;
// its next connect after the first ends is a resume.
type capsClient struct {
	client  *runnerwire.Client
	online  chan *runnerwire.Peer
	resumed chan bool
	done    chan error
}

func (r *capsRig) newSession(t *testing.T) *capsClient {
	t.Helper()
	s := &capsClient{online: make(chan *runnerwire.Peer, 2), resumed: make(chan bool, 2), done: make(chan error, 2)}
	var err error
	s.client, err = runnerwire.NewClient(runnerwire.ClientConfig{OrgURL: "https://org.example", RunnerID: r.row.ID.String(), PrivateKey: r.key,
		Hooks: sessionHooks(s.online, s.resumed),
		Dial: func(ctx context.Context) (runnerwire.Conn, error) {
			org, run := runnerwire.Loopback()
			r.serving.Go(func() { r.hubDone <- r.hub.Serve(ctx, org, r.row.ID) })
			return run, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// connect connects s and returns its runner peer once the runner is online, and whether the session resumed.
func (r *capsRig) connect(t *testing.T, s *capsClient) (*runnerwire.Peer, bool) {
	t.Helper()
	go func() { s.done <- s.client.Connect(r.ctx) }()
	p := awaitValue(t, r.ctx, s.online)
	resumed := awaitValue(t, r.ctx, s.resumed)
	waitOnline(t, r.ctx, r.link)
	waitHubOnline(t, r.ctx, r.hub, r.row.ID)
	return p, resumed
}

// end closes the runner's peer and waits for both ends of the session to finish.
func (r *capsRig) end(t *testing.T, s *capsClient, p *runnerwire.Peer) {
	t.Helper()
	p.Close()
	_ = awaitValue(t, r.ctx, s.done)
	_ = awaitValue(t, r.ctx, r.hubDone)
}

func capsEvent(t *testing.T, proxySettings ...string) runnerwire.Event {
	t.Helper()
	data, err := runnerwire.Marshal(runnerwire.Caps{Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}},
		Version: "test", ProxySettings: proxySettings})
	if err != nil {
		t.Fatal(err)
	}
	return runnerwire.Event{Kind: runnerwire.EventCaps, Data: data}
}

// capsReach waits until the substrate serves caps that satisfy is.
func (r *capsRig) capsReach(t *testing.T, is func(runnerwire.Caps) bool) {
	t.Helper()
	for {
		if c, ok := r.sub.Caps(); ok && is(c) {
			return
		}
		select {
		case <-r.ctx.Done():
			t.Fatal("the caps never arrived:", r.ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

func vmProxySpec() runner.SandboxSpec {
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	spec.ProxyConfig.VM = true
	return spec
}

func hasProxySetting(c runnerwire.Caps) bool { return len(c.ProxySettings) != 0 }

// requireNoCapsYet fails unless the substrate serves no caps and a create is refused for want of them.
func (r *capsRig) requireNoCapsYet(t *testing.T) {
	t.Helper()
	if c, ok := r.sub.Caps(); ok {
		t.Fatalf("the substrate still serves caps %+v", c)
	}
	_, err := r.sub.CreateSandbox(r.ctx, vmProxySpec())
	if !errors.Is(err, runner.ErrRunnerOffline) || err == nil || !strings.Contains(err.Error(), "no capabilities reported yet") {
		t.Fatalf("create = %v, want it refused as no capabilities reported yet", err)
	}
}

// A runner that reconnects as a fresh session is judged on the caps that session reports, never on the previous
// session's: until it reports, a create is refused, and fewer proxy settings than before are honoured.
func TestHubFreshSessionForgetsThePreviousSessionsCaps(t *testing.T) {
	r := newCapsRig(t, func(context.Context, runnerwire.Event) error { return nil })
	s1 := r.newSession(t)
	p1, resumed := r.connect(t, s1)
	if resumed {
		t.Fatal("first session resumed")
	}
	if err := p1.Event(r.ctx, capsEvent(t, runnerwire.ProxySettingVM)); err != nil {
		t.Fatal(err)
	}
	r.capsReach(t, hasProxySetting)
	r.end(t, s1, p1)

	s2 := r.newSession(t)
	p2, resumed := r.connect(t, s2)
	if resumed {
		t.Fatal("a new client resumed")
	}
	r.requireNoCapsYet(t)

	if err := p2.Event(r.ctx, capsEvent(t)); err != nil {
		t.Fatal(err)
	}
	r.capsReach(t, func(c runnerwire.Caps) bool { return !hasProxySetting(c) })
	_, err := r.sub.CreateSandbox(r.ctx, vmProxySpec())
	var pe *ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingVM {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingVM)
	}
}

// A callback of a replaced session that passed its admission check and then stalled never publishes its caps
// after the replacement attached.
func TestHubRetiredSessionsLateCapsAreDropped(t *testing.T) {
	held, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var capsSeen atomic.Int32
	r := newCapsRig(t, func(_ context.Context, ev runnerwire.Event) error {
		if ev.Kind == runnerwire.EventCaps && capsSeen.Add(1) == 1 {
			close(held)
			<-release
			close(returned)
		}
		return nil
	})
	s1 := r.newSession(t)
	p1, _ := r.connect(t, s1)
	if err := p1.Event(r.ctx, capsEvent(t, runnerwire.ProxySettingVM)); err != nil {
		t.Fatal(err)
	}
	awaitValue(t, r.ctx, held)
	// The org drops the first session while its callback is held: Hub.start refuses a new connection while the
	// old one is online, so the replacement attaches only once it is down.
	r.link.Close()
	_ = awaitValue(t, r.ctx, s1.done)
	_ = awaitValue(t, r.ctx, r.hubDone)

	s2 := r.newSession(t)
	if _, resumed := r.connect(t, s2); resumed {
		t.Fatal("a new client resumed")
	}
	close(release)
	awaitValue(t, r.ctx, returned)
	// The old callback publishes (or drops) right after the check returns; give it the time it needs.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if c, ok := r.sub.Caps(); ok {
			t.Fatalf("the retired session's caps were published: %+v", c)
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.requireNoCapsYet(t)
}

// A resumed session is the same runner process: the caps it reported stay, and its own later caps replace them.
func TestHubResumedSessionKeepsCaps(t *testing.T) {
	r := newCapsRig(t, func(context.Context, runnerwire.Event) error { return nil })
	s := r.newSession(t)
	p, resumed := r.connect(t, s)
	if resumed {
		t.Fatal("first session resumed")
	}
	if err := p.Event(r.ctx, capsEvent(t, runnerwire.ProxySettingVM)); err != nil {
		t.Fatal(err)
	}
	r.capsReach(t, hasProxySetting)
	r.end(t, s, p)

	p, resumed = r.connect(t, s)
	if !resumed {
		t.Fatal("the reconnect did not resume")
	}
	if c, ok := r.sub.Caps(); !ok || !hasProxySetting(c) {
		t.Fatalf("a resumed session lost the caps: %+v, %v", c, ok)
	}
	if err := p.Event(r.ctx, capsEvent(t)); err != nil {
		t.Fatal(err)
	}
	r.capsReach(t, func(c runnerwire.Caps) bool { return !hasProxySetting(c) })
	r.end(t, s, p)
}

// A session attached without the hub (Link.AttachSession, then Start and Ready) is fresh: it starts with no caps,
// and the caps it reports publish.
func TestAttachSessionStartsWithNoCapsAndPublishesItsOwn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	r := &capsRig{ctx: ctx, link: link, sub: New("runner-1", link, Options{})}
	attach := func() *runnerwire.Peer {
		org, run := runnerwire.Loopback()
		peer := link.AttachSession(org, runnerwire.PeerConfig{})
		if err := peer.Start(ctx, 0); err != nil {
			t.Fatal(err)
		}
		if err := link.Ready(peer); err != nil {
			t.Fatal(err)
		}
		runnerPeer := runnerwire.NewPeer(run, runnerwire.PeerConfig{})
		go func() { _ = runnerPeer.Run(ctx) }()
		t.Cleanup(func() { peer.Close(); runnerPeer.Close() })
		return runnerPeer
	}
	first := attach()
	if err := first.Event(ctx, capsEvent(t, runnerwire.ProxySettingVM)); err != nil {
		t.Fatal(err)
	}
	r.capsReach(t, hasProxySetting)

	second := attach()
	r.requireNoCapsYet(t)
	if err := second.Event(ctx, capsEvent(t)); err != nil {
		t.Fatal(err)
	}
	r.capsReach(t, func(c runnerwire.Caps) bool { return !hasProxySetting(c) })
}
