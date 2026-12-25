// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestRenewFailureLogsAndCauseKeepTheClass: a refusal whose body echoes the run token and the recovery key reaches the
// log and the termination message as its status, with neither secret in either.
func TestRenewFailureLogsAndCauseKeepTheClass(t *testing.T) {
	ts := newTokenSource("RUNTOK-echoed-9f2c")
	echo := func(status int) error {
		return &renewStatusError{Status: status, Body: "bad bearer " + ts.Get() + " key " + ts.recoveryKey}
	}
	logs := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	tune := defaultRenewerTuning()
	backoff := tune.firstRetry
	renewFailed(t.Context(), ts, nil, tune, echo(http.StatusBadGateway), tune.now(), time.Time{}, &backoff)
	renewFailed(t.Context(), ts, nil, tune, echo(http.StatusForbidden), tune.now(), time.Time{}, &backoff)
	renewFailed(t.Context(), ts, nil, tune, echo(http.StatusUnauthorized), tune.now().Add(-2*time.Hour), time.Time{}, &backoff)
	g := newLapseGate(&fakeBoot{}, testLapseTTL, gateOpts{pausable: true, startOpen: true})
	recoverAnswer(t.Context(), ts, g, 0, "", echo(http.StatusForbidden), tune)

	out := logs.String()
	if strings.Count(out, "renew status ") < 4 {
		t.Fatalf("the log does not carry each failure's status:\n%s", out)
	}
	for _, secret := range []string{ts.Get(), ts.recoveryKey} {
		if strings.Contains(out, secret) {
			t.Fatalf("the log holds %q:\n%s", secret, out)
		}
		if cause := ts.cause(echo(http.StatusBadGateway)); strings.Contains(cause, secret) || !strings.HasPrefix(cause, "renew status 502") {
			t.Fatalf("termination cause %q, want the status class without %q", cause, secret)
		}
		if cause := g.lastCause(); strings.Contains(cause, secret) || !strings.Contains(cause, "renew status 403") {
			t.Fatalf("the gate's cause %q, want the status class without %q", cause, secret)
		}
	}
}

// TestGatedRenewerInstallsTokenInsideTheGate: a renewal still in flight when a strict gate's deadline passes installs
// nothing: the gate stays lapsed and the token and its install times keep their values.
func TestGatedRenewerInstallsTokenInsideTheGate(t *testing.T) {
	inFlight, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(inFlight) })
		<-release
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "late", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	}))
	defer srv.Close()
	clock := &fakeBoot{}
	g := newLapseGate(clock, 30*time.Minute, gateOpts{startOpen: true}) // not pausable: it lapses at the deadline
	ts := newTokenSource("seed")
	ts.atMs, ts.atBoot = 1, 1
	ended := make(chan struct{})
	go func() {
		runTokenRenewerGated(t.Context(), ts, srv.URL, srv.Client(), rcGatedTune(time.Hour), g)
		close(ended)
	}()
	<-inFlight
	clock.set(31 * time.Minute)
	close(release)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop on the lapsed gate")
	}
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	if ts.tok != "seed" || ts.atMs != 1 || ts.atBoot != 1 {
		t.Fatalf("token %q installed at %d/%d, want the seed token and its sentinel times kept", ts.tok, ts.atMs, ts.atBoot)
	}
	if g.serving() {
		t.Fatal("the gate serves after its deadline")
	}
}

// TestGatedRenewerPauseWakesAfterOpenAndRecovery: with a half-hour wait after every success, a gate that pauses right
// after it first opens, and again right after a recovery reopens it, starts the next recovery at once.
func TestGatedRenewerPauseWakesAfterOpenAndRecovery(t *testing.T) {
	p := rcNewPlane(t, http.StatusOK, http.StatusOK)
	clock := &fakeBoot{}
	g := newLapseGate(clock, 30*time.Minute, gateOpts{pausable: true}) // closed until its first renew
	ts := newTokenSource("seed")
	rcGo(t, func(ctx context.Context) {
		runTokenRenewerGated(ctx, ts, p.srv.URL, p.srv.Client(), rcGatedTune(time.Hour), g)
	})
	if !gateEventually(5*time.Second, g.serving) {
		t.Fatal("the gate did not open on its first renew")
	}
	for i, at := range []time.Duration{31 * time.Minute, 62 * time.Minute} {
		clock.set(at)
		g.check()
		if !gateEventually(2*time.Second, func() bool { return p.recovers.Load() == int32(i+1) && g.serving() }) {
			t.Fatalf("pause %d: %d recover asks, state %v; want the recovery to start without waiting out the success timer",
				i+1, p.recovers.Load(), pgState(g))
		}
	}
}

// TestTokenDoorRefusesAnOversizeReply: a reply longer than the limit is a renewal failure, not a token.
func TestTokenDoorRefusesAnOversizeReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "t", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"pad": strings.Repeat("a", 4*maxTokenReply)})
	}))
	defer srv.Close()
	tok, _, _, err := renewToken(t.Context(), srv.URL, "held", srv.Client())
	if err == nil || tok != "" {
		t.Fatalf("token %q, error %v, want an error for a reply over %d bytes", tok, err, maxTokenReply)
	}
	// The loops install a token only from a successful door answer, so a refused reply leaves the held identity.
	ts := newTokenSource("held")
	atMs, atBoot := ts.atMs, ts.atBoot
	if tok, _, _, err := renewToken(t.Context(), srv.URL, ts.Get(), srv.Client()); err == nil {
		ts.Set(tok)
	}
	if ts.Get() != "held" || ts.atMs != atMs || ts.atBoot != atBoot {
		t.Fatalf("held identity %q at %d/%d, want %q at %d/%d", ts.Get(), ts.atMs, ts.atBoot, "held", atMs, atBoot)
	}
}

// TestTokenSourceQuietSurvivesTheWallClockSetBack: an install time moved ahead of the wall clock does not shorten
// the age the boot clock measured, so the Git broker's offline bound still refuses and wakes the renewer; an
// unreadable boot clock is the longest age.
func TestTokenSourceQuietSurvivesTheWallClockSetBack(t *testing.T) {
	ts, clock := newTokenSource("t"), &fakeBoot{}
	ts.boot, ts.atBoot = clock, 0
	now := time.Now()
	ts.atMs = now.Add(time.Hour).UnixMilli() // the wall clock went back an hour after the install
	clock.set(31 * time.Minute)
	if q := ts.quiet(now); q < 31*time.Minute {
		t.Fatalf("quiet %v, want at least the 31 minutes the boot clock counted", q)
	}
	clock.set(math.MaxInt64)
	if q := ts.quiet(now); q != math.MaxInt64 {
		t.Fatalf("quiet %v with an unreadable boot clock, want the longest age", q)
	}

	up := newGitBrokerUpstream(t, "ghs_wall")
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))
	clock.set(31 * time.Minute)
	p.runToken.boot, p.runToken.atBoot, p.runToken.atMs = clock, 0, now.Add(time.Hour).UnixMilli()
	if err := p.brokerOfflineErr(); err != errBrokerOffline {
		t.Fatalf("offline error %v, want %v", err, errBrokerOffline)
	}
	select {
	case <-p.runToken.nudged():
	default:
		t.Fatal("the refusal left no wake")
	}
}

// TestTokenDoorRefusesAnExpiredReply: a reply whose expiry has passed is a renewal failure: the held token stays
// and a gate that has not opened stays closed, until a live reply arrives.
func TestTokenDoorRefusesAnExpiredReply(t *testing.T) {
	p := rcNewPlane(t, http.StatusOK, http.StatusOK)
	p.renewExp.Store(time.Now().Add(-time.Minute).Unix())
	if tok, _, _, err := renewToken(t.Context(), p.srv.URL, "held", p.srv.Client()); err == nil || tok != "" {
		t.Fatalf("token %q, error %v, want an error for an expired reply", tok, err)
	}
	if tok, _, err := recoverToken(t.Context(), p.srv.URL, "held", "key", p.srv.Client()); err != nil || tok != "recovered" {
		t.Fatalf("recover door: token %q, error %v, want its live reply", tok, err)
	}

	g := newLapseGate(&fakeBoot{}, 30*time.Minute, gateOpts{pausable: true})
	ts := newTokenSource("seed")
	rcGo(t, func(ctx context.Context) {
		runTokenRenewerGated(ctx, ts, p.srv.URL, p.srv.Client(), rcGatedTune(time.Hour), g)
	})
	if !gateEventually(5*time.Second, func() bool { return p.renews.Load() >= 3 }) {
		t.Fatalf("%d renews, want the loop to keep asking", p.renews.Load())
	}
	if !g.isClosed() || ts.Get() != "seed" {
		t.Fatalf("expired reply: gate closed %v, token %q, want a closed gate and the seed token", g.isClosed(), ts.Get())
	}
	p.renewExp.Store(time.Now().Add(time.Hour).Unix())
	if !gateEventually(5*time.Second, func() bool { return g.serving() && ts.Get() == "renewed" }) {
		t.Fatalf("a live reply did not open the gate: state %v, token %q", pgState(g), ts.Get())
	}
}
