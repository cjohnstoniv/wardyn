// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// Reconnect timing for `run forward` on the gateway path. Vars only so a test can shrink them.
var (
	// forwardSettle: a forward is up once ssh has reported ready and kept running this long, so a forward that drops
	// at once does not reset the outage budget.
	forwardSettle = 10 * time.Second
	// forwardStartup bounds how long a reconnect may take to report ready; the first attempt has no bound (a key
	// passphrase may be being typed).
	forwardStartup = 30 * time.Second
	// forwardBackoffMin is the first wait between attempts; it doubles up to forwardBackoffMax.
	forwardBackoffMin = time.Second
	forwardBackoffMax = 15 * time.Second
	// forwardGiveUp ends the command when no forward has been up for this long.
	forwardGiveUp = 2 * time.Minute
	// forwardNotifyTimeout bounds `run forward-ready`'s dial and write, and the listener's read: ssh waits for its
	// LocalCommand before it serves the forward.
	forwardNotifyTimeout = 2 * time.Second
)

// forwardReadyEnv carries "127.0.0.1:<port>/<token>" from this command, through ssh(1)'s environment, to the
// `run forward-ready` LocalCommand.
const forwardReadyEnv = "WARDYN_FORWARD_READY"

// forwardKeepalive is ssh(1)'s keepalive on every gateway forward: ssh notices a dead path in about a minute and
// exits, so the loop reconnects instead of leaving a forward that hangs until TCP gives up.
var forwardKeepalive = []string{"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"}

// errForwardNotUp is a reconnect stopped at forwardStartup, or at the give-up deadline before it was up.
var errForwardNotUp = errors.New("forward: ssh did not bring the forward up in time")

// forwardSupervised pins, ahead of the user's ssh config (ssh keeps the first value it reads, and argv is read first),
// what a ready report must mean: this ssh keeps its -L listeners (ClearAllForwardings), a listener it cannot bind
// ends it (ExitOnForwardFailure), and it holds the forwards itself rather than handing them to a control master.
var forwardSupervised = []string{"-o", "ClearAllForwardings=no", "-o", "ExitOnForwardFailure=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none"}

// forwardForeground keeps a supervised ssh in the foreground, so a ForkAfterAuthentication in the user's config cannot
// leave a detached forward the command no longer watches. It is left out only for a client that refuses the keyword
// (older than OpenSSH 8.7), which would not start with it and cannot fork from its config either.
// IgnoreUnknown is no way around that: ssh keeps the first IgnoreUnknown it reads, so one on argv would replace the
// user's own and break a config that leans on it.
var forwardForeground = []string{"-o", "ForkAfterAuthentication=no"}

// forwardReadyOpts returns the options that make ssh(1) report an attempt ready, forwardSupervised first, then
// forwardForeground when foreground is true: once it has authenticated and bound every -L listener
// (ExitOnForwardFailure ends it first when one fails), it runs `wardyn run forward-ready` as its LocalCommand. The
// line holds only this program's path, single-quoted for the user's shell, with every % doubled, since ssh expands %
// tokens in it. The address and token travel in ssh's environment, never in the line. ok is false on Windows
// (Win32-OpenSSH 7.7 ends ssh on any LocalCommand, and how cmd.exe reads the line is unchecked) and for a path holding
// a quote, a backslash or a control character (proxyCommandWords' rule: fish reads a backslash inside single quotes).
func forwardReadyOpts(goos, exe string, foreground bool) (opts []string, ok bool) {
	if goos == "windows" || exe == "" || strings.ContainsAny(exe, `'"\`) || strings.IndexFunc(exe, unicode.IsControl) >= 0 {
		return nil, false
	}
	line := strings.ReplaceAll(cliutil.ShellQuote(exe)+" run forward-ready", "%", "%%")
	opts = slices.Clip(forwardSupervised)
	if foreground {
		opts = append(opts, forwardForeground...)
	}
	return append(opts, "-o", "PermitLocalCommand=yes", "-o", "LocalCommand="+line), true
}

// forwardProbeBound bounds the ForkAfterAuthentication probe twice over: ssh is killed once it has run this long, and
// its stderr is then given this long again to close, so the probe takes at most two bounds. A var so a test can
// shorten it.
var forwardProbeBound = 5 * time.Second

// forwardSSHKnowsFork reports false only when ssh(1) on PATH says it does not know ForkAfterAuthentication: an offline
// `ssh -G` that reads no config file (-F none) and is given that option first exits normally with status 255 and
// names the option as a bad configuration option. That answer counts whenever it arrives; a killed probe never exits
// normally. Every other outcome (success, a timeout, no ssh, a signal, any other status or message) keeps the pin, so
// a supervised ssh never runs without it on a guess; a client that cannot take it then fails at start with its own
// error. The option comes before -G so that a client too old for -G (before 6.8) still refuses the option first. It
// asks the client rather than parsing `ssh -V`, whose wording differs between vendors and does not show backports. A
// var so a test can answer it.
var forwardSSHKnowsFork = func(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, forwardProbeBound)
	defer cancel()
	c := exec.CommandContext(ctx, "ssh", "-o", "ForkAfterAuthentication=no", "-G", "-F", "none", "wardyn-probe.invalid")
	c.Env = cliutil.ScrubChildEnv(os.Environ())
	c.WaitDelay = forwardProbeBound
	var stderr probeStderr
	c.Stderr = &stderr
	var exit *exec.ExitError
	if err := c.Run(); !errors.As(err, &exit) || !exit.Exited() || exit.ExitCode() != 255 {
		return true
	}
	msg := strings.ToLower(string(stderr))
	return !strings.Contains(msg, "bad configuration option") || !strings.Contains(msg, "forkafterauthentication")
}

// probeStderr keeps the first 4 KiB written to it and drops the rest.
type probeStderr []byte

func (w *probeStderr) Write(p []byte) (int, error) {
	*w = append(*w, p[:min(len(p), max(0, 4096-len(*w)))]...)
	return len(p), nil
}

// thisForwardReadyOpts is forwardReadyOpts for this program on this OS, with forwardForeground unless ssh refuses it.
func thisForwardReadyOpts(ctx context.Context) ([]string, bool) {
	exe, err := os.Executable()
	if err != nil {
		return nil, false
	}
	if _, ok := forwardReadyOpts(runtime.GOOS, exe, false); !ok {
		return nil, false
	}
	return forwardReadyOpts(runtime.GOOS, exe, forwardSSHKnowsFork(ctx))
}

// forwardReadiness takes `run forward-ready` reports on one loopback listener for the whole command. arm starts an
// attempt with a fresh random token. It returns that attempt's environment entry and a channel that receives the
// instant a report carrying the token arrived. Any other report, including the token of an earlier attempt, is
// dropped.
type forwardReadiness struct {
	ln  net.Listener
	mu  sync.Mutex
	tok string
	ch  chan time.Time
}

func newForwardReadiness() (*forwardReadiness, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &forwardReadiness{ln: ln}
	go r.serve()
	return r, nil
}

func (r *forwardReadiness) serve() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			return // Close
		}
		go func() {
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(forwardNotifyTimeout))
			line, _ := bufio.NewReader(io.LimitReader(c, 128)).ReadString('\n')
			got := []byte(strings.TrimSpace(line))
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.ch != nil && subtle.ConstantTimeCompare(got, []byte(r.tok)) == 1 {
				r.ch <- time.Now() // buffered for this one report
				r.ch = nil
			}
		}()
	}
}

func (r *forwardReadiness) arm() (env string, ready <-chan time.Time) {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand; it never returns an error (Go 1.24+)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tok, r.ch = hex.EncodeToString(b), make(chan time.Time, 1)
	return forwardReadyEnv + "=" + r.ln.Addr().String() + "/" + r.tok, r.ch
}

func (r *forwardReadiness) Close() error { return r.ln.Close() }

// forwardNotify is `run forward-ready`: it sends v's token to v's address, which must be on 127.0.0.1, and gives up
// quietly on any error. ssh ignores the LocalCommand's status and waits for it, so it never blocks past
// forwardNotifyTimeout and never prints.
func forwardNotify(v string) {
	addr, tok, ok := strings.Cut(v, "/")
	if !ok || tok == "" {
		return
	}
	if host, _, err := net.SplitHostPort(addr); err != nil || host != "127.0.0.1" {
		return
	}
	c, err := net.DialTimeout("tcp", addr, forwardNotifyTimeout)
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.SetWriteDeadline(time.Now().Add(forwardNotifyTimeout))
	_, _ = io.WriteString(c, tok+"\n")
}

// forwardReadyCmd is `wardyn run forward-ready`, the LocalCommand forwardReadyOpts gives ssh(1). It reads only
// WARDYN_FORWARD_READY from its environment (ssh's own, which on the ticket path also holds the ticket the proxy has
// already spent) and exits 0 whatever happens.
func forwardReadyCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "forward-ready",
		Short:  "Tell 'wardyn run forward' that ssh has its forwards up (run by ssh as its LocalCommand)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(*cobra.Command, []string) error {
			forwardNotify(os.Getenv(forwardReadyEnv))
			return nil
		},
	}
}

// forwardReport is what a report that arrived at readyAt makes of an attempt, judged on instants alone so the order
// in which the attempt's timers are read cannot change it.
type forwardReport int

const (
	forwardReportSettles    forwardReport = iota // in time: up once ssh has kept running until readyAt+settle
	forwardReportLate                            // at or after the start deadline: a start timeout
	forwardReportPastGiveUp                      // readyAt+settle at or after the give-up instant: never up
)

// judgeForwardReport judges a report that arrived at readyAt against the attempt's start deadline and give-up
// instant, each zero when there is none.
func judgeForwardReport(readyAt, startBy, stopAt time.Time, settle time.Duration) forwardReport {
	switch {
	case !startBy.IsZero() && !readyAt.Before(startBy):
		return forwardReportLate
	case !stopAt.IsZero() && !readyAt.Add(settle).Before(stopAt):
		return forwardReportPastGiveUp
	}
	return forwardReportSettles
}

// forwardTimer is time.NewTimer as a channel and its Stop; a var only so a test can hold a timer back.
var forwardTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// forwardAttempt runs attempt on a child of ctx and reports whether the forward came up: a report arrived (ssh
// reported its forwards bound) and attempt was still running forwardSettle after it. A report ends the start bound,
// so a healthy forward is never bounded once up. With a non-zero startBy, an attempt with no report before then is
// cancelled and returns errForwardNotUp, however long the attempt itself would block. With a non-zero stopAt, an
// attempt not yet up by then is cancelled the same way, report or not: a report whose settle would end at or after
// stopAt can never count, so a late report does not stretch the give-up deadline. judgeForwardReport decides on
// instants, and a report already waiting when a deadline fires is judged first, so a report that waited behind an
// expired timer is judged by when it arrived. The attempt's end is judged the same way: the attempt came up when it
// ended at or after its settle instant, whichever of the end and the settle timer the loop reads first.
func forwardAttempt(ctx context.Context, startBy, stopAt time.Time, ready <-chan time.Time, attempt func(context.Context) error) (bool, error) {
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	type attemptEnd struct {
		err error
		at  time.Time
	}
	done := make(chan attemptEnd, 1)
	go func() {
		err := attempt(actx)
		done <- attemptEnd{err, time.Now()}
	}()
	notUp := func() (bool, error) {
		cancel()
		<-done
		return false, errForwardNotUp
	}
	var startC, stopC, settleC <-chan time.Time
	if !startBy.IsZero() {
		c, stop := forwardTimer(time.Until(startBy))
		defer stop()
		startC = c
	}
	if !stopAt.IsZero() {
		c, stop := forwardTimer(time.Until(stopAt))
		defer stop()
		stopC = c
	}
	var settleAt time.Time // when a report's settle ends; zero until one counts
	stopSettle := func() bool { return false }
	defer func() { stopSettle() }()
	// report judges a report that arrived at readyAt; false means the attempt is not up.
	report := func(readyAt time.Time) bool {
		ready, startC = nil, nil
		switch judgeForwardReport(readyAt, startBy, stopAt, forwardSettle) {
		case forwardReportLate:
			return false
		case forwardReportSettles:
			settleAt = readyAt.Add(forwardSettle)
			settleC, stopSettle = forwardTimer(time.Until(settleAt))
		} // forwardReportPastGiveUp: no settle; stopC ends it
		return true
	}
	// pending judges a report already waiting when a deadline fires, whichever channel select read first.
	pending := func() bool {
		select {
		case readyAt := <-ready:
			return report(readyAt) && settleC != nil
		default:
			return false
		}
	}
	for {
		select {
		case end := <-done:
			pending()
			return !settleAt.IsZero() && !end.at.Before(settleAt), end.err
		case readyAt := <-ready:
			if !report(readyAt) {
				return notUp()
			}
		case <-settleC:
			settleC, stopC = nil, nil
		case <-startC:
			if !pending() {
				return notUp()
			}
		case <-stopC:
			// A settle is armed only when it ends before the give-up instant, so with one armed the attempt had
			// qualified by instants, however long the loop was parked before it read the give-up timer.
			if settleC == nil && !pending() {
				return notUp()
			}
			settleC, stopC = nil, nil
		}
	}
}

// forwardLoop runs attempt (one ssh -N -L child) until Ctrl-C. attempt gets "" or an environment entry for
// forwardReadyEnv; with one, it must start ssh with forwardReadyOpts and that entry.
//
// Without reconnect it runs attempt once with "". With reconnect, a first attempt that never came up returns its own
// result, as before. After a forward has been up, the command stops with an error when no forward has been up for
// forwardGiveUp, when the run has ended, or on a refusal (4xx) from the server. A failed run read that is not a
// refusal is left to the next attempt. Every reconnect's start and settle, the run read and the backoff all end at
// the give-up deadline, so the command returns within forwardGiveUp of the last forward that was up, plus the time a
// cancelled ssh takes to exit.
func forwardLoop(ctx context.Context, c *sdk.Client, runID string, reconnect bool, stderr io.Writer, attempt func(ctx context.Context, readyEnv string) error) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	once := func() error {
		err := attempt(ctx, "")
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if !reconnect {
		return once()
	}
	rd, err := newForwardReadiness()
	if err != nil {
		fmt.Fprintf(stderr, "forward: cannot listen for ssh's ready report (%v); running ssh once\n", err)
		return once()
	}
	defer rd.Close()
	id := uuid.MustParse(runID) // the caller parsed it
	var upAt time.Time          // when a forward that was up last ended; zero before the first
	var last error              // the last attempt's result, for the give-up message
	backoff := forwardBackoffMin
	for {
		var startBy, stopAt time.Time
		if !upAt.IsZero() {
			stopAt = upAt.Add(forwardGiveUp)
			now := time.Now()
			if !now.Before(stopAt) {
				return fmt.Errorf("forward: no forward has been up for %s; stopping (last attempt: %v)", forwardGiveUp, last)
			}
			startBy = now.Add(forwardStartup)
			if startBy.After(stopAt) {
				startBy = stopAt
			}
		}
		env, ready := rd.arm()
		up, err := forwardAttempt(ctx, startBy, stopAt, ready, func(actx context.Context) error { return attempt(actx, env) })
		last = err
		if ctx.Err() != nil {
			return nil
		}
		if up {
			upAt, backoff = time.Now(), forwardBackoffMin
		}
		if upAt.IsZero() {
			return err
		}
		var ae *sdk.APIError
		if errors.As(err, &ae) && ae.Status < 500 {
			if strings.HasPrefix(err.Error(), "forward: ") {
				return err // a refused ticket mint already names the verb
			}
			return fmt.Errorf("forward: %w", err)
		}
		deadline := upAt.Add(forwardGiveUp)
		if time.Until(deadline) <= 0 {
			continue // the top of the loop stops it
		}
		rctx, rcancel := context.WithDeadline(ctx, deadline)
		run, rerr := c.GetRun(rctx, id)
		rcancel()
		if ctx.Err() != nil {
			return nil
		}
		if errors.As(rerr, &ae) && ae.Status < 500 {
			return fmt.Errorf("forward: %w", rerr)
		}
		if rerr == nil && run.State.IsTerminal() {
			return fmt.Errorf("forward: the run is %s; stopping", run.State)
		}
		wait := min(backoff, time.Until(deadline))
		why := "ssh exited 0"
		if err != nil {
			why = err.Error()
		}
		fmt.Fprintf(stderr, "forward: the forward ended (%s); reconnecting in %s (Ctrl-C to stop)\n", why, max(wait, 0).Round(time.Millisecond))
		if wait > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
		}
		backoff = min(backoff*2, forwardBackoffMax)
	}
}
