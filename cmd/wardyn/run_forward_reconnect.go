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
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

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
// ForkAfterAuthentication is not pinned: OpenSSH before 8.7 refuses the keyword and would not start, and an ssh that
// forks has its parent exit right after the report, so it never runs for forwardSettle and never counts as up.
var forwardSupervised = []string{"-o", "ClearAllForwardings=no", "-o", "ExitOnForwardFailure=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none"}

// forwardReadyOpts returns the options that make ssh(1) report an attempt ready, forwardSupervised first: once it has
// authenticated and bound every -L listener (ExitOnForwardFailure ends it first when one fails), it runs
// `wardyn run forward-ready` as its LocalCommand. The line holds only this program's path, single-quoted for the user's shell, with every % doubled,
// since ssh expands % tokens in it. The address and token travel in ssh's environment, never in the line. ok is false
// on Windows (Win32-OpenSSH 7.7 ends ssh on any LocalCommand, and how cmd.exe reads the line is unchecked) and for a
// path holding a quote, a backslash or a control character (proxyCommandWords' rule: fish reads a backslash inside
// single quotes).
func forwardReadyOpts(goos, exe string) (opts []string, ok bool) {
	if goos == "windows" || exe == "" || strings.ContainsAny(exe, `'"\`) || strings.IndexFunc(exe, unicode.IsControl) >= 0 {
		return nil, false
	}
	line := strings.ReplaceAll(shellQuote(exe)+" run forward-ready", "%", "%%")
	return append(slices.Clip(forwardSupervised), "-o", "PermitLocalCommand=yes", "-o", "LocalCommand="+line), true
}

// thisForwardReadyOpts is forwardReadyOpts for this program on this OS.
func thisForwardReadyOpts() ([]string, bool) {
	exe, err := os.Executable()
	if err != nil {
		return nil, false
	}
	return forwardReadyOpts(runtime.GOOS, exe)
}

// forwardReadiness takes `run forward-ready` reports on one loopback listener for the whole command. arm starts an
// attempt with a fresh random token. It returns that attempt's environment entry and a channel that closes when a
// report carries the token. Any other report, including the token of an earlier attempt, is dropped.
type forwardReadiness struct {
	ln  net.Listener
	mu  sync.Mutex
	tok string
	ch  chan struct{}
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
				close(r.ch)
				r.ch = nil
			}
		}()
	}
}

func (r *forwardReadiness) arm() (env string, ready <-chan struct{}) {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand; it never returns an error (Go 1.24+)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tok, r.ch = hex.EncodeToString(b), make(chan struct{})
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

// forwardAttempt runs attempt on a child of ctx and reports whether the forward came up: ready closed (ssh reported
// its forwards bound) and attempt was still running forwardSettle later. A report ends the start bound, so a healthy
// forward is never bounded once up. With startBy > 0, an attempt with no report by then is cancelled and returns
// errForwardNotUp, however long the attempt itself would block. With stopBy > 0, an attempt not yet up by then is
// cancelled the same way, report or not: a report that comes late does not stretch the give-up deadline.
func forwardAttempt(ctx context.Context, startBy, stopBy time.Duration, ready <-chan struct{}, attempt func(context.Context) error) (bool, error) {
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- attempt(actx) }()
	var startC, stopC, settleC <-chan time.Time
	if startBy > 0 {
		t := time.NewTimer(startBy)
		defer t.Stop()
		startC = t.C
	}
	if stopBy > 0 {
		t := time.NewTimer(stopBy)
		defer t.Stop()
		stopC = t.C
	}
	up := false
	for {
		select {
		case err := <-done:
			return up, err
		case <-ready:
			ready, startC = nil, nil
			t := time.NewTimer(forwardSettle)
			defer t.Stop()
			settleC = t.C
		case <-settleC:
			up, settleC, stopC = true, nil, nil
		case <-startC:
			cancel()
			<-done
			return false, errForwardNotUp
		case <-stopC:
			cancel()
			<-done
			return false, errForwardNotUp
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
		var startBy, stopBy time.Duration
		if !upAt.IsZero() {
			left := time.Until(upAt.Add(forwardGiveUp))
			if left <= 0 {
				return fmt.Errorf("forward: no forward has been up for %s; stopping (last attempt: %v)", forwardGiveUp, last)
			}
			startBy, stopBy = min(forwardStartup, left), left
		}
		env, ready := rd.arm()
		up, err := forwardAttempt(ctx, startBy, stopBy, ready, func(actx context.Context) error { return attempt(actx, env) })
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
