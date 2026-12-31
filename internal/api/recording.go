// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordingAuthorizer is the owner-or-admin authorization callback wired into recording.Handler (server.go's Mount call): a
// run's recording is exactly as sensitive as its live PTY attach (it may show whatever the agent's injected credentials left on
// screen), so it gets the SAME ownership gate as getRunForInspectOrStop: an admin, or the run's own creator, may read it.
// runIDPrefix is the cast key's run-id portion (Handler has already enforced it equals the outer mount {id}); a prefix that
// doesn't parse as a run id, or names no real run, is denied (fails closed) rather than erroring: recording.Handler turns a
// false return that wrote nothing into the SAME 404 "recording not found" a truly-missing cast gets. The one answer written
// here is the data_out refusal to a reader who passed the ownership gate (403, or 503 for a rule that cannot be read): it names
// the run's own rule to its own reader, so it leaks nothing.
// auditRecordingRead is an operator's replay of a recording of a run someone else created, or of a run whose
// row is gone (run_deleted).
const auditRecordingRead = "recording.read"

// errRecordingReceipt is a replay receipt that neither the audit store nor the audit spool accepted;
// errRecordingNoAudit one that has nowhere to go, on a server with no audit recorder configured.
var (
	errRecordingReceipt = errors.New("the replay's audit row was neither written nor spooled")
	errRecordingNoAudit = errors.New("no audit recorder is configured for the replay's audit row")
)

func (s *Server) recordingAuthorizer(w http.ResponseWriter, r *http.Request, runIDPrefix string) (bool, func() error) {
	id, err := uuid.Parse(runIDPrefix)
	if err != nil {
		return false, nil
	}
	// An operator reads every recording (recordingReader). Replaying another person's session is
	// audited, as attaching to it live is; an owner's own replay is not. The row is the receipt
	// recording.Handler calls once the recording has opened, before any of it is sent, so a replay
	// that finds no recording writes none. A recording whose run row is gone (the run history
	// retention sweep deleted it; the recording stays) has no owner to compare, so its replay is
	// always audited, marked run_deleted. A run whose owner cannot be read for any other reason is
	// audited as another person's, marked owner_unknown: a failed read never serves a replay
	// without its receipt.
	if s.isOperator(r.Context()) {
		run, err := s.cfg.Store.GetRun(r.Context(), id)
		if err == nil && run.CreatedBy == principalFromRequest(r) {
			return true, nil
		}
		var data []byte
		switch {
		case errors.Is(err, store.ErrNotFound):
			data = mustJSON(map[string]bool{"run_deleted": true})
		case err != nil:
			data = mustJSON(map[string]bool{"owner_unknown": true})
		}
		actorType, actor := actorFromRequest(r)
		key := chi.URLParam(r, "runID")
		return true, func() error {
			// The receipt must be durable (written, or held by the spool) before any of the recording is sent. With no
			// recorder there is no receipt at all, though recordAuditDurably counts that as accepted for its other callers.
			if s.cfg.Audit == nil {
				return errRecordingNoAudit
			}
			if !s.recordAuditDurably(r.Context(), s.auditEvent(&id, actorType, actor, auditRecordingRead, key, "success", data)) {
				return errRecordingReceipt
			}
			return nil
		}
	}
	run, err := s.cfg.Store.GetRun(r.Context(), id)
	if err != nil {
		return false, nil
	}
	if s.recordingReader(r, run) {
		// data_out review or blocked keeps a recording from its owner, and says so; a rule that cannot be read
		// answers 503. refuseDataOutReader writes the answer, so the handler does not add its 404.
		return !s.refuseDataOutReader(w, r, run, "recording", dataOutRecordingMsg, false), nil
	}
	// Audited only once the run is confirmed to genuinely exist — a
	// malformed prefix or an unknown run (both branches above) stays silent;
	// only a POSITIVELY identified foreign run reaches this audit. The 404
	// recording.Handler writes on a false return is unaffected either way.
	s.recordRefusal(r.Context(), r, authz.Deny(authz.ReasonNotOwner, id.String(), "").OnRun(id))
	return false, nil
}

// recordingReader is the one rule for who may read a run's recording, and
// anything quoted from it (projectModelAccessQuote): the run's owner or an
// operator. DELIBERATELY isOperator (three-tier doctrine, internal/auth/oidc's
// RoleSecurityAdmin): a recording is a PRIVACY surface — a replay of
// someone's terminal with their agent's injected credentials on screen.
// Governing policy does not include watching people work, and this is the
// one place ownsRunOrAdmin's incident-response widening must NOT reach.
func (s *Server) recordingReader(r *http.Request, run types.AgentRun) bool {
	return s.isOperator(r.Context()) || run.CreatedBy == principalFromRequest(r)
}

// maxRecordingUploadBytes caps a single recording PUT. An authenticated
// in-sandbox agent could otherwise stream an
// unbounded cast and fill the control plane's disk. 64 MiB comfortably holds a
// long PTY session's asciicast while bounding a single hostile upload. Bytes
// beyond the cap cause http.MaxBytesReader to error, which we surface as 413.
const maxRecordingUploadBytes = 64 << 20 // 64 MiB

// recordingUploadReadWindow bounds how long an upload's body may take to
// arrive once the store starts reading it (the Postgres store first admits the
// save; the file store reads at once), so a slow or stalled client holds a save
// slot for at most this long. It stays below the proxy's 130 s
// control-plane call timeout: an upload admitted within the store's 65 s
// admission wait still answers in 65 + 60 = 125 s, before its proxy gives up.
// 60 s carries a 32 MiB part (where wardyn-rec cuts one) at about 4.5 Mbit/s
// and a 64 MiB upload at about 9 Mbit/s. A body still arriving then fails as
// any read error does: nothing is stored. A var so tests can shorten it.
var recordingUploadReadWindow = 60 * time.Second

// readWindow arms the connection's read deadline at the body's first Read. A
// store that queues saves reads only once it has admitted one, so queue time is
// not charged. A save that ends before its first Read arms it as it ends (storeUpload).
type readWindow struct {
	io.ReadCloser
	rc    *http.ResponseController
	armed bool
}

// arm sets the read deadline once; later calls keep the first deadline.
func (b *readWindow) arm() error {
	if b.armed {
		return nil
	}
	b.armed = true
	return b.rc.SetReadDeadline(time.Now().Add(recordingUploadReadWindow))
}

func (b *readWindow) Read(p []byte) (int, error) {
	if err := b.arm(); err != nil {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

// storeUpload masks and stores one upload body as part of runID's cast, with guard (nil: none) asked as it commits, and
// fills rep with what the save replaced. A connection that cannot take a read deadline is refused, never read without one.
func (s *Server) storeUpload(w http.ResponseWriter, r *http.Request, run types.AgentRun, runID uuid.UUID, part int, guard *uploadSeal, rep *recording.SaveReport) error {
	ownsBodyWindow(r)
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("recording upload: connection takes no read deadline: %w", err)
	}

	// Cap the upload before masking; the reader preserves MaxBytesError so an
	// over-cap upload remains a 413 rather than a successful truncated cast. That holds for a cast. A plain
	// log is cut at the masked limit with the server's marker and answered 2xx, and when masking lengthens it
	// so the masked output reaches the limit before the raw stream passes the upload cap, the raw overrun is
	// never read and the cut log is stored all the same.
	window := &readWindow{ReadCloser: r.Body, rc: rc}
	limited := http.MaxBytesReader(w, window, maxRecordingUploadBytes)

	// PRIMARY masking point: read the upload body through a MaskingWriter so
	// verbatim secret values are replaced with "<secret-hidden>" before the bytes
	// reach the RecordingStore. A nil MaskRegistry is a safe no-op (pass-through).
	//
	// Honest residual: only verbatim byte-identical occurrences are masked.
	// base64-encoded, hex-encoded, or model-narrated representations of secrets
	// are NOT caught. This is intentional — masking catches the most likely
	// accidental leakage vector (token printed to stdout/asciicast).
	//
	// Read only on the store's demand: an early storage failure must not leave
	// an independent goroutine blocked reading the request body.
	body := buildGuardedMaskingBody(limited, s.cfg.MaskRegistry, runID, s.maskGuard(runID))
	if mr, ok := body.(*recordingMaskReader); ok {
		// A recorder that says its body is a plain log is believed over the first-bytes guess below.
		mr.plainLog = r.Header.Get(recording.FormatHeader) == recording.FormatLog
	}
	// One person's uploads queue behind each other before they queue with
	// everyone else's; a run with no person owner queues as itself.
	ctx := r.Context()
	if run.CreatedBy != "" && !run.OperatorOwned {
		ctx = recording.WithAdmissionGroup(ctx, "owner:"+run.CreatedBy)
	}
	if guard != nil {
		ctx = recording.WithSaveGuard(ctx, guard)
	}
	ctx = recording.WithSaveReport(ctx, rep)
	var err error
	if part == 1 {
		err = s.cfg.RecordingStore.SaveCast(ctx, runID.String(), body)
	} else {
		err = s.cfg.RecordingStore.SaveCastNamed(ctx, runID.String(), recording.PartSuffix(part), body)
	}
	err = refusalBeforeErasure(err, body)
	// A save that failed before its first Read (a store failure, or a run whose masking cover was gone at
	// the first Read) left the body unread, and net/http reads up to 256 KiB more of it before it writes the
	// answer. The same window bounds that read. Its error is not checked: this connection took a deadline above.
	_ = window.arm()
	return err
}

// refusalBeforeErasure keeps the size and masking refusals ahead of an erased run's 410, the route's
// documented refusal order. The file store (recording.FSStore) refuses an erased run before it reads any
// of the body, so the rest of the body is read here, into nothing, and an upload over the cap, or for
// a run its masking no longer covers, answers as it would have. Any other read failure leaves the erasure as the answer.
func refusalBeforeErasure(err error, body io.Reader) error {
	if !errors.Is(err, recording.ErrErased) {
		return err
	}
	_, rerr := io.Copy(io.Discard, body)
	var maxErr *http.MaxBytesError
	if errors.As(rerr, &maxErr) || errors.Is(rerr, errMaskUncovered) {
		return rerr
	}
	return err
}

// handleUploadRecording accepts a PUT /api/v1/internal/recordings/{runID} from
// wardyn-rec running inside the agent container. The caller must hold a valid
// run token (enforced by internalAuth). The run ID in the path must match the
// sub claim of the token to prevent cross-run pollution.
//
// The request body is the raw asciicast stream. Content-Type is not enforced
// so the fallback .log uploads also work. It is the whole cast of a short run,
// or part 1 of a long one's tail upload (see handleUploadRecordingPart).
func (s *Server) handleUploadRecording(w http.ResponseWriter, r *http.Request) {
	s.saveRecording(w, r, 1)
}

// handleUploadRecordingPart accepts PUT
// /api/v1/internal/recordings/{runID}/parts/{part}: part n >= 2 of a long run's
// cast, which wardyn-rec uploads every 24 h or 32 MiB (RL-12). Each part is
// masked, capped and audited exactly like part 1, and stored under its own key;
// replay joins them (recording.OpenJoined). Part 1 has one address, the bare
// route, so a number that is not canonical decimal >= 2 is a 404; one above
// types.RecordingMaxParts is refused (saveRecording).
func (s *Server) handleUploadRecordingPart(w http.ResponseWriter, r *http.Request) {
	raw := chi.URLParam(r, "part")
	part, err := strconv.Atoi(raw)
	if err != nil || part < 2 || strconv.Itoa(part) != raw {
		writeErrorReason(w, http.StatusNotFound, reasonRecordingInvalidPart, "invalid recording part")
		return
	}
	s.saveRecording(w, r, part)
}

// labelRecordingEvidence marks a recording.upload row as self-reported when the
// run's evidence comes from a self-hosted runner: the cast was produced on a
// developer-administered host. A substrate run's row is left as it was.
func labelRecordingEvidence(run types.AgentRun, fields map[string]any) map[string]any {
	if run.EvidenceSource == types.RunEvidenceRunnerAsserted {
		fields["evidence_source"] = types.RunEvidenceRunnerAsserted
	}
	return fields
}

func (s *Server) saveRecording(w http.ResponseWriter, r *http.Request, part int) {
	// Cross-run guard: the caller must hold the run's OWN token — prevent a
	// token from run A uploading a recording under run B.
	claims, ok := claimsForRunUpload(w, r)
	if !ok {
		return
	}

	// An organisation with recording off still serves the route, behind internalAuth and the relay
	// binding, so a runner that records anyway is told why its upload has nowhere to go.
	if s.cfg.RecordingStore == nil {
		writeErrorReason(w, http.StatusConflict, reasonRecordingOff, "this organisation keeps no session recordings")
		return
	}
	// Door 1 of five (mask_manifest.go): a run whose masking corpus this server
	// cannot prove complete is refused, not passed through. Before the part
	// limit so an uncovered run's refusal never depends on what it uploads.
	if s.refuseUncoveredAgent(w, r, claims, "recordings.upload") {
		return
	}
	// The run internalAuth's liveness gate already read (every part would otherwise read it again); a call
	// that did not come through that gate reads it here.
	run, ok := liveRunFromContext(r.Context())
	if !ok && s.cfg.Store != nil {
		var err error
		if run, err = s.cfg.Store.GetRun(r.Context(), claims.RunID); err != nil {
			if !notFoundIf(w, err, "run", reasonRunNotFound) {
				writeServerError(w, r, "load run", err)
			}
			return
		}
	}
	if part > types.RecordingMaxParts {
		runID := claims.RunID
		s.recordAudit(r.Context(), s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, "recording.upload",
			runID.String(), "failure", mustJSON(labelRecordingEvidence(run, map[string]any{"part": part, "reason": reasonRecordingPartLimit}))))
		writeErrorReason(w, http.StatusRequestEntityTooLarge, reasonRecordingPartLimit, "recording exceeds its part limit")
		return
	}

	if s.refuseDeclinedUpload(w, run) {
		runID := claims.RunID
		s.recordAudit(r.Context(), s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, "recording.upload",
			runID.String(), "failure", mustJSON(labelRecordingEvidence(run, map[string]any{"part": part, "reason": reasonRecordingOff}))))
		return
	}

	guard, repeat, ok := s.checkRecordingSeal(w, r, claims, run, part)
	if !ok {
		return
	}

	var saveErr error
	var replaced recording.SaveReport
	if repeat {
		saveErr = drainUpload(w, r)
	} else {
		saveErr = s.storeUpload(w, r, run, claims.RunID, part, guard, &replaced)
	}
	lateWrite, sealOpened := guard.lateWriteAudit(saveErr == nil)
	cleared := false
	if saveErr == nil && !repeat {
		cleared = s.clearDeclinedOnUpload(r.Context(), run)
	}
	if saveErr == nil {
		saveErr = s.uploadedRecordingOutput(r.Context(), claims.RunID)
	}

	// Audit BOTH outcomes, like every sibling recording lane: a full store or
	// an over-cap upload is exactly how a long session's provenance gets lost,
	// and a success-only trail renders that loss invisible.
	runIDUUID := claims.RunID
	outcome := "success"
	fields := map[string]any{}
	if part > 1 {
		fields["part"] = part
	}
	if cleared {
		fields["not_recorded_cleared"] = types.NotRecordedRunnerDeclined
	}
	if lateWrite {
		fields["late_write"] = true
	}
	if sealOpened {
		fields["seal_opened"] = true
	}
	if replaced.Replaced {
		fields["replaced"] = true
		if replaced.PrevBytes >= 0 {
			fields["replaced_bytes"] = replaced.PrevBytes
		}
		fields["bytes"] = replaced.Bytes
	}
	if saveErr != nil {
		outcome = "failure"
		fields["error"] = auditStep(r.Context(), auditStepSaveRecording, saveErr, slog.String("run_id", runIDUUID.String()))
		if _, reason, _ := uploadRefusal(saveErr); reason != "" {
			fields["reason"] = reason
		}
	}
	labelRecordingEvidence(run, fields)
	var data []byte
	if len(fields) > 0 {
		data = mustJSON(fields)
	}
	// Detached: a client that hung up (HTTP/1 cancels the request context) must not cost the outcome row.
	s.recordAudit(context.WithoutCancel(r.Context()), s.auditEvent(
		&runIDUUID,
		types.ActorAgent,
		claims.SPIFFEID,
		"recording.upload",
		claims.RunID.String(),
		outcome,
		data,
	))

	if errors.Is(saveErr, errMaskUncovered) {
		// The run was fenced or lost its manifest mid-upload: nothing past
		// that point was masked against a corpus proven whole.
		s.refuseAgent(w, r, claims, "recordings.upload")
		return
	}
	if saveErr != nil {
		if status, reason, msg := uploadRefusal(saveErr); reason != "" {
			writeErrorReason(w, status, reason, msg)
			return
		}
		writeServerError(w, r, "save recording", saveErr)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// uploadRefusal is the answer to an upload that failed for a reason the recorder is told: over the size cap (which
// surfaces as *http.MaxBytesError through the masker), erased, or refused by the run's seal as it committed
// (uploadSeal). reason is "" for any other failure.
func uploadRefusal(err error) (status int, reason, msg string) {
	var maxErr *http.MaxBytesError
	var sealed recordingSealedError
	switch {
	case errors.As(err, &maxErr):
		return http.StatusRequestEntityTooLarge, reasonRecordingTooLarge, "recording exceeds size limit"
	case errors.Is(err, recording.ErrErased):
		return http.StatusGone, reasonRecordingErased, "recordings for this run have been erased"
	case errors.As(err, &sealed):
		return http.StatusConflict, reasonRecordingSealed, "this run's recording ended at part " + strconv.Itoa(sealed.part)
	case errors.Is(err, errUploadSuperseded):
		return http.StatusConflict, reasonRecordingSuperseded, "this run's agent was started again after this upload began"
	}
	return 0, "", ""
}

// checkRecordingSeal reads an upload's final-part header and the run's recording seal, before the body is read. The
// recorder marks the last upload of its cast (recording.FinalHeader) with that upload's own part; any other value is
// refused. Once the cast is sealed, every part but 1 is refused here, so the sealed cast cannot change, except the
// marked part, when it is above 1, sent again with its mark (repeat): the recorder's retry after a reply it lost. Nothing
// of it is stored and no second check is made; the recording is read again as after the first, which a failure there
// may have left unread, and it is answered as the first should have been. A part 1, marked or not, and every upload
// while the cast is open, goes on to the store with guard, which decides again as it commits, under the run's
// recording lock (uploadSeal). guard is nil for a store that keeps no seal. ok is false when the
// upload has been answered.
func (s *Server) checkRecordingSeal(w http.ResponseWriter, r *http.Request, claims *identity.Claims, run types.AgentRun, part int) (guard *uploadSeal, repeat, ok bool) {
	finalVals := r.Header.Values(recording.FinalHeader)
	final := len(finalVals) > 0
	if final && (len(finalVals) != 1 || finalVals[0] != strconv.Itoa(part)) {
		s.refuseRecordingUpload(w, r, claims, run, part, http.StatusBadRequest, reasonRecordingFinalInvalid,
			"the final-part header does not name this upload's part")
		return nil, false, false
	}
	sealer, _ := s.cfg.Store.(store.RecordingSealer)
	if sealer == nil {
		return nil, false, true
	}
	seen, found, err := sealer.RecordingSeal(r.Context(), nil, claims.RunID)
	if err != nil {
		writeServerError(w, r, "read recording seal", err)
		return nil, false, false
	}
	guard = &uploadSeal{sealer: sealer, runID: claims.RunID, part: part, final: final}
	if !found {
		return guard, false, true
	}
	guard.seen = &seen
	repeat = seen.Part > 1 && final && part == seen.Part
	if seen.Part > 0 && part > 1 && !repeat {
		s.refuseRecordingUpload(w, r, claims, run, part, http.StatusConflict, reasonRecordingSealed,
			"this run's recording ended at part "+strconv.Itoa(seen.Part))
		return nil, false, false
	}
	return guard, repeat, true
}

// recordingSealedError is an upload refused as it committed because the run's recording is sealed at part: the upload is
// above it, or holds other bytes for a part the seal covers and was in flight when the cast was sealed, so it is older
// than what the seal covers.
type recordingSealedError struct{ part int }

func (e recordingSealedError) Error() string {
	return "recording upload: the run's recording was sealed at part " + strconv.Itoa(e.part) + " while the upload was in flight"
}

// errUploadSuperseded is an upload refused as it committed because the run's seal moved to a new epoch while the
// cast was open: the run's agent was started again (unsealRunRecording) after the upload's check, so the upload belongs
// to the cast that start replaced.
var errUploadSuperseded = errors.New("recording upload: the run's agent was started again while the upload was in flight")

// uploadSeal is an upload's recording.SaveGuard. As the upload commits, under the run's recording lock, it reads the
// run's seal again and decides:
//   - an open cast (or none) takes the upload if it is still the state the upload's check read (seen); else the run's
//     agent was started again meanwhile, and the upload is refused (errUploadSuperseded);
//   - a sealed cast refuses a part above the sealed one, and stores nothing of bytes it already holds (a retry, or a
//     duplicate that overlapped the first, keeps the seal and flushed as they are). An unmarked part 1 sent under the
//     seal counts as held when the stored part 1 begins with it: an interim upload that arrived late;
//   - other bytes for a part the seal covers are a late write only from a part 1 whose check read this same seal: a new
//     cast's first part after a restart no server start made. The seal goes in the same commit as the bytes (lateWrite,
//     audited); its row's flushed reads false at once. Anything else was in flight when the cast was sealed, is older
//     than what the seal covers, and is refused (recordingSealedError).
//
// A part 1 with bytes the stored one does not begin with is taken, not refused: nothing the recorder sends tells a new cast whose start this server
// did not see (a server of an earlier release, during a rolling upgrade, opens no cast when it starts an agent) from a
// stale one, and refusing it would lose that cast's recording, evidence the server keeps on purpose. flushed is final
// for the cast it was read from, and the docs say so.
//
// A marked upload that was written seals the cast at its part (Written). Because PGStore asks both in the save's own
// transaction, and FSStore under the run's file lock with the reopening before the rename and the seal after it, and a
// start opens the cast only under that same lock (unsealRunRecording), no read ever finds a seal standing over bytes
// that change while it stands.
type uploadSeal struct {
	sealer store.RecordingSealer
	runID  uuid.UUID
	part   int
	final  bool
	seen   *store.RecordingSeal
	// at is the state Admit leaves for Written.
	at *store.RecordingSeal
	// lateWrite: Admit opened a sealed cast for a new cast's part 1. inTx: Admit ran in the save's transaction
	// (PGStore), which an error before its commit rolls back with the opening. placed: FSStore placed the bytes
	// (recording.SaveGuard.Placed), so they stand whatever follows.
	lateWrite, inTx, placed bool
}

// lateWriteAudit is what the upload's recording.upload row says of a late write, as far as the server can tell;
// stored is whether the save returned no error. late_write: the bytes replaced a recording marked final, in a save
// that was stored (its row is a failure still when a step after the save fails), or in an FSStore save that failed
// after its bytes were placed. seal_opened: an FSStore save that opened the seal and then failed before its bytes
// were placed; the recording is unchanged, but output read from it is no longer flushed. A PGStore save that failed
// before its commit rolled the opening back with its bytes, so its row says neither. A step whose outcome the server
// cannot know, a lost commit acknowledgement or an opening cut off as the request ended, leaves both unset.
func (u *uploadSeal) lateWriteAudit(stored bool) (lateWrite, sealOpened bool) {
	if u == nil || !u.lateWrite {
		return false, false
	}
	if stored || u.placed {
		return true, false
	}
	return false, !u.inTx
}

// epochOf is seal's epoch, or the nil UUID for no seal.
func epochOf(seal *store.RecordingSeal) uuid.UUID {
	if seal == nil {
		return uuid.Nil
	}
	return seal.Epoch
}

// Admit — see recording.SaveGuard.
func (u *uploadSeal) Admit(ctx context.Context, tx pgx.Tx, same func(earlier bool) (bool, error)) (bool, error) {
	u.inTx = tx != nil
	cur, found, err := u.sealer.RecordingSeal(ctx, tx, u.runID)
	if err != nil {
		return false, err
	}
	u.at = nil
	if found {
		u.at = &cur
	}
	if !found || cur.Part == 0 {
		if epochOf(u.at) != epochOf(u.seen) {
			return false, errUploadSuperseded
		}
		return true, nil
	}
	if u.part > cur.Part {
		return false, recordingSealedError{cur.Part}
	}
	// An unmarked part 1 checked under this seal may be the recorder's own interim upload, delayed: the stored part 1
	// then begins with it.
	interim := u.part == 1 && !u.final && epochOf(u.seen) == cur.Epoch
	if eq, err := same(interim); err != nil || eq {
		return false, err // eq: these bytes are stored already, so nothing changes and the seal stands
	}
	if u.part != 1 || epochOf(u.seen) != cur.Epoch {
		return false, recordingSealedError{cur.Part}
	}
	opened, moved, err := u.sealer.MoveRecordingSeal(ctx, tx, u.runID, &cur, 0)
	if err != nil {
		return false, err
	}
	if !moved {
		return false, errUploadSuperseded
	}
	u.at, u.lateWrite = &opened, true
	return true, nil
}

// Placed — see recording.SaveGuard.
func (u *uploadSeal) Placed() { u.placed = true }

// Written — see recording.SaveGuard. A start opens the cast only under the lock the save holds (recording.RunFence),
// so no start moves the seal between Admit and Written. On PGStore nothing else does either: Admit holds an existing
// seal row FOR UPDATE to the end of the transaction. On FSStore an erasure can delete the row meanwhile: the save then
// fails after its rename, which nothing undoes, and the erasure removes the bytes. A failed PGStore save is rolled
// back; either way the recorder's retry is decided afresh.
func (u *uploadSeal) Written(ctx context.Context, tx pgx.Tx) error {
	if !u.final {
		return nil
	}
	_, moved, err := u.sealer.MoveRecordingSeal(ctx, tx, u.runID, u.at, u.part)
	if err == nil && !moved {
		err = errors.New("recording upload: the run's recording seal moved while the upload was written")
	}
	return err
}

// refuseRecordingUpload answers an upload refused before its body is read, with the recording.upload failure row
// that names the part and the reason.
func (s *Server) refuseRecordingUpload(w http.ResponseWriter, r *http.Request, claims *identity.Claims, run types.AgentRun, part, status int, reason, msg string) {
	runID := claims.RunID
	s.recordAudit(r.Context(), s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, "recording.upload",
		runID.String(), "failure", mustJSON(labelRecordingEvidence(run, map[string]any{"part": part, "reason": reason}))))
	writeErrorReason(w, status, reason, msg)
}

// drainUpload reads an upload body the server keeps nothing of to its end, under the same read window and size cap
// as a stored one, so the recorder sending it gets its answer rather than a connection closed mid-body.
func drainUpload(w http.ResponseWriter, r *http.Request) error {
	ownsBodyWindow(r)
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("recording upload: connection takes no read deadline: %w", err)
	}
	_, err := io.Copy(io.Discard, http.MaxBytesReader(w, &readWindow{ReadCloser: r.Body, rc: rc}, maxRecordingUploadBytes))
	return err
}

// unsealRunRecording opens runID's cast under a new epoch before the server starts an agent exec for the run: its
// recorder starts a new cast, and a seal left by an earlier exec (a BYOI selftest's, or the agent's before a revive or
// resume) would otherwise mark output read from that cast flushed before the new cast's part 1 lands. It runs under
// the recording store's run fence (recording.RunFence), the lock every save holds from its guard's Admit to the end of
// its write: a save admitted before the start commits first, and one that reaches its commit after it finds the new
// epoch and is refused (uploadSeal). A store that keeps no seal has none to move.
//
// The whole step is bounded (recordingStartFenceWait): a start's context may never end (dispatch runs on one that
// outlives its request), and a lock held, or a database that does not answer, past the bound fails the start rather
// than stalling it. A timeout names the step under way, as far as the store says: on PGStore, a transaction for the
// lock that did not begin (recording.ErrRunLockDatabase), or the lock statement (recording.ErrRunLock), which a held
// lock and a database that stopped answering both leave running; otherwise neither. The error of a start whose own
// context ended first is returned as it is. With recording off there are no saves to order against, and the cast is
// opened without the lock, within the same bound.
// With a recording store that has no lock, which none of this tree's is (FSStore and PGStore both have one), the cast
// is opened without it as well: a store that does not ask the save guard never seals a cast. An error is logged, in
// case the store is a wrapper that passes saves through but not the lock.
// A run whose recording level is off (runRecordsNothing) has no saves to order against either, since the upload route
// refuses its uploads (refuseDeclinedUpload): its cast is opened without the lock, so its start does not depend on the
// store's lock (FSStore's is a file in the recordings directory, which may be read-only or missing).
func (s *Server) unsealRunRecording(ctx context.Context, run types.AgentRun) error {
	runID := run.ID
	sealer, ok := s.cfg.Store.(store.RecordingSealer)
	if !ok {
		return nil
	}
	wait := recordingStartFenceWait
	if s.recordingStartFenceWaitOverride > 0 {
		wait = s.recordingStartFenceWaitOverride
	}
	fctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var err error
	fence, fenced := s.cfg.RecordingStore.(recording.RunFence)
	switch {
	case runRecordsNothing(run):
		err = sealer.UnsealRecording(fctx, nil, runID)
	case fenced:
		err = fence.FenceRun(fctx, runID.String(), func(tx pgx.Tx) error { return sealer.UnsealRecording(fctx, tx, runID) })
	default:
		if s.cfg.RecordingStore != nil {
			slog.ErrorContext(ctx, "wardynd: the recording store has no run lock, so the run's recording cast is opened without one",
				slog.String("run_id", runID.String()), slog.String("store", fmt.Sprintf("%T", s.cfg.RecordingStore)))
		}
		err = sealer.UnsealRecording(fctx, nil, runID)
	}
	if err == nil || fctx.Err() == nil || ctx.Err() != nil {
		return err
	}
	switch {
	case errors.Is(err, recording.ErrRunLockDatabase):
		return fmt.Errorf("opening the run's recording cast timed out after %s before the run's recording lock was taken: %w", wait, err)
	case errors.Is(err, recording.ErrRunLock):
		return fmt.Errorf("opening the run's recording cast timed out after %s waiting for the run's recording lock: %w", wait, err)
	}
	return fmt.Errorf("opening the run's recording cast timed out after %s: %w", wait, err)
}

// runRecordsNothing reports whether run's recording level resolved to off, by its level or its policy_off mark.
func runRecordsNothing(run types.AgentRun) bool {
	return run.RecordingLevel == types.RecordingOff || run.NotRecorded == types.NotRecordedPolicyOff
}

// recordingStartFenceWait bounds a start's opening of the run's cast: the database connection, the run's recording
// lock, the write and the commit. A save holds the lock from its guard's Admit to its commit, seconds even for the
// largest upload. Held longer, it is a save that is stuck, or, on FSStore, another process using the store's directory:
// wardyn-rec's out-dir delivery (internal/runner/docker RecordingMount) saves into the same directory under the same
// lock file.
const recordingStartFenceWait = time.Minute

func buildMaskingBody(src io.Reader, reg *secretmask.Registry, runID uuid.UUID) io.Reader {
	return buildGuardedMaskingBody(src, reg, runID, nil)
}

// buildGuardedMaskingBody is buildMaskingBody whose reader also ends with
// errMaskUncovered when guard (non-nil) turns false: the run was fenced while
// its upload was in flight, and the rest of it is not read.
func buildGuardedMaskingBody(src io.Reader, reg *secretmask.Registry, runID uuid.UUID, guard func() bool) io.Reader {
	if reg == nil {
		return src
	}
	// Wrapped even with no secret yet: one registered for the run while this upload waits in the store's queue, or while its body is read, is
	// masked as well (refresh).
	// The upload body is asciicast JSON: asciinema (which wardyn-rec execs) json-encodes each terminal-output chunk into an "o" event, so a
	// secret containing any byte JSON escapes (newline, quote, backslash, control char) never appears verbatim in the body, and the Masker's
	// exact-byte match would miss it. That includes a MULTI-LINE SSH private key, which broker.mint() mask-registers precisely so
	// PTY/asciicast streams mask it. secretmask.JSONEscapedVariants adds each secret's JSON-string-escaped rendering so those land masked on
	// this path too. Residual (disclosed in THREAT-MODEL.md and secretmask.Mask): a secret SPLIT across two asciicast events by wardyn-rec's
	// PTY read boundaries is still not caught, since the `"],[t,"o","` event framing breaks the verbatim byte run, which no per-value match
	// closes.
	//
	// The Masker is the registry's JSON-variant one (JSONEscapedVariants of the run's snapshot), and refresh derives it again, after the
	// bytes it masks arrived, whenever the corpus moved since this one.
	mask, gen := reg.JSONVariantMaskerGen(runID)
	r := &recordingMaskReader{src: src, guard: guard, reg: reg, runID: runID, gen: gen, mask: mask, limit: recording.MaxCastBytes}
	r.masker = secretmask.NewMaskingWriter(&r.output, r.mask)
	return r
}

// freshBatch is how many body bytes a server with a shared masking corpus reads before it proves the corpus fresh
// and masks them. A proof per read would cost a corpus read per read, at most one per 50 ms, and a 32 MiB part
// would outrun its read window. The bytes wait in memory, never handed on, until the proof.
const freshBatch = 1 << 20

// errMaskStale ends an upload when this server cannot prove it has read every masking value committed before a
// part of the body arrived, or cannot hold its masker still across the coverage check (maskAdoptTries). It
// answers as an uncovered run does, 503 mask_state_unavailable, and as any read error does, the store keeps
// nothing of the upload.
var errMaskStale = fmt.Errorf("api: the shared masking corpus was not read after the upload's bytes arrived: %w", errMaskUncovered)

type recordingMaskReader struct {
	src    io.Reader
	output bytes.Buffer
	reg    *secretmask.Registry
	runID  uuid.UUID
	gen    uint64 // the registry generation mask was built at
	mask   secretmask.Masker
	masker *secretmask.MaskingWriter
	chunk  [32 << 10]byte
	raw    []byte // the bytes fill read, not yet masked
	// held are the last bytes read, kept from the masker until the end says whether they are a log cut marker.
	held  []byte
	err   error
	guard func() bool // nil, or false once the run is no longer covered
	// limit is the most masked bytes a plain log may leave this reader. Masking can lengthen a body, so a log
	// within the upload cap can come out past the store's. Past limit the output is cut and ends with
	// maskCutMarker(limit) in place of the rest. The cut is of masked bytes after the masker has flushed, so it
	// cannot split a secret. A cast is never cut here, its lines would break: the store refuses it.
	limit int
	sent  int    // masked bytes handed to the caller
	head  []byte // the first bytes read, to tell a cast from a plain log
	cut   bool
	// plainLog is the recorder's own word that the body is a plain log, whatever its first bytes are.
	plainLog bool
}

// isCast says whether the body is a cast, which is never cut: by the recorder's word when it gave one,
// else by the cast header's first bytes.
func (r *recordingMaskReader) isCast() bool {
	return !r.plainLog && strings.HasPrefix(string(r.head), castHeadPrefix)
}

// maskCutMarker is the line a log cut at limit masked bytes ends with. It is not wardyn-rec's cut marker, which
// says the sender cut the log; this one says the server did. A log wardyn-rec already cut that then passes the
// limit ends with this marker alone: its own marker, and the original size it carried, are dropped with the rest.
func maskCutMarker(limit int) string {
	return fmt.Sprintf("\n[wardyn: log truncated: the masked log passed the %d byte limit; the rest was dropped]\n", limit)
}

const castHeadPrefix = `{"version"`

// held back from the caller until the end or the cap is known: the room the cut marker needs.
func (r *recordingMaskReader) holdBack() int {
	if r.err != nil || r.cut || r.limit == 0 || r.isCast() {
		return 0
	}
	return len(maskCutMarker(r.limit))
}

// capOutput cuts a plain log's masked output at the limit: whatever was not yet handed on, up to the room the
// marker needs, then the marker. The source is not read again.
func (r *recordingMaskReader) capOutput() {
	if r.limit == 0 || r.cut || r.sent+r.output.Len() <= r.limit || r.isCast() {
		return
	}
	marker := maskCutMarker(r.limit)
	r.output.Truncate(r.limit - len(marker) - r.sent)
	r.output.WriteString(marker)
	r.cut, r.held = true, nil
	if r.err == nil {
		r.err = io.EOF
	}
}

// finish masks the held bytes and flushes the masker. A body that ends with wardyn-rec's log cut marker
// was cut just before it, so a secret the cut split is masked as far as it arrived.
func (r *recordingMaskReader) finish(eof bool) error {
	held := r.held
	r.held = nil
	if i := recording.LogCutAt(held); eof && i >= 0 {
		_, err := r.masker.Write(held[:i])
		err = cmp.Or(err, r.masker.CloseCut())
		r.output.Write(r.mask.Mask(recording.StoredLogMarker(held[i:])))
		return err
	}
	_, err := r.masker.Write(held)
	return cmp.Or(err, r.masker.Close())
}

// fill reads the next bytes to mask: one read, or with a shared corpus up to freshBatch bytes, so one proof of
// freshness covers them. It stops early at an error or an empty read, and ends with errMaskUncovered, dropping
// what it read, when the guard says the run is no longer covered.
func (r *recordingMaskReader) fill() ([]byte, error) {
	want := 1
	if r.reg.Persisted() {
		want = freshBatch
	}
	r.raw = r.raw[:0]
	for {
		if r.guard != nil && !r.guard() {
			return nil, errMaskUncovered
		}
		n, err := r.src.Read(r.chunk[:])
		r.raw = append(r.raw, r.chunk[:n]...)
		if err != nil || n == 0 || len(r.raw) >= want {
			return r.raw, err
		}
	}
}

// maskAdoptTries bounds refresh's attempts to adopt a masker whose generation held still across its coverage
// check. Past it the upload fails as a stale corpus does, 503, for the recorder to send again.
const maskAdoptTries = 8

// refresh makes the masker answer for a corpus read after arrived, by when every byte about to be masked had arrived, and proven covered at
// the generation it adopts. Its order:
//  1. Fresh: a value another server committed before arrived is in the registry, and so is any erasure's drop.
//  2. The Masker and its generation, read together under the registry's lock, so the Masker is that corpus.
//  3. The guard, after both: its answer is read at or after that generation (Watch reads Covered again once the generation moved), so a corpus an erasure made smaller is never adopted on an answer from before.
//  4. The generation again: had it moved, the guard may have loaded values the Masker lacks, or a drop came after it, so steps 2 to 4 run again.
//
// A registration that ended before arrived moved the generation before step 2. The swap keeps the bytes the masker holds as they arrived, and
// r.held is not masked yet, so both are masked against the adopted corpus. A value registered after arrived is in no byte already masked: the
// run is handed a value only after it is registered. It runs before anything of a batch is masked, flushed or handed on, the end of the body
// included.
func (r *recordingMaskReader) refresh(arrived time.Time) error {
	if !r.reg.Fresh(arrived) {
		return errMaskStale
	}
	for range maskAdoptTries {
		mask, gen := r.reg.JSONVariantMaskerGen(r.runID)
		if r.guard != nil && !r.guard() {
			return errMaskUncovered
		}
		if r.reg.RunGeneration(r.runID) != gen {
			continue
		}
		if gen != r.gen {
			r.mask, r.gen = mask, gen
			r.masker.SetMasker(mask)
		}
		return nil
	}
	return errMaskStale
}

func (r *recordingMaskReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.output.Len() <= r.holdBack() && r.err == nil {
		raw, readErr := r.fill()
		if errors.Is(readErr, errMaskUncovered) {
			r.err = readErr
			return 0, r.err
		}
		n := len(raw)
		if n == 0 && readErr == nil {
			return 0, nil
		}
		// Every byte masked from here on, r.held's included, has arrived: none was masked yet.
		if err := r.refresh(time.Now()); err != nil {
			r.err = err
			return 0, r.err
		}
		r.held = append(r.held, raw...)
		if room := len(castHeadPrefix) - len(r.head); room > 0 {
			r.head = append(r.head, raw[:min(n, room)]...)
		}
		var maskErr error
		if over := len(r.held) - recording.LogCutMarkerMax; over > 0 {
			_, maskErr = r.masker.Write(r.held[:over])
			r.held = append(r.held[:0], r.held[over:]...)
		}
		r.err = cmp.Or(maskErr, readErr)
		r.capOutput()
		if r.err != nil && !r.cut {
			// Flush the retained masked tail before exposing EOF or the source
			// error, including MaxBytesError. Neither may discard buffered bytes.
			closeErr := r.finish(r.err == io.EOF)
			if r.err == io.EOF && closeErr != nil {
				r.err = closeErr
			}
			r.capOutput()
		}
	}
	n, _ := r.output.Read(p[:min(len(p), r.output.Len()-r.holdBack())])
	r.sent += n
	if r.output.Len() > 0 {
		return n, nil
	}
	return n, r.err
}
