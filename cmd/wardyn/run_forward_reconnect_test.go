// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// upFor is how long an attempt that comes up keeps running, and slack is the margin on every timing bound: both are
// wide against the 30ms settle so a scheduling stall on a busy runner cannot fail a test, while every defect these
// tests catch overshoots by far more.
const (
	upFor = 275 * time.Millisecond
	slack = 250 * time.Millisecond
)

// shrinkForwardTiming sets the reconnect timing small for one test. forwardNotifyTimeout stays as it is: the
// readiness listener reads it on its own goroutines, which may outlive the loop.
func shrinkForwardTiming(t *testing.T) {
	t.Helper()
	prev := [...]time.Duration{forwardSettle, forwardStartup, forwardBackoffMin, forwardBackoffMax, forwardGiveUp}
	forwardSettle, forwardStartup = 30*time.Millisecond, 150*time.Millisecond
	forwardBackoffMin, forwardBackoffMax = 5*time.Millisecond, 10*time.Millisecond
	forwardGiveUp = 400 * time.Millisecond
	t.Cleanup(func() {
		forwardSettle, forwardStartup, forwardBackoffMin, forwardBackoffMax, forwardGiveUp = prev[0], prev[1], prev[2], prev[3], prev[4]
	})
}

// runReadServer answers GET /api/v1/runs/{id} with h, or with a running run when h is nil, and counts the reads.
func runReadServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *sdk.Client, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	if h == nil {
		h = runStateHandler("RUNNING")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/runs/"+testRunID {
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		reads.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &sdk.Client{BaseURL: srv.URL}, &reads
}

func runStateHandler(state string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"state":%q}`, testRunID, state)
	}
}

// exit255 is ssh's exit when its connection ends.
func exit255() error { return &exitError{code: 255, err: errors.New("ssh: exit status 255")} }

// readyToken is the token in a readyEnv entry, "" when there is none.
func readyToken(env string) string {
	_, tok, _ := strings.Cut(env, "/")
	return tok
}

// readyValue is a readyEnv entry's value, as `run forward-ready` reads it from its environment.
func readyValue(env string) string { return strings.TrimPrefix(env, forwardReadyEnv+"=") }

// upThenEnd is an attempt that reports ready the way ssh's LocalCommand does, keeps running for d, and ends with
// ssh's 255.
func upThenEnd(ctx context.Context, env string, d time.Duration) error {
	forwardNotify(readyValue(env))
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	return exit255()
}

// attempts records each attempt: its readyEnv, when it started and ended, and whether its ctx was cancelled.
type attempts struct {
	mu   sync.Mutex
	list []attemptRec
}

type attemptRec struct {
	env        string
	start, end time.Time
	cancelled  bool
}

// run records one attempt around fn; n is the attempt's number from 1.
func (a *attempts) run(ctx context.Context, env string, fn func(ctx context.Context, env string, n int) error) error {
	a.mu.Lock()
	a.list = append(a.list, attemptRec{env: env, start: time.Now()})
	n := len(a.list)
	a.mu.Unlock()
	err := fn(ctx, env, n)
	a.mu.Lock()
	a.list[n-1].end, a.list[n-1].cancelled = time.Now(), ctx.Err() != nil
	a.mu.Unlock()
	return err
}

func (a *attempts) get() []attemptRec {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]attemptRec(nil), a.list...)
}

// loop runs forwardLoop with reconnect on, recording attempts. A loop that never stops ends at 10s with a nil
// return, which fails the test instead of hanging it.
func (a *attempts) loop(ctx context.Context, c *sdk.Client, stderr *bytes.Buffer, fn func(ctx context.Context, env string, n int) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return forwardLoop(ctx, c, testRunID, true, stderr, func(ctx context.Context, env string) error { return a.run(ctx, env, fn) })
}

// wantGaveUp checks a give-up return within forwardGiveUp+slack of the first attempt's end.
func wantGaveUp(t *testing.T, err error, firstEnd, returned time.Time) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "no forward has been up for") {
		t.Fatalf("err = %v, want the give-up error", err)
	}
	if took := returned.Sub(firstEnd); took > forwardGiveUp+slack {
		t.Errorf("returned %s after the forward ended, want within %s", took, forwardGiveUp+slack)
	}
}

func TestForwardLoop_ReconnectsAfterAForwardThatWasUp(t *testing.T) {
	shrinkForwardTiming(t)
	_, c, _ := runReadServer(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var a attempts
	var stderr bytes.Buffer
	err := a.loop(ctx, c, &stderr, func(ctx context.Context, env string, n int) error {
		if n <= 2 {
			return upThenEnd(ctx, env, upFor)
		}
		cancel()
		return nil
	})
	if err != nil {
		t.Fatalf("err = %v, want nil after Ctrl-C", err)
	}
	got := a.get()
	if len(got) < 3 {
		t.Fatalf("attempts = %d, want 3 or more", len(got))
	}
	seen := map[string]bool{}
	for i, r := range got {
		tok := readyToken(r.env)
		if !strings.HasPrefix(r.env, forwardReadyEnv+"=127.0.0.1:") || len(tok) != 32 || seen[tok] {
			t.Errorf("attempt %d: readyEnv %q, want a fresh 128-bit token on 127.0.0.1", i+1, r.env)
		}
		seen[tok] = true
	}
	if !strings.Contains(stderr.String(), "reconnecting in") {
		t.Errorf("stderr = %q, want the reconnecting line", stderr.String())
	}
}

func TestForwardLoop_FirstAttemptNeverUpReturnsItsResult(t *testing.T) {
	shrinkForwardTiming(t)
	for _, want := range []error{nil, exit255()} {
		_, c, reads := runReadServer(t, nil)
		var a attempts
		var stderr bytes.Buffer
		err := a.loop(context.Background(), c, &stderr, func(context.Context, string, int) error {
			time.Sleep(time.Millisecond)
			return want
		})
		if err != want || len(a.get()) != 1 || reads.Load() != 0 {
			t.Errorf("want %v: got %v, attempts %d, run reads %d; want its own result, 1 attempt, no read", want, err, len(a.get()), reads.Load())
		}
	}
}

func TestForwardLoop_FirstAttemptHasNoStartBound(t *testing.T) {
	shrinkForwardTiming(t)
	_, c, _ := runReadServer(t, nil)
	var a attempts
	var stderr bytes.Buffer
	want := exit255()
	err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, _ string, _ int) error {
		select {
		case <-ctx.Done():
		case <-time.After(3 * forwardStartup):
		}
		return want
	})
	got := a.get()
	if err != want || len(got) != 1 || got[0].cancelled {
		t.Errorf("err = %v, attempts %d, cancelled %v; want its own result, 1 attempt, never cancelled", err, len(got), len(got) > 0 && got[0].cancelled)
	}
}

// blockedStarts: attempt 1 is up and ends; every later attempt blocks until its ctx is cancelled, never reports,
// and returns nil.
func blockedStarts(ctx context.Context, env string, n int) error {
	if n == 1 {
		return upThenEnd(ctx, env, upFor)
	}
	<-ctx.Done()
	return nil
}

func TestForwardLoop_LongFailedSetupDoesNotResetTheBudget(t *testing.T) {
	shrinkForwardTiming(t)
	_, c, _ := runReadServer(t, nil)
	var a attempts
	var stderr bytes.Buffer
	err := a.loop(context.Background(), c, &stderr, blockedStarts)
	returned := time.Now()
	got := a.get()
	if len(got) < 2 {
		t.Fatalf("attempts = %d, want later attempts", len(got))
	}
	wantGaveUp(t, err, got[0].end, returned)
	full := 0
	for i, r := range got[1:] {
		took := r.end.Sub(r.start)
		if !r.cancelled || took > forwardStartup+slack {
			t.Errorf("attempt %d: cancelled %v after %s, want cancelled by the %s start bound", i+2, r.cancelled, took, forwardStartup)
		}
		if took >= forwardStartup-10*time.Millisecond {
			full++
		}
	}
	if full == 0 {
		t.Errorf("no later attempt ran to the %s start bound: %+v", forwardStartup, got)
	}
}

func TestForwardLoop_CancelWhileStarting(t *testing.T) {
	shrinkForwardTiming(t)
	_, c, _ := runReadServer(t, nil)
	t.Run("start", func(t *testing.T) {
		// The start bound and the give-up stay far past the 100ms cancel, so an attempt that ignored the
		// caller's cancel would run on to the start bound and miss the slack by more than a second.
		forwardStartup, forwardGiveUp = 2*time.Second, 3*time.Second
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var a attempts
		var stderr bytes.Buffer
		var cancelledAt atomic.Int64
		err := a.loop(ctx, c, &stderr, func(ctx context.Context, env string, n int) error {
			if n == 1 {
				return upThenEnd(ctx, env, upFor)
			}
			time.AfterFunc(100*time.Millisecond, func() { cancelledAt.Store(time.Now().UnixNano()); cancel() })
			<-ctx.Done()
			return nil
		})
		returned := time.Now()
		got := a.get()
		if err != nil || len(got) != 2 || !got[1].cancelled {
			t.Fatalf("err = %v, attempts %d; want nil and attempt 2 cancelled", err, len(got))
		}
		if took := returned.Sub(time.Unix(0, cancelledAt.Load())); took > slack {
			t.Errorf("returned %s after Ctrl-C, want within %s", took, slack)
		}
	})
	t.Run("backoff", func(t *testing.T) {
		forwardBackoffMin = 350 * time.Millisecond // the cancel at 120ms lands in this wait, after the run read
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var a attempts
		var stderr bytes.Buffer
		var cancelledAt atomic.Int64
		err := a.loop(ctx, c, &stderr, func(ctx context.Context, env string, _ int) error {
			err := upThenEnd(ctx, env, upFor)
			time.AfterFunc(120*time.Millisecond, func() { cancelledAt.Store(time.Now().UnixNano()); cancel() })
			return err
		})
		returned := time.Now()
		if err != nil || len(a.get()) != 1 {
			t.Fatalf("err = %v, attempts %d; want nil and no second attempt", err, len(a.get()))
		}
		if !strings.Contains(stderr.String(), "reconnecting in") {
			t.Fatalf("stderr = %q, want the cancel to land in the backoff", stderr.String())
		}
		if took := returned.Sub(time.Unix(0, cancelledAt.Load())); took > slack {
			t.Errorf("returned %s after Ctrl-C, want within %s", took, slack)
		}
	})
}

func TestForwardLoop_StopsWhenTheRunEnds(t *testing.T) {
	shrinkForwardTiming(t)
	_, c, _ := runReadServer(t, runStateHandler("COMPLETED"))
	var a attempts
	var stderr bytes.Buffer
	err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, env string, _ int) error {
		return upThenEnd(ctx, env, upFor)
	})
	if err == nil || !strings.Contains(err.Error(), "the run is COMPLETED; stopping") || len(a.get()) != 1 {
		t.Errorf("err = %v, attempts %d; want the run-ended stop after 1 attempt", err, len(a.get()))
	}
}

func TestForwardLoop_StopsOnARefusal(t *testing.T) {
	shrinkForwardTiming(t)
	t.Run("run read 403", func(t *testing.T) {
		_, c, _ := runReadServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"Not allowed.","reason":"forbidden"}`))
		})
		var a attempts
		var stderr bytes.Buffer
		err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, env string, _ int) error {
			return upThenEnd(ctx, env, upFor)
		})
		var ae *sdk.APIError
		if !errors.As(err, &ae) || ae.Status != http.StatusForbidden || len(a.get()) != 1 {
			t.Errorf("err = %v, attempts %d; want the 403 wrapped after 1 attempt", err, len(a.get()))
		}
	})
	t.Run("attempt 401", func(t *testing.T) {
		_, c, _ := runReadServer(t, nil)
		var a attempts
		var stderr bytes.Buffer
		err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, env string, n int) error {
			if n == 1 {
				return upThenEnd(ctx, env, upFor)
			}
			return &sdk.APIError{Status: http.StatusUnauthorized, Body: "{}"}
		})
		var ae *sdk.APIError
		if !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized || len(a.get()) != 2 {
			t.Errorf("err = %v, attempts %d; want the 401 and no third attempt", err, len(a.get()))
		}
	})
	t.Run("ticket mint refusal", func(t *testing.T) {
		for _, reason := range []string{"support_door_not_granted", "ssh_ticket_unsupported_caller", "capability_feature"} {
			_, c, _ := runReadServer(t, nil)
			var a attempts
			var stderr bytes.Buffer
			err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, env string, n int) error {
				if n == 1 {
					return upThenEnd(ctx, env, upFor)
				}
				return ticketMintError("forward", &sdk.APIError{Status: http.StatusForbidden, Reason: reason, Body: `{"error":"Refused."}`})
			})
			var ae *sdk.APIError
			if !errors.As(err, &ae) || ae.Reason != reason || len(a.get()) != 2 || exitCodeFor(err) != 1 {
				t.Errorf("%s: err = %v (exit %d), attempts %d; want the refusal, exit 1 and no third attempt", reason, err, exitCodeFor(err), len(a.get()))
			}
			if strings.Contains(err.Error(), "forward: forward:") {
				t.Errorf("%s: err = %q names the verb twice", reason, err)
			}
		}
	})
	t.Run("run read transport error", func(t *testing.T) {
		srv, c, _ := runReadServer(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var a attempts
		var stderr bytes.Buffer
		err := a.loop(ctx, c, &stderr, func(ctx context.Context, env string, n int) error {
			if n == 1 {
				err := upThenEnd(ctx, env, upFor)
				srv.Close()
				return err
			}
			cancel()
			return nil
		})
		if err != nil || len(a.get()) != 2 {
			t.Errorf("err = %v, attempts %d; want another attempt after a failed run read", err, len(a.get()))
		}
	})
}

// lastEnv is the last value env gives key, as a process reads it.
func lastEnv(env []string, key string) string {
	v := ""
	for _, e := range env {
		if k, val, ok := strings.Cut(e, "="); ok && k == key {
			v = val
		}
	}
	return v
}

func TestRunForward_TicketPathReportsAndMintsPerAttempt(t *testing.T) {
	shrinkForwardTiming(t)
	// This test checks each attempt's ticket and readiness token, not the timing: a minted ticket and a readiness
	// notice that take longer than the shrunk startup bound on a busy race runner must not end the loop.
	forwardStartup, forwardGiveUp = time.Second, 2*time.Second
	conflictingSSHConfig(t, homeWithKey(t, false))
	knowsFork(t, true)
	hk := newTestHostKey(t)
	f := newTicketFixture(t, ticketHealthz(hk, true, ""))
	// The fixture has no run read; put one in front of it.
	target, err := url.Parse(f.url)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/runs/"+testRunID, runStateHandler("RUNNING"))
	mux.Handle("/", httputil.NewSingleHostReverseProxy(target))
	front := httptest.NewServer(mux)
	t.Cleanup(front.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var argvs [][]string
	var tickets, readies, envErrs []string
	prev := runSSHChild
	runSSHChild = func(c *exec.Cmd) error {
		argvs = append(argvs, c.Args)
		tickets = append(tickets, lastEnv(c.Env, sshTicketEnv))
		envErrs = append(envErrs, ticketThenReadyEnv(c.Env, len(argvs)))
		ready := lastEnv(c.Env, forwardReadyEnv)
		readies = append(readies, ready)
		forwardNotify(ready)
		time.Sleep(upFor)
		if len(argvs) == 2 {
			cancel()
		}
		return exit255()
	}
	t.Cleanup(func() { runSSHChild = prev })
	t.Setenv(sshTicketEnv, "")

	cmd := runForwardCmd(func() *sdk.Client { return &sdk.Client{BaseURL: front.URL, Token: "bearer-x"} })
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{testRunID, "8080:3000"})
	cmd.SilenceUsage = true
	if err := cmd.Execute(); err != nil {
		t.Fatalf("err = %v, want nil after Ctrl-C; stderr %q", err, errOut.String())
	}
	if len(argvs) != 2 || f.mints.Load() != 2 {
		t.Fatalf("ssh runs %d, mints %d; want 2 and 2", len(argvs), f.mints.Load())
	}
	eq(t, tickets, []string{"tkt-1", "tkt-2"})
	for i, e := range envErrs {
		if e != "" {
			t.Errorf("attempt %d: %s", i+1, e)
		}
	}
	if v := os.Getenv(sshTicketEnv); v != "" {
		t.Errorf("this process's %s = %q after the runs; want it never set", sshTicketEnv, v)
	}
	tok1, tok2 := readyToken(readies[0]), readyToken(readies[1])
	if len(tok1) != 32 || len(tok2) != 32 || tok1 == tok2 {
		t.Errorf("ready entries %q, want two different tokens", readies)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "LocalCommand=" + strings.ReplaceAll(cliutil.ShellQuote(exe)+" run forward-ready", "%", "%%")
	for i, argv := range argvs {
		joined := "\x00" + strings.Join(argv, "\x00") + "\x00"
		pins := append(slices.Clip(forwardSupervised), forwardForeground...)
		if len(argv) <= len(pins) || strings.Join(argv[1:1+len(pins)], " ") != strings.Join(pins, " ") {
			t.Errorf("attempt %d argv %q, want %q first, ahead of the ssh config", i+1, argv, pins)
		}
		if !strings.Contains(joined, "\x00PermitLocalCommand=yes\x00") || !strings.Contains(joined, "\x00"+wantLine+"\x00") {
			t.Errorf("attempt %d argv %q, want PermitLocalCommand=yes and %q", i+1, argv, wantLine)
		}
		for _, secret := range []string{"tkt-1", "tkt-2", tok1, tok2} {
			if strings.Contains(joined, secret) {
				t.Errorf("attempt %d argv %q holds %q", i+1, argv, secret)
			}
		}
	}
	if !strings.Contains(errOut.String(), "reconnecting in") {
		t.Errorf("stderr = %q, want the reconnecting line", errOut.String())
	}
}

// ticketThenReadyEnv says what is wrong with a reconnecting ticket-path child's environment, or "": the scrubbed
// environment, then the attempt's ticket once, then the readiness entry last, and the ticket never in this process.
func ticketThenReadyEnv(env []string, attempt int) string {
	if v := os.Getenv(sshTicketEnv); v != "" {
		return fmt.Sprintf("this process's %s = %q at the child's start; want it never set", sshTicketEnv, v)
	}
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, sshTicketEnv+"=") {
			n++
		}
	}
	want := fmt.Sprintf("%s=tkt-%d", sshTicketEnv, attempt)
	if n != 1 || len(env) < 2 || env[len(env)-2] != want || !strings.HasPrefix(env[len(env)-1], forwardReadyEnv+"=") {
		return fmt.Sprintf("child env holds the ticket %d times and ends %q; want %q once, then the %s entry last", n, env[max(0, len(env)-2):], want, forwardReadyEnv)
	}
	if !slices.Equal(env[:len(env)-2], cliutil.ScrubChildEnv(os.Environ())) {
		return "the entries before the ticket are not the scrubbed environment"
	}
	return ""
}

func TestForwardReadyOpts(t *testing.T) {
	supervised := []string{"-o", "ClearAllForwardings=no", "-o", "ExitOnForwardFailure=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none"}
	local := []string{"-o", "PermitLocalCommand=yes", "-o", "LocalCommand='/opt/war dyn%%x/wardyn' run forward-ready"}
	// An ssh that knows ForkAfterAuthentication gets it pinned off, with the other pins; one that does not, never sees it.
	for _, tc := range []struct {
		foreground bool
		want       []string
	}{
		{true, append(append(append([]string{}, supervised...), "-o", "ForkAfterAuthentication=no"), local...)},
		{false, append(append([]string{}, supervised...), local...)},
	} {
		opts, ok := forwardReadyOpts("linux", "/opt/war dyn%x/wardyn", tc.foreground)
		if !ok {
			t.Fatal("ok = false for a plain path")
		}
		eq(t, opts, tc.want)
	}
	for _, bad := range []string{"/opt/a'b/wardyn", `/opt/a"b/wardyn`, `/opt/a\b/wardyn`, "/opt/a\nb/wardyn", ""} {
		if opts, ok := forwardReadyOpts("linux", bad, true); ok || opts != nil {
			t.Errorf("path %q: ok %v, opts %q; want no readiness", bad, ok, opts)
		}
	}
	if _, ok := forwardReadyOpts("windows", `C:\w\wardyn.exe`, true); ok {
		t.Error("windows: ok = true, want false")
	}
	if _, ok := forwardReadyOpts("darwin", "/usr/local/bin/wardyn", true); !ok {
		t.Error("darwin: ok = false, want true")
	}
}

// stillOpen reports whether ch stays open for 100ms.
func stillOpen(ch <-chan time.Time) bool {
	select {
	case <-ch:
		return false
	case <-time.After(100 * time.Millisecond):
		return true
	}
}

func TestForwardReadinessTakesOnlyThisAttemptsToken(t *testing.T) {
	rd, err := newForwardReadiness()
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	env1, _ := rd.arm()
	env2, ch2 := rd.arm()
	forwardNotify(readyValue(env1))
	if !stillOpen(ch2) {
		t.Fatal("an earlier attempt's token closed this attempt's channel")
	}
	forwardNotify(readyValue(env2))
	select {
	case <-ch2:
	case <-time.After(2 * time.Second):
		t.Fatal("this attempt's token did not close its channel")
	}
	env3, ch3 := rd.arm()
	addr, tok, _ := strings.Cut(readyValue(env3), "/")
	wrong := strings.Repeat("0", len(tok))
	if wrong == tok {
		wrong = strings.Repeat("1", len(tok))
	}
	forwardNotify(addr + "/" + wrong)
	if !stillOpen(ch3) {
		t.Fatal("a wrong token of the right length closed the channel")
	}
	// A report goes only to 127.0.0.1 and only with a token: listeners this computer has, reached by another name or
	// address, or sent no token, see no connection at all.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	_, port, _ := net.SplitHostPort(probe.Addr().String())
	quiet := []net.Listener{probe}
	sends := []string{"localhost:" + port + "/abc", "127.0.0.1:" + port + "/", "garbage", "10.0.0.1:9/abc"}
	if alt, err := net.Listen("tcp", "127.0.0.2:0"); err == nil { // Linux answers all of 127/8; others may not
		defer alt.Close()
		quiet = append(quiet, alt)
		sends = append(sends, alt.Addr().String()+"/abc")
	}
	for _, v := range sends {
		forwardNotify(v)
	}
	for _, ln := range quiet {
		_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(200 * time.Millisecond))
		if c, err := ln.Accept(); err == nil {
			c.Close()
			t.Errorf("forwardNotify dialled %s, want reports to 127.0.0.1 with a token only (sent %q)", ln.Addr(), sends)
		}
	}

	t.Setenv(forwardReadyEnv, "")
	_ = os.Unsetenv(forwardReadyEnv)
	cmd := forwardReadyCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil || out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("forward-ready with nothing set: err %v, stdout %q, stderr %q; want nil and silence", err, out.String(), errOut.String())
	}
}

func TestForwardLoop_CompetingListenerAndAStalledStartAreBounded(t *testing.T) {
	shrinkForwardTiming(t)
	// Another program holds a local port for the whole test: ssh's own bind would fail, so it never reports.
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	_, c, _ := runReadServer(t, nil)
	for _, tc := range []struct {
		name    string
		startup time.Duration
	}{{"startup 150ms", 150 * time.Millisecond}, {"startup past the whole outage", 5 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			forwardStartup = tc.startup
			var a attempts
			var stderr bytes.Buffer
			err := a.loop(context.Background(), c, &stderr, blockedStarts)
			returned := time.Now()
			got := a.get()
			if len(got) < 2 {
				t.Fatalf("attempts = %d, want later attempts", len(got))
			}
			wantGaveUp(t, err, got[0].end, returned)
			for i, r := range got[1:] {
				if !r.cancelled {
					t.Errorf("attempt %d was not cancelled", i+2)
				}
			}
			if tc.startup > forwardGiveUp && len(got) != 2 {
				t.Errorf("attempts = %d, want one later attempt cancelled at the deadline", len(got))
			}
		})
	}
}

func TestForwardLoop_ReadyButShortLivedIsNotUp(t *testing.T) {
	shrinkForwardTiming(t)
	forwardSettle = 120 * time.Millisecond // a stall in a 5ms attempt cannot reach the settle; attempt 1 still lasts upFor
	_, c, _ := runReadServer(t, nil)
	var a attempts
	var stderr bytes.Buffer
	err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, env string, n int) error {
		if n == 1 {
			return upThenEnd(ctx, env, upFor)
		}
		return upThenEnd(ctx, env, 5*time.Millisecond)
	})
	returned := time.Now()
	got := a.get()
	if len(got) < 2 {
		t.Fatalf("attempts = %d, want later attempts", len(got))
	}
	wantGaveUp(t, err, got[0].end, returned)

	// A first attempt that reports and ends before the settle returns its own result.
	var b attempts
	want := exit255()
	err = b.loop(context.Background(), c, &stderr, func(_ context.Context, env string, _ int) error {
		forwardNotify(readyValue(env))
		time.Sleep(5 * time.Millisecond)
		return want
	})
	if err != want || len(b.get()) != 1 {
		t.Errorf("err = %v, attempts %d; want its own result after 1 attempt", err, len(b.get()))
	}
}

func TestForwardLoop_StatusReadAndBackoffEndAtTheDeadline(t *testing.T) {
	shrinkForwardTiming(t)
	forwardGiveUp = 100 * time.Millisecond
	forwardBackoffMin, forwardBackoffMax = time.Second, 2*time.Second
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
	}{
		{"slow run read", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
			}
			runStateHandler("RUNNING")(w, r)
		}},
		{"backoff", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c, _ := runReadServer(t, tc.h)
			var a attempts
			var stderr bytes.Buffer
			err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, env string, _ int) error {
				return upThenEnd(ctx, env, upFor)
			})
			returned := time.Now()
			got := a.get()
			if len(got) != 1 {
				t.Fatalf("attempts = %d, want 1 (the budget ends before a second)", len(got))
			}
			wantGaveUp(t, err, got[0].end, returned)
		})
	}
}

func TestForwardLoop_ReconnectFalseRunsOnce(t *testing.T) {
	_, c, reads := runReadServer(t, nil)
	var envs []string
	want := exit255()
	var stderr bytes.Buffer
	err := forwardLoop(context.Background(), c, testRunID, false, &stderr, func(_ context.Context, env string) error {
		envs = append(envs, env)
		return want
	})
	if err != want || len(envs) != 1 || envs[0] != "" || reads.Load() != 0 {
		t.Errorf("err = %v, attempts %q, run reads %d; want its result, one attempt with no ready entry, no read", err, envs, reads.Load())
	}
}

// A cancelled ssh gets SIGTERM before any kill, so ssh can restore a terminal it left at a passphrase prompt.
func TestRunSSHBinaryCancelSendsSIGTERMFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM; the child is killed after WaitDelay")
	}
	dir := t.TempDir()
	mark, ready := filepath.Join(dir, "got-term"), filepath.Join(dir, "ready")
	fakeBinOnPath(t, "ssh", "#!/bin/sh\ntrap 'echo term > "+mark+"; exit 0' TERM\n: > "+ready+"\nwhile :; do sleep 0.05; done\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancelledAt atomic.Int64
	go func() { // cancel only once the fake ssh has its trap set, so the signal cannot beat it
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(ready); err == nil {
				break
			}
		}
		cancelledAt.Store(time.Now().UnixNano())
		cancel()
	}()
	_ = runSSHBinaryEnv(ctx, []string{"-N"}, nil)
	if took := time.Since(time.Unix(0, cancelledAt.Load())); took > time.Second {
		t.Errorf("ssh took %s to end after the cancel, want it to exit on SIGTERM well before the 2s kill", took)
	}
	if got, err := os.ReadFile(mark); err != nil || strings.TrimSpace(string(got)) != "term" {
		t.Errorf("the child saw no SIGTERM (%v, %q); want SIGTERM before any kill", err, got)
	}
}

// conflictingSSHConfig writes an ssh config under home that would make a ready report lie if it won: it drops the -L
// listeners, forks ssh away and hands the forwards to a control master.
func conflictingSSHConfig(t *testing.T, home string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, ".ssh", "config"), "Host *\n  ClearAllForwardings yes\n  ExitOnForwardFailure no\n  ForkAfterAuthentication yes\n  ControlMaster auto\n  ControlPath ~/.ssh/cm-%C\n")
}

// knowsFork answers whether ssh knows ForkAfterAuthentication for one test.
func knowsFork(t *testing.T, known bool) {
	t.Helper()
	prev := forwardSSHKnowsFork
	forwardSSHKnowsFork = func(context.Context) bool { return known }
	t.Cleanup(func() { forwardSSHKnowsFork = prev })
}

// legacyProbeMsg is how OpenSSH 9.6 refuses an option it does not know (measured with a made-up keyword in place of
// ForkAfterAuthentication), and legacyProbe answers the probe that way.
const (
	legacyProbeMsg = "echo 'command-line: line 0: Bad configuration option: forkafterauthentication' >&2"
	legacyProbe    = legacyProbeMsg + "; exit 255"
)

// forkProbeSSH puts an ssh(1) on PATH that answers the ForkAfterAuthentication probe (`ssh -o ... -G ...`) by running
// the shell line probe and records its arguments in the first returned file, and records any other run's arguments in
// the second and exits 0.
func forkProbeSSH(t *testing.T, probe string) (probeLog, runLog string) {
	t.Helper()
	dir := t.TempDir()
	probeLog, runLog = filepath.Join(dir, "probe-args"), filepath.Join(dir, "ssh-args")
	fakeBinOnPath(t, "ssh", "#!/bin/sh\nif [ \"$3\" = -G ]; then\n  for a in \"$@\"; do printf '%s\\n' \"$a\"; done > "+probeLog+
		"\n  "+probe+"\nfi\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > "+runLog+"\nexit 0\n")
	return probeLog, runLog
}

// The foreground pin is left out only when ssh exits 255 naming ForkAfterAuthentication as a bad option, however long
// its stderr stays open. A timeout, a signal, no ssh at all, another status or another message keeps it, even beside
// the legacy message. Only the rows marked short shrink the bound, since they need it to expire; the rest keep 5s.
func TestForwardSSHKnowsFork_PinsUnlessSSHRefusesTheKeyword(t *testing.T) {
	for _, tc := range []struct {
		name, probe string
		short, pin  bool
	}{
		{"exits 0", "exit 0", false, true},
		{"refuses the keyword", legacyProbe, false, false},
		{"refuses it in capitals", "echo 'Bad configuration option: ForkAfterAuthentication' >&2; exit 255", false, false},
		{"refuses while a child holds stderr past the bound", legacyProbeMsg + "; sleep 5 & exit 255", true, false},
		{"255 with another message", "echo 'ssh: Could not resolve hostname' >&2; exit 255", false, true},
		{"255 refusing another option", "echo 'command-line: line 0: Bad configuration option: foo' >&2; exit 255", false, true},
		{"255 naming the keyword without a refusal", "echo 'forkafterauthentication: something else' >&2; exit 255", false, true},
		{"255 with the keyword cut short", "echo 'command-line: line 0: Bad configuration option: forkafterauth' >&2; exit 255", false, true},
		{"254 with the legacy message", legacyProbeMsg + "; exit 254", false, true},
		{"another status with the legacy message", legacyProbeMsg + "; exit 1", false, true},
		{"past the bound", legacyProbeMsg + "; exec sleep 5", true, true},
		{"killed by a signal", legacyProbeMsg + "; kill -9 $$", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.short {
				prev := forwardProbeBound
				forwardProbeBound = 500 * time.Millisecond
				t.Cleanup(func() { forwardProbeBound = prev })
			}
			forkProbeSSH(t, tc.probe)
			start := time.Now()
			if got := forwardSSHKnowsFork(context.Background()); got != tc.pin {
				t.Errorf("pin = %v, want %v", got, tc.pin)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("probe took %v, want it bounded", d)
			}
		})
	}
	t.Run("no ssh on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if !forwardSSHKnowsFork(context.Background()) {
			t.Error("pin = false, want it kept when there is no ssh to ask")
		}
	})
}

// On the key path the supervised options come first on argv, so they win over the user's ssh config (ssh keeps the
// first value it reads, and argv is read before any file). ForkAfterAuthentication=no joins them unless the
// client refuses the keyword. With reconnect off the argv is the one-shot one and no probe runs.
func TestRunForward_SupervisedOptionsComeFirst(t *testing.T) {
	conflictingSSHConfig(t, homeWithKey(t, true))
	f := newGatewayFixture(t, gatewayOnHealthz, oneKey)
	for _, tc := range []struct {
		probe string
		pins  []string
	}{
		{"exit 0", append(slices.Clip(forwardSupervised), forwardForeground...)},
		{legacyProbe, forwardSupervised},
	} {
		probeLog, runLog := forkProbeSSH(t, tc.probe)
		if _, err := runGateway(t, runForwardCmd, f, "", testRunID, "3000"); err != nil {
			t.Fatal(err)
		}
		eq(t, readArgs(t, probeLog), []string{"-o", "ForkAfterAuthentication=no", "-G", "-F", "none", "wardyn-probe.invalid"})
		argv := readArgs(t, runLog)
		if len(argv) <= len(tc.pins)+4 || strings.Join(argv[:len(tc.pins)], " ") != strings.Join(tc.pins, " ") {
			t.Fatalf("probe %q: argv %q, want %q first", tc.probe, argv, tc.pins)
		}
		if rest := argv[len(tc.pins):]; rest[0] != "-o" || rest[1] != "PermitLocalCommand=yes" || !strings.HasPrefix(rest[3], "LocalCommand=") || rest[4] != "-N" {
			t.Errorf("probe %q: argv %q, want the LocalCommand options and then the forward's own", tc.probe, argv)
		}
	}
	probeLog, runLog := forkProbeSSH(t, "exit 0")
	if _, err := runGateway(t, runForwardCmd, f, "", testRunID, "3000", "--reconnect=false"); err != nil {
		t.Fatal(err)
	}
	neverRan(t, probeLog)
	if joined := strings.Join(readArgs(t, runLog), " "); strings.Contains(joined, "ClearAllForwardings") || strings.Contains(joined, "ControlMaster") ||
		strings.Contains(joined, "LocalCommand") || strings.Contains(joined, "ForkAfterAuthentication") {
		t.Errorf("--reconnect=false argv %q, want the one-shot argv with no supervised options", joined)
	}
}

// A report that comes just before the give-up deadline, with its settle crossing it, does not count the attempt up:
// the loop stops at the deadline.
func TestForwardLoop_LateReportDoesNotStretchTheGiveUp(t *testing.T) {
	shrinkForwardTiming(t)
	forwardSettle, forwardStartup = 400*time.Millisecond, 5*time.Second
	_, c, _ := runReadServer(t, nil)
	var a attempts
	var stderr bytes.Buffer
	err := a.loop(context.Background(), c, &stderr, func(ctx context.Context, env string, n int) error {
		if n == 1 {
			return upThenEnd(ctx, env, 2*forwardSettle)
		}
		// Report 100ms before the deadline, so the settle would end 300ms after it.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Until(a.get()[0].end.Add(forwardGiveUp - 100*time.Millisecond))):
		}
		forwardNotify(readyValue(env))
		<-ctx.Done()
		return nil
	})
	returned := time.Now()
	got := a.get()
	if len(got) != 2 || !got[1].cancelled {
		t.Fatalf("attempts = %d, want the late attempt cancelled at the deadline", len(got))
	}
	wantGaveUp(t, err, got[0].end, returned)
}

// judgeForwardReport decides on instants: a report at or after the start deadline is late, and one whose settle ends
// at or after the give-up instant can never count; before either, it settles. A zero deadline is none.
func TestJudgeForwardReport(t *testing.T) {
	base := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	const settle = 10 * time.Second
	ms := time.Millisecond
	for _, tc := range []struct {
		name                     string
		readyAt, startBy, stopAt time.Time
		want                     forwardReport
	}{
		{"no deadlines", base, time.Time{}, time.Time{}, forwardReportSettles},
		{"report before the start deadline", base.Add(-ms), base, time.Time{}, forwardReportSettles},
		{"report at the start deadline", base, base, time.Time{}, forwardReportLate},
		{"report after the start deadline", base.Add(ms), base, time.Time{}, forwardReportLate},
		{"settle ends before the give-up", base.Add(-settle - ms), time.Time{}, base, forwardReportSettles},
		{"settle ends at the give-up", base.Add(-settle), time.Time{}, base, forwardReportPastGiveUp},
		{"settle ends after the give-up", base.Add(-settle + ms), time.Time{}, base, forwardReportPastGiveUp},
		{"late wins over past the give-up", base, base, base, forwardReportLate},
	} {
		if got := judgeForwardReport(tc.readyAt, tc.startBy, tc.stopAt, settle); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

// heldTimers makes the first n timers an attempt starts never fire and every later one fire at once, so a test can
// leave a deadline unread while the next timer is ready.
func heldTimers(t *testing.T, n int) {
	t.Helper()
	prev := forwardTimer
	var made atomic.Int32
	forwardTimer = func(time.Duration) (<-chan time.Time, func() bool) {
		c := make(chan time.Time, 1)
		if made.Add(1) > int32(n) {
			c <- time.Now()
		}
		return c, func() bool { return true }
	}
	t.Cleanup(func() { forwardTimer = prev })
}

// An attempt judges its report on instants, whatever channel select reads first. The deadline timers are held back,
// so on a revert to timer order alone the only readable channels would count the attempt up.
func TestForwardAttemptJudgesReportsOnInstants(t *testing.T) {
	shrinkForwardTiming(t)
	block := func(ctx context.Context) error {
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
		return nil
	}
	t.Run("report at the start deadline", func(t *testing.T) {
		heldTimers(t, 1) // the start timer never fires; a settle timer would fire at once
		startBy := time.Now().Add(time.Second)
		ready := make(chan time.Time, 1)
		ready <- startBy
		up, err := forwardAttempt(context.Background(), startBy, time.Time{}, ready, block)
		if up || !errors.Is(err, errForwardNotUp) {
			t.Errorf("up %v, err %v; want a start timeout", up, err)
		}
	})
	t.Run("settle ending at the give-up", func(t *testing.T) {
		heldTimers(t, 1) // the give-up timer never fires; a settle timer would fire at once
		stopAt := time.Now().Add(time.Second)
		ready := make(chan time.Time, 1)
		ready <- stopAt.Add(-forwardSettle)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		up, err := forwardAttempt(ctx, time.Time{}, stopAt, ready, block)
		if up {
			t.Errorf("up %v, err %v; want an attempt whose settle reaches the give-up never counted up", up, err)
		}
	})
}

// A report that arrived before the start deadline counts, even when the start timer is readable beside it. Go's
// select picks between two readable channels at random, so a revert to judging the start timer alone fails each
// round with even odds; 64 rounds make that a failure in all but 2^-64 of runs. The settle timer's send closes
// settled, so the attempt ends only after forwardAttempt has counted it up.
func TestForwardAttemptCountsAReportWaitingBesideTheStartTimer(t *testing.T) {
	prev := forwardTimer
	t.Cleanup(func() { forwardTimer = prev })
	for round := range 64 {
		made := 0
		settled, quit := make(chan struct{}), make(chan struct{})
		forwardTimer = func(time.Duration) (<-chan time.Time, func() bool) {
			made++
			if made == 1 { // the start timer, readable at once
				c := make(chan time.Time, 1)
				c <- time.Now()
				return c, func() bool { return true }
			}
			c := make(chan time.Time) // the settle timer
			go func() {
				select {
				case c <- time.Now():
					close(settled)
				case <-quit:
				}
			}()
			return c, func() bool { return true }
		}
		startBy := time.Now().Add(time.Second)
		ready := make(chan time.Time, 1)
		ready <- startBy.Add(-time.Hour) // before the start deadline, and its settle long over when the attempt ends
		up, err := forwardAttempt(context.Background(), startBy, time.Time{}, ready, func(ctx context.Context) error {
			select {
			case <-settled:
			case <-ctx.Done():
			}
			return nil
		})
		close(quit)
		if !up || err != nil {
			t.Fatalf("round %d: up %v, err %v; want a report before the start deadline counted up", round, up, err)
		}
	}
}

// An attempt whose settle is armed when the give-up timer is read counts up: a settle is armed only when it ends
// before the give-up instant. Both timers are readable when the loop reaches them, and select reads the give-up
// timer before the report in about one round in four, so a revert to cancelling on it passes all 64 rounds in about
// one run in 10^8 ((3/4)^64).
func TestForwardAttemptCountsAnArmedSettleWhenTheGiveUpTimerIsRead(t *testing.T) {
	prev := forwardTimer
	t.Cleanup(func() { forwardTimer = prev })
	forwardTimer = func(time.Duration) (<-chan time.Time, func() bool) {
		c := make(chan time.Time, 1)
		c <- time.Now() // the give-up timer and the settle timer are both due
		return c, func() bool { return true }
	}
	for round := range 64 {
		stopAt := time.Now().Add(time.Hour)
		ready := make(chan time.Time, 1)
		ready <- time.Now().Add(-forwardSettle - time.Second) // its settle is over when the attempt ends
		up, err := forwardAttempt(context.Background(), time.Time{}, stopAt, ready, func(context.Context) error {
			time.Sleep(20 * time.Millisecond) // the loop reads both timers meanwhile
			return nil
		})
		if !up || err != nil {
			t.Fatalf("round %d: up %v, err %v; want the attempt counted up", round, up, err)
		}
	}
}

// An attempt is judged by when it ended against its settle instant, not by which of the end and the settle timer
// select reads first. Every timer fires at once here (settle ends an hour on), so the end and the settle timer are
// both readable when the loop reaches them, and a revert to reading the timer as "up" fails about half the rounds;
// 64 rounds make that a failure in all but 2^-64 of runs.
func TestForwardAttemptEndedBeforeSettleIsNotUp(t *testing.T) {
	prev := forwardSettle
	t.Cleanup(func() { forwardSettle = prev })
	forwardSettle = time.Hour
	heldTimers(t, 0)
	for round := range 64 {
		ready := make(chan time.Time, 1)
		ready <- time.Now()
		up, err := forwardAttempt(context.Background(), time.Time{}, time.Time{}, ready, func(context.Context) error { return nil })
		if up || err != nil {
			t.Fatalf("round %d: up %v, err %v; want an attempt that ended before its settle counted down", round, up, err)
		}
	}
}

// The other side: an attempt that ended after its settle instant is up even when the settle timer was never read,
// because the timers here never fire. A revert to counting the timer alone fails every round.
func TestForwardAttemptEndedAfterSettleIsUp(t *testing.T) {
	heldTimers(t, 10)
	for round := range 64 {
		ready := make(chan time.Time, 1)
		ready <- time.Now().Add(-forwardSettle - time.Second)
		up, err := forwardAttempt(context.Background(), time.Time{}, time.Time{}, ready, func(context.Context) error {
			time.Sleep(time.Millisecond)
			return nil
		})
		if !up || err != nil {
			t.Fatalf("round %d: up %v, err %v; want an attempt that ended after its settle counted up", round, up, err)
		}
	}
}
