// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Admission is supplied by the org's durable routing/reconciliation layer.
// Pending, BeginInventory, StatePage and Event are required: missing durable
// reconciliation must not silently admit a runner. Substrate and Link must be
// the same pair.
type Admission struct {
	Substrate *Substrate
	Link      *Link
	Pending   func(context.Context) ([]runnerwire.PendingAction, error)
	// BeginInventory captures the org's candidate set for a fresh session
	// before AUTH_OK and PENDING, fencing every earlier session's inventory.
	// It runs under the runner's session slot; a resumed session skips it.
	BeginInventory func(ctx context.Context, sessionID string) error
	// StatePage durably accepts one bounded, already-ordered page of that
	// session's inventory. It runs on the peer read loop, so it must neither
	// call this runner nor wait on a lock held across a call to it. An error
	// refuses READY and forces a fresh session; the Hub keeps only a cursor.
	StatePage func(ctx context.Context, sessionID string, page runnerwire.StatePage) error
	// Event ingests one event of the session; its context names that session (EventSession).
	Event func(context.Context, runnerwire.Event) error
	// Activity checks current run ownership/lifecycle in its database transaction.
	// Nil refuses live activity; historical EVENT ingestion never calls it.
	Activity func(context.Context, uuid.UUID) error
	// Ready, when set, is told once the session is READY, the first moment the runner accepts a LEASE. It
	// runs on the peer read loop for a fresh session, so it must not block or call this runner.
	Ready func()
}

// HubConfig binds proof of possession to stored identity and org admission.
type HubConfig struct {
	OrgURL string
	Lookup func(context.Context, uuid.UUID) (types.Runner, error)
	// LookupMany, when set, reads the stored rows of several runners in one call, for the stored-row recheck of
	// every live session at once. A runner missing from its answer is read as not found. Nil reads each with Lookup.
	LookupMany func(context.Context, []uuid.UUID) ([]types.Runner, error)
	Admit      func(context.Context, types.Runner) (Admission, error)
	// Connected and Disconnected are audit/lifecycle callbacks. A resumed
	// session emits neither; Disconnected waits for the resume window.
	Connected    func(context.Context, uuid.UUID) error
	Disconnected func(context.Context, uuid.UUID) error
	// LinkLost, when set, is called once a session's resume window passes unresumed, with the session that ended and how
	// long ago it ended on this replica's monotonic clock. Never for a session a fresh one replaced, nor by Close, which
	// NewHub runs at shutdown: a stopped server is a gap in the control-plane heartbeat, not a runner's link outage.
	LinkLost func(ctx context.Context, runnerID uuid.UUID, sessionID string, droppedFor time.Duration)
	// Verified runs once the runner proves possession of its stored key,
	// before any further lookup or admission. An error refuses the connection.
	Verified func(context.Context, uuid.UUID) error
	// Inactive, when set, says a claimed runner may hold no session now (its
	// owner is deactivated), without revoking it. Such a connection is sent
	// GOAWAY (runner_owner_inactive) before admission, and the stored-row
	// recheck ends a live session with GOAWAY (fresh_session_required), so a
	// connection after reactivation is admitted again. The stored-row recheck asks once per person for all of
	// that person's runners, so for a person's runner (OwnerKind not org) the answer must depend on its Owner alone.
	Inactive func(context.Context, types.Runner) (bool, error)
	// Disabled, when set, says runners are switched off. The stored-row recheck ends a live session with
	// GOAWAY, so a session admitted while the switch was being turned off cannot outlive it by more than
	// one recheck. The stored-row recheck asks once for all live sessions.
	Disabled func(context.Context) bool
	// ProxyImage, when set, names the proxy image the organisation runs for a claimed runner (chosen
	// for its reported architecture); AUTH_OK carries it, so the runner follows the organisation's
	// upgrades. "" says nothing.
	ProxyImage func(types.Runner) string
	// LocalAttach, when set, says whether AUTH_OK tells a claimed runner the organisation allows local
	// attach (runnerwire.AuthOK.LocalAttach). Nil says false.
	LocalAttach func(types.Runner) bool
	// LocalWindow, when set, says whether AUTH_OK tells a claimed runner the organisation allows a local window
	// onto a Linux VM run (runnerwire.AuthOK.LocalWindow). Nil says false.
	LocalWindow func(context.Context, types.Runner) bool
	// DeviceCert, when set, answers the SHA-256 (DeviceCertHash) of the organisation's MDM device CA PEM, or the
	// empty string when none is set. AUTH_OK tells every claimed runner whether one is set
	// (runnerwire.AuthOK.DeviceCert), and the stored-row recheck asks once for all live sessions and ends a Mac's
	// session (posture OS darwin) whose AUTH_OK carried another answer, so a CA set, cleared or replaced through
	// any replica reaches it within one recheck. Nil, or an error, says false in AUTH_OK and ends no session.
	DeviceCert func(context.Context) (string, error)
	// Peer, when set, records this replica as the holder of each session it admits, touches the rows of the
	// sessions whose link is up every second peerRefreshEvery, and drops a session's row when the session ends.
	Peer PeerLoop
}

type hubSession struct {
	mu    sync.Mutex
	id    string
	peer  *runnerwire.Peer
	link  *Link
	ended time.Time
	// readyID names the session whose own READY was admitted. A late READY
	// from a superseded session stores its own id, never the current one.
	readyID   atomic.Pointer[string]
	timer     *time.Timer
	connected bool
	// abort cancels an admission in progress, which holds mu: a revocation or GOAWAY that finds mu taken
	// ends the attach with it, instead of waiting out a stalled one.
	abort atomic.Pointer[context.CancelFunc]
	// perRun is the per-run pair the session's AUTH_OK carried, which recheck compares with the stored
	// row: a limits change committed through another replica ends the session. Nil before the first AUTH_OK.
	perRun atomic.Pointer[perRunLimits]
	// deviceCert is the CA hash (DeviceCertHash) the session's AUTH_OK was sent with, empty for no CA, which
	// recheck compares with the organisation's answer now. Nil before the first AUTH_OK.
	deviceCert atomic.Pointer[string]
	// activityPeer is the peer a current-activity check has verified under mu, set while that check
	// holds mu across its store lookups: Online reads it instead of reading the held mu as a session
	// in transition. Nil whenever no check runs.
	activityPeer atomic.Pointer[runnerwire.Peer]
	// hub is the Hub that made this session; nil only for a session built outside one.
	hub *Hub
	// fenced is the last peer whose authority expired (authorityDue): it reads offline, is never made READY and
	// is never resumed, while a peer that replaced it is untouched.
	fenced atomic.Pointer[runnerwire.Peer]
	// authorityRead is when start's admission read of the stored row began, the first read confirming the
	// session it admits. Under mu.
	authorityRead time.Time
}

// perRunLimits is the per-run CPU (milli-CPU) and memory (MiB) AUTH_OK names; zero when the runner
// has declared no limits.
type perRunLimits struct{ cpuMillis, memoryMiB int64 }

func perRunOf(rn types.Runner) perRunLimits {
	if rn.Limits == nil {
		return perRunLimits{}
	}
	return perRunLimits{rn.Limits.PerRun.CPUMillis, rn.Limits.PerRun.MemoryMiB}
}

// readyFor reports whether id is the current session and reached READY
// itself. Callers hold s.mu, which guards s.id.
func (s *hubSession) readyFor(id string) bool {
	p := s.readyID.Load()
	return id != "" && p != nil && *p == id && id == s.id
}

// Hub retains only authenticated sessions, for the bounded resume window.
// Connections and callbacks belong to ctx, the daemon lifetime.
type Hub struct {
	ctx      context.Context
	cfg      HubConfig
	mu       sync.Mutex
	sessions map[uuid.UUID]*hubSession
	closed   bool
	// live is every session serveClaimed serves past its admission, by its peer: the set the stored-row recheck
	// reads, once per recheckEvery for all of them together (recheckAll). Under mu.
	live map[*runnerwire.Peer]liveSession
	// recheckEvery is storedRowRecheck as NewHub read it; recheckOnce starts the one recheck loop.
	recheckEvery time.Duration
	recheckOnce  sync.Once
	// rechecking is the sessions whose last stored-row action (recheckRow) is still running: recheckAll starts each
	// action and does not wait for it, so a stuck one is skipped at the next tick, never doubled. Under mu.
	rechecking map[*runnerwire.Peer]bool
	// clock times each session's authority deadline and the recheck schedule.
	clock hubClock
}

// liveSession is one session the stored-row recheck covers.
type liveSession struct {
	id   uuid.UUID
	s    *hubSession
	link *Link
	auth *peerAuthority
}

// NewHub does not enable dispatch when Admit is absent.
func NewHub(ctx context.Context, cfg HubConfig) *Hub {
	h := &Hub{ctx: ctx, cfg: cfg, sessions: map[uuid.UUID]*hubSession{}, live: map[*runnerwire.Peer]liveSession{}, rechecking: map[*runnerwire.Peer]bool{}, recheckEvery: storedRowRecheck, clock: realClock{}}
	context.AfterFunc(ctx, h.Close)
	if cfg.Peer != nil {
		go h.peerLoop()
	}
	return h
}

// Serve authenticates the route's runner before resolving or attaching its
// substrate. A reconnect always checks the stored key and claim state anew.
func (h *Hub) Serve(ctx context.Context, conn runnerwire.Conn, id uuid.UUID) error {
	defer conn.Close()
	if federation.CheckOrgURL(h.cfg.OrgURL) != nil || h.cfg.Lookup == nil {
		return errors.New("runner hub requires the public organisation URL and identity store")
	}
	row, err := h.cfg.Lookup(ctx, id)
	if err != nil || row.ID != id {
		// The same HELLO, and the same refusal of the AUTH that answers it, as a registered id with no key on the
		// row would get: a caller without the key learns nothing about which ids are registered.
		_, _ = runnerwire.AuthenticateRunner(ctx, conn, types.Runner{ID: id, OrgURLSHA256: federation.OrgURLSHA256(h.cfg.OrgURL)}, h.cfg.OrgURL)
		return fmt.Errorf("%w: no registered runner by that id, or it could not be read: %s", runnerwire.ErrAuth, readCause(err))
	}
	auth, err := runnerwire.AuthenticateRunner(ctx, conn, row, h.cfg.OrgURL)
	if err != nil {
		return err
	}
	if h.cfg.Verified != nil {
		if err := h.cfg.Verified(ctx, id); err != nil {
			return err
		}
	}
	current, err := h.cfg.Lookup(ctx, id)
	if err != nil || current.ID != id || string(current.PublicKey) != string(row.PublicKey) || current.OrgURLSHA256 != row.OrgURLSHA256 {
		if err == nil {
			// The registration was replaced; a deleted row (ErrNotFound) or a failed read tells the runner nothing.
			_ = runnerwire.WriteControl(ctx, conn, runnerwire.TypeGoaway, runnerwire.Reason{Reason: runnerwire.ReasonRegistrationLapsed})
		}
		return fmt.Errorf("%w: the registration changed or could not be read while the runner authenticated: %s", runnerwire.ErrAuth, readCause(err))
	}
	if current.ClaimExpired(time.Now()) {
		_ = runnerwire.WriteControl(ctx, conn, runnerwire.TypeGoaway, runnerwire.Reason{Reason: runnerwire.ReasonRegistrationLapsed})
		return fmt.Errorf("%w: the runner's claim has lapsed", runnerwire.ErrAuth)
	}
	if current.State == types.RunnerRevoked {
		_ = runnerwire.WriteControl(ctx, conn, runnerwire.TypeRevoked, runnerwire.Reason{Reason: "runner_revoked"})
		return runnerwire.ErrRevoked
	}
	if current.State != types.RunnerClaimed {
		// Proof of possession succeeds, but no Link is attached and no run data
		// is sent. A subsequent claim takes effect on a fresh connection.
		ok := runnerwire.AuthOK{SessionID: uuid.NewString(), PingInterval: runnerwire.PingInterval}
		if err := runnerwire.WriteControl(ctx, conn, runnerwire.TypeAuthOK, ok); err != nil {
			return err
		}
		return runnerwire.WriteControl(ctx, conn, runnerwire.TypeGoaway, runnerwire.Reason{Reason: "runner_unclaimed"})
	}
	if h.cfg.Inactive != nil {
		inactive, err := h.cfg.Inactive(ctx, current)
		if err != nil {
			return err
		}
		if inactive {
			_ = runnerwire.WriteControl(ctx, conn, runnerwire.TypeGoaway, runnerwire.Reason{Reason: reasonOwnerInactive})
			return errOwnerInactive
		}
	}
	if h.cfg.Admit == nil {
		return errors.New("runner hub admission is not configured")
	}
	a, err := h.cfg.Admit(ctx, current)
	if err != nil {
		return err
	}
	if a.Substrate == nil || a.Link == nil || a.Substrate.RunnerID() != auth.RunnerID || a.Substrate.t != a.Link ||
		a.Pending == nil || a.BeginInventory == nil || a.StatePage == nil || a.Event == nil {
		return errors.New("runner hub admission is incomplete or bound to another runner")
	}
	a.Substrate.mu.Lock()
	a.Substrate.requireExecutionGeneration = true
	a.Substrate.mu.Unlock()
	return h.serveClaimed(ctx, conn, current, auth, a)
}

// readCause says why a registration read refused: the read's own error, or that the row read no longer
// matches.
func readCause(err error) string {
	if err == nil {
		return "the stored row no longer matches"
	}
	return err.Error()
}

func (h *Hub) lockSession(id uuid.UUID) (*hubSession, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.ctx.Err() != nil {
		return nil, runnerwire.ErrLinkDown
	}
	if h.sessions[id] == nil {
		h.sessions[id] = &hubSession{hub: h}
	}
	s := h.sessions[id]
	// TryLock cannot wait while holding the map lock: expiry takes these
	// locks in the other order. Acquiring both closes the lookup/expiry gap.
	if !s.mu.TryLock() {
		return nil, errors.New("runner connection is already being established")
	}
	return s, nil
}

func (h *Hub) serveClaimed(ctx context.Context, conn runnerwire.Conn, row types.Runner, auth runnerwire.Auth, a Admission) error {
	s, err := h.lockSession(row.ID)
	if err != nil {
		return err
	}
	attach, cancel := context.WithCancel(ctx)
	defer cancel()
	s.abort.Store(&cancel)
	peer, err := h.start(attach, conn, row, auth, a, s)
	s.abort.Store(nil)
	s.mu.Unlock()
	if err != nil {
		if peer != nil {
			h.removeLive(peer)
			h.ended(row.ID, s, peer)
		} else {
			h.dropEmpty(row.ID, s)
		}
		return err
	}
	select {
	case <-peer.Done():
	case <-ctx.Done():
		peer.Close()
	case <-h.ctx.Done():
		peer.Close()
	}
	h.removeLive(peer)
	h.ended(row.ID, s, peer)
	return peer.Err()
}

// errFreshSessionRequired ends a resumed session that an action was queued for after its PENDING read:
// only a fresh session carries PENDING.
var errFreshSessionRequired = errors.New("runner: an action was queued for this runner; a fresh session carries it")

// maxUnconfirmedAuthority is the published bound on how long a session outlives the last read that confirmed its
// runner's stored row as claimed. At it the session ends, whether or not a read is still running.
const maxUnconfirmedAuthority = 15 * time.Second

// authorityRefresh is how often the stored-row recheck runs, and how long its batched read may take: a session's
// first read starts at most one refresh after admission and lands at least one refresh before its deadline.
const authorityRefresh = maxUnconfirmedAuthority / 3

// storedRowRecheck is how often the stored-row recheck runs, so it also bounds how long a session outlives a
// revocation, or its owner's deactivation, committed through another replica. NewHub reads it once.
var storedRowRecheck = authorityRefresh

// reasonOwnerInactive is the GOAWAY reason of a runner whose owner is deactivated.
const reasonOwnerInactive = "runner_owner_inactive"

var errOwnerInactive = errors.New("runner hub: the runner's owner is deactivated")

// addLive puts peer under the stored-row recheck, its authority confirmed by the read that began at confirmed, and
// arms its deadline. start calls it before the peer runs or its link can be made READY. A deadline already reached
// is refused, with nothing registered.
func (h *Hub) addLive(id uuid.UUID, s *hubSession, link *Link, peer *runnerwire.Peer, confirmed time.Time) error {
	h.mu.Lock()
	deadline := confirmed.Add(maxUnconfirmedAuthority)
	if !h.clock.Now().Before(deadline) {
		h.mu.Unlock()
		return errAuthorityLapsed
	}
	auth := &peerAuthority{}
	h.live[peer] = liveSession{id: id, s: s, link: link, auth: auth}
	h.armAuthority(peer, auth, deadline)
	h.mu.Unlock()
	h.recheckOnce.Do(func() { go h.recheckLoop() })
	return nil
}

func (h *Hub) removeLive(peer *runnerwire.Peer) {
	h.mu.Lock()
	if ls, ok := h.live[peer]; ok {
		ls.auth.stop()
	}
	delete(h.live, peer)
	h.mu.Unlock()
}

// recheckLoop runs the stored-row recheck every recheckEvery until the daemon stops or the Hub closes. Each period
// is timed from the start of the last recheck, not its end, so a slow read does not stretch the cadence.
func (h *Hub) recheckLoop() {
	tick := make(chan struct{}, 1)
	arm := func() {
		h.clock.AfterFunc(h.recheckEvery, func() {
			select {
			case tick <- struct{}{}:
			default:
			}
		})
	}
	arm()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-tick:
			arm()
			if !h.recheckAll(h.ctx) {
				return
			}
		}
	}
}

// recheckAll is the stored-row recheck of every live session at once: one read of their runner rows, one read
// of the runners switch, and one owner check per person, all under a timeout of one recheckEvery, at most
// authorityRefresh. Each session is then ended as recheckRow decides, in a goroutine of its own that recheckAll
// does not wait for, and only if that session's last action has finished: a stalled link, or an admission holding
// a runner's slot, delays that session alone, never another runner's revocation. A row that cannot be read, or whose
// owner check failed, is checked again at the next tick and leaves its sessions' deadlines where they were
// (confirmAuthority). It reports false once the Hub is closed.
func (h *Hub) recheckAll(ctx context.Context) bool {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return false
	}
	live := maps.Clone(h.live)
	h.mu.Unlock()
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer h.clock.AfterFunc(min(h.recheckEvery, authorityRefresh), cancel)()
	readAt := h.clock.Now()
	rows := h.lookupLive(rctx, live)
	if len(rows) == 0 {
		return true
	}
	owner := h.inactiveOf(rctx, rows)
	h.confirmAuthority(live, ownerConfirmed(rows, owner), readAt)
	disabled := h.cfg.Disabled != nil && h.cfg.Disabled(rctx)
	deviceCert := h.deviceCertAnswer(rctx)
	for peer, ls := range live {
		row, ok := rows[ls.id]
		if !ok || !h.claimRecheck(peer) {
			continue
		}
		go func() { // on ctx, not rctx: the tick's reads end with the tick, an action may outlast it
			defer h.releaseRecheck(peer)
			h.recheckRow(ctx, ls.id, ls.s, peer, row, owner[ls.id] == ownerInactive, disabled, deviceCert)
		}()
	}
	return true
}

// claimRecheck marks peer's stored-row action as running, and reports false when the last one still is.
func (h *Hub) claimRecheck(peer *runnerwire.Peer) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rechecking[peer] {
		return false
	}
	h.rechecking[peer] = true
	return true
}

func (h *Hub) releaseRecheck(peer *runnerwire.Peer) {
	h.mu.Lock()
	delete(h.rechecking, peer)
	h.mu.Unlock()
}

// lookupLive reads the stored row of each live session's runner: by LookupMany when set, else by Lookup for
// each. A row that could not be read, or that names another runner, is left out.
func (h *Hub) lookupLive(ctx context.Context, live map[*runnerwire.Peer]liveSession) map[uuid.UUID]types.Runner {
	want := map[uuid.UUID]bool{}
	ids := make([]uuid.UUID, 0, len(live))
	for _, ls := range live {
		if !want[ls.id] {
			want[ls.id] = true
			ids = append(ids, ls.id)
		}
	}
	rows := make(map[uuid.UUID]types.Runner, len(ids))
	if len(ids) == 0 {
		return rows
	}
	if h.cfg.LookupMany != nil {
		got, err := h.cfg.LookupMany(ctx, ids)
		if err != nil {
			return rows
		}
		for _, rn := range got {
			if want[rn.ID] {
				rows[rn.ID] = rn
			}
		}
		return rows
	}
	for _, id := range ids {
		if rn, err := h.cfg.Lookup(ctx, id); err == nil && rn.ID == id {
			rows[id] = rn
		}
	}
	return rows
}

// ownerStatus is one runner's owner check: unknown until Inactive answered without error.
type ownerStatus uint8

const (
	ownerUnknown ownerStatus = iota
	ownerActive
	ownerInactive
)

// inactiveOf asks Inactive once per person among rows' owners and once per organisation runner, skipping
// revoked rows (recheckRow revokes those first). A runner whose check failed is recorded as unknown, which
// neither ends its session nor renews its authority. With no Inactive set every row's owner is active.
func (h *Hub) inactiveOf(ctx context.Context, rows map[uuid.UUID]types.Runner) map[uuid.UUID]ownerStatus {
	out := map[uuid.UUID]ownerStatus{}
	answer := func(rn types.Runner) ownerStatus {
		if h.cfg.Inactive == nil {
			return ownerActive
		}
		inactive, err := h.cfg.Inactive(ctx, rn)
		switch {
		case err != nil:
			return ownerUnknown
		case inactive:
			return ownerInactive
		}
		return ownerActive
	}
	person := map[string]ownerStatus{}
	for id, rn := range rows {
		if rn.State == types.RunnerRevoked {
			continue
		}
		if rn.OwnerKind == types.RunnerOwnerOrg || h.cfg.Inactive == nil {
			out[id] = answer(rn)
			continue
		}
		v, asked := person[rn.Owner]
		if !asked {
			v = answer(rn)
			person[rn.Owner] = v
		}
		out[id] = v
	}
	return out
}

// ownerConfirmed is rows without the runners whose owner is inactive, unknown or unanswered, so
// confirmAuthority renews only a session whose owner check answered active; the others keep the deadline their last
// confirmed read set, which bounds a GOAWAY that is delayed or skipped.
func ownerConfirmed(rows map[uuid.UUID]types.Runner, owner map[uuid.UUID]ownerStatus) map[uuid.UUID]types.Runner {
	out := make(map[uuid.UUID]types.Runner, len(rows))
	for id, rn := range rows {
		if owner[id] != ownerActive {
			continue
		}
		out[id] = rn
	}
	return out
}

// recheckRow ends one live session as its stored row current says: with REVOKED once the row is revoked, and
// with GOAWAY once its owner is inactive, runners are switched off, its per-run limits differ from the pair
// peer's AUTH_OK carried, or, on a Mac, deviceCert (the organisation's answer this tick, nil when unread) differs
// from the device_cert answer that AUTH_OK carried. The store already refuses a revoked runner's writes, so this
// only bounds the session's lifetime.
func (h *Hub) recheckRow(ctx context.Context, id uuid.UUID, s *hubSession, peer *runnerwire.Peer, current types.Runner, inactive, disabled bool, deviceCert *string) {
	if current.ID != id {
		return
	}
	switch {
	case current.State == types.RunnerRevoked:
		_ = h.Revoke(ctx, id)
	case inactive || disabled:
		_ = h.Goaway(ctx, id)
	default:
		limits, cert := s.perRun.Load(), s.deviceCert.Load()
		// Each is what the one peer's AUTH_OK carried: a reconnect since then has its own, so end only peer's session.
		if (limits != nil && *limits != perRunOf(current)) ||
			(current.Posture.OS == "darwin" && deviceCert != nil && cert != nil && *cert != *deviceCert) {
			_ = h.endWithControl(ctx, id, runnerwire.TypeGoaway, "fresh_session_required", peer, "")
		}
	}
}

func (h *Hub) dropEmpty(id uuid.UUID, s *hubSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.peer != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[id] == s {
		delete(h.sessions, id)
	}
}

// start holds the runner's slot while authenticating a connection transition.
func (h *Hub) start(ctx context.Context, conn runnerwire.Conn, row types.Runner, auth runnerwire.Auth, a Admission, s *hubSession) (*runnerwire.Peer, error) {
	id := row.ID
	// Admission may wait on durable routing. Re-read under the session lock
	// so a revocation that found no attached peer cannot leave a stale row
	// poised to attach afterwards. This read is the first to confirm the session's authority.
	s.authorityRead = h.clock.Now()
	current, err := h.cfg.Lookup(ctx, id)
	if err != nil || current.ID != id || current.State != types.RunnerClaimed ||
		string(current.PublicKey) != string(row.PublicKey) || current.OrgURLSHA256 != row.OrgURLSHA256 {
		return nil, fmt.Errorf("%w: the runner was released, revoked or re-registered while it was being admitted: %s", runnerwire.ErrAuth, readCause(err))
	}
	if s.peer != nil && s.peer.Online() {
		return nil, errors.New("runner already has an active connection")
	}
	cfg, resumed, err := h.resume(ctx, s, auth.Resume)
	if err != nil {
		_ = runnerwire.WriteControl(ctx, conn, runnerwire.TypeGoaway, runnerwire.Reason{Reason: "resume_gap"})
		return nil, err
	}
	if resumed {
		// Only a fresh session carries PENDING. An action queued while the
		// link was down turns this resume into a fresh session that delivers it.
		open, err := a.Pending(ctx)
		if err != nil {
			return nil, err
		}
		if len(open) != 0 {
			cfg, resumed = runnerwire.PeerConfig{}, false
		}
	}
	var pending []runnerwire.PendingAction
	if !resumed {
		if pending, err = h.fresh(ctx, s, a, id); err != nil {
			return nil, err
		}
	}
	ok := runnerwire.AuthOK{SessionID: s.id, Resumed: resumed, PingInterval: runnerwire.PingInterval, LastSeq: cfg.LastReceived}
	sentCert := h.orgChoices(ctx, &ok, current)
	ok.StreamWindow = runnerwire.GrantStreamWindow(auth.StreamWindow)
	s.perRun.Store(&perRunLimits{ok.PerRunCPUMillis, ok.PerRunMemoryMiB})
	s.deviceCert.Store(&sentCert)
	if err := runnerwire.WriteControl(ctx, conn, runnerwire.TypeAuthOK, ok); err != nil {
		return nil, err
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	var peer *runnerwire.Peer
	configureAdmission(ctx, &cfg, resumed, pending, a, s, s.id, func() *runnerwire.Peer { return peer })
	h.configureActivity(ctx, &cfg, row, a, s, func() *runnerwire.Peer { return peer })
	cfg.StreamWindow = int64(ok.StreamWindow)
	peer = a.Link.attachSession(conn, cfg, resumed)
	if resumed {
		// A resumed session sends no STATE page: it is past the org's page check from its start.
		a.Link.stateFinal(peer)
	}
	s.peer, s.link, s.ended = peer, a.Link, time.Time{}
	// The authority bound covers the peer before it runs, so no admission step can outlast it unfenced.
	if err := h.addLive(id, s, a.Link, peer, s.authorityRead); err != nil {
		peer.Close()
		return peer, err
	}
	last := uint64(0)
	if resumed {
		last = auth.Resume.LastSeq
	}
	if err := peer.Start(h.ctx, last); err != nil {
		peer.Close()
		return peer, err
	}
	if resumed {
		// An action queued after the PENDING read above is not carried by a resumed session: end it, so
		// the runner's next one is fresh and delivers it. The link is made READY only after this read, under
		// authority still in force. An action queued after the read finds the link not ready, and its queueing
		// ends this session itself (Link.requireFresh: a resumed session is past its final STATE page).
		if open, perr := a.Pending(ctx); perr != nil || len(open) != 0 {
			err = errors.Join(errFreshSessionRequired, perr)
		}
		if err == nil {
			err = s.ready(a.Link, peer)
		}
		if err == nil && a.Ready != nil {
			a.Ready()
		}
	} else {
		if h.cfg.Connected != nil {
			err = h.cfg.Connected(ctx, id)
			s.connected = err == nil
		}
		if err == nil {
			var payload []byte
			payload, err = runnerwire.Marshal(pending)
			if err == nil {
				err = peer.Send(ctx, runnerwire.Frame{Type: runnerwire.TypePending, Payload: payload})
			}
		}
	}
	if err != nil {
		peer.Close()
		return peer, err
	}
	return peer, nil
}

func (h *Hub) resume(ctx context.Context, s *hubSession, request *runnerwire.Resume) (runnerwire.PeerConfig, bool, error) {
	if request == nil || !s.readyFor(request.SessionID) || s.peer == nil || s.fenced.Load() == s.peer ||
		(!s.ended.IsZero() && time.Since(s.ended) > runnerwire.ResumeWindow) {
		return runnerwire.PeerConfig{}, false, nil
	}
	cfg, err := s.peer.ResumeConfig(ctx)
	if err == nil {
		var replay []runnerwire.Frame
		if replay, err = cfg.Replay.Since(request.LastSeq); err == nil && runnerwire.ReplaysStreamCall(replay) {
			// A fresh session sends no replay, so the runner never starts a stream call its caller gave up on.
			return runnerwire.PeerConfig{}, false, nil
		}
	}
	return cfg, err == nil, err
}

// fresh replaces the session identity before any durable call, so a refused
// inventory or PENDING read leaves nothing resumable.
func (h *Hub) fresh(ctx context.Context, s *hubSession, a Admission, id uuid.UUID) ([]runnerwire.PendingAction, error) {
	s.id = uuid.NewString()
	s.readyID.Store(nil)
	if err := a.BeginInventory(ctx, s.id); err != nil {
		return nil, err
	}
	h.claimHolder(ctx, id, s.id)
	pending, err := a.Pending(ctx)
	if err != nil {
		return nil, err
	}
	if s.connected && h.cfg.Disconnected != nil {
		if err := h.cfg.Disconnected(ctx, id); err != nil {
			return nil, err
		}
		s.connected = false
	}
	return pending, nil
}

// eventSessionKey carries, on the context of each Admission.Event call, the session the event came in on.
type eventSessionKey struct{}

// EventSession is the session id the Admission.Event call whose context is ctx came in on: the
// connection's own, fresh or resumed, the one BeginInventory recorded when that session began. "" when
// ctx is not such a call's.
func EventSession(ctx context.Context) string {
	id, _ := ctx.Value(eventSessionKey{}).(string)
	return id
}

// WithEventSession returns ctx carrying session as the session an Admission.Event call came in on (EventSession).
func WithEventSession(ctx context.Context, session string) context.Context {
	return context.WithValue(ctx, eventSessionKey{}, session)
}

// configureAdmission binds sessionID by value: a superseded peer's late page
// must reach the store under its own, already fenced, inventory, and each
// event carries it (EventSession).
func configureAdmission(ctx context.Context, cfg *runnerwire.PeerConfig, resumed bool, actions []runnerwire.PendingAction, a Admission, session *hubSession, sessionID string, peer func() *runnerwire.Peer) {
	eventCtx := WithEventSession(ctx, sessionID)
	state := resumed
	ready := resumed
	var inventory runnerwire.StateInventory
	pending := make(map[uuid.UUID]bool, len(actions))
	for _, action := range actions {
		pending[action.ID] = true
	}
	cfg.OnControlChecked = func(f runnerwire.Frame) error {
		switch f.Type {
		case runnerwire.TypeState:
			if state || ready || len(pending) != 0 {
				return fmt.Errorf("%w: unexpected STATE", runnerwire.ErrBadFrame)
			}
			var page runnerwire.StatePage
			if err := runnerwire.Unmarshal(f.Payload, &page); err != nil {
				return err
			}
			next, err := inventory.Next(page)
			if err != nil {
				return err
			}
			// Marked before the final page is judged, not after: a teardown queued while it is judged, past
			// the page's own look at the queue, then ends this session itself (Link.requireFresh).
			if next.Complete && a.Link != nil {
				a.Link.stateFinal(peer())
			}
			if err := a.StatePage(ctx, sessionID, page); err != nil {
				return err
			}
			inventory, state = next, next.Complete
		case runnerwire.TypeReady:
			if !state || ready || len(f.Payload) != 0 {
				return fmt.Errorf("%w: unexpected READY", runnerwire.ErrBadFrame)
			}
			if err := session.ready(a.Link, peer()); err != nil {
				return err
			}
			if a.Ready != nil {
				a.Ready()
			}
			ready = true
			session.readyID.Store(&sessionID)
		default:
			return fmt.Errorf("%w: unexpected %s", runnerwire.ErrBadFrame, f.Type)
		}
		return nil
	}
	cfg.OnEventChecked = func(ev runnerwire.Event) error {
		if !state {
			var result runnerwire.ActionResult
			if ev.Kind != runnerwire.EventActionResult || runnerwire.Unmarshal(ev.Data, &result) != nil || !pending[result.ID] {
				return fmt.Errorf("%w: expected pending action result before STATE", runnerwire.ErrBadFrame)
			}
			if err := a.Event(eventCtx, ev); err != nil {
				var refusal *runnerwire.EventRefusal
				if errors.As(err, &refusal) {
					delete(pending, result.ID) // answered: the org refused it for good and recorded that; the peer acknowledges
				}
				return err
			}
			delete(pending, result.ID)
			return nil
		}
		return a.Event(eventCtx, ev)
	}
}

func (h *Hub) ended(id uuid.UUID, s *hubSession, peer *runnerwire.Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.peer != peer {
		return
	}
	h.mu.Lock()
	current := !h.closed && h.sessions[id] == s
	h.mu.Unlock()
	if !current {
		return
	}
	endedAt, endedID := time.Now(), s.id
	s.ended = endedAt
	s.timer = time.AfterFunc(runnerwire.ResumeWindow, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.peer != peer || peer.Online() {
			return
		}
		h.mu.Lock()
		if h.sessions[id] == s {
			delete(h.sessions, id)
		}
		h.mu.Unlock()
		h.dropHolder(id, endedID)
		if s.connected && h.cfg.LinkLost != nil {
			h.cfg.LinkLost(h.ctx, id, endedID, time.Since(endedAt))
		}
		if s.connected && h.cfg.Disconnected != nil {
			_ = h.cfg.Disconnected(h.ctx, id)
			s.connected = false
		}
	})
}

// Close drops this replica's connections and timers at daemon shutdown. A session that reported
// Connected reports Disconnected here, each under a short bound, so the runner's disconnect is
// recorded by this replica before it exits rather than never.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	sessions := h.sessions
	h.sessions = map[uuid.UUID]*hubSession{}
	h.mu.Unlock()
	for id, s := range sessions {
		s.mu.Lock()
		if s.timer != nil {
			s.timer.Stop()
		}
		if s.link != nil {
			s.link.Close()
		}
		if s.connected && h.cfg.Disconnected != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), time.Second)
			_ = h.cfg.Disconnected(ctx, id)
			cancel()
			s.connected = false
		}
		s.mu.Unlock()
	}
}

// orgChoices fills the fields of AUTH_OK the organisation chooses for the claimed runner current. It returns the
// device CA hash AUTH_OK's DeviceCert was set from, empty for none, which the session keeps for the recheck.
func (h *Hub) orgChoices(ctx context.Context, ok *runnerwire.AuthOK, current types.Runner) (certHash string) {
	if h.cfg.ProxyImage != nil {
		ok.ProxyImage = h.cfg.ProxyImage(current)
	}
	if h.cfg.LocalAttach != nil {
		ok.LocalAttach = h.cfg.LocalAttach(current)
	}
	if h.cfg.LocalWindow != nil {
		ok.LocalWindow = h.cfg.LocalWindow(ctx, current)
	}
	p := perRunOf(current)
	ok.PerRunCPUMillis, ok.PerRunMemoryMiB = p.cpuMillis, p.memoryMiB
	if hash := h.deviceCertAnswer(ctx); hash != nil {
		certHash = *hash
		ok.DeviceCert = certHash != ""
	}
	// A build fact: this organisation stores every spool record version this build writes.
	ok.SpoolVersion = runnerspool.RecordVersion
	// Another: this organisation's agent_exit decoder knows AgentExit.Reason.
	ok.ExitReason = true
	return certHash
}

// DeviceCertHash is the hex SHA-256 of a device CA's PEM bytes, the empty string for no CA: the key the stored-row
// recheck compares, so replacing one CA with another ends a Mac's session as setting or clearing one does.
func DeviceCertHash(pem string) string {
	if pem == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(pem))
	return hex.EncodeToString(sum[:])
}

// deviceCertAnswer is DeviceCert's answer, nil when none is set or it could not be read: AUTH_OK then says no, and
// the recheck ends no session on it.
func (h *Hub) deviceCertAnswer(ctx context.Context) *string {
	if h.cfg.DeviceCert == nil {
		return nil
	}
	on, err := h.cfg.DeviceCert(ctx)
	if err != nil {
		return nil
	}
	return &on
}
