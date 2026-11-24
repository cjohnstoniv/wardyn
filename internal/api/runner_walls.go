// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Walls for a runner (#3860): one narrow-only walls document per registered runner, binding every run placed
// on it. A person's runner's walls are its owner's, on /me/runners/{id}/walls; an organisation's runner's are
// the security tier's, on /runners/{id}/walls. The seal re-asserts them beside the run owner's own walls
// (runnerWallsSealLayer), dispatch reads their recording floor (wallsRecordingFloor), and an egress approval
// of a host they deny is refused (innerWallsAdmitApproval).

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	auditRunnerWallsSet    = "runner.walls.set"
	auditRunnerWallsDelete = "runner.walls.delete"

	runnerWallsVersionMsg = "The runner's walls are at another version. Reload them and try again."
)

// runnerWallsEnforced is every walls knob a runner's walls may name: the ones the seal re-asserts
// (wallsSealLayer) and the recording floor dispatch reads. runnerWallsRefused is every other walls knob,
// refused at the write because nothing enforces it for a runner yet. Together they are every json name of
// PersonalWallsSpec and PersonalWallsPushRules (types.PersonalWallsSpec, types.PersonalWallsPushRules).
var (
	runnerWallsEnforced = []string{"denied_domains", "desktop", "withheld_grants", "push_rules.deny_all", "recording"}
	runnerWallsRefused  = []string{"allowed_domains", "allow_all_egress", "first_use_approval", "min_confinement_class",
		"azure_devops_capabilities", "github_capabilities", "tool_rules", "push_rules.deny_paths", "auto_stop_after_sec"}
)

// runnerReader is the one runner read the walls doors and the approval projection need.
type runnerReader interface {
	GetRunner(ctx context.Context, id uuid.UUID) (types.Runner, error)
}

// runnerWallsDoc is the GET answer: the stored walls with the version a write must name, or {spec: {}}
// when none are saved.
type runnerWallsDoc struct {
	Spec      types.PersonalWallsSpec `json:"spec"`
	Version   int64                   `json:"version,omitempty"`
	UpdatedAt *time.Time              `json:"updated_at,omitempty"`
}

// runnerWallsWrite is the PUT body: the whole walls document and the version it replaces (0 when none
// are saved).
type runnerWallsWrite struct {
	Spec    types.PersonalWallsSpec `json:"spec"`
	Version int64                   `json:"version"`
}

func (s *Server) handleGetMyRunnerWalls(w http.ResponseWriter, r *http.Request) {
	s.getRunnerWalls(w, r, false)
}
func (s *Server) handlePutMyRunnerWalls(w http.ResponseWriter, r *http.Request) {
	s.putRunnerWalls(w, r, false)
}
func (s *Server) handleDeleteMyRunnerWalls(w http.ResponseWriter, r *http.Request) {
	s.deleteRunnerWalls(w, r, false)
}
func (s *Server) handleGetOrgRunnerWalls(w http.ResponseWriter, r *http.Request) {
	s.getRunnerWalls(w, r, true)
}
func (s *Server) handlePutOrgRunnerWalls(w http.ResponseWriter, r *http.Request) {
	s.putRunnerWalls(w, r, true)
}
func (s *Server) handleDeleteOrgRunnerWalls(w http.ResponseWriter, r *http.Request) {
	s.deleteRunnerWalls(w, r, true)
}

// runnerWallsTarget is the runner a walls request names, when the caller's route may reach it: on the
// person route a person's runner the signed-in caller owns, on the organisation route an organisation's
// runner. Any other runner, and an absent one, gets the same 404, so a refusal never says whose runner it
// is, and nothing is read or written. ok=false: the answer is written.
func (s *Server) runnerWallsTarget(w http.ResponseWriter, r *http.Request, org bool) (store.RunnerWallsStore, types.Runner, bool) {
	ws, okWalls := s.cfg.Store.(store.RunnerWallsStore)
	rs, okRunners := s.cfg.Store.(runnerReader)
	if !okWalls || !okRunners {
		writeErrorReason(w, http.StatusNotImplemented, reasonRunnerRegistrationUnavailable, "This deployment keeps no walls for runners.")
		return nil, types.Runner{}, false
	}
	id, ok := parseIDParam(w, r, "id", "runner")
	if !ok {
		return nil, types.Runner{}, false
	}
	row, err := rs.GetRunner(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeServerError(w, r, "read the runner", err)
		return nil, types.Runner{}, false
	}
	reach := row.OwnerKind == types.RunnerOwnerOrg
	if !org {
		person := wallsPerson(r.Context())
		reach = !reach && person != "" && row.Owner == person
	}
	if err != nil || !reach {
		writeErrorReason(w, http.StatusNotFound, reasonRunnerNotFound, "runner not found")
		return nil, types.Runner{}, false
	}
	return ws, row, true
}

// getRunnerWalls answers the runner's walls: {spec, version, updated_at}, or {spec: {}} when none are saved.
func (s *Server) getRunnerWalls(w http.ResponseWriter, r *http.Request, org bool) {
	ws, row, ok := s.runnerWallsTarget(w, r, org)
	if !ok {
		return
	}
	doc, found, err := ws.GetRunnerWalls(r.Context(), row.ID)
	if err != nil {
		writeServerError(w, r, "read the runner's walls", err)
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, runnerWallsDoc{})
		return
	}
	at := doc.UpdatedAt.UTC()
	writeJSON(w, http.StatusOK, runnerWallsDoc{Spec: doc.Spec, Version: doc.Version, UpdatedAt: &at})
}

// putRunnerWalls replaces the runner's walls with the body's spec, whole, at the version it names. The walls
// must pass the walls rules (validatePersonalWalls, 400) and name only knobs a runner's walls enforce (422).
func (s *Server) putRunnerWalls(w http.ResponseWriter, r *http.Request, org bool) {
	ws, row, ok := s.runnerWallsTarget(w, r, org)
	if !ok {
		return
	}
	var body runnerWallsWrite
	if !decodeStrict(w, r, &body) {
		return
	}
	if err := validatePersonalWalls(body.Spec); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonWallsInvalid, "invalid walls: "+err.Error())
		return
	}
	if field := runnerWallsUnenforcedField(body.Spec); field != "" {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonRunnerWallsUnenforced, field+": walls for a runner bind a run when it "+
			"starts on that runner, so they can deny sites, block desktop directions, keep credentials out, refuse every push and "+
			"raise the recording level; "+field+" can't be set here yet. Set it in your own walls or in the policy.")
		return
	}
	version, err := ws.PutRunnerWalls(r.Context(), row.ID, body.Spec, principalFromRequest(r), body.Version)
	if errors.Is(err, store.ErrConflict) {
		writeErrorReason(w, http.StatusConflict, reasonRunnerWallsConflict, runnerWallsVersionMsg)
		return
	}
	if err != nil {
		writeServerError(w, r, "write the runner's walls", err)
		return
	}
	data := wallsAuditData(body.Spec)
	data["version"] = version
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), auditRunnerWallsSet,
		row.ID.String(), "success", mustJSON(data)))
	writeJSON(w, http.StatusOK, runnerWallsDoc{Spec: body.Spec, Version: version})
}

// deleteRunnerWalls removes the runner's walls at ?version (204). Walls at another version, or none, are 409.
func (s *Server) deleteRunnerWalls(w http.ResponseWriter, r *http.Request, org bool) {
	ws, row, ok := s.runnerWallsTarget(w, r, org)
	if !ok {
		return
	}
	version, err := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
	if err != nil || version <= 0 {
		writeErrorReason(w, http.StatusBadRequest, reasonWallsInvalid, "Name the version to delete with ?version=<n>, a positive integer.")
		return
	}
	err = ws.DeleteRunnerWalls(r.Context(), row.ID, version)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusConflict, reasonRunnerWallsConflict, runnerWallsVersionMsg)
		return
	}
	if err != nil {
		writeServerError(w, r, "remove the runner's walls", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), auditRunnerWallsDelete,
		row.ID.String(), "success", mustJSON(map[string]any{"knobs": []string{}, "version": version})))
	w.WriteHeader(http.StatusNoContent)
}

// runnerWallsUnenforcedField is the first knob of runnerWallsRefused that sp names, "" when it names none.
func runnerWallsUnenforcedField(sp types.PersonalWallsSpec) string {
	named := map[string]json.RawMessage{}
	_ = json.Unmarshal(mustJSON(sp), &named)
	push := map[string]json.RawMessage{}
	if raw, ok := named["push_rules"]; ok {
		_ = json.Unmarshal(raw, &push)
	}
	for _, field := range runnerWallsRefused {
		if sub, ok := strings.CutPrefix(field, "push_rules."); ok {
			if _, set := push[sub]; set {
				return field
			}
		} else if _, set := named[field]; set {
			return field
		}
	}
	return ""
}

// runnerWalls is the walls of the runner run is placed on: none for a run with no registered runner (a
// remote run, or one on a remote-hosted pool runner), a store that keeps no runner walls, or a runner with
// none saved. An error means they cannot be read.
func (s *Server) runnerWalls(ctx context.Context, run types.AgentRun) (types.PersonalWallsSpec, bool, error) {
	if run.RunnerID == nil {
		return types.PersonalWallsSpec{}, false, nil
	}
	ws, ok := s.cfg.Store.(store.RunnerWallsStore)
	if !ok {
		return types.PersonalWallsSpec{}, false, nil
	}
	doc, found, err := ws.GetRunnerWalls(ctx, *run.RunnerID)
	if err != nil {
		return types.PersonalWallsSpec{}, false, err
	}
	return doc.Spec, found, nil
}

// runnerWallsReadError is a read of the walls of the run's runner that failed, kept apart from a failed read
// of the person's walls so the refusal names what could not be read (recordingFloorReadFailure).
type runnerWallsReadError struct{ err error }

func (e *runnerWallsReadError) Error() string { return "read the runner's walls: " + e.err.Error() }
func (e *runnerWallsReadError) Unwrap() error { return e.err }

func runnerWallsProvenance(id uuid.UUID) policyref.Provenance {
	return policyref.Provenance{Layer: policyref.LayerRunnerWalls, Name: id.String()}
}

// runnerWallsSealLayer is the walls of the run's runner as a seal layer, built as the owner's walls' is
// (wallsSealLayer). A run with no registered runner, or a runner with no walls, has none. Walls that cannot
// be read seal the run to no egress and no credential, as the owner's unread walls do.
func (s *Server) runnerWallsSealLayer(ctx context.Context, run types.AgentRun) []sealLayer {
	walls, found, err := s.runnerWalls(ctx, run)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: read the walls of the run's runner at the seal; the run is sealed to no egress",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		off := false
		return []sealLayer{{rec: runnerWallsProvenance(*run.RunnerID), egress: types.CeilingOverlay{AllowedDomains: &[]string{}, AllowAllEgress: &off},
			grants: &[]types.GrantSpec{}}}
	}
	if !found {
		return nil
	}
	return wallsSealLayer(runnerWallsProvenance(*run.RunnerID), walls)
}

// innerWallsAdmitApproval is the bound the rules of the run's agents and the walls of the run's runner put on
// an egress approval of host, whoever decides: a host either denies is not admitted. Neither lives in the
// stores wallsDenyHosts asks about, so it runs on every store. Rules or walls that cannot be read refuse the
// approve (500). ok=false: the answer is written and the approval stays pending.
func (s *Server) innerWallsAdmitApproval(w http.ResponseWriter, r *http.Request, run types.AgentRun, host string) bool {
	if s.agentRulesKept() {
		ids, err := s.runHarnessIDs(r.Context(), run)
		var rules []types.AgentRules
		if err == nil {
			rules, err = s.agentRulesFor(r.Context(), ids)
		}
		if err != nil {
			writeServerError(w, r, "read the run's agent rules", err)
			return false
		}
		for _, rule := range rules {
			if d := rule.Spec.DeniedDomains; d != nil && ceilingDenies(*d, host) {
				_, whoStart := agentRulesLabel(rule.Harness)
				writeErrorReason(w, http.StatusForbidden, reasonAgentRulesHost, whoStart+" block "+host+" for this run. Ask a security admin to change them.")
				return false
			}
		}
	}
	walls, _, err := s.runnerWalls(r.Context(), run)
	if err != nil {
		writeServerError(w, r, "read the walls of the run's runner", err)
		return false
	}
	if d := walls.DeniedDomains; d != nil && ceilingDenies(*d, host) {
		writeErrorReason(w, http.StatusForbidden, reasonRunnerWallsHost, "The walls of the runner this run is on block "+host+", so no approval can admit it.")
		return false
	}
	return true
}

// wallsBlockCheck is one layer's verdict on a host for one run, in the approve gate's order.
type wallsBlockCheck struct {
	layer  string
	name   string
	policy *policyref.Ref
	runner *types.WallsBlockRunner
	denies func(host string) bool
}

// runWallsBlocks reads every layer that can refuse an approve of a host on run, in admitApprovalBounds' order:
// the boundary (boundaryAdmitApproval), each captured restriction (restrictionAdmitApproval's denied-or-outside
// test), the run's no-network preset, the agent rules of the run's agents, the runner's walls, and then, only
// when wallsDenyHosts says the store keeps walls or presets, the run owner's walls and the preset's denied list
// (wallsAdmitApproval returns before those two otherwise). A layer that cannot be read is left out, so the row
// stays unmarked by it and the approve still refuses on its own.
func (s *Server) runWallsBlocks(ctx context.Context, runID uuid.UUID) []wallsBlockCheck {
	if s.cfg.Store == nil {
		return nil
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		return nil
	}
	var checks []wallsBlockCheck
	if b, err := s.governanceBoundary(ctx); err == nil && b.HardLimits() {
		checks = append(checks, wallsBlockCheck{layer: types.WallsBlockBoundary,
			policy: policyref.Layered(policyref.Project(policyref.SourceDeployment, "", b.Contact)),
			denies: func(host string) bool { return !boundaryAdmitsHost(b, host) }})
	}
	if rs, ok := s.restrictionStore(); ok && len(run.RestrictionIDs) > 0 {
		if list, err := rs.GetRestrictionsByID(ctx, run.RestrictionIDs); err == nil {
			for _, rst := range list {
				spec := rst.Spec
				// The denied-or-outside test of restrictionAdmitApproval.
				checks = append(checks, wallsBlockCheck{layer: types.WallsBlockUnit,
					policy: policyref.Layered(policyref.Project(policyref.SourceUnit, rst.Name, rst.Contact)),
					denies: func(host string) bool {
						denied := spec.DeniedDomains != nil && ceilingDenies(*spec.DeniedDomains, host)
						outside := spec.AllowedDomains != nil && !ceilingDenies(*spec.AllowedDomains, host)
						return denied || outside
					}})
			}
		}
	}
	if noNetworkPreset(run.WallPreset) {
		checks = append(checks, wallsBlockCheck{layer: types.WallsBlockPreset, denies: func(string) bool { return true }})
	}
	checks = append(checks, s.innerWallsBlocks(ctx, run)...)
	if !s.wallsDenyHosts() {
		return checks
	}
	if spec, err := s.personalWalls(ctx, run.CreatedBy); err == nil && spec.DeniedDomains != nil {
		checks = append(checks, denyCheck(types.WallsBlockOwn, *spec.DeniedDomains))
	}
	if p := run.WallPreset; p != nil && p.Spec.DeniedDomains != nil {
		checks = append(checks, denyCheck(types.WallsBlockPreset, *p.Spec.DeniedDomains))
	}
	return checks
}

// innerWallsBlocks is the agent rules' and the runner walls' checks of runWallsBlocks, read as
// innerWallsAdmitApproval reads them.
func (s *Server) innerWallsBlocks(ctx context.Context, run types.AgentRun) []wallsBlockCheck {
	var checks []wallsBlockCheck
	if s.agentRulesKept() {
		var rules []types.AgentRules
		if ids, err := s.runHarnessIDs(ctx, run); err == nil {
			rules, _ = s.agentRulesFor(ctx, ids)
		}
		for _, rule := range rules {
			if d := rule.Spec.DeniedDomains; d != nil {
				c := denyCheck(types.WallsBlockAgentRules, *d)
				c.name = agentDisplay(rule.Harness)
				checks = append(checks, c)
			}
		}
	}
	walls, found, err := s.runnerWalls(ctx, run)
	if err != nil || !found || walls.DeniedDomains == nil {
		return checks
	}
	rs, ok := s.cfg.Store.(runnerReader)
	if !ok {
		return checks
	}
	row, err := rs.GetRunner(ctx, *run.RunnerID)
	if err != nil {
		return checks
	}
	c := denyCheck(types.WallsBlockRunnerLayer, *walls.DeniedDomains)
	c.runner = &types.WallsBlockRunner{ID: row.ID, Name: row.Name, OwnerKind: row.OwnerKind, Owner: row.Owner}
	if row.OwnerKind == types.RunnerOwnerOrg {
		c.runner.Owner = ""
	}
	return append(checks, c)
}

func denyCheck(layer string, deny []string) wallsBlockCheck {
	return wallsBlockCheck{layer: layer, denies: func(host string) bool { return ceilingDenies(deny, host) }}
}
