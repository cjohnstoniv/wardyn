// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Attach-session holder registry + audited take-over.
//
// The problem this exists to fix: attach is a SHARED tmux session. handleAttachWS
// (attach.go) opens a fresh Runner.Attach per client against the same persistent
// session, so opening the run page while a `wardyn attach` holds it from a CLI
// means two clients silently compete for one PTY — and neither can observe the
// other. The Redraw button in ui/src/app/components/attach-terminal.tsx exists
// only to clean up the tmux clamp that competition leaves behind.
//
// The honest version: name the holder, admit the second client READ-ONLY, hand
// it the PTY in place when the holder leaves, and make displacing them an
// audited act.
package api

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The two transports that can hold a run's PTY, as reported by GET
// /runs/{id}/attach/holder and the attach-mode control frame. "ssh" is not
// decoration: a CLI holder over the SSH gateway (sshgateway_channels.go) is
// invisible to the browser unless it registers here too, and a browser that
// confidently reports "nobody is attached" while somebody is typing is worse
// than one that reports nothing at all.
const (
	attachSourceWeb   = "web"
	attachSourceSSH   = "ssh"
	attachSourceLocal = "local" // the CLI on the run's own runner (attach_local.go)
)

// attachTakeoverReasonPrefix is the load-bearing half of the close reason a
// displaced client receives. The contract with the UI: a take-over closes the
// displaced WebSocket with code 1008 (websocket.StatusPolicyViolation) and a
// reason of exactly `taken over by <principal>`. The UI matches on that code
// (or this prefix) and must NOT take its bounded-reconnect path — a displaced
// client that reconnects lands straight back on top of the new holder, which is
// the two-clients-fighting state this whole file exists to end. Every OTHER
// close (1000 clean, 1006 abnormal, any network blip) keeps its existing
// reconnect behaviour untouched.
const attachTakeoverReasonPrefix = "taken over by "

// wsCloseReasonMax is RFC 6455 §5.5's hard cap on a close frame's reason: the
// whole control frame payload is 125 bytes, 2 of which are the status code. A
// longer reason is not truncated by the library — coder/websocket REFUSES to
// send the frame at all — so a long principal (an SSO sub, an email) would
// silently cost the displaced client the very reason it needs to distinguish a
// take-over from a network drop. attachTakeoverReason enforces it.
const wsCloseReasonMax = 123

// attachHolder is ONE client attached to a run's shared tmux PTY — the writer
// whose keystrokes reach the terminal, or a read-only observer queued behind
// it. The two are the same type because an observer becomes the writer in
// place, on the socket it already has, the moment the writer leaves: writable
// says which one it is right now, and "who has this terminal" is answered by
// the registry's writer slot, never by the object's type.
type attachHolder struct {
	// Immutable reference captured after the run entry check, for delayed audit rows.
	sandboxRef string
	principal  string
	actorType  types.ActorType
	since      time.Time
	source     string // attachSourceWeb | attachSourceSSH | attachSourceLocal
	// onInput, when set, is told before a writer's keystrokes reach the PTY:
	// a person typing is presence, and a paused run is thawed first
	// (run_pause.go). An observer's input is dropped, so it never counts.
	onInput func()
	// onDrop, when set, is told how many bytes of a writer's input canWrite refused
	// (dropInput); the web pump tells its client (attach_pump.go tellDropped).
	onDrop func(n int)
	// via is the portal a delegated attach ticket was minted through (#1142),
	// nil otherwise: a promotion is written long after the attach, on the
	// daemon's context, so the holder carries it to session.promote (#1234).
	via *types.DelegationVia
	// recheck is an issuer portal's socket's own authority check (attachPromotionCheck), nil for every other
	// holder: establishExec asks it before any opening the ticket's check does not cover. It returns when the
	// check started and whether it passed.
	recheck func(context.Context) (time.Time, bool)
	// gated is set by establishExec when this holder's openings are gated (openingGate): an issuer portal's
	// ticket or a check of its own. canDeliver reads it beside recheck, so a gated holder with no check of its
	// own, whose every later opening establishExec refuses, delivers through no exec either.
	gated atomic.Bool
	// support is the support grant this holder's ticket was minted under (uuid.Nil for everyone else). A
	// support holder never keeps the writer seat against the run's owner (evictSupportWriter), and waits
	// behind every non-support observer (nextObserver).
	support uuid.UUID

	// displace ends this holder's session with a reason the DISPLACED CLIENT can
	// read, and is deliberately a closure rather than the bare context.CancelFunc
	// the two transports share: how you deliver "you were taken over" is
	// transport-specific (a WebSocket close frame vs a line on the SSH channel's
	// stderr), and on the WebSocket lane the ORDER is load-bearing — cancelling
	// the pump context first makes coder/websocket tear the connection down
	// abruptly, and an abruptly-killed socket delivers no close frame at all, so
	// the client would see a bare drop and reconnect into the fight. It must not
	// block its caller (the take-over HTTP request); both implementations hand
	// the teardown to a goroutine.
	displace func(reason string)

	// mu guards the LIVE geometry only. cols/rows are updated from the resize
	// control frames the pumps already handle, because the handshake value goes
	// stale the first time the operator drags their window — and a confidently
	// reported stale geometry is worse than none. Everything above is immutable
	// after construction, so it needs no lock.
	mu   sync.Mutex
	cols uint16
	rows uint16

	// writable is THIS client's write authority, and it is also the OBSERVER
	// MARKER. It used to be "holder == nil": both pumps nulled their own holder
	// for an observer, so a promoted observer had no object left to flip and
	// the only way to get the keyboard was to reconnect. Moving the marker onto
	// the client makes promotion one atomic store under the registry lock, and
	// every write and resize — which already funnel through canWrite — changes
	// answer together.
	//
	// atomic, not mu: the pumps read it per chunk and must never contend with a
	// resize write.
	writable atomic.Bool
	// promotions counts this holder's promotions (promote). Read with writable, it names the promotion an
	// issuer portal's check covers (establishExec).
	promotions atomic.Uint64
	// writerGen is promotions+1 as it stood when establishExec installed a writer exec under it, 0 before any:
	// a holder with its own check (an issuer portal's) delivers input and resizes only while it matches
	// (canDeliver). A promotion counts first, so it is stale before the slot is handed over.
	writerGen atomic.Uint64

	// notify tells THIS client something about its mode, in two cases.
	// readOnly=false: it was promoted (read-only -> writable). The transport
	// re-attaches it as a writer first (establishExec), and only then tells the
	// client: a second attach-mode frame on the WebSocket, a stderr line on the
	// SSH channel. readOnly=true: the writer's geometry changed, and `holder` is
	// that writer, so the observer's browser can re-pin its grid (the SSH lane
	// has nothing to say). NEVER called with the registry lock held: a client
	// write can block for the full attachWriteTimeout, which would stall every
	// other attach on the daemon behind one unresponsive peer. The registry
	// hands the caller a closure to run on its own goroutine instead
	// (releaseAttach).
	notify func(readOnly bool, holder *attachHolder)

	// ping, when set, probes this holder's client for liveness (the WebSocket
	// lane's Ping; the SSH lane has none and is never probed). lastOutput is
	// when PTY output last reached the client, unix nanoseconds. Both feed the
	// stale-writer probe (attach_stale.go).
	ping       func(ctx context.Context) error
	lastOutput atomic.Int64

	// cast is this client's session recording once it is built (nil when the session is not
	// recorded). A size change of the shared PTY, the writer's own or one fanned out to an
	// observer, is recorded into it (recordResize).
	cast atomic.Pointer[sessionTee]

	// ready is this holder's attach state: attaching until its exec matches its
	// role, ready after (attach_exec.go). A promotion sends it back to attaching
	// while the observer's exec is replaced by a writer's.
	ready attachReady
	// mux is the session the pumps read and write: the holder's current exec.
	mux muxSession
	// openMu serialises establishExec; the four fields below are its state.
	openMu     sync.Mutex
	execOpened bool
	execWriter bool   // the current exec was opened without ignore-size
	execGen    uint64 // the promotions the current exec's authority covers
	execCancel context.CancelFunc

	// evicted flips the instant a take-over removes this holder from the
	// registry, and it is what actually REVOKES write authority.
	//
	// The bug this fixes: the pumps gate writes on the *attachHolder pointer
	// they captured at attach time. Removing the entry from the registry map
	// does not touch that pointer, and displace() deliberately closes the
	// socket rather than cancelling the pump context (a cancelled ctx sends no
	// close frame, so the client would see a bare drop and reconnect into the
	// fight). But coder/websocket's Close does a full handshake — writeClose
	// then waitCloseHandshake, each with its own multi-second budget, the
	// second of which blocks on the read mutex the displaced pump is holding.
	// So between "take-over returned 200" and "the displaced socket finally
	// dies" there was a window, bounded only by those timeouts against an
	// unresponsive peer, in which the OLD client still wrote into the same tmux
	// session as the new one. Two writers is the exact state this file exists
	// to end, and the gate was asking the client's socket to cooperate.
	//
	// The SSH lane never had the window: its displace() calls cancel() and the
	// pump returns immediately. That asymmetry was the tell.
	//
	// atomic, not mu: the pumps read it on every frame and must never contend
	// with a resize write.
	evicted atomic.Bool
	// evictClose is the close the eviction means to send this socket (code and reason), recorded with it and before
	// evicted reads true, for the pump's backstop (attachEvictionBackstop) to send if the closer has not by then.
	evictClose  atomic.Pointer[attachClose]
	unconfirmed atomic.Bool // set while the socket's access has no confirmed check (the session budget's window): input is dropped and told (onDrop)

	// id and lease are this client's claim on the run's cross-replica writer lease
	// (attach_lease.go). Both are zero for a store that keeps no leases, and the lease is
	// part of canWrite.
	id    uuid.UUID
	lease *attachLease
	// waitRemote: this observer is queued behind a lease another replica's holder had, so a
	// free lease goes to it (firstWaiting).
	waitRemote atomic.Bool
	// demoted, when set, is signalled (never blocking) when this writer is put back among the
	// observers, so a local session pushes the change to its runner at once (attach_local.go).
	demoted chan struct{}
}

// canWrite reports whether this holder may still drive the PTY: it must hold
// the write slot (writable — an observer never did, a promoted observer does)
// and must not have been displaced (evicted AT EVICTION, not whenever its
// socket happens to finish dying), and while the session budget's window is open (unconfirmed: no check of the
// socket's access has answered). A nil holder is nobody and never writes.
func (h *attachHolder) canWrite() bool {
	return h != nil && h.writable.Load() && !h.evicted.Load() && !h.unconfirmed.Load() && h.lease.live()
}

// canDeliver reports whether input and resizes may reach the sandbox through this holder now: canWrite, and for
// a holder with its own check (an issuer portal's), or whose openings are gated (gated), a writer exec installed
// for its current promotion (writerGen). canWrite alone admits input to the queue, so keystrokes typed during a
// promotion wait for that writer; they never reach the observer's exec, nor an exec whose check a newer
// promotion has not repeated.
func (h *attachHolder) canDeliver() bool {
	return h.canWrite() && ((h.recheck == nil && !h.gated.Load()) || h.writerGen.Load() == h.promotions.Load()+1)
}

// attachWriteChunk bounds ONE Session.Write issued on a client's behalf, and so
// is the granularity at which write authority is re-tested.
//
// The bug this bounds: canWrite was read once per FRAME and the whole frame was
// then handed to the sandbox. A web frame is one message up to attachReadLimit
// (1 MiB — a paste, deliberately raised for exactly that), and the runner's
// Write blocks under PTY back-pressure, so the window was "however long tmux
// takes to drain the paste", not nanoseconds. A take-over decided and AUDITED
// inside that window still had the displaced human's paste landing in the same
// tmux session the new holder was told they own. 4 KiB is a pipe buffer's worth:
// small enough that the residual after an eviction is one chunk, large enough
// that a paste is not syscall-bound.
const attachWriteChunk = 4 * 1024

// writeGated writes p into sess in attachWriteChunk pieces, re-testing write
// authority before EACH piece, and stops the instant this holder is evicted. It
// is the ONE client->PTY write path both pumps use (attachPump and
// sshShellPump), so the two transports sharing this registry cannot drift on the
// gate the way their resize gates did.
//
// A nil holder is a read-only observer: nothing is written at all.
//
// Ceiling: the chunk already handed to the sandbox cannot be recalled — a
// take-over landing mid-chunk still delivers that chunk. Bounding the residual
// to attachWriteChunk is the honest guarantee; making it exactly zero means
// tearing the runner exec down at eviction (docker's hijacked write aborts on
// Close), which also kills the displaced client's OUTPUT mid-frame.
// ponytail: chunk loop, no queue and no writer goroutine — the upgrade path is
// that exec teardown, if one chunk is ever one too many.
func (h *attachHolder) writeGated(sess runner.Session, p []byte) error {
	if h == nil {
		return nil
	}
	if h.onInput != nil && len(p) > 0 && h.canDeliver() {
		h.onInput()
	}
	for len(p) > 0 {
		if !h.canDeliver() {
			h.dropInput(len(p))
			return nil // evicted, an observer, fenced or mid-promotion: drop the rest, server-side
		}
		n := min(len(p), attachWriteChunk)
		if _, err := sess.Write(p[:n]); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// dropInput reports n bytes of input canWrite refused. A holder that is the writer here and not
// evicted was told it drives, so its client is told the input did not land (onDrop): a lease fence
// check that errors or finds the row lapsed (attachLease.live) refuses input and moves neither.
// An observer's or a displaced client's input is dropped unannounced, as its client already knows.
func (h *attachHolder) dropInput(n int) {
	if h.onDrop != nil && n > 0 && h.writable.Load() && !h.evicted.Load() {
		h.onDrop(n)
	}
}

// promote hands this observer the write slot. The caller holds the registry
// lock. The holder goes back to attaching, because its exec is still the
// observer's: input stays held until the transport has replaced it. The count
// goes first, so whoever reads the slot as this promotion's reads its count too.
func (h *attachHolder) promote() {
	h.promotions.Add(1)
	h.writable.Store(true)
	h.ready.setAttaching()
}

func (h *attachHolder) setSize(cols, rows uint16) {
	h.mu.Lock()
	h.cols, h.rows = cols, rows
	h.mu.Unlock()
}

// size is the client's own last-known geometry, recorded for observers too: a
// promoted observer opens its writer exec at it, because its own resizes never
// reached the shared tmux window while it was watching.
func (h *attachHolder) size() (cols, rows uint16) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cols, h.rows
}

// attachHolderView is the wire shape for BOTH GET /runs/{id}/attach/holder and
// the holder half of the attach-mode control frame — one Go type, one TS type
// for the UI lane. A nil receiver is the "nobody holds it" answer, so the read
// path never has to branch.
type attachHolderView struct {
	Held      bool       `json:"held"`
	Principal string     `json:"principal,omitempty"`
	Since     *time.Time `json:"since,omitempty"`
	Cols      uint16     `json:"cols,omitempty"`
	Rows      uint16     `json:"rows,omitempty"`
	Source    string     `json:"source,omitempty"` // "web" | "ssh" | "local"
}

func (h *attachHolder) view() attachHolderView {
	if h == nil {
		return attachHolderView{Held: false}
	}
	h.mu.Lock()
	cols, rows := h.cols, h.rows
	h.mu.Unlock()
	since := h.since
	return attachHolderView{
		Held:      true,
		Principal: h.principal,
		Since:     &since,
		Cols:      cols,
		Rows:      rows,
		Source:    h.source,
	}
}

// attachModeMsg is the server->client control frame that carries the mode on the attach
// WebSocket, sent as a TEXT frame the instant the socket opens — the mirror of
// the client->server resize frame, using the same split the protocol already
// has (binary = raw PTY bytes, text = control JSON). The client MUST learn it
// is read-only from the server; asking the client to refrain from sending is
// not a control, it is a request to the one component we do not control.
//
// The contract the UI implements against:
//
//	{"type":"attach-mode","read_only":true,
//	 "holder":{"held":true,"principal":"alice@example.com",
//	           "since":"2026-08-16T12:00:00Z","cols":120,"rows":40,"source":"web"}}
//
// It is sent on EVERY connect, read_only=false included (with holder naming the
// caller itself), so the UI never has to infer its mode from silence. holder is
// omitted only in the impossible-in-practice case of a holder that vanished
// between registration and this write. Existing clients are unaffected: the
// current terminal already ignores non-binary frames (attach-terminal.tsx's
// onmessage checks `ev.data instanceof ArrayBuffer`).
type attachModeMsg struct {
	Type     string            `json:"type"` // always "attach-mode"
	ReadOnly bool              `json:"read_only"`
	Holder   *attachHolderView `json:"holder,omitempty"`
	// Transport is "local" on every frame of a transport=local socket (attach_local.go), absent on
	// the relay, so a CLI that asked for local and reads no "local" here runs the socket as a relay.
	Transport string `json:"transport,omitempty"`
}

// attachInputDroppedMsg is the server->client control frame that tells a client which believes it
// drives that input it sent did not reach the shell (attachHolder.dropInput): Bytes is how much since
// the last such frame. A client that does not know the type ignores it, as it ignores any text frame
// but attach-mode.
//
//	{"type":"input-dropped","bytes":12}
type attachInputDroppedMsg struct {
	Type  string `json:"type"` // always "input-dropped"
	Bytes int64  `json:"bytes"`
}

// writeAttachMode sends the attach-mode frame. Called from the handler
// goroutine BEFORE the pump starts, so it never races the pump's own writer.
func writeAttachMode(ctx context.Context, c *websocket.Conn, readOnly bool, holder *attachHolder) error {
	return writeAttachModeAs(ctx, c, readOnly, holder, "")
}

// writeAttachModeAs is writeAttachMode naming the socket's transport ("" for the relay).
func writeAttachModeAs(ctx context.Context, c *websocket.Conn, readOnly bool, holder *attachHolder, transport string) error {
	msg := attachModeMsg{Type: "attach-mode", ReadOnly: readOnly, Transport: transport}
	if holder != nil {
		v := holder.view()
		msg.Holder = &v
	}
	wctx, cancel := context.WithTimeout(ctx, attachWriteTimeout)
	defer cancel()
	return c.Write(wctx, websocket.MessageText, mustJSON(msg))
}

// attachHolderRegistry is the per-daemon map of run id -> attach state: the
// current PTY writer and the observers queued behind it.
//
// The registry is IN-PROCESS: it holds this replica's clients, the queue of its
// observers and who among them may write. Which replica's client may write is the
// run's attach lease (attach_lease.go), a Postgres row every replica agrees on;
// canWrite asks it. A client that is the writer here is the writer everywhere, and
// GET /runs/{id}/attach/holder names a holder on another replica from the lease.
type attachHolderRegistry struct {
	mu       sync.Mutex
	attaches map[uuid.UUID]*runAttach
	// slots counts each run's live attach sessions, writers and observers, until their
	// recordings are finalized (reserveAttachSlot, attach_slots.go).
	slots map[uuid.UUID]int
	// principalSlots counts the same sessions per principal, on runs more than one principal can attach to.
	principalSlots map[attachPrincipalKey]int
}

// runAttach is one run's attach state: the single writer, and the observers
// queued behind it in arrival order. The queue is what makes in-place promotion
// possible at all — while the registry knew only the writer, a writer leaving
// meant "nobody is attached" even with three clients watching, and every one of
// them had to reconnect to get the keyboard.
type runAttach struct {
	writer    *attachHolder
	observers []*attachHolder // oldest first; observers[0] is promoted first
}

// The registry lives on Server (server.go's attachHolders field), beside
// sshSessions and lastTouch — the same per-process, per-run bookkeeping shape
// this package already uses twice. A package-level sync.Map
// keyed by *Server would keep the mechanism in one file but leak one
// entry per Server for the process's lifetime (a test binary builds many and
// the map has no eviction), and would put a global where the house pattern is a
// struct field.
func (s *Server) attachRegistry() *attachHolderRegistry { return &s.attachHolders }

// registerAttachHolder claims runID's PTY for h, or queues h behind the client
// that already holds it.
//
// readOnly=true means h is an OBSERVER: it streams output, its input and its
// resizes are dropped server-side (see attachPump / sshShellPump), and it is
// now IN LINE for the write slot — h.writable flips on this same object the
// moment the writer leaves, with no reconnect and no new socket.
//
// release MUST be deferred by the caller, not called inline next to its
// session.detach audit: a panicking pump would otherwise strand a phantom
// holder that every later attach reads as "held" forever, and only a restart
// would clear it. release is idempotent and identity-checked — a holder that
// was already displaced by a take-over (and replaced by a fresh attach) never
// evicts its successor, and an observer's release only leaves the queue.
//
// release RETURNS the promotion it caused, or nil. Run it on your own
// goroutine (releaseAttach does both in one call): it audits the promotion and
// writes to the PROMOTED client's socket, and that write can block for the full
// attachWriteTimeout — under the registry lock it would stall every other
// attach on the daemon behind one unresponsive peer.
func (s *Server) registerAttachHolder(runID uuid.UUID, h *attachHolder) (readOnly bool, release func() (announce func())) {
	s.bindAttachLease(runID, h)
	reg := s.attachRegistry()
	reg.mu.Lock()
	// Lazily built so the zero Server is ready to use (every other per-run map
	// on Server does the same). Reads elsewhere in this file need no such
	// guard — a nil map reads as empty.
	if reg.attaches == nil {
		reg.attaches = map[uuid.UUID]*runAttach{}
	}
	ra := reg.attaches[runID]
	if ra == nil {
		ra = &runAttach{}
		reg.attaches[runID] = ra
	}
	// A support holder takes a free seat only when no non-support client waits for it.
	var supportWriter *attachHolder
	if ra.writer == nil && (h.support == uuid.Nil || !hasOwnObserver(ra)) {
		ra.writer = h
		h.writable.Store(true)
	} else {
		ra.observers = append(ra.observers, h)
		readOnly = true
		if h.support == uuid.Nil && ra.writer != nil && ra.writer.support != uuid.Nil {
			supportWriter = ra.writer
		}
	}
	reg.mu.Unlock()
	// The slot here is the writer's only with the lease: another replica's holder may have it.
	if h.lease != nil && !readOnly && !s.acquireAttachLease(runID, h, uuid.Nil) {
		s.demoteWriter(runID, h)
		readOnly = true
	}
	if supportWriter != nil {
		// The owner always wins the seat (support_terminal.go): the helper's session is displaced, h promoted.
		s.evictSupportWriter(runID, h, supportWriter)
		readOnly = !h.writable.Load()
	}

	return readOnly, func() (announce func()) {
		reg.mu.Lock()
		ra := reg.attaches[runID]
		if ra == nil {
			reg.mu.Unlock()
			return nil // already released (release is deferred AND called)
		}
		var promoted *attachHolder
		wasWriter := ra.writer == h
		if wasWriter {
			ra.writer = nil
			// FIFO: the oldest observer still on its socket takes the slot.
			// A promoted observer whose socket is ALREADY dead holds it until
			// the pump's ping probe notices — up to about twice
			// attachPingInterval. Named, not fixed: the registry cannot tell a
			// silent peer from an idle one, and the probe already exists.
			if i := nextObserver(ra); i >= 0 {
				promoted = ra.observers[i]
				ra.observers = slices.Delete(ra.observers, i, i+1)
				ra.writer = promoted
				promoted.promote()
			}
		} else {
			ra.observers = slices.DeleteFunc(ra.observers, func(o *attachHolder) bool { return o == h })
		}
		if ra.writer == nil && len(ra.observers) == 0 {
			delete(reg.attaches, runID)
		}
		reg.mu.Unlock()
		if wasWriter && h.lease != nil && !s.handoffAttachLease(runID, h, promoted, "") {
			promoted = nil
		}
		return s.announceAttachPromotion(runID, promoted, h.principal)
	}
}

// releaseAttach frees a client's slot and delivers the promotion it caused on
// its own goroutine. One shape, used by both transports, so the two cannot
// drift on it. The goroutine is not optional: the promotion writes to ANOTHER
// client's socket, and a departing session must not wait out a stranger's
// unresponsive peer before recording its own detach.
func releaseAttach(release func() (announce func())) {
	if announce := release(); announce != nil {
		go announce()
	}
}

// announceAttachPromotion is the deferred half of a promotion — the audit row
// and the promoted client's own notice — built under the registry lock and run
// after it is dropped. nil when nothing was promoted, which is the common case.
//
// Audited (session.promote) because write authority over a live sandbox moved
// without anyone asking for it, which is the same reason session.takeover is.
// It grants no NEW capability — every observer passed the same entry rule
// (mayEnterRun) when it connected, and a take-over promotes only the taker's own
// socket — but "who could type into this terminal, and from when" has to be
// answerable from the log alone.
func (s *Server) announceAttachPromotion(runID uuid.UUID, promoted *attachHolder, previous string) func() {
	if promoted == nil {
		return nil
	}
	return func() {
		// Daemon-lifetime ctx, never the departing session's: the promotion
		// outlives the release that caused it, and the one row recording that
		// write authority moved must not be dropped with a cancelled context —
		// the same fix the detach and take-over audits carry.
		ctx := s.cfg.BaseCtx
		if ctx == nil {
			ctx = context.Background()
		}
		if promoted.via != nil {
			ctx = audit.WithDelegation(ctx, *promoted.via)
		}
		s.recordStreamAudit(ctx, promoted.sandboxRef, s.auditEvent(&runID, promoted.actorType, promoted.principal, "session.promote",
			runID.String(), "success", mustJSON(promoted.supportFields(map[string]any{
				"principal":       promoted.principal,
				"source":          promoted.source,
				"previous_holder": previous,
			}))))
		if promoted.notify != nil {
			promoted.notify(false, promoted)
		}
	}
}

// attachHolderFor returns runID's WRITER, or nil when nobody holds it — never
// a queued observer. It feeds GET /runs/{id}/attach/holder and the attach-mode
// frame's holder field, and both answer one question: whose keystrokes reach
// this terminal.
func (s *Server) attachHolderFor(runID uuid.UUID) *attachHolder {
	reg := s.attachRegistry()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if ra := reg.attaches[runID]; ra != nil {
		return ra.writer
	}
	return nil
}

// evictAttachHolderFor removes and returns runID's writer for a take-over by
// `taker`, together with the promotion that take-over caused — in one atomic
// step, so two concurrent take-overs displace exactly one session between them
// (the loser gets nil and reports "nobody is attached") instead of both
// auditing a take-over of the same human.
//
// Only the TAKER'S OWN observer socket is promoted. Promoting the oldest
// bystander instead would hand the terminal — and the audited consequences of
// an act that names the taker — to somebody who never asked for it. A taker
// with no observer socket leaves the slot FREE and reconnects into it, exactly
// as before; queued bystanders stay observers.
func (s *Server) evictAttachHolderFor(runID uuid.UUID, taker string) (prev *attachHolder, announce func()) {
	return s.evictAttachWriter(runID, taker, nil)
}

// evictAttachWriter is evictAttachHolderFor, optionally pinned to one writer:
// when want is non-nil and is no longer runID's writer, nothing is evicted. The
// stale-writer probe needs that, because the writer it judged dead may have left
// and been replaced during the probe, and the replacement must not be displaced
// for it.
func (s *Server) evictAttachWriter(runID uuid.UUID, taker string, want *attachHolder) (prev *attachHolder, announce func()) {
	return s.evictAttachWriterAs(runID, taker, want, nil)
}

// evictAttachWriterAs is evictAttachWriter with the close frame the displaced client reads given by the
// caller. It is published under the registry lock, before evicted is set, so a backstop that fires while
// this call is still handing the lease off sends it rather than a generic one. A nil frame keeps the
// default: the take-over reason when there is a taker, none otherwise.
func (s *Server) evictAttachWriterAs(runID uuid.UUID, taker string, want *attachHolder, frame *attachClose) (prev *attachHolder, announce func()) {
	reg := s.attachRegistry()
	reg.mu.Lock()
	ra := reg.attaches[runID]
	if ra == nil || ra.writer == nil || (want != nil && ra.writer != want) {
		reg.mu.Unlock()
		return nil, nil
	}
	prev, ra.writer = ra.writer, nil
	// Revoke write authority HERE, under the same lock that removes the entry,
	// so it takes effect the moment the take-over is decided rather than
	// whenever the displaced socket finishes closing. See the evicted field's
	// doc for the window this closes.
	switch {
	case frame != nil:
		prev.evictClose.Store(frame)
	case taker != "":
		prev.noteEvictClose(websocket.StatusPolicyViolation, attachTakeoverReason(taker))
	}
	prev.evicted.Store(true)

	var promoted *attachHolder
	if taker != "" {
		for i, o := range ra.observers {
			if o.principal != taker {
				continue
			}
			promoted = o
			ra.observers = slices.Delete(ra.observers, i, i+1)
			ra.writer = promoted
			promoted.promote()
			break
		}
	}
	if ra.writer == nil && len(ra.observers) == 0 {
		delete(reg.attaches, runID)
	}
	reg.mu.Unlock()
	if prev.lease != nil && !s.handoffAttachLease(runID, prev, promoted, taker) {
		promoted = nil
	}
	return prev, s.announceAttachPromotion(runID, promoted, prev.principal)
}

// evictAttachHolder evicts runID's writer and promotes NOBODY. The take-over
// path names the taking principal (evictAttachHolderFor) so it can promote that
// principal's own observer; this is the plain eviction the probes drive
// directly, where there is no taker to attribute a promotion to.
func (s *Server) evictAttachHolder(runID uuid.UUID) *attachHolder {
	prev, _ := s.evictAttachHolderFor(runID, "")
	return prev
}

// attachTakeoverReason builds the close reason the displaced client reads,
// trimmed on a RUNE boundary to RFC 6455's 123-byte cap (see wsCloseReasonMax):
// a mid-rune cut would make the reason invalid UTF-8, which a strict client is
// entitled to reject outright.
func attachTakeoverReason(principal string) string {
	reason := attachTakeoverReasonPrefix + principal
	for len(reason) > wsCloseReasonMax {
		_, size := utf8.DecodeLastRuneInString(reason)
		reason = reason[:len(reason)-size]
	}
	return reason
}

// handleAttachHolder serves GET /api/v1/runs/{id}/attach/holder — "who has this
// run's terminal right now":
//
//	{"held":false}
//	{"held":true,"principal":"alice@example.com","since":"2026-08-16T12:00:00Z",
//	 "cols":120,"rows":40,"source":"web"}
//
// OWNER-OR-ADMIN (getRunForInspectOrStop): a foreign run gets the byte-identical 404 a
// missing run would, so this cannot be used as an existence oracle — or, worse,
// as an "is anyone watching?" oracle over somebody else's run.
func (s *Server) handleAttachHolder(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	if _, ok := s.getRunForInspectOrStop(w, r, id); !ok {
		return
	}
	view := s.attachHolderFor(id).view()
	if !view.Held {
		// Nobody holds it through this replica: another replica's lease may.
		if remote := s.remoteAttachHolderView(r.Context(), id); remote != nil {
			view = *remote
		}
	}
	writeJSON(w, http.StatusOK, view)
}

// recordTakeover writes the session.takeover row for prev's displacement.
// reason is empty for a person's explicit take-over and names the cause
// otherwise (the stale-writer probe's "stale_writer"). Callers write it after
// the eviction decided and before displace(), so the row is never lost to the
// teardown it describes.
func (s *Server) recordTakeover(ctx context.Context, runID uuid.UUID, sandboxRef string, actorType types.ActorType, principal string, prev *attachHolder, reason string) {
	data := map[string]any{
		"previous_holder": prev.principal,
		"previous_source": prev.source,
		"held_since":      prev.since,
	}
	if reason != "" {
		data["reason"] = reason
	}
	s.recordStreamAudit(ctx, sandboxRef, s.auditEvent(&runID, actorType, principal, "session.takeover",
		runID.String(), "success", mustJSON(data)))
}

// handleAttachTakeover serves POST /api/v1/runs/{id}/attach/takeover — taking a
// live terminal away from another human, which is why it is audited rather than
// silent:
//
//	200 {"taken_over":true,"previous_holder":"alice@example.com","previous_source":"web","promoted":false}
//	409 nobody is attached (taking over nothing is a client bug worth surfacing)
//
// The owner only (a super admin on a run with no personal owner), unlike the read above.
//
// The take-over promotes the caller's OWN read-only socket if it has one (in
// place, no reconnect — see evictAttachHolderFor), and otherwise frees the slot
// for the caller to attach into. It never promotes a bystander. Between an
// unpromoted eviction and the caller's attach the registry reports held:false,
// which is true: nobody holds it.
func (s *Server) handleAttachTakeover(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	// The owner only (getRunForEntry), NOT ownsRunOrAdmin: this is the one
	// /runs/{id} route that writes into a live sandbox instead of inspecting or
	// stopping it, so the security tier — refused a ticket, refused the cookie
	// attach lane, stamped `member` on its SSH keys — is refused here too,
	// through the same byte-identical 404. A super admin who is not the owner
	// gets the 403 naming why (#1476), unless the run has no personal owner.
	run, ok := s.getRunForEntry(w, r, id)
	if !ok || s.refuseBackgroundOnly(w, r, run, "terminal") {
		return
	}

	actorType, principal := actorFromRequest(r)

	prev, promote := s.evictAttachHolderFor(id, principal)
	if prev == nil {
		prev, promote = s.evictRemoteAttachHolder(id, principal)
	}
	if prev == nil {
		writeErrorReason(w, http.StatusConflict, reasonAttachTakeoverNoHolder, "nobody is attached to this run; nothing to take over")
		return
	}
	// Audit first, displace second. The displaced session's own teardown is what
	// makes the reverse order unsafe: see the FINDING on attach.go's
	// session.detach audit, where recording on a context the teardown cancels
	// dropped the event outright. Displacing first means the take-over audit
	// races the very teardown it describes — and the one event that says a human
	// took another human's terminal is exactly the one that must not be lost. An
	// audit written for a displacement that then somehow fails is the safe
	// failure of the two. Daemon-lifetime ctx, NOT r.Context(): the eviction
	// below is irreversible the moment it runs, and a client that aborts the
	// POST mid-flight must not cancel the one write that records who took the
	// terminal — the same fix the four detach/exec/sftp/forward audits carry.
	auditCtx := s.cfg.BaseCtx
	if auditCtx == nil {
		auditCtx = context.Background()
	}
	s.recordTakeover(auditCtx, id, run.SandboxRef, actorType, principal, prev, "")

	prev.displace(attachTakeoverReason(principal))
	promoted := promote != nil
	if promote != nil {
		// Off this goroutine and after the displacement: the notice goes to the
		// taker's OTHER socket, whose write can block for attachWriteTimeout,
		// and this HTTP response must not wait on it.
		go promote()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"taken_over":      true,
		"previous_holder": prev.principal,
		"previous_source": prev.source,
		// promoted: the taker already had an observer socket on this run and
		// its first one was flipped to writer IN PLACE (announceAttachPromotion's
		// notify sends that socket a fresh attach-mode frame). A caller whose
		// socket is still open must NOT reconnect on this answer — see
		// doTakeover in attach-terminal.tsx.
		"promoted": promoted,
	})
}

// attachClose is a WebSocket close frame: its code and reason.
type attachClose struct {
	code   websocket.StatusCode
	reason string
}

// noteEvictClose records the close frame h's eviction means to send, replacing an earlier one.
func (h *attachHolder) noteEvictClose(code websocket.StatusCode, reason string) {
	h.evictClose.Store(&attachClose{code: code, reason: reason})
}
