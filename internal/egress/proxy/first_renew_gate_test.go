// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// renewPlane is a control plane whose token renewal answers what the test says; every other path
// answers 204, so the sidecar's other control-plane calls neither fail nor matter.
type renewPlane struct {
	srv       *httptest.Server
	renews    atomic.Int32
	hangFirst atomic.Bool  // the first renewal request never answers
	status    atomic.Int32 // the renewal's status
	spent     atomic.Int64 // the renewal's spent count; 0 sends none, as an older control plane
	release   chan struct{}
}

func newRenewPlane(t *testing.T, status int, hold bool) *renewPlane {
	t.Helper()
	rp := &renewPlane{release: make(chan struct{})}
	rp.status.Store(int32(status))
	rp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/internal/token/renew") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if rp.renews.Add(1) == 1 && rp.hangFirst.Load() {
			<-r.Context().Done()
			return
		}
		if hold {
			select {
			case <-rp.release:
			case <-r.Context().Done():
				return
			}
		}
		switch st := int(rp.status.Load()); st {
		case http.StatusOK:
			reply := map[string]any{"token": "fresh", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}
			if n := rp.spent.Load(); n > 0 {
				reply["spent_tokens"] = n
			}
			_ = json.NewEncoder(w).Encode(reply)
		case http.StatusServiceUnavailable:
			http.Error(w, "token_lineage_retired: retired by a revive; retry", st)
		default:
			http.Error(w, "refused", st)
		}
	}))
	t.Cleanup(rp.srv.Close)
	return rp
}

// sidecar is a started server-mode proxy. Its listener is on 127.0.0.1:0, so the port is chosen when it
// binds: a port picked and freed beforehand could be taken by another process while the gate held the bind,
// and a dial would then reach that process. Whether it bound is read from OnListening, which runs right
// after the bind, never from a dial.
type sidecar struct {
	srv       *Server
	clock     *fakeBoot
	listening atomic.Bool // OnListening ran
}

// startSidecar builds a server-mode sidecar (no self_lapse) against cp, as cmd/wardyn-proxy does,
// and runs ListenAndServe. flag sets FirstRenewGateEnv, as a runner does for a replacement proxy.
func startSidecar(t *testing.T, cp string, controlPlane, flag bool) *sidecar {
	t.Helper()
	if flag {
		t.Setenv(FirstRenewGateEnv, "1")
	} else {
		t.Setenv(FirstRenewGateEnv, "")
	}
	sc := &sidecar{clock: &fakeBoot{}}
	cfg := &Config{RunID: uuid.New(), RunToken: "seed", Listen: "127.0.0.1:0", DecisionBufferSize: defaultBufferSize,
		Policy: types.RunPolicySpec{AllowAllEgress: true}}
	if controlPlane {
		cfg.ControlPlaneURL = cp
	}
	srv, err := newServer(context.Background(), cfg, http.DefaultClient, io.Discard, serverHooks{lapseClock: sc.clock})
	if err != nil {
		t.Fatal(err)
	}
	sc.srv = srv
	srv.OnListening(func() { sc.listening.Store(true) })
	go func() { _ = srv.ListenAndServe() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return sc
}

func gateEventually(d time.Duration, cond func() bool) bool {
	for end := time.Now().Add(d); ; time.Sleep(5 * time.Millisecond) {
		if cond() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// TestSidecar_ClosedUntilFirstRenew: a server-mode sidecar with a control plane that the runner started as
// a replacement (FirstRenewGateEnv, set by withFirstRenewGate) binds its port and runs OnListening only
// once its first renewal has answered 200.
func TestSidecar_ClosedUntilFirstRenew(t *testing.T) {
	rp := newRenewPlane(t, http.StatusOK, true)
	sc := startSidecar(t, rp.srv.URL, true, true)
	if !gateEventually(5*time.Second, func() bool { return rp.renews.Load() > 0 }) {
		t.Fatal("the sidecar never asked for its first renewal")
	}
	if gateEventually(300*time.Millisecond, sc.listening.Load) {
		t.Fatal("the sidecar bound its port before its first renewal answered")
	}
	close(rp.release)
	if !gateEventually(5*time.Second, sc.listening.Load) {
		t.Fatal("the sidecar never served after its first renewal landed")
	}
	if !sc.srv.proxy.lapse.serving() {
		t.Fatal("the gate is not open after the first renewal")
	}
}

// TestSidecar_FirstRenewCarriesTheSpentCount: a replacement proxy has the count its first renewal carried before it
// binds. The count only rises: a control plane that sends none, or a smaller one, leaves the proxy's own.
func TestSidecar_FirstRenewCarriesTheSpentCount(t *testing.T) {
	for name, tc := range map[string]struct {
		sent, want int64
		done       bool
	}{
		"budget reached during the swap": {1000, 1000, true},
		"more spent, budget left":        {700, 700, false},
		"fewer than the proxy started":   {300, 400, false},
		"none sent":                      {0, 400, false},
	} {
		t.Run(name, func(t *testing.T) {
			rp := newRenewPlane(t, http.StatusOK, false)
			rp.spent.Store(tc.sent)
			t.Setenv(FirstRenewGateEnv, "1")
			cfg := &Config{RunID: uuid.New(), RunToken: "seed", Listen: "127.0.0.1:0", DecisionBufferSize: defaultBufferSize,
				ControlPlaneURL: rp.srv.URL, ModelBudget: &ModelBudgetConfig{MaxTokens: 1000, SpentTokens: 400}}
			srv, err := newServer(context.Background(), cfg, http.DefaultClient, io.Discard, serverHooks{lapseClock: &fakeBoot{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = srv.Shutdown(ctx)
			})
			type state struct {
				spent int64
				done  bool
			}
			atBind := make(chan state, 1)
			srv.OnListening(func() {
				done, _ := srv.proxy.budget.exhausted()
				srv.proxy.budget.mu.Lock()
				defer srv.proxy.budget.mu.Unlock()
				atBind <- state{srv.proxy.budget.spent, done}
			})
			go func() { _ = srv.ListenAndServe() }()
			select {
			case got := <-atBind:
				if got != (state{tc.want, tc.done}) {
					t.Fatalf("at the bind: %+v, want %d spent, over %v", got, tc.want, tc.done)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the sidecar never bound")
			}
		})
	}
}

// TestSidecar_ClosedNeverBinds: while its gate is closed a sidecar does not try to bind its port, so a
// connect to that port (a runner's readiness probe) cannot reach it before its first renewal. The test
// holds the port itself, so no other process can take it and an early bind fails at once.
func TestSidecar_ClosedNeverBinds(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	rp := newRenewPlane(t, http.StatusOK, true)
	t.Setenv(FirstRenewGateEnv, "1")
	cfg := &Config{RunID: uuid.New(), RunToken: "seed", Listen: held.Addr().String(), DecisionBufferSize: defaultBufferSize,
		ControlPlaneURL: rp.srv.URL, Policy: types.RunPolicySpec{AllowAllEgress: true}}
	srv, err := newServer(context.Background(), cfg, http.DefaultClient, io.Discard, serverHooks{lapseClock: &fakeBoot{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		close(rp.release)
	})
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	if !gateEventually(5*time.Second, func() bool { return rp.renews.Load() > 0 }) {
		t.Fatal("the sidecar never asked for its first renewal")
	}
	select {
	case err := <-served:
		t.Fatalf("the sidecar tried to bind its port before its first renewal answered: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestSidecar_RetiredOrRevokedTokenNeverServes: a renewal refused with the retired-lineage 503, a
// 401 or a 403 never opens the sidecar: it never binds, never reports ready, and its gate lapses.
// On a tuned renewer, the lapse waits for firstRenewWithin on the clock.
func TestSidecar_RetiredOrRevokedTokenNeverServes(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			rp := newRenewPlane(t, status, false)
			sc := startSidecar(t, rp.srv.URL, true, true)
			g := sc.srv.proxy.lapse
			if status != http.StatusForbidden {
				// A refusal that may pass keeps being retried until firstRenewWithin.
				if !gateEventually(5*time.Second, func() bool { return rp.renews.Load() >= 1 }) {
					t.Fatal("the sidecar never asked for its renewal")
				}
				sc.clock.set(firstRenewWithin)
			}
			select {
			case <-sc.srv.Lapsed():
			case <-time.After(10 * time.Second):
				t.Fatal("the gate never lapsed")
			}
			want := LapseDeadline
			if status == http.StatusForbidden {
				want = LapseRenewRefused
			}
			if g.reason != want || g.serving() {
				t.Fatalf("reason %q serving %v; want %q, closed", g.reason, g.serving(), want)
			}
			if gateEventually(300*time.Millisecond, sc.listening.Load) {
				t.Fatal("a sidecar whose renewal was refused bound its port")
			}
		})
	}

	t.Run("lapses at firstRenewWithin", func(t *testing.T) {
		rp := newRenewPlane(t, http.StatusServiceUnavailable, false)
		clock := &fakeBoot{}
		g := newLapseGate(clock, 1<<62, gateOpts{})
		tune := renewerTuning{firstRetry: 5 * time.Millisecond, maxInterval: 20 * time.Millisecond, giveUpAfter: time.Hour,
			expiryMargin: time.Minute, closedRetry: 5 * time.Millisecond, now: time.Now}
		go runTokenRenewerGated(t.Context(), newTokenSource("seed"), rp.srv.URL, http.DefaultClient, tune, g)
		if !gateEventually(5*time.Second, func() bool { return rp.renews.Load() >= 3 }) {
			t.Fatal("the renewer did not keep trying")
		}
		select {
		case <-g.Done():
			t.Fatal("the gate lapsed before firstRenewWithin")
		default:
		}
		clock.set(firstRenewWithin)
		select {
		case <-g.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the gate did not lapse at firstRenewWithin")
		}
		if g.serving() || g.reason != LapseDeadline || !strings.Contains(g.lastCause(), "token_lineage_retired") {
			t.Fatalf("serving %v reason %q cause %q", g.serving(), g.reason, g.lastCause())
		}
	})
}

// TestSidecar_OpenStaysOpenAfterLaterFailures: once the first renewal landed, no later failure closes
// the gate before its outage allowance; past it the gate pauses (#4082), and a pause never ends the
// process.
func TestSidecar_OpenStaysOpenAfterLaterFailures(t *testing.T) {
	t.Run("through the server", func(t *testing.T) {
		rp := newRenewPlane(t, http.StatusOK, false)
		sc := startSidecar(t, rp.srv.URL, true, true)
		if !gateEventually(5*time.Second, sc.listening.Load) {
			t.Fatal("the sidecar never served")
		}
		rp.status.Store(http.StatusServiceUnavailable)
		sc.clock.advance(30 * time.Minute)
		if !sc.srv.proxy.lapse.serving() {
			t.Fatalf("the gate closed inside its allowance (reason %q)", sc.srv.proxy.lapse.reason)
		}
		sc.clock.advance(24 * time.Hour)
		if sc.srv.proxy.lapse.serving() || !sc.srv.proxy.lapse.paused() {
			t.Fatal("the gate did not pause past its allowance")
		}
		select {
		case <-sc.srv.Lapsed():
			t.Fatal("a paused server-mode gate ended the process")
		default:
		}
	})

	t.Run("failures and a permanent refusal", func(t *testing.T) {
		for _, status := range []int{http.StatusServiceUnavailable, http.StatusForbidden} {
			rp := newRenewPlane(t, http.StatusOK, false)
			clock := &fakeBoot{}
			g := newLapseGate(clock, 1<<62, gateOpts{})
			ts := newTokenSource("seed")
			tune := renewerTuning{firstRetry: 5 * time.Millisecond, maxInterval: 10 * time.Millisecond, giveUpAfter: time.Hour,
				expiryMargin: time.Minute, closedRetry: 5 * time.Millisecond, now: time.Now}
			ended := make(chan struct{})
			go func() {
				runTokenRenewerGated(t.Context(), ts, rp.srv.URL, http.DefaultClient, tune, g)
				close(ended)
			}()
			if !gateEventually(5*time.Second, g.serving) {
				t.Fatal("the gate never opened")
			}
			rp.status.Store(int32(status))
			before := rp.renews.Load()
			if !gateEventually(5*time.Second, func() bool {
				return rp.renews.Load() >= before+2 || status == http.StatusForbidden && rp.renews.Load() > before
			}) {
				t.Fatalf("status %d: no later renewal was tried", status)
			}
			clock.advance(24 * time.Hour)
			if !g.serving() {
				t.Fatalf("status %d closed an open gate (reason %q)", status, g.reason)
			}
			if status == http.StatusForbidden {
				select {
				case <-ended:
				case <-time.After(5 * time.Second):
					t.Fatal("the renewer kept running after a permanent refusal")
				}
			}
		}
	})
}

// TestViaOrgEngine_NeverGated: the via_org engine builds through newServer too and starts no
// renewer, so it must not carry a gate that nothing would ever open.
func TestViaOrgEngine_NeverGated(t *testing.T) {
	t.Setenv(FirstRenewGateEnv, "1")
	cfg := &Config{RunID: uuid.New(), ControlPlaneURL: "https://wardynd.test", RunToken: "RUNTOK", DecisionBufferSize: defaultBufferSize,
		Policy: types.RunPolicySpec{AllowAllEgress: true}}
	e, err := NewViaOrgEngine(context.Background(), cfg, ViaOrgEngineOptions{Client: &http.Client{Transport: &fakeOrg{}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	if e.srv.proxy.lapse != nil || e.srv.Lapsed() != nil {
		t.Fatal("the via_org engine carries a first-renew gate")
	}
}

// TestSidecar_NoControlPlaneNoGate: without a control plane there is no renewal to wait for, so the
// sidecar has no gate and binds at once.
func TestSidecar_NoControlPlaneNoGate(t *testing.T) {
	sc := startSidecar(t, "", false, true)
	if sc.srv.proxy.lapse != nil {
		t.Fatal("a sidecar with no control plane has a gate")
	}
	if !gateEventually(5*time.Second, sc.listening.Load) {
		t.Fatal("a sidecar with no control plane did not bind")
	}
}

// TestSidecar_OneRefusalThenAnswerOpensQuickly: a closed gate retries every second, not at the
// ordinary one-minute gap, so one refused renewal does not spend a replace's ten-second wait.
func TestSidecar_OneRefusalThenAnswerOpensQuickly(t *testing.T) {
	rp := newRenewPlane(t, http.StatusServiceUnavailable, false)
	sc := startSidecar(t, rp.srv.URL, true, true)
	if !gateEventually(5*time.Second, func() bool { return rp.renews.Load() >= 1 }) {
		t.Fatal("the sidecar never asked for its renewal")
	}
	if gateEventually(100*time.Millisecond, sc.listening.Load) {
		t.Fatal("the sidecar bound after a refusal")
	}
	rp.status.Store(http.StatusOK)
	if !gateEventually(10*time.Second, sc.listening.Load) {
		t.Fatal("the sidecar did not open within ten seconds of the renewal answering")
	}
}

// TestSidecar_FlagUnsetServesAtOnce: without FirstRenewGateEnv (a create, or an older runner) a
// sidecar binds before its renewal answers, as before: its gate starts open.
func TestSidecar_FlagUnsetServesAtOnce(t *testing.T) {
	rp := newRenewPlane(t, http.StatusOK, true)
	sc := startSidecar(t, rp.srv.URL, true, false)
	if !sc.srv.proxy.lapse.serving() || sc.srv.proxy.lapse.isClosed() {
		t.Fatal("a sidecar without the flag does not serve from its start")
	}
	if !gateEventually(5*time.Second, sc.listening.Load) {
		t.Fatal("a sidecar without the flag did not bind at once")
	}
	close(rp.release)
}

// TestSidecar_HungFirstRenewThenAnswerOpensQuickly: while the gate is closed a renewal request is
// cut off at about three seconds, so a first request that hangs still leaves room for a retry that
// opens the proxy within a replace's ten-second wait.
func TestSidecar_HungFirstRenewThenAnswerOpensQuickly(t *testing.T) {
	rp := newRenewPlane(t, http.StatusOK, false)
	rp.hangFirst.Store(true)
	sc := startSidecar(t, rp.srv.URL, true, true)
	if !gateEventually(10*time.Second, sc.listening.Load) {
		t.Fatalf("the sidecar did not open within ten seconds after a hung first renewal (%d tries)", rp.renews.Load())
	}
}
