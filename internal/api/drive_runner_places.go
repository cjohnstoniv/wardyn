// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const orgRunnerDrivesOffMsg = "Drives kept on organisation runners are off. An admin turns them on with features.org_runner_drives.enabled in the site config."
const drivePlaceRunnerIDMsg = "The runner_id must be a runner's id."
const drivePlaceNamespaceMsg = "The runs_namespace must be a Kubernetes namespace name: lowercase letters, digits and -, at most 63 characters."
const drivePlaceUnsupportedMsg = "This deployment cannot keep drives on runners."

const (
	auditDrivePlaceWrite  = "drive.place.write"
	auditDrivePlaceDelete = "drive.place.delete"
)

// drivePlaceRequest is PUT /drives/{id}/place's body.
type drivePlaceRequest struct {
	RunnerID      string `json:"runner_id"`
	RunsNamespace string `json:"runs_namespace"`
	// OldServersStopped is the operator's statement, on every place write, that every control-plane replica runs
	// drivePlaceFloor or later (drivePlaceFence).
	OldServersStopped bool `json:"old_servers_stopped"`
	// ConfirmSessionsDigest overrides unknown sessions only: it must equal the sessions_digest of the 409 that listed
	// them, and the set must not have changed since. It never clears a wardynd below the floor.
	ConfirmSessionsDigest string `json:"confirm_sessions_digest"`
}

// handlePutDrivePlace keeps the admin drive {id} on one organisation runner, in one of its runs namespaces, replacing
// any place it had. The checks here answer early with the precise sentence; the store judges the drive and the
// runner again inside its transaction (store.DrivePlaceRefusedError), so an edit that races this write cannot leave
// a pair no check would admit.
func (s *Server) handlePutDrivePlace(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "user drive")
	if !ok {
		return
	}
	on, err := s.orgRunnerDrivesOn(r.Context())
	if err != nil {
		writeServerError(w, r, "read the site config", err)
		return
	}
	if !on {
		writeErrorReason(w, http.StatusForbidden, reasonOrgRunnerDrivesOff, orgRunnerDrivesOffMsg)
		return
	}
	var req drivePlaceRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	runnerID, err := uuid.Parse(req.RunnerID)
	if err != nil || runnerID == uuid.Nil {
		writeErrorReason(w, http.StatusBadRequest, reasonDrivePlaceInvalid, drivePlaceRunnerIDMsg)
		return
	}
	if !types.DrivePlaceNamespaceValid(req.RunsNamespace) {
		writeErrorReason(w, http.StatusBadRequest, reasonDrivePlaceInvalid, drivePlaceNamespaceMsg)
		return
	}
	ps, okPlaces := s.cfg.Store.(store.DriveRunnerPlaceStore)
	rs, okRunners := s.cfg.Store.(store.RunnerStore)
	if !okPlaces || !okRunners {
		writeErrorReason(w, http.StatusNotImplemented, reasonDrivePlaceUnavailable, drivePlaceUnsupportedMsg)
		return
	}
	d, err := s.cfg.Store.GetUserDrive(r.Context(), id)
	if notFoundIf(w, err, "user drive", reasonUserDriveNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "read user drive", err)
		return
	}
	rn, err := rs.GetRunner(r.Context(), runnerID)
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDrivePlaceRefused, fmt.Sprintf("drive place: no runner %s is registered", runnerID))
		return
	}
	if err != nil {
		writeServerError(w, r, "read runner", err)
		return
	}
	if err := types.ValidateDriveRunnerPlace(d, rn); err != nil {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDrivePlaceRefused, "drive place: "+err.Error())
		return
	}
	if drives, namespaces, known := s.runnerPlacedDriveCaps(r.Context(), runnerID); known && (!drives || !slices.Contains(namespaces, req.RunsNamespace)) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDrivePlaceRefused, fmt.Sprintf("drive place: runner %s reports that it does not mount drives in namespace %q; set drives.enabled in its chart and list the namespace in its runs namespaces", runnerID, req.RunsNamespace))
		return
	}
	overridden, ok := s.drivePlaceFence(w, req)
	if !ok {
		return
	}
	saved, prev, err := ps.PutDriveRunnerPlace(r.Context(), types.DriveRunnerPlace{DriveID: d.ID, RunnerID: runnerID, RunsNamespace: req.RunsNamespace})
	var refused *store.DrivePlaceRefusedError
	switch {
	case errors.As(err, &refused):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonDrivePlaceRefused, "drive place: "+refused.Error())
		return
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonUserDriveNotFound, "the drive or the runner was deleted meanwhile")
		return
	case err != nil:
		writeServerError(w, r, "write drive place", err)
		return
	}
	data := map[string]any{"drive_id": d.ID, "runner_id": saved.RunnerID, "runs_namespace": saved.RunsNamespace}
	if prev != nil {
		data["previous_runner_id"], data["previous_runs_namespace"] = prev.RunnerID, prev.RunsNamespace
	}
	if len(overridden) > 0 {
		data["overridden_sessions"], data["sessions_digest"] = overridden, placeSuspectsDigest(overridden)
	}
	s.auditDrivePlace(r, auditDrivePlaceWrite, d.ID, data)
	writeJSON(w, http.StatusOK, saved)
}

// handleDeleteDrivePlace removes the drive's place, whether or not it had one, and whatever the switch says: an admin
// can always clean up. The audit row is written only when a place was removed.
func (s *Server) handleDeleteDrivePlace(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "user drive")
	if !ok {
		return
	}
	ps, ok := s.cfg.Store.(store.DriveRunnerPlaceStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonDrivePlaceUnavailable, drivePlaceUnsupportedMsg)
		return
	}
	gone, err := ps.DeleteDriveRunnerPlace(r.Context(), id)
	if err != nil {
		writeServerError(w, r, "delete drive place", err)
		return
	}
	if gone != nil {
		s.auditDrivePlace(r, auditDrivePlaceDelete, id, map[string]any{"drive_id": id, "runner_id": gone.RunnerID, "runs_namespace": gone.RunsNamespace})
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleListDrivePlaces lists every place, sorted by drive id, whatever the switch says.
func (s *Server) handleListDrivePlaces(w http.ResponseWriter, r *http.Request) {
	ps, ok := s.cfg.Store.(store.DriveRunnerPlaceStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonDrivePlaceUnavailable, drivePlaceUnsupportedMsg)
		return
	}
	places, err := ps.DriveRunnerPlaces(r.Context(), nil)
	if err != nil {
		writeServerError(w, r, "list drive places", err)
		return
	}
	out := make([]types.DriveRunnerPlace, 0, len(places))
	for _, p := range places {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b types.DriveRunnerPlace) int { return strings.Compare(a.DriveID.String(), b.DriveID.String()) })
	writeJSON(w, http.StatusOK, map[string]any{"places": out})
}

// auditDrivePlace records one place change, targeting the drive.
func (s *Server) auditDrivePlace(r *http.Request, action string, drive uuid.UUID, data map[string]any) {
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), action, drive.String(), "success", mustJSON(data)))
}

// driveWriteTarget is the runner target a drive write is validated for: an administrator's pre-provisioned claim
// mounts on an organisation Kubernetes runner while features.org_runner_drives is on, whatever this deployment's own
// substrate is. Otherwise, and on a read error, it is this deployment's.
func (s *Server) driveWriteTarget(ctx context.Context, b types.DriveBackend) string {
	if b != types.DriveBackendK8sPVCStatic {
		return s.cfg.RunnerTarget
	}
	if on, err := s.orgRunnerDrivesOn(ctx); err != nil || !on {
		return s.cfg.RunnerTarget
	}
	return b.RunnerTarget()
}

// drivePlaceEditRefusal refuses a drive write that would leave a kept drive unable to hold its place: any backend but
// k8s_pvc_static, or a second place. It does not read the switch: a place holds while it is off. The store refuses
// the same write again under the drive's row lock (store.ErrDriveKept), for an edit that races a PUT.
func (s *Server) drivePlaceEditRefusal(ctx context.Context, d types.UserDrive) (int, string, string) {
	if d.ID == uuid.Nil || (d.Backend == types.DriveBackendK8sPVCStatic && d.AltBackend == "") {
		return 0, "", ""
	}
	ps, ok := s.cfg.Store.(store.DriveRunnerPlaceStore)
	if !ok {
		return 0, "", ""
	}
	places, err := ps.DriveRunnerPlaces(ctx, []uuid.UUID{d.ID})
	if err != nil {
		return http.StatusInternalServerError, reasonDrivePlaceUnavailable, "the drive's place could not be read; nothing was written"
	}
	if _, kept := places[d.ID]; kept {
		return http.StatusUnprocessableEntity, reasonDrivePlaceRefused, drivePlaceEditMsg(d)
	}
	return 0, "", ""
}

// drivePlaceEditMsg is the refusal of a backend change or a second place on a kept drive.
func drivePlaceEditMsg(d types.UserDrive) string {
	return fmt.Sprintf("drive %q is kept on an organisation runner; remove its place (DELETE /api/v1/drives/%s/place) before changing its backend or adding a second place", d.Name, d.ID)
}

// drivePlacedForPreview reports whether d has a place, whatever features.org_runner_drives says. A read error reads
// false, and the preview answers as it did before.
func (s *Server) drivePlacedForPreview(ctx context.Context, d types.UserDrive) bool {
	ps, ok := s.cfg.Store.(store.DriveRunnerPlaceStore)
	if !ok {
		return false
	}
	places, err := ps.DriveRunnerPlaces(ctx, []uuid.UUID{d.ID})
	_, placed := places[d.ID]
	return err == nil && placed
}
