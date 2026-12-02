// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// withoutSetting is every proxy setting this build carries but setting: an older runner's caps.
func withoutSetting(setting string) []string {
	return slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == setting })
}

// outageSpec sets strict outage terms, which a runner without the outage setting would decode away.
func outageSpec() runner.SandboxSpec {
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	spec.ProxyConfig.Outage = &proxy.OutageConfig{AllowanceS: 1800, Strict: true}
	return spec
}

// boundSession is one runner session attached as the hub attaches one (AttachSession, Start, Ready), its runner
// counting each method that reached it.
type boundSession struct {
	org   *runnerwire.Peer
	mu    sync.Mutex
	calls map[string]int
}

func (b *boundSession) reached(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[method]
}

// attachBound attaches a fresh session to link whose runner reports caps naming settings and answers creates and
// proxy replacements.
func attachBound(t *testing.T, ctx context.Context, sub *Substrate, link *Link, settings []string) *boundSession {
	t.Helper()
	b := &boundSession{calls: map[string]int{}}
	org, run := runnerwire.Loopback()
	b.org = link.AttachSession(org, runnerwire.PeerConfig{})
	if err := b.org.Start(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := link.Ready(b.org); err != nil {
		t.Fatal(err)
	}
	runnerEnd := runnerwire.NewPeer(run, runnerwire.PeerConfig{OnCall: func(_ context.Context, _ uint32, method string, _ json.RawMessage) (any, error) {
		b.mu.Lock()
		b.calls[method]++
		b.mu.Unlock()
		switch method {
		case runnerwire.MethodCreateSandbox:
			return runnerwire.CreateSandboxResult{Sandbox: runner.Sandbox{Ref: placement.RunnerRefPrefix(sub.RunnerID()) + "sb"}}, nil
		case runnerwire.MethodReplaceProxy:
			return runnerwire.ReplaceProxyResult{}, nil
		}
		return nil, errors.New("unexpected method " + method)
	}})
	go func() { _ = runnerEnd.Run(ctx) }()
	t.Cleanup(func() { b.org.Close(); runnerEnd.Close() })
	sub.handleSessionCaps(b.org, capsEvent(t, settings...))
	return b
}

// hookReplace sets judgedSendHook to attach an older runner's fresh session, one without the outage setting, in
// place of the judged one, and returns where that session will be.
func hookReplace(t *testing.T, ctx context.Context, sub *Substrate, link *Link) **boundSession {
	t.Helper()
	var replaced *boundSession
	judgedSendHook = func() { replaced = attachBound(t, ctx, sub, link, withoutSetting(runnerwire.ProxySettingOutage)) }
	t.Cleanup(func() { judgedSendHook = nil })
	return &replaced
}

// A create is judged on the caps of the session it is sent on. An older runner's fresh session that replaces the
// judged one before the send gets nothing: the create is refused as the runner being offline, which a retry retries,
// and the retry is judged on the replacement's own caps, which refuse the setting it would drop. A create without
// that setting goes to the replacement.
func TestCreateJudgedOnTheSessionItIsSentOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	newer := attachBound(t, ctx, sub, link, runnerwire.ProxySettings)
	replaced := hookReplace(t, ctx, sub, link)
	_, err := sub.CreateSandbox(ctx, outageSpec())
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("create across the handoff = %v, want the runner offline", err)
	}
	if *replaced == nil {
		t.Fatal("the hook never ran")
	}
	older := *replaced
	if n := newer.reached(runnerwire.MethodCreateSandbox) + older.reached(runnerwire.MethodCreateSandbox); n != 0 {
		t.Fatalf("the create judged on the replaced session reached a runner %d times", n)
	}
	_, err = sub.CreateSandbox(ctx, outageSpec())
	var pe *ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingOutage {
		t.Fatalf("the retry = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingOutage)
	}
	if n := older.reached(runnerwire.MethodCreateSandbox); n != 0 {
		t.Fatalf("the refused retry reached the replacement %d times", n)
	}
	plain := outageSpec()
	plain.ProxyConfig.Outage = nil
	if _, err := sub.CreateSandbox(ctx, plain); err != nil {
		t.Fatalf("a create the replacement carries: %v", err)
	}
	if n := older.reached(runnerwire.MethodCreateSandbox); n != 1 {
		t.Fatalf("the replacement received %d creates, want 1", n)
	}
}

// A revive is judged on the session it is sent on, as a create is: sent on the judged session, refused as offline
// once an older runner's session replaced it before the send, then refused by the replacement's own caps.
func TestReviveJudgedOnTheSessionItIsSentOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	newer := attachBound(t, ctx, sub, link, runnerwire.ProxySettings)
	ref := placement.RunnerRefPrefix(sub.RunnerID()) + "sb"
	cfg, err := runner.BuildProxyConfig(uuid.New(), outageSpec().ProxyConfig, 8080)
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.ReplaceProxy(ctx, ref, cfg); err != nil {
		t.Fatalf("a revive on the session it was judged on: %v", err)
	}
	if n := newer.reached(runnerwire.MethodReplaceProxy); n != 1 {
		t.Fatalf("the judged session received %d revives, want 1", n)
	}
	replaced := hookReplace(t, ctx, sub, link)
	err = sub.ReplaceProxy(ctx, ref, cfg)
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("revive across the handoff = %v, want the runner offline", err)
	}
	if *replaced == nil {
		t.Fatal("the hook never ran")
	}
	older := *replaced
	if n := newer.reached(runnerwire.MethodReplaceProxy) + older.reached(runnerwire.MethodReplaceProxy); n != 1 {
		t.Fatalf("the revive judged on the replaced session reached a runner (%d revives in all, want 1)", n)
	}
	err = sub.ReplaceProxy(ctx, ref, cfg)
	var pe *ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingOutage {
		t.Fatalf("the retry = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingOutage)
	}
	if n := older.reached(runnerwire.MethodReplaceProxy); n != 0 {
		t.Fatalf("the refused retry reached the replacement %d times", n)
	}
}

// sessionDoor is a holder replica's door as a caller sees it: it serves only the session the holder holds now, as
// the real door refuses not_live_session, answers caps with that session's own, and counts what reached each
// session. row is the session the store's holder row names, which can lag the holder.
type sessionDoor struct {
	ctx    context.Context
	runner uuid.UUID

	mu        sync.Mutex
	held, row uuid.UUID
	caps      map[uuid.UUID]runnerwire.Caps
	capsReads int
	creates   map[uuid.UUID]int
}

func (d *sessionDoor) set(held, row uuid.UUID) {
	d.mu.Lock()
	d.held, d.row = held, row
	d.mu.Unlock()
}

func (d *sessionDoor) holds(session uuid.UUID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.held == session
}

// counts is the caps reads served so far and the creates session received.
func (d *sessionDoor) counts(session uuid.UUID) (reads, creates int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.capsReads, d.creates[session]
}

func (d *sessionDoor) lookup(context.Context, uuid.UUID) (PeerRoute, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return PeerRoute{ReplicaID: "a", PeerURL: "https://a", SessionID: d.row}, true, nil
}

func (d *sessionDoor) dial(_ context.Context, _ PeerRoute, h http.Header) (runnerwire.Conn, error) {
	tok, _, err := ReadPeerToken(h)
	if err != nil {
		return nil, err
	}
	if !d.holds(tok.Session) {
		return nil, &peerRefusedError{class: "not_live_session"}
	}
	callerConn, doorConn := runnerwire.Loopback()
	door := runnerwire.NewPeer(doorConn, runnerwire.PeerConfig{OnCall: func(_ context.Context, _ uint32, method string, _ json.RawMessage) (any, error) {
		if !d.holds(tok.Session) {
			return nil, errOffline
		}
		var out any
		d.mu.Lock()
		switch method {
		case PeerMethodCaps:
			d.capsReads++
			out = PeerCaps{Caps: d.caps[tok.Session], OK: true}
		case runnerwire.MethodCreateSandbox:
			d.creates[tok.Session]++
			out = runnerwire.CreateSandboxResult{Sandbox: runner.Sandbox{Ref: placement.RunnerRefPrefix(d.runner.String()) + "sb"}}
		}
		d.mu.Unlock()
		if out == nil {
			return nil, errors.New("unexpected method " + method)
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		return peerReply{Result: raw}, nil
	}})
	go func() { _ = door.Run(d.ctx) }()
	return callerConn, nil
}

// caller is another replica's Substrate for the runner, reaching it through d, whose holder view names
// viewSession and stays as it is; the returned clock is its peer transport's.
func (d *sessionDoor) caller(t *testing.T, viewSession uuid.UUID) (*Substrate, *time.Time) {
	t.Helper()
	clock := time.Now()
	pt := NewPeerTransport(PeerConfig{Key: make([]byte, 32)}, "b", d.lookup)
	pt.dial = d.dial
	pt.now = func() time.Time { return clock }
	view := NewHolderView("b", func(context.Context) (map[uuid.UUID]PeerRoute, error) {
		return map[uuid.UUID]PeerRoute{d.runner: {ReplicaID: "a", PeerURL: "https://a", SessionID: viewSession}}, nil
	})
	if err := view.Refresh(d.ctx); err != nil {
		t.Fatal(err)
	}
	link := &Link{}
	sub := New(d.runner.String(), link, Options{})
	link.UsePeer(d.runner, view, pt)
	return sub, &clock
}

// doorCaps is a runner's caps naming settings.
func doorCaps(settings []string) runnerwire.Caps {
	return runnerwire.Caps{Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}}, Version: "test", ProxySettings: settings}
}

// Through another replica, a create is judged on the caps of the session its pin names, read at that session's
// door, and sent there only. While the view and the answer kept for the first session are still inside the kept
// answer's window: a store row that lags the holder judges on the first session's answer and the door refuses the
// send; a row that names an older runner's replacement judges on the replacement's own answer, which refuses the
// setting it would drop. The replacement's answer is kept for its window, then read again.
func TestPeerCreateJudgedOnThePinnedSessionsCaps(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s1, s2 := uuid.New(), uuid.New()
	d := &sessionDoor{ctx: ctx, runner: uuid.New(), held: s1, row: s1, creates: map[uuid.UUID]int{},
		caps: map[uuid.UUID]runnerwire.Caps{s1: doorCaps(runnerwire.ProxySettings), s2: doorCaps(withoutSetting(runnerwire.ProxySettingOutage))}}
	sub, clock := d.caller(t, s1)
	check := func(step string, session uuid.UUID, wantReads, wantCreates int) {
		t.Helper()
		if reads, creates := d.counts(session); reads != wantReads || creates != wantCreates {
			t.Fatalf("%s: %d caps reads and %d creates, want %d and %d", step, reads, creates, wantReads, wantCreates)
		}
	}

	if _, err := sub.CreateSandbox(ctx, outageSpec()); err != nil {
		t.Fatalf("same session: %v", err)
	}
	check("same session", s1, 1, 1)

	d.set(s2, s1)
	if _, err := sub.CreateSandbox(ctx, outageSpec()); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("row lagging the holder: create = %v, want the runner offline", err)
	}
	check("row lagging the holder", s2, 1, 0)

	d.set(s2, s2)
	_, err := sub.CreateSandbox(ctx, outageSpec())
	var pe *ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingOutage {
		t.Fatalf("row naming the replacement: create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingOutage)
	}
	check("row naming the replacement", s2, 2, 0)

	plain := outageSpec()
	plain.ProxyConfig.Outage = nil
	if _, err := sub.CreateSandbox(ctx, plain); err != nil {
		t.Fatalf("inside the window: %v", err)
	}
	check("inside the window", s2, 2, 1)
	*clock = clock.Add(peerCapsFor)
	plain.RunID = uuid.New()
	if _, err := sub.CreateSandbox(ctx, plain); err != nil {
		t.Fatalf("past the window: %v", err)
	}
	check("past the window", s2, 3, 2)
}
