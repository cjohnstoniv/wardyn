// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The two bounds on the auth.fail emit. authFailedLimiter caps the RATE (~1
// row/sec, burst 5); the streak below folds a slow, permanent DRIP — the
// failure mode that actually emptied a deployment's audit window: one row a
// minute from a single sidecar retrying a renew the control plane would never
// grant, forever, under a limiter it never once tripped. The limiter answers
// "how fast", the streak "how many of the same thing"; both were split out of
// http.go along that seam because http.go was at its size ceiling. Each key
// (actor, reason and path) has its own streak, so drips from several sources
// that interleave all fold, up to maxAuthFailedStreaks at once.

package api

import (
	"context"
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// authFailedRatePerSec and authFailedBurst bound the auth.fail audit emit
// (see authFailedLimiter.allow) — a steady 1/sec with a small burst so a
// handful of genuine failures in the same second are not silently dropped,
// while a scanner's rapid-fire 401s past the burst are.
const (
	authFailedRatePerSec = 1.0
	authFailedBurst      = 5.0
)

// authFailedLimiter is a process-local token bucket gating auth.fail
// audit emits. Zero value is ready to use (tokens fill to authFailedBurst on
// first call).
type authFailedLimiter struct {
	mu     sync.Mutex
	last   time.Time
	tokens float64
}

func (l *authFailedLimiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last.IsZero() {
		l.tokens = authFailedBurst
	} else if elapsed := now.Sub(l.last).Seconds(); elapsed > 0 {
		l.tokens += elapsed * authFailedRatePerSec
		if l.tokens > authFailedBurst {
			l.tokens = authFailedBurst
		}
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// authFailedAllowed charges one refusal's audit row, written before any caller has proved who it is, to
// authFailedLimiter, and counts a dropped row in the same suppressed series as every other drop.
func (s *Server) authFailedAllowed() bool {
	if s.authFailedLimiter.allow(s.cfg.Now()) {
		return true
	}
	s.metrics.authFailedSuppressedInc()
	return false
}

// auditUIRefusedBounded writes the ui.authorize/denied row of a refusal made before any ticket proved who
// is asking (the actor is "unknown"), within authFailedAllowed's bound.
func (s *Server) auditUIRefusedBounded(runID uuid.UUID, app string, data map[string]any) {
	if s.authFailedAllowed() {
		s.auditUI(&runID, types.ActorHuman, "unknown", "ui.authorize", app, "denied", data)
	}
}

// authFailedKey is what makes two auth.fail rows "identical" for coalescing: the boundary that refused,
// its bounded reason, and the request path.
//
// The peer is deliberately NOT in the key: with it, a caller rotating its source address opened a fresh
// streak on every request, so an unauthenticated drip over ten addresses recorded one row per refusal
// up to the rate limiter's ~1/sec (#347). The peer is carried in the streak instead: the summary row
// keeps the opening peer as SourceIP and counts the distinct peers it folded (authFailedStreak.peers).
// Peers are counted by IP, without the ephemeral port (r.RemoteAddr is host:port, a fresh port per TCP
// connection), or a client without keep-alive would count as a new peer per request.
type authFailedKey struct {
	actor, reason, target string
}

// peerIP strips the ephemeral port off a net/http RemoteAddr, leaving the bare
// peer address (IPv6 loses its brackets, which is what SplitHostPort does). A
// RemoteAddr with no port — a test double, a non-TCP listener — is returned
// unchanged; this is a coalescing key, so an unparseable value only has to be
// consistent.
func peerIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

// maxAuthFailedStreak caps one summary row's count. Past it the streak closes and
// a new one starts, so a tight loop produces a row every 1000 refusals rather
// than one row whenever it happens to stop — an upper bound on how much volume a
// single row is allowed to stand for.
const maxAuthFailedStreak = 1000

// maxAuthFailedPeers caps how many distinct peer IPs one streak remembers, so a
// caller rotating through a large address pool cannot grow the set without
// bound. The summary's peers and peer_ips fields stop growing here, and
// peers_truncated says a further peer was seen.
const maxAuthFailedPeers = 100

// maxAuthFailedStreaks caps how many keys have an open streak at once: the path
// is the caller's to choose, so the table must not grow with it. A new key past
// the cap closes the streak that has been quiet longest.
const maxAuthFailedStreaks = 32

// authFailedStreak is the open run of identical refusals of one key.
type authFailedStreak struct {
	key authFailedKey
	// sourceAddr is the opening refusal's full RemoteAddr (host:port). The KEY
	// holds the port-less peer IP; the summary ROW carries this, so source_ip
	// keeps the host:port shape every other audit row in the package uses and a
	// streak's summary stays readable next to the row that opened it.
	sourceAddr string
	// proxyPeer is the opening refusal's trusted-proxy TCP peer, "" when it came direct.
	proxyPeer string
	// peers is the set of distinct peer IPs (peerIP) the streak folded, capped
	// at maxAuthFailedPeers.
	peers     map[string]struct{}
	count     int
	firstSeen time.Time
	lastSeen  time.Time
	timer     *time.Timer

	// peersTruncated records that a peer arrived after the set was full.
	peersTruncated bool
}

// coalesceAuthFailed folds identical refusals together, whatever else is refused between them. It returns (absorbed, summary):
//   - absorbed=true means the caller must NOT emit this row; it was folded into the open streak.
//   - summary non-nil is a streak that just closed (this key's at the count cap, or the quietest one's when a
//     new key found the table full) and whose count must be recorded as a NEW row,
//     never an update of the first: audit_events is append-only and hash-chained (0047).
//
// The window is the maximum GAP between two identical rows, not a cap on a streak's total
// duration: the flood was one row a minute forever, and a 5m gap window folds exactly that while
// leaving spaced-out failures visible. proxyPeer is the TCP peer behind a proxy-reported remoteAddr (""
// for a direct connection); the streak keeps the opening one so the summary row, whose source_ip is the
// opening address, names the connection that sent it.
func (s *Server) coalesceAuthFailed(actor, reason, target, remoteAddr, proxyPeer string) (bool, *types.AuditEvent) {
	window := s.cfg.AuditCoalesceWindow
	if window <= 0 {
		return false, nil // disabled: every refusal is its own row, exactly as before
	}
	key := authFailedKey{actor: actor, reason: reason, target: target}
	peer := peerIP(remoteAddr)
	now := s.cfg.Now()

	s.authFailedStreakMu.Lock()
	defer s.authFailedStreakMu.Unlock()
	if open := s.authFailedStreaks[key]; open != nil {
		open.count++
		open.lastSeen = now
		if _, seen := open.peers[peer]; !seen {
			if len(open.peers) < maxAuthFailedPeers {
				open.peers[peer] = struct{}{}
			} else {
				open.peersTruncated = true
			}
		}
		if open.count >= maxAuthFailedStreak {
			return true, s.closeAuthFailedStreakLocked(open)
		}
		if open.timer != nil {
			open.timer.Reset(window)
		}
		return true, nil
	}
	// No streak for this key: start one, whose FIRST row the caller goes on to
	// emit normally.
	var summary *types.AuditEvent
	if len(s.authFailedStreaks) >= maxAuthFailedStreaks {
		summary = s.closeAuthFailedStreakLocked(slices.MinFunc(slices.Collect(maps.Values(s.authFailedStreaks)),
			func(a, b *authFailedStreak) int { return a.lastSeen.Compare(b.lastSeen) }))
	}
	fresh := &authFailedStreak{key: key, sourceAddr: remoteAddr, proxyPeer: proxyPeer, peers: map[string]struct{}{peer: {}},
		count: 1, firstSeen: now, lastSeen: now}
	// A streak closed by the timer has no request in flight, so its summary is
	// recorded under BaseCtx (daemon lifetime) — a cancelled request context
	// would drop the row on the floor.
	fresh.timer = time.AfterFunc(window, func() {
		s.authFailedStreakMu.Lock()
		var ev *types.AuditEvent
		if s.authFailedStreaks[key] == fresh { // not already closed, nor replaced by a newer streak of the key
			ev = s.closeAuthFailedStreakLocked(fresh)
		}
		s.authFailedStreakMu.Unlock()
		s.recordAuthFailedSummary(s.cfg.BaseCtx, ev)
	})
	if s.authFailedStreaks == nil {
		s.authFailedStreaks = map[authFailedKey]*authFailedStreak{}
	}
	s.authFailedStreaks[key] = fresh
	return false, summary
}

// FlushAuthFailedStreak closes every streak still open and records its summary row, the largest first. Called at
// daemon shutdown (cmd/wardynd's serveAndShutdown, after httpSrv.Shutdown and before the audit sinks
// close), mirroring the proxy's flushPrivateIPMemo: a streak closes only at the
// 1000-cap, on a full table, or on the 5m gap timer, so a restart during a steady drip lost up to 999 refusals' COUNT (the
// opening row is already recorded). The timer cannot save it: its AfterFunc records under BaseCtx,
// already cancelled by shutdown, so this records under context.WithoutCancel(BaseCtx), keeping the
// daemon's values (the audit recorder reads them) and none of its cancellation.
//
// Ceiling, stated rather than implied: this is the ORDERLY stop. A SIGKILL, an OOM kill or a deleted
// pod drops the open streaks' counts, never the refusals themselves; so does a shutdown mid-flood with
// the rate limiter empty, or one with more open streaks than its burst, since these rows pay the limiter
// like every other summary (recordAuthFailedSummary).
func (s *Server) FlushAuthFailedStreak() {
	s.authFailedStreakMu.Lock()
	var evs []*types.AuditEvent
	for _, open := range slices.SortedFunc(maps.Values(s.authFailedStreaks),
		func(a, b *authFailedStreak) int { return b.count - a.count }) {
		evs = append(evs, s.closeAuthFailedStreakLocked(open))
	}
	s.authFailedStreakMu.Unlock()
	base := s.cfg.BaseCtx
	if base == nil {
		base = context.Background()
	}
	ctx := context.WithoutCancel(base)
	// The device routes' failure streams close here too, for the same reason
	// (device_audit_bounds.go).
	s.enrolFailures.flush(s, ctx)
	s.ingestFailures.flush(s, ctx)
	for _, ev := range evs {
		s.recordAuthFailedSummary(ctx, ev)
	}
}

// recordAuthFailedSummary is the ONE way a closing streak's summary row reaches the trail, and it is
// charged to the same rate limiter a first row pays. Going straight to recordAudit would make the
// coalescer's own closing behavior (a new key on a full table closes a streak, and any streak of 2 or more
// is summarised) an unbounded emit path: a client rotating through more paths than the table holds, two
// requests each, would produce one unmetered row per two requests.
//
// A refused summary is DROPPED and counted in the same suppressed series as every other dropped
// auth.fail row: the count it carried is lost, the refusals themselves are not (each opened its own
// recorded row or was already counted as suppressed). A real streak is one key, so it pays the limiter
// twice in total (opening row and summary) however many refusals it folds.
func (s *Server) recordAuthFailedSummary(ctx context.Context, ev *types.AuditEvent) {
	if ev == nil {
		return
	}
	if !s.authFailedLimiter.allow(s.cfg.Now()) {
		s.metrics.authFailedSuppressedInc()
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.recordAudit(ctx, *ev)
}

// closeAuthFailedStreakLocked closes open and returns the summary row to record,
// or nil when there is nothing to summarize (a streak of exactly one row, which
// the trail already carries verbatim). Caller holds the lock.
func (s *Server) closeAuthFailedStreakLocked(open *authFailedStreak) *types.AuditEvent {
	delete(s.authFailedStreaks, open.key)
	if open.timer != nil {
		open.timer.Stop()
	}
	if open.count < 2 {
		return nil
	}
	// peer_ips carries the addresses themselves, so an operator can see who, not
	// just how many; sorted, so the row is deterministic.
	ev := s.auditEvent(nil, types.ActorSystem, open.key.actor, "auth.fail", open.key.target,
		"failure", mustJSON(map[string]any{
			"reason":          open.key.reason,
			"count":           open.count,
			"peers":           len(open.peers),
			"peer_ips":        slices.Sorted(maps.Keys(open.peers)),
			"peers_truncated": open.peersTruncated,
			"first_seen":      open.firstSeen.UTC().Format(time.RFC3339),
			"last_seen":       open.lastSeen.UTC().Format(time.RFC3339),
		}))
	ev.SourceIP = open.sourceAddr
	if open.proxyPeer != "" {
		// The summary is recorded outside any request, so the request's stamp is not there to add this.
		ev.Data = audit.StampProxyPeer(audit.WithProxyPeer(context.Background(), open.proxyPeer), ev.SourceIP, ev.Data)
	}
	return &ev
}
