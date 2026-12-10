// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"log/slog"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/setup"
)

// Host-proxy sweep memo. setup.DetectHostProxy's OS tier shells out to the
// platform's proxy configuration and costs ~450ms on WSL, on an endpoint the
// console polls every 5s. The sweep runs in the BACKGROUND and a caller never
// waits: probeTimeout bounds each child but not the call (a grandchild can hold
// the stdout pipe open indefinitely), and a readiness snapshot must never block
// on a subprocess. What keeps that honest: a seeded install
// (WARDYN_HOST_PROXY_B64, decoded in-process) resolves SYNCHRONOUSLY, so it never
// reports a false "nothing is there"; hostProxySweepDeadline abandons, logs and
// retries a hanging sweep; and GET /setup/status?recheck=1 forces a re-detect.
// The memo lives on the Server (hostProxyMemo), so two Servers in one process
// never see each other's answer; wardynd builds one. hostProxyMemo.detect is the
// seam the memo tests swap.
const hostProxyTTL = 30 * time.Second

// hostProxySweepDeadline is how long a sweep may run before it is abandoned. The
// honest worst case is DetectHostProxy's two interop probes at probeTimeout each
// (3s + 3s, now that probeWaitDelay actually bounds them) plus the cheap
// env/shell/git/file tiers, so 10s is comfortably above "slow but working" and
// far below "nobody is coming". Past it the answer would be too stale to be
// worth the wait anyway: the next poll is 5s away.
//
// The memo's own deadline field overrides it, only so the abandonment tests need
// not sleep ten seconds to watch it work; that field is read and written ONLY
// under the memo's mutex (see setSweepDeadline), because a test that swapped it
// while a previous sweep goroutine was still waiting on it would be a data race.
const hostProxySweepDeadline = 10 * time.Second

// hostProxyRecheckWait is how long the FORCED Re-check door waits for the sweep
// it started before answering with last-known. Only the forced path ever waits:
// the unforced poll must never block on a subprocess (that is the whole point of
// the memo), but a button whose one job is "look at the host again" and which
// answers from the memo it just invalidated is always one press behind — and
// stamps "checked just now" over the old value. Two seconds covers the
// env/shell/git/file tiers and a healthy OS tier; a wedged interop blows through
// it and gets the same last-known answer a poll gets.
const hostProxyRecheckWait = 2 * time.Second

// hostProxyMemo is the host-proxy sweep memo. The zero value is ready to use.
type hostProxyMemo struct {
	mu sync.Mutex
	at time.Time
	// val is the last sweep that ANSWERED — the zero value until the
	// first one lands. See the SEEDED INSTALLS bullet above for why the install
	// this detection exists for never reads that zero.
	val setup.HostProxyDetection
	// sweeping: at most one sweep in flight, so a burst of polls (the
	// console opens with two concurrent /setup/status calls) starts one.
	sweeping bool
	// seq names the CURRENT sweep. reset bumps it, and so does an abandonment
	// (deadline or contained panic) — so a sweep still running after either can
	// neither land its answer on a memo that has moved on, nor clear a NEWER
	// sweep's in-flight flag.
	seq uint64
	// warned keeps the abandonment warning to ONE line per process: a wedged host
	// abandons every poll, and a journal full of the same sentence is how the
	// sentence stops being read.
	warned bool
	// settled is closed when the CURRENT sweep stops being in flight —
	// answered, abandoned or panicked. Only the forced Re-check door waits on it
	// (bounded), so a sweep nobody is waiting for costs nothing.
	settled chan struct{}
	// forcedAt is when Re-check last FORCED a re-detect. One forced
	// re-detect per sweep deadline is the aggregate bound single-flight
	// deliberately yields: the wedged sweep Re-check exists for is
	// unstuck by one, and N presses inside one deadline otherwise started N
	// overlapping sweeps with up to two host subprocesses each.
	forcedAt time.Time
	// detect is the detector; nil means setup.DetectHostProxy. Tests set it.
	detect func() setup.HostProxyDetection
	// deadline overrides hostProxySweepDeadline when non-zero. Tests set it.
	deadline time.Duration
}

// detector returns the detector in force. The caller holds m.mu or owns m.
func (m *hostProxyMemo) detector() func() setup.HostProxyDetection {
	if m.detect != nil {
		return m.detect
	}
	return setup.DetectHostProxy
}

// sweepDeadline returns the deadline in force. The caller holds m.mu.
func (m *hostProxyMemo) sweepDeadline() time.Duration {
	if m.deadline != 0 {
		return m.deadline
	}
	return hostProxySweepDeadline
}

// setSweepDeadline swaps the deadline under the memo's own lock and returns the
// previous override. Test-only seam; the production value never moves.
func (m *hostProxyMemo) setSweepDeadline(d time.Duration) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.deadline
	m.deadline = d
	return prev
}

// cached returns the last-known host-proxy sweep and NEVER runs a
// SUBPROCESS on the caller's goroutine — a stale or not-yet-taken memo starts a
// background refresh and returns immediately.
//
// The one exception is the seeded install, which is not a sweep at all: the
// answer is already in this process's environment and decoding it is microseconds
// with no exec, so the first caller resolves it in line rather than being told
// "none detected" for a window.
func (m *hostProxyMemo) cached() setup.HostProxyDetection {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.at.IsZero() && time.Since(m.at) < hostProxyTTL {
		return m.val
	}
	if m.at.IsZero() && setup.HostProxySeeded() {
		m.val, m.at = m.detector()(), time.Now()
		return m.val
	}
	m.startSweepLocked()
	return m.val
}

// startSweepLocked starts the one background sweep. The caller holds
// m.mu; the sweep itself runs outside it, so nothing on a request path
// can ever block behind the subprocesses DetectHostProxy spawns.
//
// TWO goroutines, not one, and both are load-bearing: the detector may never
// return (see the package comment's Output()-pipe note), so the waiter that owns
// the deadline cannot be the same goroutine that calls it.
//
// "Nothing on a request path blocks behind it" holds for every POLL; the one
// exception is the operator-only forced Re-check, which waits a bounded
// hostProxyRecheckWait for the sweep it started (recheck).
func (m *hostProxyMemo) startSweepLocked() {
	if m.sweeping {
		return
	}
	m.sweeping = true
	m.seq++
	detect, seq, deadline := m.detector(), m.seq, m.sweepDeadline()

	settled := make(chan struct{})
	m.settled = settled

	done := make(chan setup.HostProxyDetection, 1) // buffered: an abandoned sweep must not block on the send
	go func() {
		// Contain a panic in the detached sweep so it cannot crash the daemon —
		// the same law sshGo and the run watcher state, and this one parses
		// whatever a host .exe printed (JSON/regexp over foreign output), which is
		// exactly the shape those recovers exist for.
		defer func() {
			if r := recover(); r != nil {
				slog.Error("wardynd: PANIC in host-proxy sweep (contained)", slog.Any("panic", r))
				// Release the flag, or a panic strands it forever and the memo is
				// blind for the life of the process.
				m.abandon(seq)
			}
		}()
		done <- detect()
	}()

	go func() {
		// Closed on EVERY exit — stored, deadline, or a detector that panicked
		// and left this waiter to time out — so a forced Re-check waiting on it
		// is released by the sweep ending, whichever way it ends.
		defer close(settled)
		timer := time.NewTimer(deadline)
		defer timer.Stop()
		select {
		case val := <-done:
			m.mu.Lock()
			defer m.mu.Unlock()
			if seq != m.seq {
				return // reset or abandoned meanwhile: this answer is not ours to store
			}
			m.sweeping = false
			m.val, m.at = val, time.Now()
		case <-timer.C:
			if m.abandon(seq) {
				slog.Warn("wardynd: host-proxy sweep exceeded its deadline; reporting last-known host proxy",
					slog.Duration("deadline", deadline))
			}
		}
	}()
}

// abandon retires the sweep named by seq: the in-flight flag is
// released so the NEXT poll retries, and the sequence moves on so the abandoned
// goroutine — which may still be inside a wedged powershell.exe — can never land
// its answer or clear a successor's flag.
//
// It reports whether this call is the one that should be spoken about, which is
// at most once per process (see m.warned).
func (m *hostProxyMemo) abandon(seq uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if seq != m.seq {
		return false
	}
	m.seq++
	m.sweeping = false
	if m.warned {
		return false
	}
	m.warned = true
	return true
}

// recheck is the whole Re-check door (handleSetupStatus's recheck
// param): force a re-detect (at most one per hostProxySweepDeadline),
// start the sweep, and wait a BOUNDED moment for it so the answer this press
// returns is the one it asked for. A press inside the bound starts
// nothing, but still waits on the sweep already in flight.
//
// It invalidates the memo's FRESHNESS without forgetting its answer: a full
// forget would answer the very press that asked with an empty detection. The
// per-deadline bound keeps N presses from starting N overlapping sweeps.
func (m *hostProxyMemo) recheck() setup.HostProxyDetection {
	m.mu.Lock()
	if m.forcedAt.IsZero() || time.Since(m.forcedAt) >= m.sweepDeadline() {
		m.forcedAt = time.Now()
		m.seq++
		m.sweeping = false
		m.at = time.Time{}
	}
	m.mu.Unlock()

	val := m.cached() // starts the sweep, or resolves a seeded install in line
	m.mu.Lock()
	settled, sweeping := m.settled, m.sweeping
	m.mu.Unlock()
	if !sweeping || settled == nil {
		return val
	}
	timer := time.NewTimer(hostProxyRecheckWait)
	defer timer.Stop()
	select {
	case <-settled:
	case <-timer.C: // a wedged host answers with last-known, exactly like a poll
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.val
}

// reset forgets the memo ENTIRELY — value included — so the next
// caller re-detects from nothing. The test door; the Re-check door above
// deliberately keeps the last-known answer.
//
// It clears m.sweeping, which is the whole point: without that, a reset
// taken while a sweep is in flight left startSweepLocked early-returning
// on a stale flag and "the next caller re-detects" was simply false.
func (m *hostProxyMemo) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	m.sweeping = false
	m.warned = false
	m.at = time.Time{}
	m.forcedAt = time.Time{}
	m.settled = nil
	m.val = setup.HostProxyDetection{}
}
