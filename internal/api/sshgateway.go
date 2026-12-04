// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The SSH gateway: `ssh <run-id>@<advertise-host>` lands in the same
// tmux session and masked live recorder the web terminal (attach.go) uses.
// Lives here, next to attach.go, rather than a new package, because the SSH
// caller must go through the SAME runIsUnrecordable gate and liveMaskWriter
// the web terminal does — splitting them across packages would let a second
// caller miss that gate.
//
// Channel-level protocol handling (session requests, exec/sftp/direct-tcpip
// bridging) is sshgateway_channels.go; this file is connection lifecycle:
// listener bring-up, the DoS bounds, and public-key auth+authz.
package api

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sshHandshakeTimeoutNS bounds ONLY the pre-auth handshake (net.Conn deadline,
// cleared once ssh.NewServerConn succeeds) — NewServerConn otherwise blocks
// with no default timeout, and a slowloris against wardynd's pre-auth
// listener is a containment incident, not a nuisance.
//
// An atomic.Int64 of nanoseconds (not a const) purely so a test can shrink it
// instead of waiting out the real 15s to exercise the "the deadline actually
// closes it" path, without racing the background connection goroutine
// (sshGo) that reads it concurrently with the test's own cleanup — see
// TestSSHHandshakeTimeout_ProductionValueUnchanged for the guard that the
// production default itself is untouched. sshHandshakeTimeout/setSSHHandshakeTimeout
// wrap it so call sites read like the old time.Duration var.
var sshHandshakeTimeoutNS = func() *atomic.Int64 {
	var v atomic.Int64
	v.Store(int64(15 * time.Second))
	return &v
}()

func sshHandshakeTimeout() time.Duration {
	return time.Duration(sshHandshakeTimeoutNS.Load())
}

func setSSHHandshakeTimeout(d time.Duration) (prev time.Duration) {
	return time.Duration(sshHandshakeTimeoutNS.Swap(int64(d)))
}

// sshKeepaliveNS is how often the gateway asks an established connection's client to answer; the
// liveness bounds (sshSilentIntervals, sshUnansweredNS) count in these intervals. Like
// sshHandshakeTimeoutNS an atomic only so a test can shrink it.
// The web terminal's sockets are probed on this cadence (attachPingInterval); an SSH shell never was,
// so a dead peer held one of its run's attach slots until TCP noticed.
var sshKeepaliveNS = func() *atomic.Int64 {
	var v atomic.Int64
	v.Store(int64(attachPingInterval))
	return &v
}()

func sshKeepaliveEvery() time.Duration { return time.Duration(sshKeepaliveNS.Load()) }

func setSSHKeepaliveEvery(d time.Duration) (prev time.Duration) {
	return time.Duration(sshKeepaliveNS.Swap(int64(d)))
}

// sshSilentIntervals is how many keepalive intervals a connection may go with no validated progress from its client
// before the gateway closes it (OpenSSH's ClientAliveCountMax default).
const sshSilentIntervals = 3

// sshUnansweredNS is how many keepalive intervals one keepalive may stay unanswered before the gateway closes the
// connection, whatever else moves: the hard bound behind sshSilentIntervals. An atomic only so a test can change it.
var sshUnansweredNS = func() *atomic.Int64 {
	var v atomic.Int64
	v.Store(10)
	return &v
}()

// sshLiveness is one connection's last validated progress from its client, on the monotonic clock: every mark comes
// from a message x/crypto/ssh has already decoded and authenticated, never from raw transport bytes, so bytes that
// never complete a message prove nothing. Progress is a keepalive answer, a global request, channel data read from the
// client, or a channel write that completed (a write needs window, which only the client's decoded window updates and
// its channel-open confirmation grant); a channel's stderr (extended data) counts as its data does.
type sshLiveness struct {
	base time.Time
	last atomic.Int64 // time.Since(base) at the last mark
}

func newSSHLiveness() *sshLiveness { return &sshLiveness{base: time.Now()} }

func (l *sshLiveness) now() time.Duration { return time.Since(l.base) }

// mark records progress now. It only ever moves last forward, so a goroutine that read the clock earlier and stores
// later cannot set it back.
func (l *sshLiveness) mark() {
	now := int64(l.now())
	for {
		last := l.last.Load()
		if now <= last || l.last.CompareAndSwap(last, now) {
			return
		}
	}
}

func (l *sshLiveness) quiet() time.Duration {
	return l.now() - time.Duration(l.last.Load())
}

// sshLiveNewChannel hands its accepted channel to sshLiveChannel, so every gateway channel marks progress.
type sshLiveNewChannel struct {
	ssh.NewChannel
	live *sshLiveness
}

func (n sshLiveNewChannel) Accept() (ssh.Channel, <-chan *ssh.Request, error) {
	ch, reqs, err := n.NewChannel.Accept()
	if err != nil {
		return nil, nil, err
	}
	return sshLiveChannel{Channel: ch, live: n.live}, reqs, nil
}

// sshLiveChannel marks progress on a read that returned the client's data and on a write that completed.
type sshLiveChannel struct {
	ssh.Channel
	live *sshLiveness
}

func (c sshLiveChannel) Read(p []byte) (int, error) {
	n, err := c.Channel.Read(p)
	if n > 0 {
		c.live.mark()
	}
	return n, err
}

func (c sshLiveChannel) Write(p []byte) (int, error) {
	n, err := c.Channel.Write(p)
	if n > 0 {
		c.live.mark()
	}
	return n, err
}

// Stderr is the channel's extended-data stream, marking progress the same way, so a command that writes only to stderr
// keeps its connection.
func (c sshLiveChannel) Stderr() io.ReadWriter {
	return sshLiveRW{rw: c.Channel.Stderr(), live: c.live}
}

// sshLiveRW marks progress on a read that returned data and on a write that completed.
type sshLiveRW struct {
	rw   io.ReadWriter
	live *sshLiveness
}

func (s sshLiveRW) Read(p []byte) (int, error) {
	n, err := s.rw.Read(p)
	if n > 0 {
		s.live.mark()
	}
	return n, err
}

func (s sshLiveRW) Write(p []byte) (int, error) {
	n, err := s.rw.Write(p)
	if n > 0 {
		s.live.mark()
	}
	return n, err
}

// sshProbeConn closes conn when its client stops making progress: when nothing validated (sshLiveness) has come for
// sshSilentIntervals keepalive intervals, or when one keepalive has gone unanswered for sshUnansweredNS intervals,
// whatever else moved. A "keepalive@openssh.com" request goes out every interval, at most one at a time, so an idle
// client has something to answer and each hop sees traffic both ways. It returns why it closed conn for liveness
// ("silent" or "unanswered") and after how long, or "" when ctx ended or a recheck closed it. The recheck runs on every
// tick whatever the traffic.
//
// recheck, when set, runs first on every tick and returns why the connection may no longer stand ("" if
// it may) and whether that is a read that failed: an idle connection opens no channel, so without it a deleted
// key or a revoked session would keep the connection, and its slots, until the client left. A reason that is a
// failed store read does not close it at once: the connection rides the site's session budget
// (session_budget.go), then closes; a key that is gone closes it at the next tick.
func sshProbeConn(ctx context.Context, conn ssh.Conn, b *sessionBudget, recheck func() (reason string, unread bool), live *sshLiveness) (string, time.Duration) {
	every := sshKeepaliveEvery()
	if live == nil {
		live = newSSHLiveness()
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	defer b.leave()
	var asking atomic.Bool
	var askedAt time.Duration // live.now() when the outstanding request went out; written before asking is set
	for {
		retry := b.retryC()
		select {
		case <-ctx.Done():
			return "", 0
		case <-tick.C:
		case <-retry:
			// A retry asks the recheck alone: the tick's probe keeps its own clock.
			reason, unread := recheck()
			if ctx.Err() != nil {
				return "", 0 // the connection ended on its own meanwhile
			}
			if sshProbeEnds(conn, b, reason, unread) {
				return "", 0
			}
			continue
		}
		if recheck != nil {
			reason, unread := recheck()
			if ctx.Err() != nil {
				return "", 0 // the connection ended on its own meanwhile
			}
			if sshProbeEnds(conn, b, reason, unread) {
				return "", 0
			}
		}
		if q := live.quiet(); q >= sshSilentIntervals*every {
			_ = conn.Close()
			return "silent", q
		}
		if asking.Load() {
			if w := live.now() - askedAt; w >= time.Duration(sshUnansweredNS.Load())*every {
				_ = conn.Close()
				return "unanswered", w
			}
			continue
		}
		askedAt = live.now()
		asking.Store(true)
		sshGo(func() {
			defer asking.Store(false)
			if _, _, err := conn.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				_ = conn.Close()
				return
			}
			live.mark()
		})
	}
}

// sshProbeEnds folds one recheck into the connection's budget and closes it when it must end: a key that is gone at
// once, a read that failed once no recheck has answered for the session budget.
func sshProbeEnds(conn ssh.Conn, b *sessionBudget, reason string, unread bool) bool {
	v := b.step("key", reason != "", unread)
	if !v.ends() {
		return false
	}
	if v == budgetSpent {
		b.end()
	}
	slog.Info("ssh gateway: closing a connection whose key is no longer authorized or could not be confirmed", slog.String("reason", reason))
	_ = conn.Close()
	return true
}

const (
	// sshMaxAuthTries bounds per-connection auth attempts. Set explicitly
	// (rather than relying on ssh.ServerConfig's own default-when-zero of 6)
	// so the bound is self-documenting here, not implicit in a zero value.
	sshMaxAuthTries = 6
	// DefaultSSHMaxHandshakes is Config.SSHMaxHandshakes' default: the connections this process is handshaking
	// at once, from Accept until NewServerConn returns, while Config.SSHMaxHandshakesPerSource bounds one
	// source address's share of them. A connection accepted over either is closed immediately — before any
	// handshake byte is read or written — so the bound bites before a goroutine or a NewServerConn call is
	// spent on it.
	DefaultSSHMaxHandshakes = 64
	// DefaultSSHMaxHandshakesPerSource is Config.SSHMaxHandshakesPerSource's default.
	DefaultSSHMaxHandshakesPerSource = 16
	// DefaultSSHMaxConnections is Config.SSHMaxConnections' default: the bound
	// on established (authenticated) SSH connections. It is counted apart from
	// the handshake bounds, so long-lived sessions never use them up and
	// connections still handshaking never use up this one; a connection
	// authenticated over it is closed.
	DefaultSSHMaxConnections = 256
	// DefaultSSHMaxConnectionsPerPrincipal is Config.SSHMaxConnectionsPerPrincipal's default: how many of
	// those authenticated connections one person may hold, so one person cannot take every slot. Counted
	// by the principal the key is registered to; a connection authenticated over it is told why and closed.
	// With no SSO every key is one principal, so there the share is the global ceiling unless set.
	DefaultSSHMaxConnectionsPerPrincipal = 8
	// defaultSSHSessionsPerRun is Config.SSHMaxSessionsPerRun's fallback
	// (WARDYN_SSH_MAX_SESSIONS_PER_RUN). It bounds concurrent SSH channels —
	// "session" (shell/exec/sftp) AND "direct-tcpip" (-L forwards) both draw
	// from the SAME per-run counter — a single run may have open across every
	// SSH connection combined. A resource-exhaustion bound, not a product
	// limit.
	defaultSSHSessionsPerRun = 8
	// maxSSHSyncSessionsPerRun is the separate per-run cap on `wardyn-sync`
	// channels (docs/design/0.9/PLAN.md §9.4): a sync never takes a shell's
	// slot and a shell never takes a sync's.
	maxSSHSyncSessionsPerRun = 2
	// sshMaxEnvVars bounds how many "env" requests a single session channel
	// accepts before dispatch (shell/exec/subsystem) — an unbounded client
	// could otherwise grow the env slice forever pre-dispatch.
	sshMaxEnvVars = 32
	// sshAuthTimeout bounds sshAuth's store lookups AND sshVerifiedAuth's
	// synchronous audit write — both run as ssh.ServerConfig callbacks
	// (PublicKeyCallback / VerifiedPublicKeyCallback respectively). The
	// pre-auth handshake deadline (sshHandshakeTimeout) cannot interrupt a
	// blocked call INSIDE either callback — NewServerConn is what owns the
	// deadline, not the callback — so a slow/blocked backend call in either
	// one would otherwise let an unauthenticated client park a connection
	// slot indefinitely.
	sshAuthTimeout = 5 * time.Second
	// defaultSSHRoleTTL is Config.SSHRoleTTL's fallback when unset (New,
	// server.go) — how stale a key's role_checked_at (migration 0046) may be
	// before sshAuth's admin-override path refuses it. 24h: long enough that
	// an admin who logs in once a working day never notices the bound, short
	// enough that a demotion is caught within one business day even if the
	// demoted human never logs in again. WARDYN_SSH_ROLE_TTL overrides it.
	defaultSSHRoleTTL = 24 * time.Hour
)

// sshGo runs fn in a new goroutine with panic recovery — the ONE place that
// containment lives, used at every per-connection and per-channel spawn site
// in this file and sshgateway_channels.go. cmd/wardynd's goSafe (the same
// contract) lives in package main and can't be imported here, but an
// unrecovered panic in ANY of these goroutines would still crash the whole
// daemon — and with it the kill switch every other run depends on, not just
// this one SSH session — so every spawn site needs this, not only the
// connection-level one.
func sshGo(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("wardynd: PANIC in ssh goroutine (contained)", slog.Any("panic", r))
			}
		}()
		fn()
	}()
}

// ServeSSHGateway blocks running the SSH gateway's accept loop until ctx is
// cancelled or the listener fails unrecoverably. A no-op (nil error) when the
// gateway is disabled — WARDYN_SSH_LISTEN empty = off = no listener, no new
// surface — so cmd/wardynd may call this unconditionally once it has decided
// whether to launch it in a goroutine at all.
func (s *Server) ServeSSHGateway(ctx context.Context) error {
	if s.cfg.SSHListenAddr == "" || len(s.cfg.SSHHostKey) == 0 {
		return nil
	}
	signer, err := ssh.NewSignerFromKey(s.cfg.SSHHostKey)
	if err != nil {
		return fmt.Errorf("ssh gateway: host signer: %w", err)
	}
	cfg := s.sshServerConfig(signer)

	ln, err := net.Listen("tcp", s.cfg.SSHListenAddr)
	if err != nil {
		return fmt.Errorf("ssh gateway: listen %s: %w", s.cfg.SSHListenAddr, err)
	}
	return s.serveSSH(ctx, ln, signer, cfg)
}

// ListenSSHGateway binds the gateway's address ahead of ServeSSHGatewayOn, so boot can learn a port is taken before
// its workers start (WARDYN_SSH_BIND_EARLY). nil, nil when the gateway is off, as ServeSSHGateway is a no-op.
func (s *Server) ListenSSHGateway() (net.Listener, error) {
	if s.cfg.SSHListenAddr == "" || len(s.cfg.SSHHostKey) == 0 {
		return nil, nil
	}
	ln, err := net.Listen("tcp", s.cfg.SSHListenAddr)
	if err != nil {
		return nil, fmt.Errorf("ssh gateway: listen %s: %w", s.cfg.SSHListenAddr, err)
	}
	return ln, nil
}

// MarkSSHGatewayUnbound records that the gateway's bind failed at boot, so /healthz stops advertising SSH
// (sshGatewayHealthz) instead of pointing people at a port nothing serves.
func (s *Server) MarkSSHGatewayUnbound() { s.sshUnbound.Store(true) }

// ServeSSHGatewayOn is ServeSSHGateway over a listener ListenSSHGateway bound: it blocks until ctx is cancelled and
// closes ln on return.
func (s *Server) ServeSSHGatewayOn(ctx context.Context, ln net.Listener) error {
	signer, err := ssh.NewSignerFromKey(s.cfg.SSHHostKey)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("ssh gateway: host signer: %w", err)
	}
	return s.serveSSH(ctx, ln, signer, s.sshServerConfig(signer))
}

// serveSSH is the accept loop both entry points share.
func (s *Server) serveSSH(ctx context.Context, ln net.Listener, signer ssh.Signer, cfg *ssh.ServerConfig) error {
	defer ln.Close()
	slog.Info("wardynd: ssh gateway listening",
		slog.String("listen", s.cfg.SSHListenAddr),
		slog.String("advertise", s.cfg.SSHAdvertiseAddr),
		slog.String("host_key_fingerprint", ssh.FingerprintSHA256(signer.PublicKey())),
	)

	// Close the listener when ctx is cancelled so Accept() unblocks with an
	// error and the loop below returns cleanly — the ctx-close idiom, no
	// second http.Server-style Shutdown needed for a bare net.Listener.
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	lim := &sshConnLimits{handshakes: make(chan struct{}, cmp.Or(s.cfg.SSHMaxHandshakes, DefaultSSHMaxHandshakes)), established: make(chan struct{}, cmp.Or(s.cfg.SSHMaxConnections, DefaultSSHMaxConnections)),
		perSource: cmp.Or(s.cfg.SSHMaxHandshakesPerSource, DefaultSSHMaxHandshakesPerSource), sources: map[string]int{},
		perPrincipal: s.sshPerPrincipalCap(), principals: map[string]int{}, metrics: &s.metrics, serveCtx: ctx}
	s.metrics.sshLimits.Store(lim)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil // clean shutdown (the goroutine above closed ln)
			}
			return fmt.Errorf("ssh gateway: accept: %w", err)
		}
		// Over a handshake cap: reject before any handshake byte is
		// read/written — the DoS bound has to bite here, not after a
		// goroutine and a NewServerConn call are already spent on it.
		src := peerKey(conn.RemoteAddr().String())
		if !sshAdmit(lim, src) {
			_ = conn.Close()
			continue
		}
		s.sshGoTracked(func() { s.handleSSHConn(ctx, conn, cfg, lim, src) })
	}
}

// sshServerConfig builds the gateway's auth posture: registered public keys
// only (no PasswordCallback / KeyboardInteractiveCallback is set, so neither
// auth method is ever offered to a client).
func (s *Server) sshServerConfig(signer ssh.Signer) *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: s.sshAuth,
		// VerifiedPublicKeyCallback runs ONLY after golang.org/x/crypto/ssh has
		// verified a real signature over the offered key (see sshVerifiedAuth's
		// doc) — this is where ssh.authenticate success is now audited, not sshAuth.
		VerifiedPublicKeyCallback: s.sshVerifiedAuth,
		MaxAuthTries:              sshMaxAuthTries,
	}
	cfg.KeyExchanges = s.sshKeyExchanges()
	cfg.AddHostKey(signer)
	return cfg
}

// sshAuth is the gateway's auth+authz DECISION (ServerConfig's
// PublicKeyCallback): registered public keys only, OWNER authorization —
// run.CreatedBy == the key's principal, OR the key's own stored role is
// oidc.RoleAdmin, it is not capped (migration 0070) AND the run has no personal
// owner (run.OperatorOwned, #1476). A fresh admin key opens no shell in a
// person's run.
// Username = the target run's UUID (conn.User()) — SSH has no cookie, so the
// run id IS the addressing the client supplies, the same way `ssh host` names
// a machine.
//
// The admin override — now the operator-owned carve-out alone — reads the key's
// ROLE COLUMN (migration 0043), stamped at
// REGISTRATION time by handleAddSSHKey and REFRESHED on every OIDC login for
// that principal's keys (oidc.Config.OnLogin, migration 0046) — deliberately
// NOT a live role check, because SSH offers no session for requireOperator to
// read, but BOUNDED-STALE rather than fixed forever: sshRoleFresh below also
// refuses the override once rec.RoleCheckedAt is older than Config.SSHRoleTTL
// (WARDYN_SSH_ROLE_TTL). That makes the override strictly weaker than the web
// terminal's live gate: a DEMOTED admin's already-registered key keeps its
// override until whichever comes first — their own next login re-stamping
// role=member, the TTL elapsing on its own, or the key being deleted
// (DELETE /api/v1/me/ssh-keys/{fingerprint}) or re-registered. The ceiling is
// stated in docs/SSH.md §Bounds, OPERATIONS.md and THREAT-MODEL.md's SSH
// gateway residual — it is the documented shape of the feature, not an
// oversight. An override is recorded as such: the ssh.authenticate success event
// carries override:true whenever the owner check did not match.
//
// Every REJECTION is audited under ssh.authenticate right here — including an
// unknown key or an unparseable/unknown run id — so a scan against the
// gateway leaves a trail. Refusals with no attributable actor (unknown key,
// bad username, unknown run) are rate-bound with auth.fail (burst 5, 1/s), and
// refusals that name a registered key's principal at a per-key bounded rate
// (burst 5, 1/s); a drop is counted in wardyn_auth_failed_suppressed_total.
// SUCCESS is deliberately NOT audited here:
// golang.org/x/crypto/ssh calls PublicKeyCallback on the UNSIGNED "query"
// every pubkey auth attempt opens with (RFC 4252 §7), and even for a direct
// signed attempt this callback still runs BEFORE the signature is verified —
// so a caller who merely KNOWS a victim's registered public key (never the
// matching private key) could reach this function, get approved, and —
// before this fix — walk away with a forged ssh.authenticate success row attributed
// to that victim, having proven nothing. The *ssh.Permissions returned on
// approval here are therefore PROVISIONAL; sshVerifiedAuth
// (VerifiedPublicKeyCallback) records the success audit, and the ssh package
// guarantees it runs ONLY after a real signature over this exact key verifies.
//
// sshAuthTimeout-bounded: this runs INSIDE ssh.NewServerConn's handshake,
// which has no deadline of its own over callback-internal work — the
// pre-auth net.Conn deadline (sshHandshakeTimeout, handleSSHConn) only fires
// on the NEXT socket I/O, so it does nothing while this function is blocked
// on a store call or an audit write. Without its own bound, a slow/stuck
// backend call here lets an UNAUTHENTICATED client park a handshake slot
// (one of Config.SSHMaxHandshakes) indefinitely.
func (s *Server) sshAuth(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	ctx, cancel := context.WithTimeout(s.cfg.BaseCtx, sshAuthTimeout)
	defer cancel()
	fp := ssh.FingerprintSHA256(key)

	runID, err := uuid.Parse(conn.User())
	if err != nil {
		s.sshAuditAuthFailure(ctx, conn, nil, "unknown", fp, "invalid username (want a run id)")
		return nil, errors.New("ssh: username must be the run id")
	}
	rec, err := s.cfg.Store.GetSSHKeyByFingerprint(ctx, fp)
	if err != nil {
		reason := "unregistered key"
		if !errors.Is(err, store.ErrNotFound) {
			// A store fault is not a stranger's key: the row says so, and the log carries the error (#2782). The actor
			// and bucket stay the unknown key's, since no key was read.
			slog.ErrorContext(ctx, "api: ssh key lookup failed; refusing the connection", slog.String("run_id", runID.String()), slog.Any("err", err))
			reason = "key lookup failed"
		}
		s.sshAuditAuthFailure(ctx, conn, &runID, "unknown", fp, reason)
		return nil, errors.New("ssh: unknown key")
	}
	// Defense in depth: re-verify byte-equality against the STORED key
	// material rather than trusting the fingerprint index alone. A SHA256
	// collision is not a realistic threat here — this guards against an
	// implementation bug in the index, not a cryptographic one.
	stored, _, _, _, perr := ssh.ParseAuthorizedKey([]byte(rec.PublicKey))
	if perr != nil || stored == nil || !bytes.Equal(stored.Marshal(), key.Marshal()) {
		s.sshAuditAuthFailure(ctx, conn, &runID, "unknown", fp, "stored key mismatch")
		return nil, errors.New("ssh: unknown key")
	}
	if reason := s.sshKeyRevocationRefusal(ctx, rec); reason != "" {
		s.sshAuditAuthFailure(ctx, conn, &runID, rec.Principal, fp, reason)
		return nil, errors.New("ssh: key is no longer authorized")
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		// The key's owner is known by now, so the row names them and spends their key's bucket, as
		// every refusal after the key lookup does. A store fault is its own reason, not a missing run.
		reason := "unknown run"
		if !errors.Is(err, store.ErrNotFound) {
			slog.ErrorContext(ctx, "api: ssh run lookup failed; refusing the connection", slog.String("run_id", runID.String()), slog.Any("err", err))
			reason = "run lookup failed"
		}
		s.sshAuditAuthFailure(ctx, conn, &runID, rec.Principal, fp, reason)
		return nil, errors.New("ssh: unknown run")
	}
	override := run.CreatedBy != rec.Principal
	var grant uuid.UUID // the support grant this entry rides on; uuid.Nil for an owner or an override
	var doors []string
	if override {
		reason := s.sshOverrideRefusal(rec)
		if reason == "" && !run.OperatorOwned {
			// A fresh admin key still opens no shell in a person's run (#1476), unless the run's owner
			// accepted this admin as a helper and ticked an SSH door. Nothing else clears the reason.
			reason = runOwnerOnlyReason
			if g, v := s.supportMayEnter(ctx, run, rec.Principal, uuid.Nil, supportDoorSSH); v == supportOK {
				grant, doors, reason = g.ID, g.Doors, ""
			}
		}
		// A service identity's run takes no SSH entry at all, its sponsor's key included, whatever
		// service_attach grant the sponsor holds (F7: sponsor attach is the terminal and UI app only).
		if _, isService := serviceOfRun(run); isService {
			reason = runOwnerOnlyReason
		}
		if reason != "" {
			s.sshAuditAuthFailure(ctx, conn, &runID, rec.Principal, fp, reason)
			return nil, errors.New("ssh: not authorized for this run")
		}
	}
	// A background task has no SSH access for anyone, a super admin included:
	// it is the run's shape, not a permission, so it sits after the ownership
	// checks (a foreign caller learns nothing) and outside adminDoorExempt.
	if rf := backgroundOnlyRefusal(run, "SSH access"); rf != nil {
		s.sshAuditAuthFailure(ctx, conn, &runID, rec.Principal, fp, rf.body.Reason)
		return nil, sshDoorRefusalErr(rf)
	}
	// deny_interactive closes SSH for all but a super admin (a fresh, uncapped admin key) on their own run or an
	// operator-owned one, never through a support grant (sshRunEntryRefusal).
	if reason, _ := s.sshRunEntryRefusal(ctx, run, s.sshOverrideRefusal(rec) == "" && grant == uuid.Nil && s.adminDoorExempt(run)); reason != "" {
		s.sshAuditAuthFailure(ctx, conn, &runID, rec.Principal, fp, reason)
		return nil, errors.New("ssh: not authorized for this run")
	}

	// Provisional approval ONLY — no success audit here, see the function doc:
	// the client has not yet proven it holds the private key for this offer.
	// sshVerifiedAuth records ssh.authenticate success, and only after
	// ssh.ServerConfig has verified a real signature over this key. The
	// override verdict rides along in Extensions for the same reason principal
	// and run_id do: it was resolved from store state HERE, and the verified
	// callback that writes the audit must not re-derive it.
	ext := map[string]string{
		"principal":       rec.Principal,
		"run_id":          runID.String(),
		"key_fingerprint": fp,
		"key_created_at":  rec.CreatedAt.Format(time.RFC3339Nano),
	}
	sshMarkEntry(ext, override, grant, doors)
	return &ssh.Permissions{Extensions: ext}, nil
}

func (s *Server) sshOverrideRefusal(key types.SSHPublicKey) string {
	// Check the permanent user-view cap before role, so both doors explain it.
	if key.Capped {
		return "capped key (registered in the user view): no admin override"
	}
	if key.Role != oidc.RoleAdmin {
		return "not the run owner"
	}
	if !sshRoleFresh(key.RoleCheckedAt, s.cfg.Now(), s.cfg.SSHRoleTTL) {
		return "admin override stale (role not re-checked within WARDYN_SSH_ROLE_TTL)"
	}
	return ""
}

// sshRoleFresh reports whether checkedAt is within ttl of now — the
// bounded-stale re-check migration 0046 adds on top of 0043's role stamp. A
// nil checkedAt (a key never refreshed since the 0046 upgrade — pre-migration
// rows, or one registered/logged-in before this deployment ever ran an OIDC
// login) is treated as infinitely stale, never as fresh: the same fail-closed
// posture 0043 gave the role column's own DEFAULT 'member'.
func sshRoleFresh(checkedAt *time.Time, now time.Time, ttl time.Duration) bool {
	return checkedAt != nil && now.Sub(*checkedAt) <= ttl
}

// sshAuditAuthFailure writes one refused attempt's ssh.authenticate row. A refusal whose actor is
// "unknown" (no username that names a run, an unregistered or mismatched key, an unknown run) is
// anything a stranger can send, so it is charged to the shared auth-failure limiter. A refusal that names
// a registered key's principal is written before any signature is verified, so anyone who knows the
// public key can cause it: it is charged to that key's own bucket (sshKeyLimiters, burst 5, 1/s), which
// an unattributed flood cannot spend, and to the shared limiter only when the key cannot be tracked.
// A dropped row is counted in wardyn_auth_failed_suppressed_total.
func (s *Server) sshAuditAuthFailure(ctx context.Context, conn ssh.ConnMetadata, runID *uuid.UUID, actor, fingerprint, reason string) {
	if actor == "unknown" {
		if !s.authFailedAllowed() {
			return
		}
	} else if admitted, tracked := s.sshKeyLimiters.allow(fingerprint, s.cfg.Now()); !tracked {
		if !s.authFailedAllowed() {
			return
		}
	} else if !admitted {
		s.metrics.authFailedSuppressedInc()
		return
	}
	ev := s.auditEvent(runID, types.ActorHuman, actor, "ssh.authenticate", fingerprint, "failure",
		mustJSON(map[string]any{"reason": reason}))
	ev.SourceIP = conn.RemoteAddr().String()
	s.recordAudit(ctx, ev)
}

// sshVerifiedAuth is ServerConfig's VerifiedPublicKeyCallback:
// golang.org/x/crypto/ssh calls it ONLY after verifying the client's
// signature over this exact key — i.e. only once the client has actually
// proven it holds the matching private key, which sshAuth's own invocation
// (PublicKeyCallback) cannot guarantee (see its doc). perms is the SAME
// *ssh.Permissions object sshAuth returned for this key, ownership
// transferred to this callback per the ssh package's contract — principal and
// run_id are already resolved in its Extensions, so no store lookups are
// needed here — only the audit write, which belongs here rather than in
// sshAuth, since sshAuth's own invocation cannot yet guarantee the client
// holds the matching key.
//
// sshAuthTimeout-bounded for the same reason sshAuth is: this also runs
// inside ssh.NewServerConn's handshake, uninterruptible by the pre-auth
// net.Conn deadline (sshHandshakeTimeout).
func (s *Server) sshVerifiedAuth(conn ssh.ConnMetadata, key ssh.PublicKey, perms *ssh.Permissions, _ string) (*ssh.Permissions, error) {
	ctx, cancel := context.WithTimeout(s.cfg.BaseCtx, sshAuthTimeout)
	defer cancel()
	runID, err := uuid.Parse(perms.Extensions["run_id"])
	if err != nil {
		// Unreachable in practice: sshAuth only ever returns Permissions with
		// a well-formed run_id already in Extensions.
		return nil, errors.New("ssh: internal: missing run id in verified permissions")
	}
	// override:true or support_grant names the cases where the run's owner is not the human
	// on the other end — an admin key reaching someone else's run. Absent
	// datum = an ordinary owner login, so the datum's presence is itself the
	// thing an auditor greps for.
	data := sshAuthData(perms.Extensions)
	ev := s.auditEvent(&runID, types.ActorHuman, perms.Extensions["principal"], "ssh.authenticate", ssh.FingerprintSHA256(key), "success", data)
	ev.SourceIP = conn.RemoteAddr().String()
	s.recordAudit(ctx, ev)
	return perms, nil
}

// handleSSHConn completes the handshake (bounded by sshHandshakeTimeout, then
// cleared for the life of the session) and dispatches every channel the
// client opens. One goroutine per connection; each channel gets its own off
// this one (sshgateway_channels.go). connCtx is cancelled the moment this
// function returns (the connection died, one way or another), so no channel
// handler outlives its connection.
func (s *Server) handleSSHConn(ctx context.Context, nc net.Conn, cfg *ssh.ServerConfig, lim *sshConnLimits, src string) {
	defer nc.Close()
	_ = nc.SetDeadline(time.Now().Add(sshHandshakeTimeout()))

	// The handshake and source slots are given back as soon as the connection is admitted or dropped.
	// A connection refused over its person's share keeps them through its refusal handling (its audit
	// write and wait), so that work stays under the existing handshake bounds. The deferred release
	// is armed before the handshake so a panic in an auth callback cannot leak them.
	release := sync.OnceFunc(func() {
		<-lim.handshakes
		lim.leaveSource(src)
	})
	defer release()
	stopPre := context.AfterFunc(ctx, func() { _ = nc.Close() }) // a stop ends a connection still in its handshake
	sconn, chans, globalReqs, err := ssh.NewServerConn(nc, cfg)
	stopPre()
	if err != nil {
		// sshAuth already audited a specific reason when PublicKeyCallback was
		// reached; a pure transport failure (bad version string, KEX failure)
		// never identified a run/principal to attribute to, so it is not
		// separately audited here.
		return
	}
	// One person's share is judged BEFORE a global slot is taken, so a connection over it never holds
	// an established-connection slot another person could use, not even during its refusal grace. Its
	// refusal work still counts against the handshake/source bounds: release() has not run yet.
	principal := sconn.Permissions.Extensions["principal"]
	if !lim.enterPrincipal(principal) {
		bound := sshBoundPrincipal
		if lim.perPrincipal >= cap(lim.established) {
			bound = sshBoundEstablished // the share is the whole ceiling: this is the ceiling's refusal
		}
		lim.refused(bound, lim.perPrincipal)
		s.sshRefuseOverPrincipalCap(ctx, sconn, chans, globalReqs, lim, principal)
		return
	}
	defer lim.leavePrincipal(principal)
	release()
	select {
	case lim.established <- struct{}{}:
		defer func() { <-lim.established }()
	default:
		lim.refused(sshBoundEstablished, cap(lim.established))
		sshRefuseChannels(chans, globalReqs, "too many SSH connections; try again later")
		_ = sconn.Close()
		return
	}
	defer sconn.Close()
	// Clear the handshake deadline: an established session runs for the life
	// of the connection, not the pre-auth bound above.
	_ = nc.SetDeadline(time.Time{})

	live := newSSHLiveness()
	// No global requests are served. This is also how "-R" (remote/reverse
	// port forwarding, the "tcpip-forward" global request) is refused:
	// the loop below replies false to every request that wants a reply (the
	// rule ssh.DiscardRequests applies), which is exactly a `ssh -R` client's
	// "request denied by peer" path. Each request also marks progress.
	go func() {
		for req := range globalReqs {
			live.mark()
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	runID, err := uuid.Parse(sconn.Permissions.Extensions["run_id"])
	if err != nil {
		return // unreachable in practice: sshAuth only succeeds after parsing this
	}

	// The connection ends while the daemon runs: the client's end (sshClientClosedFirst). A daemon stop ends ctx
	// first, so connCtx then keeps ctx's own cause.
	connCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(errSSHChannelClosed)
	connCtx = withSupportDoors(connCtx, sconn.Permissions)
	// A daemon stop cancels connCtx with its own cause, which reaches every door's context before the close, then
	// closes the connection, so its doors end with it and the stop's wait (sshGoTracked) does not wait on the client.
	defer context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)); _ = sconn.Close() })()
	dataOut := s.sshDataOut(connCtx, runID)
	b := s.newSessionBudget(connCtx, sessionWatchID{Run: runID, Actor: types.ActorHuman, Principal: principal, Surface: sessionSurfaceSSH})
	sshGo(func() {
		why, after := sshProbeConn(connCtx, sconn, b, func() (string, bool) {
			reason := s.sshCurrentAuth(connCtx, sconn.Permissions)
			return reason, sshRecheckUnread(sconn.Permissions, reason)
		}, live)
		if why != "" {
			slog.Info("ssh gateway: closing a connection whose client stopped making progress",
				slog.String("why", why), slog.String("run_id", runID.String()), slog.String("principal", principal),
				slog.Duration("after", after.Round(time.Second)))
		}
	})

	for newCh := range chans {
		newCh = sshLiveNewChannel{NewChannel: newCh, live: live}
		if newCh.ChannelType() == "session" || newCh.ChannelType() == "direct-tcpip" {
			if reason := s.sshCurrentAuth(connCtx, sconn.Permissions); reason != "" {
				s.recordAudit(connCtx, s.auditEvent(&runID, types.ActorHuman, principal, "ssh.channel.reject",
					sshConnTarget(sconn.Permissions), "failure", sshRejectData(connCtx, newCh.ChannelType(), reason)))
				_ = newCh.Reject(ssh.Prohibited, sshRejectMessage(reason))
				continue
			}
		}
		switch newCh.ChannelType() {
		// "session" (shell/exec/sftp) and "direct-tcpip" (-L forwards) share
		// ONE per-run cap (sshAcquireSession/Config.SSHMaxSessionsPerRun) — a
		// single owner opening unbounded forwards is exactly the same
		// resource-exhaustion shape as unbounded shells, so both draw from the
		// same counter rather than needing a second one. A "session" channel
		// over that cap is still accepted while a sync slot is free (the
		// channel's purpose is unknown until its first request), and may then
		// only become a wardyn-sync (sshOpenSlot).
		case "session":
			slot := s.sshOpenSlot(runID)
			if slot == nil {
				s.sshAuditChannelRejected(connCtx, runID, principal, "session", sshCapReasonChannels, s.cfg.SSHMaxSessionsPerRun)
				_ = newCh.Reject(ssh.ResourceShortage,
					fmt.Sprintf("too many concurrent SSH channels for this run (max %d)", s.cfg.SSHMaxSessionsPerRun))
				continue
			}
			slot.dataOut = dataOut
			s.sshGoTracked(func() {
				defer slot.release()
				s.handleSSHSessionChannel(connCtx, runID, principal, newCh, slot)
			})
		case "direct-tcpip":
			if s.sshRefuseForward(connCtx, runID, principal, newCh, dataOut) {
				continue
			}
			if !s.sshAcquireSession(runID) {
				s.sshAuditChannelRejected(connCtx, runID, principal, "direct-tcpip", sshCapReasonChannels, s.cfg.SSHMaxSessionsPerRun)
				_ = newCh.Reject(ssh.ResourceShortage,
					fmt.Sprintf("too many concurrent SSH channels for this run (max %d)", s.cfg.SSHMaxSessionsPerRun))
				continue
			}
			s.sshGoTracked(func() {
				defer s.sshReleaseSession(runID)
				s.handleSSHDirectTCPIP(connCtx, runID, principal, newCh)
			})
		default:
			// Structurally refuses everything else too — notably
			// "auth-agent@openssh.com" and "x11", the channel TYPES agent/X11
			// forwarding rides on. Combined with never acking the "-req"
			// request that would have authorized opening one
			// (sshgateway_channels.go's session request loop), forwarding is
			// refused by omission on both layers — no protocol
			// reimplementation needed to "reject" what is simply never granted.
			_ = newCh.Reject(ssh.UnknownChannelType, "unsupported channel type "+newCh.ChannelType())
		}
	}
}

// The reasons sshCurrentKey gives when a store read failed, so the key's standing is unknown, not gone.
const (
	sshReasonKeyLookup    = "SSH key lookup failed"
	sshReasonRunLookup    = "SSH run lookup failed"
	sshReasonCutoffLookup = "SSH session cutoff lookup failed"
)

// The reason sshCurrentKey gives when the connection's run no longer exists, or its run_id
// extension does not parse: an answer, not a failed read, so the connection closes at the next tick.
const sshReasonRunGone = "SSH key's run no longer exists"

// sshReasonTransient reports whether reason says a store read failed rather than that the key is gone.
// A new channel is refused on either; the keepalive recheck closes a connection at once on the latter, and on
// the former once the session budget runs out.
func sshReasonTransient(reason string) bool {
	switch reason {
	case sshReasonKeyLookup, sshReasonRunLookup, sshReasonCutoffLookup:
		return true
	}
	return false
}

func (s *Server) sshCurrentKey(ctx context.Context, permissions *ssh.Permissions) string {
	ctx, cancel := context.WithTimeout(ctx, sshAuthTimeout)
	defer cancel()
	fp := permissions.Extensions["key_fingerprint"]
	key, err := s.cfg.Store.GetSSHKeyByFingerprint(ctx, fp)
	if errors.Is(err, store.ErrNotFound) {
		return "SSH key registration changed" // deleted; the keepalive recheck closes the connection on this
	}
	if err != nil {
		return sshReasonKeyLookup
	}
	// Bind this connection to the original registration as well as its key:
	// deleting and registering the same public key must not revive an old connection.
	if fp == "" || key.Fingerprint != fp || key.Principal != permissions.Extensions["principal"] ||
		key.CreatedAt.Format(time.RFC3339Nano) != permissions.Extensions["key_created_at"] {
		return "SSH key registration changed"
	}
	public, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key.PublicKey))
	if err != nil || public == nil || ssh.FingerprintSHA256(public) != fp {
		return "SSH key material changed"
	}
	if reason := s.sshKeyRevocationRefusal(ctx, key); reason != "" {
		return reason
	}
	if sshSupportGrantUnreadable(permissions) {
		return sshSupportUnverified // a grant id that cannot be read is no grant, and no owner's connection either
	}
	grant := sshSupportGrant(permissions)
	if permissions.Extensions[sshExtOverride] == "true" || grant != uuid.Nil {
		if reason := s.sshOverrideRefusal(key); reason != "" {
			return reason
		}
		// The override is the operator-owned carve-out only (#1476), re-read
		// from the run: an open connection must not outlive that.
		runID, err := uuid.Parse(permissions.Extensions["run_id"])
		if err != nil {
			return sshReasonRunGone
		}
		run, err := s.cfg.Store.GetRun(ctx, runID)
		if errors.Is(err, store.ErrNotFound) {
			return sshReasonRunGone
		}
		if err != nil {
			return sshReasonRunLookup
		}
		if grant != uuid.Nil {
			// A helper's connection stands only while its grant does; this read also stamps last_seen_at.
			_, v := s.supportMayEnter(ctx, run, key.Principal, grant, supportDoorSSH)
			return sshSupportReason(v)
		}
		if !run.OperatorOwned {
			return runOwnerOnlyReason
		}
	}
	return ""
}

func (s *Server) sshKeyRevocationRefusal(ctx context.Context, key types.SSHPublicKey) string {
	// A key stored under a reserved principal (an IdP sub spelled like one,
	// before #1162) would own that identity's runs. SSO only: without it every
	// key is legitimately under admin-token or the local seat.
	if s.cfg.OIDC != nil && s.isReservedPrincipal(key.Principal) {
		return "SSH key registered under a reserved principal"
	}
	if s.cfg.SessionRevocations == nil {
		return ""
	}
	// SSH rows carry the subject, so email revocation also stamps its resolved subject.
	status, err := oidc.CheckSession(ctx, s.cfg.SessionRevocations, key.Principal, "", oidc.Issue{At: key.CreatedAt, Seq: key.RevSeq}, -1)
	if err != nil {
		return sshReasonCutoffLookup
	}
	switch status {
	case oidc.SessionRevoked:
		return "SSH key predates session revocation"
	case oidc.SessionDeactivated:
		return "SSH key owner's identity is deactivated"
	}
	return ""
}

// sshAuditChannelRejected records a per-run channel-cap refusal.
//
// Neither rejection site audited before 0.7: the client saw ResourceShortage
// and the deployment saw nothing. That was survivable while the gateway was off
// by default — but the desktop envelope now ships WARDYN_SSH_LISTEN ON, so this
// runs on every managed laptop, and "the developer's tooling silently stopped
// opening channels" is exactly the kind of thing an operator needs a row for.
// It also makes the cap's behaviour ASSERTABLE: a test can prove the counter is
// shared across channel TYPES by reading the audit trail rather than inferring
// it from a client-side error string.
//
// channelType distinguishes the callers, which is the whole point — a
// "session" refusal and a "direct-tcpip" refusal drawing on one counter is the
// property being recorded. max is the cap that refused.
func (s *Server) sshAuditChannelRejected(ctx context.Context, runID uuid.UUID, principal, channelType, reason string, limit int) {
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorHuman, principal, "ssh.channel.reject",
		runID.String(), "failure", mustJSON(map[string]any{
			"channel_type": channelType,
			"reason":       reason,
			"max":          limit,
		})))
}
