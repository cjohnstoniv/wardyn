// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The place-write fence. A wardynd of a release before drivePlaceFloor reads no drive place: one that was serving
// when migration 0453 ran keeps serving (the unknown-migration refusal is a boot check), and it would mount a kept
// drive as if the drive had none. Every place write carries the operator's statement that every such replica is
// stopped. A rolling sample of the database's other sessions, judged against the floor by assistantStalePeer's rules, except that any other client of
// the server's own login is a suspect,
// is a veto of that statement, never proof of it.

// drivePlaceFloor is the first release whose run path reads drive_runner_places and enforces a place
// (run_drive_places.go). Every session is compared with it through releaseAtLeast (assistant_token_peers.go), never
// with this replica's own version, so replicas of two later releases judge every session alike. It names the release
// whose candidate turns the feature on.
const drivePlaceFloor = "0.11.0-rc.9"

// placeSuspect is one session the fence judges. Incompatible is a wardynd server label below drivePlaceFloor, or one
// that cannot be read: nothing overrides it. Otherwise the session is unknown: one of wardynd's own login whose label
// names no release (a wardynd before 0.10.2 sets none, and nor does an operator's psql as that login).
type placeSuspect struct {
	Label        string `json:"label"`
	LabelNull    bool   `json:"label_unreadable,omitempty"`
	PID          int32  `json:"pid"`
	BackendStart string `json:"backend_start,omitempty"`
	Incompatible bool   `json:"incompatible"`
}

// placeSuspectOf classifies one session against drivePlaceFloor by assistantStalePeer's rules
// (assistant_token_peers.go), except that every session of the server's own login without a recognized server or
// subcommand label is a suspect. A server label at or above the floor, a subcommand's label and another role's client are not
// suspects.
func placeSuspectOf(c store.FenceSession) (placeSuspect, bool) {
	kind, release, _ := store.ParseDBLabel(c.Label)
	p := placeSuspect{Label: c.Label, LabelNull: c.LabelNull, PID: c.PID}
	if c.BackendStart != nil {
		p.BackendStart = c.BackendStart.UTC().Format(time.RFC3339Nano)
	}
	switch {
	case kind == store.DBLabelServer:
		if releaseAtLeast(release, drivePlaceFloor) {
			return placeSuspect{}, false
		}
		p.Incompatible = true
	case kind == store.DBLabelMalformed:
		p.Incompatible = true
	case kind == store.DBLabelOther && c.SameRole:
	default:
		return placeSuspect{}, false
	}
	return p, true
}

// comparePlaceSuspects orders suspects by label, pid and start, so a set has one spelling and one digest.
func comparePlaceSuspects(a, b placeSuspect) int {
	if c := strings.Compare(a.Label, b.Label); c != 0 {
		return c
	}
	if c := cmp.Compare(a.PID, b.PID); c != 0 {
		return c
	}
	return strings.Compare(a.BackendStart, b.BackendStart)
}

// placeSuspectsDigest binds an override to the exact unknown sessions a 409 listed: the hex SHA-256 of their JSON in
// comparePlaceSuspects order. A session that ends, starts or is replaced by another of the same label changes it.
func placeSuspectsDigest(unknown []placeSuspect) string {
	b, _ := json.Marshal(unknown)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// placeWindow is one replica's rolling sample for the fence: the suspects of each sample in the last
// portalSampleWindow, when its current unbroken run of samples began, and which labels the alarm reported today.
type placeWindow struct {
	mu      sync.Mutex
	started time.Time
	samples []placeSample
	alarmed map[[2]string]bool // {label, UTC day}
}

type placeSample struct {
	at       time.Time
	suspects []placeSuspect
}

// drivePlaceWindows holds each Server's window, as portalMonitors does, so the Server struct gains no field.
var drivePlaceWindows sync.Map

func (s *Server) drivePlaceWindow() *placeWindow {
	v, _ := drivePlaceWindows.LoadOrStore(s, &placeWindow{})
	return v.(*placeWindow)
}

// record adds a sample taken at now. A gap over portalSampleMaxGap since the last one starts a new run, so a replica
// that stopped sampling (the switch off with no place, or reads failing) waits a whole window again.
func (w *placeWindow) record(now time.Time, suspects []placeSuspect) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := len(w.samples); n == 0 || now.Sub(w.samples[n-1].at) > portalSampleMaxGap {
		w.started, w.samples = now, nil
	}
	w.samples = append(w.samples, placeSample{at: now, suspects: suspects})
	for len(w.samples) > 0 && now.Sub(w.samples[0].at) > portalSampleWindow {
		w.samples = w.samples[1:]
	}
}

// suspects is the distinct suspects of the window ending at now, in comparePlaceSuspects order, and how long this
// replica must still wait for a full window (zero when it has one). A run whose newest sample is older than
// portalSampleMaxGap is not full.
func (w *placeWindow) suspects(now time.Time) ([]placeSuspect, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := len(w.samples); n == 0 || now.Sub(w.samples[n-1].at) > portalSampleMaxGap {
		return nil, portalSampleWindow
	}
	if wait := portalSampleWindow - now.Sub(w.started); wait > 0 {
		return nil, wait
	}
	set := map[placeSuspect]bool{}
	for _, s := range w.samples {
		for _, c := range s.suspects {
			set[c] = true
		}
	}
	return slices.SortedFunc(maps.Keys(set), comparePlaceSuspects), 0
}

// newAlarms is the suspects whose label the alarm has not reported today, marked reported; earlier days are dropped.
// It dedupes by label, not by backend, so a replica that reconnects every few seconds writes one row a day.
func (w *placeWindow) newAlarms(now time.Time, suspects []placeSuspect) []placeSuspect {
	w.mu.Lock()
	defer w.mu.Unlock()
	day := now.UTC().Format(time.DateOnly)
	if w.alarmed == nil {
		w.alarmed = map[[2]string]bool{}
	}
	maps.DeleteFunc(w.alarmed, func(k [2]string, _ bool) bool { return k[1] != day })
	var out []placeSuspect
	for _, c := range suspects {
		if k := [2]string{c.Label, day}; !w.alarmed[k] {
			w.alarmed[k] = true
			out = append(out, c)
		}
	}
	return out
}

// RunDrivePlaceMonitor samples the database's other clients every portalSampleEvery until ctx ends. Boot calls it
// once on every replica (startDrivePlaceMonitor): a place write is answered from the replica it reaches, and the
// sample is database-wide, so that replica sees every replica's sessions.
func (s *Server) RunDrivePlaceMonitor(ctx context.Context) {
	for {
		_ = s.drivePlaceMonitorStep(ctx, s.cfg.Now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-time.After(portalSampleEvery):
		}
	}
}

// drivePlaceMonitorStep is one sample at now, taken while features.org_runner_drives is on or any drive has a place.
// While any drive has a place, each suspect label not reported today writes one drive.place.old_client_seen row and a
// warning.
func (s *Server) drivePlaceMonitorStep(ctx context.Context, now time.Time) error {
	ps, okPlaces := s.cfg.Store.(store.DriveRunnerPlaceStore)
	fs, okSessions := s.cfg.Store.(store.FenceSessionReader)
	if !okPlaces || !okSessions {
		return nil
	}
	places, err := ps.DriveRunnerPlaces(ctx, nil)
	if err != nil {
		slog.WarnContext(ctx, "drive places: read the places", slog.Any("err", err))
		return err
	}
	if len(places) == 0 {
		if on, err := s.orgRunnerDrivesOn(ctx); err != nil || !on {
			return err
		}
	}
	sessions, err := fs.FenceSessions(ctx)
	if err != nil {
		slog.WarnContext(ctx, "drive places: sample the database's clients", slog.Any("err", err))
		return err
	}
	var suspects []placeSuspect
	for _, c := range sessions {
		if p, ok := placeSuspectOf(c); ok {
			suspects = append(suspects, p)
		}
	}
	win := s.drivePlaceWindow()
	win.record(now, suspects)
	if len(places) == 0 {
		return nil
	}
	for _, c := range win.newAlarms(now, suspects) {
		slog.WarnContext(ctx, "drive places: a database client that may be a wardynd before "+drivePlaceFloor, slog.String("label", c.Label), slog.Bool("incompatible", c.Incompatible))
		s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardynd", auditDrivePlaceOldClientSeen, c.Label, "success",
			mustJSON(map[string]any{"application_name": c.Label, "pid": c.PID, "backend_start": c.BackendStart, "incompatible": c.Incompatible})))
	}
	return nil
}

// drivePlaceFence answers a place write the fence refuses, and reports whether the write may go on, with the
// unknown sessions the operator's digest overrode. Every write needs old_servers_stopped, so no order of concurrent
// place writes and removals yields a place without it. An incompatible suspect refuses the write whatever the body
// says. Unknown suspects refuse it unless confirm_sessions_digest is the digest of exactly the unknown suspects in
// this replica's window now.
func (s *Server) drivePlaceFence(w http.ResponseWriter, req drivePlaceRequest) ([]placeSuspect, bool) {
	if !req.OldServersStopped {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDrivePlaceStatementRequired, drivePlaceStatementMsg)
		return nil, false
	}
	suspects, wait := s.drivePlaceWindow().suspects(s.cfg.Now().UTC())
	if wait > 0 { // warming, or the sample has gone stale: either way retryable, never clean
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeErrorReason(w, http.StatusConflict, reasonDrivePlaceSampleWarming, drivePlaceSampleWarmingMsg)
		return nil, false
	}
	var incompatible, unknown []placeSuspect
	for _, c := range suspects {
		if c.Incompatible {
			incompatible = append(incompatible, c)
		} else {
			unknown = append(unknown, c)
		}
	}
	if len(incompatible) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"error": drivePlaceOldServerMsg,
			"reason": reasonDrivePlaceOldServer, "sessions": incompatible})
		return nil, false
	}
	if len(unknown) == 0 {
		return nil, true
	}
	digest := placeSuspectsDigest(unknown)
	if req.ConfirmSessionsDigest == digest {
		return unknown, true
	}
	reason, msg := reasonDrivePlaceUnknownSessions, drivePlaceUnknownSessionsMsg
	if req.ConfirmSessionsDigest != "" {
		reason, msg = reasonDrivePlaceSessionsChanged, drivePlaceSessionsChangedMsg
	}
	writeJSON(w, http.StatusConflict, map[string]any{"error": msg, "reason": reason,
		"sessions": unknown, "sessions_digest": digest})
	return nil, false
}

const auditDrivePlaceOldClientSeen = "drive.place.old_client_seen"

const (
	drivePlaceStatementMsg       = "State that every control-plane replica runs " + drivePlaceFloor + " or later (old_servers_stopped: true) to keep a drive on a runner."
	drivePlaceSampleWarmingMsg   = "This replica has not watched the database's sessions for a full two minutes (the switch was just turned on, it just started, or its checks failed lately), so it cannot check for older servers yet. Try again shortly."
	drivePlaceOldServerMsg       = "A wardynd before " + drivePlaceFloor + ", or one whose label cannot be read, is connected to the database. It reads no drive place, so no place is written until it is stopped; nothing overrides this."
	drivePlaceUnknownSessionsMsg = "A session on this server's database login names no wardynd release. Check each listed session, then resend with confirm_sessions_digest set to sessions_digest."
	drivePlaceSessionsChangedMsg = "The sessions changed since the digest you confirmed. Check the sessions listed now, then resend with the new sessions_digest."
)
