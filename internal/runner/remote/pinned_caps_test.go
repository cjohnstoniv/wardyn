// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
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
// counting each method that reached it and logging each as method@generation.
type boundSession struct {
	org   *runnerwire.Peer
	mu    sync.Mutex
	calls map[string]int
	sent  []string
	// replace, when set before the call, is the runner's answer to a proxy replacement.
	replace func() error
}

func (b *boundSession) reached(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[method]
}

func (b *boundSession) log() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.sent, " ")
}

// sentAt is method@generation, the generation read from args as a runner that reads it reads it.
func sentAt(method string, args json.RawMessage) string {
	var a struct {
		PolicyGeneration int `json:"policy_generation"`
	}
	_ = json.Unmarshal(args, &a)
	return fmt.Sprintf("%s@%d", method, a.PolicyGeneration)
}

// attachBound attaches a fresh session to link whose runner reports caps.
func attachBound(t *testing.T, ctx context.Context, sub *Substrate, link *Link, caps runnerwire.Caps) *boundSession {
	t.Helper()
	b := attachSilent(t, ctx, sub, link)
	data, err := runnerwire.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	sub.handleSessionCaps(b.org, runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	return b
}

// attachSilent attaches a fresh session to link whose runner has reported no caps yet and answers creates, proxy
// replacements, proxy stops and ends.
func attachSilent(t *testing.T, ctx context.Context, sub *Substrate, link *Link) *boundSession {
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
	runnerEnd := runnerwire.NewPeer(run, runnerwire.PeerConfig{OnCall: func(_ context.Context, _ uint32, method string, args json.RawMessage) (any, error) {
		b.mu.Lock()
		b.calls[method]++
		b.sent = append(b.sent, sentAt(method, args))
		b.mu.Unlock()
		switch method {
		case runnerwire.MethodCreateSandbox:
			return runnerwire.CreateSandboxResult{Sandbox: runner.Sandbox{Ref: placement.RunnerRefPrefix(sub.RunnerID()) + "sb"}}, nil
		case runnerwire.MethodReplaceProxy:
			if b.replace != nil {
				return nil, b.replace()
			}
			return runnerwire.ReplaceProxyResult{}, nil
		case runnerwire.MethodStopProxy, runnerwire.MethodEnd:
			return runnerwire.TeardownResult{}, nil
		}
		return nil, errors.New("unexpected method " + method)
	}})
	go func() { _ = runnerEnd.Run(ctx) }()
	t.Cleanup(func() { b.org.Close(); runnerEnd.Close() })
	return b
}

// hookReplace sets judgedSendHook to attach a fresh session reporting caps in place of the judged one, and returns
// where that session will be.
func hookReplace(t *testing.T, ctx context.Context, sub *Substrate, link *Link, caps runnerwire.Caps) **boundSession {
	t.Helper()
	var replaced *boundSession
	judgedSendHook = func() { replaced = attachBound(t, ctx, sub, link, caps) }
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
	newer := attachBound(t, ctx, sub, link, doorCaps(runnerwire.ProxySettings))
	replaced := hookReplace(t, ctx, sub, link, doorCaps(withoutSetting(runnerwire.ProxySettingOutage)))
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
	newer := attachBound(t, ctx, sub, link, doorCaps(runnerwire.ProxySettings))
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
	replaced := hookReplace(t, ctx, sub, link, doorCaps(withoutSetting(runnerwire.ProxySettingOutage)))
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
	sent      map[uuid.UUID][]string // method@generation of each revive, stop and end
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

// log is the revives, stops and ends session received, as method@generation.
func (d *sessionDoor) log(session uuid.UUID) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Join(d.sent[session], " ")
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
	door := runnerwire.NewPeer(doorConn, runnerwire.PeerConfig{OnCall: func(_ context.Context, _ uint32, method string, raw json.RawMessage) (any, error) {
		if !d.holds(tok.Session) {
			return nil, errOffline
		}
		var env peerCall
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		var out any
		d.mu.Lock()
		switch method {
		case PeerMethodCaps:
			d.capsReads++
			c, ok := d.caps[tok.Session]
			out = PeerCaps{Caps: c, OK: ok}
		case runnerwire.MethodCreateSandbox:
			d.creates[tok.Session]++
			out = runnerwire.CreateSandboxResult{Sandbox: runner.Sandbox{Ref: placement.RunnerRefPrefix(d.runner.String()) + "sb"}}
		case runnerwire.MethodReplaceProxy:
			d.sent[tok.Session] = append(d.sent[tok.Session], sentAt(method, env.Args))
			out = runnerwire.ReplaceProxyResult{}
		case runnerwire.MethodStopProxy, runnerwire.MethodEnd:
			d.sent[tok.Session] = append(d.sent[tok.Session], sentAt(method, env.Args))
			out = runnerwire.TeardownResult{}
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
	d := &sessionDoor{ctx: ctx, runner: uuid.New(), held: s1, row: s1, creates: map[uuid.UUID]int{}, sent: map[uuid.UUID][]string{},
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

// fencedCaps is doorCaps of a runner that reads the policy generation (ProxyFence).
func fencedCaps(settings []string) runnerwire.Caps {
	c := doorCaps(settings)
	c.ProxyFence = true
	return c
}

// A revive at a policy generation decides whether the generation goes on the caps of the session it is sent on. The
// caps of an older runner's session that reads none never drop it for the replacement that reads it: the revive
// judged on the older session is refused as offline once the replacement attached, and the retry carries the
// generation to the replacement, as a stop and an end at a generation do. A stop judged on that session and sent after
// an older runner's session replaced it is queued, as an offline stop is.
func TestReviveAtAGenerationJudgedOnTheSessionItIsSentOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var queued []types.RunnerActionKind
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{Queue: func(_ context.Context, kind types.RunnerActionKind, _ string) error {
		queued = append(queued, kind)
		return nil
	}})
	older := attachBound(t, ctx, sub, link, doorCaps(runnerwire.ProxySettings))
	ref := placement.RunnerRefPrefix(sub.RunnerID()) + "sb"
	cfg := []byte(`{}`)
	replaced := hookReplace(t, ctx, sub, link, fencedCaps(runnerwire.ProxySettings))
	_, err := sub.ReplaceProxyHashedAt(ctx, ref, cfg, 6)
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("revive at a generation across the handoff = %v, want the runner offline", err)
	}
	if *replaced == nil {
		t.Fatal("the hook never ran")
	}
	newer := *replaced
	if got := older.log() + newer.log(); got != "" {
		t.Fatalf("the revive judged on the replaced session reached a runner: %s", got)
	}
	if _, err := sub.ReplaceProxyHashedAt(ctx, ref, cfg, 6); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if err := sub.StopProxyAt(ctx, ref, 7); err != nil {
		t.Fatalf("a stop at a generation: %v", err)
	}
	if err := sub.EndSandboxAt(ctx, ref, 8); err != nil {
		t.Fatalf("an end at a generation: %v", err)
	}
	if got, want := newer.log(), "replace_proxy@6 stop_proxy@7 end@8"; got != want {
		t.Fatalf("the replacement received %q, want %q", got, want)
	}

	hookReplace(t, ctx, sub, link, doorCaps(runnerwire.ProxySettings))
	err = sub.StopProxyAt(ctx, ref, 9)
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrPendingOnRunner) || !slices.Equal(queued, []types.RunnerActionKind{types.RunnerActionStopProxy}) {
		t.Fatalf("a stop across the handoff = %v with %v queued, want it queued as an offline stop", err, queued)
	}
	if got, want := newer.log(), "replace_proxy@6 stop_proxy@7 end@8"; got != want {
		t.Fatalf("the stop judged on the replaced session reached it: %q, want %q", got, want)
	}
}

// With no caps known for the session a call would be sent on, a revive, or a stop or end at a generation, is refused
// as the runner being offline, which a retry retries: never as too old for a setting, and never sent unjudged.
func TestCallsWithoutTheSessionsCapsAreOffline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	b := attachSilent(t, ctx, sub, link)
	ref := placement.RunnerRefPrefix(sub.RunnerID()) + "sb"
	outage, err := runner.BuildProxyConfig(uuid.New(), outageSpec().ProxyConfig, 8080)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		call func() error
	}{
		{"a revive needing a setting", func() error { return sub.ReplaceProxy(ctx, ref, outage) }},
		{"a revive needing none", func() error { return sub.ReplaceProxy(ctx, ref, []byte(`{}`)) }},
		{"a revive at a generation", func() error { _, err := sub.ReplaceProxyHashedAt(ctx, ref, []byte(`{}`), 6); return err }},
		{"a stop at a generation", func() error { return sub.StopProxyAt(ctx, ref, 7) }},
		{"an end at a generation", func() error { return sub.EndSandboxAt(ctx, ref, 8) }},
	} {
		err := c.call()
		var pe *ProxySettingError
		if !errors.Is(err, runner.ErrRunnerOffline) || errors.As(err, &pe) {
			t.Errorf("%s = %v, want the runner offline", c.name, err)
		}
	}
	if got := b.log(); got != "" {
		t.Fatalf("calls judged on no caps reached the runner: %s", got)
	}
}

// countedReader counts the reads of carried files.
type countedReader struct{ reads int }

func (r *countedReader) Read([]byte) (int, error) {
	r.reads++
	return 0, io.EOF
}

// An import is judged on the session it is sent on, as a create is: refused as offline, before any carried file is
// read, once a session that serves no moves replaced the judged one, and the retry is refused by that session's own
// caps.
func TestImportJudgedOnTheSessionItIsSentOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	moves := doorCaps(runnerwire.ProxySettings)
	moves.MoveState = true
	attachBound(t, ctx, sub, link, moves)
	replaced := hookReplace(t, ctx, sub, link, doorCaps(runnerwire.ProxySettings))
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	set := runner.CarriedSet{Roots: []string{"/home/agent/work"}}
	carried := &countedReader{}
	_, _, err := sub.ImportSandbox(ctx, spec, set, 1<<20, carried)
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) || !errors.Is(err, runner.ErrMoveCreate) || carried.reads != 0 {
		t.Fatalf("import across the handoff = %v after %d carried reads, want the runner offline at the create stage before any", err, carried.reads)
	}
	if *replaced == nil {
		t.Fatal("the hook never ran")
	}
	if _, _, err := sub.ImportSandbox(ctx, spec, set, 1<<20, carried); !errors.Is(err, errMoveNotOffered) || carried.reads != 0 {
		t.Fatalf("the retry = %v after %d carried reads, want the replacement's caps to refuse it", err, carried.reads)
	}
	if n := (*replaced).reached(runnerwire.MethodMoveImport); n != 0 {
		t.Fatalf("the replacement received %d imports", n)
	}
}

// Through another replica, a revive, stop or end at a policy generation decides whether the generation goes on the
// caps of the session its pin names, never on the holder view's: with the view still naming an older runner's session
// whose kept caps read no generation, the replacement that reads one is sent it. A session its door has no caps for
// is refused as offline and sent nothing.
func TestPeerGenerationJudgedOnThePinnedSessionsCaps(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s1, s2, s3 := uuid.New(), uuid.New(), uuid.New()
	d := &sessionDoor{ctx: ctx, runner: uuid.New(), held: s1, row: s1, creates: map[uuid.UUID]int{}, sent: map[uuid.UUID][]string{},
		caps: map[uuid.UUID]runnerwire.Caps{s1: doorCaps(runnerwire.ProxySettings), s2: fencedCaps(runnerwire.ProxySettings)}}
	sub, _ := d.caller(t, s1)
	if c, ok := sub.Caps(); !ok || c.ProxyFence {
		t.Fatalf("the view's session's caps = %+v, %v; want the older runner's", c, ok)
	}
	d.set(s2, s2)
	if c, ok := sub.Caps(); !ok || c.ProxyFence {
		t.Fatalf("after the handoff the view answers %+v, %v; want the older session's kept caps, else nothing below is stale", c, ok)
	}
	ref := placement.RunnerRefPrefix(d.runner.String()) + "sb"
	cfg := []byte(`{}`)
	if _, err := sub.ReplaceProxyHashedAt(ctx, ref, cfg, 6); err != nil {
		t.Fatalf("a revive at a generation: %v", err)
	}
	if err := sub.StopProxyAt(ctx, ref, 7); err != nil {
		t.Fatalf("a stop at a generation: %v", err)
	}
	if err := sub.EndSandboxAt(ctx, ref, 8); err != nil {
		t.Fatalf("an end at a generation: %v", err)
	}
	if got, want := d.log(s2), "replace_proxy@6 stop_proxy@7 end@8"; got != want {
		t.Fatalf("the replacement received %q, want %q", got, want)
	}

	d.set(s3, s3)
	if _, err := sub.ReplaceProxyHashedAt(ctx, ref, cfg, 9); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("a revive to a session with no caps = %v, want the runner offline", err)
	}
	if got := d.log(s3); got != "" {
		t.Fatalf("a session with no caps received %q", got)
	}
}

// The holder's caps answer (peerHolderAnswer reads HeldCaps) is the caps of the session the door method was
// authorised for: a replacement that attaches while the method runs is never answered for the pinned session, though
// the substrate now holds the replacement's caps, and a call with no pinned session answers none.
func TestHolderCapsAnswerIsThePinnedSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	runnerID := uuid.New()
	sub := New(runnerID.String(), link, Options{})
	first := attachBound(t, ctx, sub, link, doorCaps(runnerwire.ProxySettings))
	sid := uuid.New()
	id := sid.String()
	h := NewHub(ctx, HubConfig{})
	hs := &hubSession{id: id, link: link, peer: first.org}
	hs.readyID.Store(&id)
	h.mu.Lock()
	h.sessions[runnerID] = hs
	h.mu.Unlock()

	reading, swapped := make(chan struct{}), make(chan struct{})
	held := make(chan PeerCaps, 1)
	answer := func(ctx context.Context, _ json.RawMessage) (any, error) {
		reading <- struct{}{}
		<-swapped
		c, ok := sub.HeldCaps(ctx)
		held <- PeerCaps{Caps: c, OK: ok}
		return PeerCaps{Caps: c, OK: ok}, nil
	}
	// ask runs one caps call through the holder's door, running during while the method waits, and returns what the
	// method read and what the caller was answered.
	ask := func(during func()) (read, res PeerCaps, err error) {
		callerConn, doorConn := runnerwire.Loopback()
		go func() { _ = h.ServeHolderMethod(ctx, doorConn, runnerID, sid, PeerMethodCaps, answer, nil) }()
		cp := runnerwire.NewPeer(callerConn, runnerwire.PeerConfig{Org: true})
		go func() { _ = cp.Run(ctx) }()
		defer cp.Close()
		called := make(chan error, 1)
		go func() { called <- peerSend(ctx, cp, PeerMethodCaps, nil, &res) }()
		select {
		case <-reading:
		case <-ctx.Done():
			t.Fatal("the door method never ran")
		}
		during()
		swapped <- struct{}{}
		read = <-held
		err = <-called
		return read, res, err
	}

	read, res, err := ask(func() {})
	if err != nil || !read.OK || !res.OK || res.Caps.ProxyFence {
		t.Fatalf("same session: read %v, answered %+v, %v; want the session's own caps", read.OK, res, err)
	}
	read, res, err = ask(func() { attachBound(t, ctx, sub, link, fencedCaps(runnerwire.ProxySettings)) })
	if read.OK || (err == nil && res.OK) {
		t.Fatalf("a replacement during the method: read %+v, answered %+v, %v; want none for the pinned session", read, res, err)
	}
	if c, ok := sub.Caps(); !ok || !c.ProxyFence {
		t.Fatal("the substrate does not hold the replacement's caps, so the case above proves nothing")
	}
	if _, ok := sub.HeldCaps(ctx); ok {
		t.Fatal("a call with no pinned session answered caps")
	}
}

// Only the runner's own answer says a refused replace left the old proxy untouched. A replace whose answer never came,
// because the link dropped or the call's time ran out, says the proxy may be gone, and keeps its cause.
func TestAReplaceWithoutTheRunnersAnswerMayHaveReplacedTheProxy(t *testing.T) {
	for name, tc := range map[string]struct {
		answer   func(b *boundSession, cancel context.CancelFunc) error
		mayBe    bool
		wantAlso error
	}{
		"the runner refused it":  {answer: func(*boundSession, context.CancelFunc) error { return errors.New("the image cannot be pulled") }},
		"the runner is stopping": {answer: func(*boundSession, context.CancelFunc) error { return runner.ErrRunnerOffline }, wantAlso: runner.ErrRunnerOffline},
		"the link dropped": {mayBe: true, wantAlso: runner.ErrRunnerOffline, answer: func(b *boundSession, _ context.CancelFunc) error {
			b.org.Close()
			return nil
		}},
		"the call ended first": {mayBe: true, wantAlso: context.Canceled, answer: func(b *boundSession, cancel context.CancelFunc) error {
			cancel()
			<-b.org.Done()
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			link := &Link{}
			sub := New(uuid.NewString(), link, Options{})
			b := attachBound(t, ctx, sub, link, doorCaps(runnerwire.ProxySettings))
			call, end := context.WithCancel(ctx)
			defer end()
			b.replace = func() error { return tc.answer(b, end) }
			err := sub.ReplaceProxy(call, placement.RunnerRefPrefix(sub.RunnerID())+"sb", []byte(`{}`))
			if err == nil || errors.Is(err, runner.ErrProxyReplaceFailed) != tc.mayBe || (tc.wantAlso != nil && !errors.Is(err, tc.wantAlso)) {
				t.Fatalf("replace = %v; want runner.ErrProxyReplaceFailed %v, and %v", err, tc.mayBe, tc.wantAlso)
			}
		})
	}
}
