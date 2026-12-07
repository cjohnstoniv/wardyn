// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// headerGuestSensorProxy carries a run proxy's key to the guest-sensor doors (internal/egress/proxy guest_sensor.go).
const headerGuestSensorProxy = "X-Wardyn-Guest-Sensor-Proxy"

const maxGuestSensorSilenceBody = 4 << 10

// guestSensorSecrets mints a Linux VM run's two guest-sensor secrets at dispatch, each 32 random bytes,
// base64url without padding, while features.guest_kernel_sensor is on in the dispatch's site configuration
// snapshot (sc, err: siteConfigForDispatch's one retried read); both are "" otherwise, and for an unread snapshot.
//   - token authenticates the sensor in the guest to the run's proxy. It reaches the proxy
//     (proxy.Config.GuestSensorToken) and the guest agent's memory (guestagent.Init.GuestSensor), never an
//     exec's environment.
//   - proxyKey authenticates that proxy to wardynd's guest-sensor doors. It reaches only the proxy
//     (proxy.Config.GuestSensorProxyKey), never the guest, so root in the guest cannot present it.
func (s *Server) guestSensorSecrets(run types.AgentRun, sc types.SiteConfig, err error) (token, proxyKey string) {
	if run.MachineKind != types.MachineLinuxVM || s.cfg.Store == nil || err != nil || !siteFeatureOn(sc, featureGuestKernelSensor) {
		return "", ""
	}
	token, proxyKey = guestSensorSecret(), guestSensorSecret()
	if token == "" || proxyKey == "" {
		return "", ""
	}
	return token, proxyKey
}

// guestSensorSecret is 32 random bytes as base64url without padding, or "" when the system's randomness fails.
func guestSensorSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// guestSensorSealed is the part of a run's sealed proxy config the doors read.
type guestSensorSealed struct {
	GuestSensorToken    string `json:"guest_sensor_token"`
	GuestSensorProxyKey string `json:"guest_sensor_proxy_key"`
}

// guestSensorAssigned says whether the run behind this call was assigned a sensor and the caller is its proxy.
// It never trusts the run token alone: a Linux VM run whose create dropped the sensor still has both secrets
// sealed (the config is kept before the create), but its proxy never received the key. ok false means the
// refusal is already written.
func (s *Server) guestSensorAssigned(w http.ResponseWriter, r *http.Request, claims *identity.Claims) (types.AgentRun, bool) {
	ctx := r.Context()
	run, live := liveRunFromContext(ctx)
	if !live {
		if s.cfg.Store == nil {
			s.refuseGuestSensor(w, http.StatusForbidden, reasonGuestSensorNotEnabled)
			return run, false
		}
		var err error
		if run, err = s.cfg.Store.GetRun(ctx, claims.RunID); err != nil {
			return run, s.guestSensorUnreadable(w, err)
		}
	}
	if run.MachineKind != types.MachineLinuxVM {
		s.refuseGuestSensor(w, http.StatusForbidden, reasonGuestSensorNotEnabled)
		return run, false
	}
	raw, err := s.loadRunProxyConfig(ctx, run.ID)
	if err != nil {
		return run, s.guestSensorUnreadable(w, err)
	}
	var sealed guestSensorSealed
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return run, s.guestSensorUnreadable(w, err)
	}
	if sealed.GuestSensorToken == "" || sealed.GuestSensorProxyKey == "" || !guestSensorKeyMatches(r.Header.Get(headerGuestSensorProxy), sealed.GuestSensorProxyKey) {
		s.refuseGuestSensor(w, http.StatusForbidden, reasonGuestSensorNotEnabled)
		return run, false
	}
	return run, true
}

// guestSensorKeyMatches compares the presented key with the sealed one over their SHA-256 sums, in constant time.
func guestSensorKeyMatches(presented, sealed string) bool {
	a, b := sha256.Sum256([]byte(presented)), sha256.Sum256([]byte(sealed))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// guestSensorUnreadable answers a failed assignment read: a run or config that is not there or not kept is a
// refusal, any other error a retryable 503. It always returns false.
func (s *Server) guestSensorUnreadable(w http.ResponseWriter, err error) bool {
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, errRunProxyConfigNotKept) {
		s.refuseGuestSensor(w, http.StatusForbidden, reasonGuestSensorNotEnabled)
		return false
	}
	slog.Warn("api: guest sensor assignment unreadable", slog.Any("err", err))
	writeErrorReason(w, http.StatusServiceUnavailable, reasonGuestSensorAssignmentUnreadable, "the run's sensor assignment could not be read; retry")
	return false
}

func (s *Server) refuseGuestSensor(w http.ResponseWriter, status int, reason string) {
	writeErrorReason(w, status, reason, "this run has no in-guest sensor, or the caller is not its proxy")
}

// guestSensorEventIn is one event as the run's proxy forwards it (egress/proxy guest_sensor.go): four fields.
type guestSensorEventIn struct {
	Action  string          `json:"action"`
	Outcome string          `json:"outcome"`
	Target  string          `json:"target"`
	Data    json.RawMessage `json:"data"`
}

type guestSensorForward struct {
	Events []guestSensorEventIn `json:"events"`
	Probe  bool                 `json:"probe,omitempty"` // set by the proxy alone
}

// guestSensorSilenceIn is the proxy's own notice: it never carries a guest event.
type guestSensorSilenceIn struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`         // "never_heard" | "no_heartbeat"
	Hold   bool      `json:"hold,omitempty"` // ask the run's state only; never write
}

// guestSensorSilenceOut says whether a row was written, so the proxy latches only a recorded notice.
type guestSensorSilenceOut struct {
	Recorded bool   `json:"recorded"`
	State    string `json:"state,omitempty"` // "paused" | "over" | "live", when not recorded
}

// guestSensorBatchEvents is the most events one batch may hold, and what the proxy sends at most.
const guestSensorBatchEvents = 1000

// handleGuestSensorEvents takes a batch of the in-guest sensor's events from the run's own proxy and records
// each as a kernel.guest_* row on the token's run. The body names no run, and each row is built fresh from four
// fields: nothing else the guest sent reaches it. It answers 202 only after every row, and the probe row, committed.
func (s *Server) handleGuestSensorEvents(w http.ResponseWriter, r *http.Request) {
	arrived := time.Now()
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	if _, ok := s.guestSensorAssigned(w, r, claims); !ok {
		return
	}
	var body guestSensorForward
	err = types.DecodeOneJSONRows(http.MaxBytesReader(w, r.Body, maxGroundtruthBatchBytes), &body, true, "events", guestSensorBatchEvents)
	var tooMany *types.TooManyJSONRowsError
	switch {
	case errors.As(err, &tooMany):
		writeErrorReason(w, http.StatusRequestEntityTooLarge, reasonGuestSensorBatchTooLarge, "batch too large")
		return
	case err != nil:
		writeErrorReason(w, http.StatusBadRequest, reasonGuestSensorBatchInvalid, "invalid guest sensor batch")
		return
	}
	names := make([]string, len(body.Events))
	for i, in := range body.Events {
		guest, ok := groundtruth.GuestActionFor(in.Action)
		if !ok {
			writeErrorReason(w, http.StatusBadRequest, reasonGuestSensorActionRefused, "action is not one the in-guest sensor may send")
			return
		}
		names[i] = guest
	}
	if len(body.Events) == 0 {
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": 0})
		return
	}
	vouched := s.guestSensorVouched(r.Context(), claims.RunID, arrived)
	rows := make([]types.AuditEvent, len(body.Events))
	for i, in := range body.Events {
		rows[i] = guestSensorRow(r, claims, in, names[i])
		if rows[i].Action != groundtruth.ActionGuestSensorPing { // a ping carries numbers and fixed keys only
			s.maskGroundtruthEvent(&rows[i], claims.RunID, vouched)
		}
	}
	for _, ev := range rows {
		if err := s.recordGroundtruthAudit(r.Context(), ev); err != nil {
			writeErrorReason(w, http.StatusBadGateway, reasonGuestSensorWriteFailed, loggedMsg(r.Context(), "record guest sensor event", err))
			return
		}
	}
	if body.Probe {
		if err := s.recordGroundtruthAudit(r.Context(), s.guestSensorSystemRow(claims.RunID, groundtruth.ActionGuestSensorProbe, "success",
			map[string]any{"stream": groundtruth.StreamGuest, "source": "proxy"})); err != nil {
			writeErrorReason(w, http.StatusBadGateway, reasonGuestSensorWriteFailed, loggedMsg(r.Context(), "record guest sensor probe", err))
			return
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": len(rows)})
}

// guestSensorRow builds one event's row fresh: the run, actor and source are the call's, the action is the guest
// name, and the data is an allowlist of what the sensor sent.
func guestSensorRow(r *http.Request, claims *identity.Claims, in guestSensorEventIn, guestAction string) types.AuditEvent {
	run := claims.RunID
	ev := types.AuditEvent{RunID: &run, ActorType: types.ActorAgent, Actor: claims.SPIFFEID, Action: guestAction, SourceIP: r.RemoteAddr}
	if guestAction == groundtruth.ActionGuestSensorPing {
		ev.Outcome, ev.Data = "success", groundtruth.GuestPingData(in.Data)
		return ev
	}
	ev.Target, ev.Outcome, ev.Data = in.Target, "success", groundtruth.GuestData(in.Data)
	if in.Outcome == "failure" {
		ev.Outcome = "failure"
	}
	return ev
}

// guestSensorSystemRow is a row wardynd itself writes about the run's sensor: the system actor, the run id as target.
func (s *Server) guestSensorSystemRow(runID uuid.UUID, action, outcome string, data map[string]any) types.AuditEvent {
	return s.auditEvent(&runID, types.ActorSystem, "wardynd", action, runID.String(), outcome, mustJSON(data))
}

// guestSensorVouched is the host door's two checks, asked once per batch: every masking value committed before
// the batch arrived has been read, and this server holds the run's complete manifest. Failing either, an exec's
// raw arguments are stored as the placeholder.
func (s *Server) guestSensorVouched(ctx context.Context, run uuid.UUID, arrived time.Time) func() bool {
	var fresh, covered *bool
	return func() bool {
		if fresh == nil {
			ok := s.cfg.MaskRegistry.Fresh(arrived)
			fresh = &ok
		}
		if covered == nil {
			ok := true
			if m := s.cfg.MaskManifests; m != nil {
				cctx, cancel := context.WithTimeout(ctx, maskCheckTimeout)
				ok = m.Covered(cctx, run)
				cancel()
			}
			covered = &ok
		}
		return *fresh && *covered
	}
}

// handleGuestSensorSilence takes the run's proxy's own notice that the sensor went quiet. It answers by the run's
// state, and writes the one kernel.guest_sensor.silence row only for a live run and a notice that is not a hold ask.
// A paused run's sensor stops beating for a known reason, and a run that is over ends cleanly: neither is a row.
func (s *Server) handleGuestSensorSilence(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	run, ok := s.guestSensorAssigned(w, r, claims)
	if !ok {
		return
	}
	var in guestSensorSilenceIn
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxGuestSensorSilenceBody), &in, true); err != nil ||
		in.Since.IsZero() || (in.Reason != "never_heard" && in.Reason != "no_heartbeat") {
		writeErrorReason(w, http.StatusBadRequest, reasonGuestSensorBatchInvalid, "invalid guest sensor silence notice")
		return
	}
	over, err := s.runIsOverNow(r.Context(), run)
	if err != nil {
		writeServerError(w, r, "read the database's clock", err)
		return
	}
	switch {
	case over:
		writeJSON(w, http.StatusOK, guestSensorSilenceOut{State: "over"})
	case run.PausedAt != nil:
		writeJSON(w, http.StatusOK, guestSensorSilenceOut{State: "paused"})
	case in.Hold:
		writeJSON(w, http.StatusOK, guestSensorSilenceOut{State: "live"})
	default:
		row := s.guestSensorSystemRow(run.ID, groundtruth.ActionGuestSensorSilent, "failure", map[string]any{
			"stream": groundtruth.StreamGuest, "source": "proxy", "since": in.Since.UTC().Format(time.RFC3339), "reason": in.Reason,
		})
		if err := s.recordGroundtruthAudit(r.Context(), row); err != nil {
			writeErrorReason(w, http.StatusBadGateway, reasonGuestSensorWriteFailed, loggedMsg(r.Context(), "record guest sensor silence", err))
			return
		}
		writeJSON(w, http.StatusCreated, guestSensorSilenceOut{Recorded: true})
	}
}

// auditGuestSensorStart records what became of the run's sensor at start: no row when no token was sent.
// Outcome success only for ready. The state is the guest agent's own report, except the pairs only the runner
// states (runner.RunnerReportedSensorPair), which the runner reports. A pair outside the fixed vocabulary is never
// written: the dispatch has already replaced it (runner.VetGuestSensorReply), and the row records the replacement.
func (s *Server) auditGuestSensorStart(ctx context.Context, run types.AgentRun, sb runner.Sandbox) {
	if sb.GuestSensor == "" {
		return
	}
	reportedBy := "guest_agent"
	if runner.RunnerReportedSensorPair(sb.GuestSensor, sb.GuestSensorReason) {
		reportedBy = "runner"
	} else if !runner.GuestOwnedSensorPair(sb.GuestSensor, sb.GuestSensorReason) {
		sb.GuestSensor, sb.GuestSensorReason = runner.GuestSensorFailed, runner.GuestSensorReasonInvalidRunner
		reportedBy = "runner"
	}
	data := map[string]any{"stream": groundtruth.StreamGuest, "state": sb.GuestSensor, "reported_by": reportedBy}
	if sb.GuestSensorReason != "" {
		data["reason"] = sb.GuestSensorReason
	}
	outcome := "failure"
	if sb.GuestSensor == runner.GuestSensorReady {
		outcome = "success"
	}
	s.recordAudit(ctx, s.guestSensorSystemRow(run.ID, groundtruth.ActionGuestSensorStart, outcome, data))
}
