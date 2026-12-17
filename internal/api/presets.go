// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Launch presets (#1143, migration 0087): an admin-managed, named, versioned
// bundle of existing POST /runs fields that a launcher names instead of
// sending the whole spec. The server expands a preset into the equivalent
// explicit request BEFORE any create-path gate runs, so a preset carries no
// capability of its own: the caller's ceiling, capabilities, owner-scoped
// secrets and drive apply exactly as they would to the explicit body.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

type presetRequest = client.PresetRequest

const maxPresetDescriptionLen = 1000

// presetNameRE: lowercase letters and digits joined by single hyphens, the
// shape a launcher can put in a URL path and a CI file without quoting.
var presetNameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

const maxPresetNameLen = 63

// presetLaunchFields are the create-run fields a caller may set alongside
// `preset` — the per-launch half (title, task, correlation_id, client,
// environment, the wall preset) and the preset reference itself. A stored
// preset may carry none of them.
var presetLaunchFields = map[string]bool{"title": true, "task": true, "correlation_id": true, "client": true, "environment": true, "preset": true, "preset_version": true, "wall_preset": true}

// mountPresetRoutes registers /presets. Reads are open to any signed-in
// person, narrowed to the presets their user type may launch; writes are
// operatorOnly for the stored-policy reason (routes.go): a preset is
// selectable CONTENT.
func (s *Server) mountPresetRoutes(r, operatorOnly chi.Router) {
	r.Get("/presets", s.handleListPresets)
	r.Get("/presets/{name}", s.handleGetPreset)
	operatorOnly.Put("/presets/{name}", s.handlePutPreset)
	operatorOnly.Delete("/presets/{name}", s.handleDeletePreset)
}

// setRunFields names, by JSON key, every field of req that is not its zero
// value.
func setRunFields(req createRunRequest) []string {
	v := reflect.ValueOf(req)
	var out []string
	for i := range v.NumField() {
		if !v.Field(i).IsZero() {
			name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
			out = append(out, name)
		}
	}
	return out
}

// presetOpenTo reports whether the caller may list and read p: every
// preset for an admin, otherwise one open to every type or to theirs.
func (s *Server) presetOpenTo(r *http.Request, p types.LaunchPreset) bool {
	return s.isOperator(r.Context()) || len(p.UserTypes) == 0 || slices.Contains(p.UserTypes, runCreatorUserType(r.Context()))
}

// presetView decodes a stored row into its wire shape.
func presetView(p types.LaunchPreset) (client.Preset, error) {
	out := client.Preset{
		Name: p.Name, Version: p.Version, Description: p.Description, UserTypes: p.UserTypes,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt, CreatedBy: p.CreatedBy, UpdatedBy: p.UpdatedBy,
	}
	if out.UserTypes == nil {
		out.UserTypes = []string{}
	}
	dec := json.NewDecoder(bytes.NewReader(p.Request))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out.Request); err != nil {
		return client.Preset{}, fmt.Errorf("stored preset %q: %w", p.Name, err)
	}
	return out, nil
}

// presetReadView is presetView for a read: a legacy request's repository URLs
// are served without their credential. A launch reads presetView, so the door
// still refuses such a row.
func presetReadView(p types.LaunchPreset) (client.Preset, error) {
	p.Request = redactRepoURLsInJSON(p.Request)
	return presetView(p)
}

// presetForRead is presetReadView with the redaction every policy read applies to
// the stored inline_policy, and the same for policy_overlay, for the two reads a
// member reaches. Launch and the write answers keep the unredacted view.
func (s *Server) presetForRead(r *http.Request, p types.LaunchPreset) (client.Preset, error) {
	v, err := presetReadView(p)
	tier := s.specReadTierFor(r.Context())
	if err == nil && v.Request.InlinePolicy != nil {
		spec := redactSpecForRead(*v.Request.InlinePolicy, tier)
		v.Request.InlinePolicy = &spec
	}
	if err == nil {
		v.Request.PolicyOverlay = redactPresetOverlay(v.Request.PolicyOverlay, tier)
	}
	return v, err
}

// overlayOperatorKeys are the policy_overlay keys whose values redactSpecForRead strips for a reader
// below the super admin tier: the same details, by the same code, as in an inline_policy. A security
// admin loses only the first (a mount's host path); a member loses all three.
var overlayOperatorKeys = []string{"workspace_mounts", "eligible_grants", "llm_inspection"}

// redactOverlayValue is one overlay value after redactSpecForRead at tier, or nil when it does not decode.
func redactOverlayValue(key string, raw json.RawMessage, tier specReadTier) json.RawMessage {
	var spec types.RunPolicySpec
	one, err := json.Marshal(map[string]json.RawMessage{key: raw})
	if err != nil || json.Unmarshal(one, &spec) != nil {
		return nil
	}
	out, err := json.Marshal(redactSpecForRead(spec, tier))
	var redacted map[string]json.RawMessage
	if err != nil || json.Unmarshal(out, &redacted) != nil {
		return nil
	}
	return redacted[key]
}

// redactPresetOverlay is a stored policy_overlay as a reader may see it. A super admin (the preset's
// author) gets it as stored; anyone else gets the details of the keys above that their tier may not
// read redacted exactly as an inline_policy's would be. A value that does not decode as its key's type
// is dropped rather than guessed at.
func redactPresetOverlay(overlay json.RawMessage, tier specReadTier) json.RawMessage {
	if tier == specReadFull || len(overlay) == 0 {
		return overlay
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(overlay, &fields) != nil {
		return nil
	}
	for k, raw := range fields {
		i := slices.IndexFunc(overlayOperatorKeys, func(o string) bool { return strings.EqualFold(k, o) })
		if i < 0 || (tier == specReadSecurity && i != 0) {
			continue
		}
		if v := redactOverlayValue(overlayOperatorKeys[i], raw, tier); v != nil {
			fields[k] = v
		} else {
			delete(fields, k)
		}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return out
}

func (s *Server) handleListPresets(w http.ResponseWriter, r *http.Request) {
	list, err := s.cfg.Store.ListLaunchPresets(r.Context())
	if err != nil {
		writeServerError(w, r, "list presets", err)
		return
	}
	doc := client.PresetsDocument{Presets: []client.Preset{}}
	for _, p := range list {
		if !s.presetOpenTo(r, p) {
			continue
		}
		v, err := s.presetForRead(r, p)
		if err != nil {
			writeServerError(w, r, "decode preset", err)
			return
		}
		doc.Presets = append(doc.Presets, v)
	}
	writeJSON(w, http.StatusOK, doc)
}

// handleGetPreset answers 404 for a preset the caller's type may not launch,
// exactly as for one that does not exist: the list leaves it out, so the read
// by name must too.
func (s *Server) handleGetPreset(w http.ResponseWriter, r *http.Request) {
	p, err := s.cfg.Store.GetLaunchPreset(r.Context(), chi.URLParam(r, "name"))
	if errors.Is(err, store.ErrNotFound) || err == nil && !s.presetOpenTo(r, p) {
		writeErrorReason(w, http.StatusNotFound, reasonPresetNotFound, "preset not found")
		return
	}
	if err != nil {
		writeServerError(w, r, "get preset", err)
		return
	}
	v, err := s.presetForRead(r, p)
	if err != nil {
		writeServerError(w, r, "decode preset", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// validatePresetRequest checks a preset write and writes its own 400. It
// checks what can be known without a caller: the name, the description, the
// user types named, and that the stored request is a well-formed create-run
// body carrying no per-launch field and holding the run contract's shape and
// availability checks, as a document does at the import door. Everything else
// is the create path's, at launch, under the launching caller.
func (s *Server) validatePresetRequest(w http.ResponseWriter, r *http.Request, name string, req presetRequest) bool {
	if len(name) > maxPresetNameLen || !presetNameRE.MatchString(name) {
		writeErrorReason(w, http.StatusBadRequest, reasonPresetRequestInvalid, fmt.Sprintf(
			"preset name must be lowercase letters and digits joined by single hyphens, at most %d characters", maxPresetNameLen))
		return false
	}
	if utf8.RuneCountInString(req.Description) > maxPresetDescriptionLen || !runFieldCharsAllowed(req.Description, true) {
		writeErrorReason(w, http.StatusBadRequest, reasonPresetRequestInvalid, fmt.Sprintf(
			"description must be at most %d characters, with no control characters", maxPresetDescriptionLen))
		return false
	}
	if bad := slices.DeleteFunc(setRunFields(req.Request), func(f string) bool { return !presetLaunchFields[f] }); len(bad) > 0 {
		writeErrorReason(w, http.StatusBadRequest, reasonPresetRequestInvalid, fmt.Sprintf(
			"request.%s is set per launch, so a preset cannot carry it", bad[0]))
		return false
	}
	// The overlay is walked here as it is at launch, so a preset the launch would refuse every time
	// is refused once, at the admin's write.
	if presetRunModeRefusal(req.Request).write(s, w, r) || s.presetContractRefusal(req.Request).write(s, w, r) ||
		policyOverlayRefusal(req.Request).write(s, w, r) {
		return false
	}
	if paths := documentAvailabilityRefusal(req.Request); len(paths) > 0 {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonRequestFieldUnavailable, fmt.Sprintf(
			"request.%s is not available on this server yet, so it cannot be stored in a preset.", paths[0]))
		return false
	}
	if msg := agentRequirementError(req.Request); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonPresetRequestInvalid, "request: "+msg)
		return false
	}
	if _, ok := parseConfinementClass(req.Request.ConfinementClass); !ok {
		writeErrorReason(w, http.StatusBadRequest, reasonPresetRequestInvalid, fmt.Sprintf("request: unknown confinement_class %q", req.Request.ConfinementClass))
		return false
	}
	// A gated api_key grant the stored preset already carries is left alone by a write that does not
	// change it: only a grant this write adds or changes is refused.
	held := s.storedPresetGrants(r, name)
	if req.Request.InlinePolicy != nil {
		if err := validateAuthoredPolicySpecHolding(*req.Request.InlinePolicy, held); err != nil {
			writeErrorReason(w, http.StatusBadRequest, specRefusalReason(err, reasonPresetRequestInvalid), "request: invalid inline_policy: "+err.Error())
			return false
		}
		if s.ruleUIAppCallersHTTP(w, r, *req.Request.InlinePolicy) {
			return false
		}
	}
	// The overlay's UI apps are ruled too: it is checked below only for its gated keys.
	if err := s.ruleUIAppCallerApps(r.Context(), uiAppsOfRawOverlay(req.Request.PolicyOverlay)); err != nil {
		return !uiAppCallerRefusal(err).write(s, w, r)
	}
	if err := authoredAPIKeyApprovalRefusal(rawEligibleGrants(req.Request.PolicyOverlay), held); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonPresetRequestInvalid, "request: invalid policy_overlay: "+err.Error())
		return false
	}
	if !s.validateRunTextFields(w, req.Request) {
		return false
	}
	if len(req.UserTypes) == 0 {
		return true
	}
	known, err := s.cfg.Store.ListUserTypes(r.Context())
	if err != nil {
		writeServerError(w, r, "list user types", err)
		return false
	}
	for _, t := range req.UserTypes {
		if !slices.ContainsFunc(known, func(k types.UserType) bool { return k.ID == t }) {
			writeErrorReason(w, http.StatusBadRequest, reasonPresetRequestInvalid, fmt.Sprintf("user type %q does not exist", t))
			return false
		}
	}
	return true
}

// storedPresetGrants is the eligible_grants the stored preset called name carries in its
// inline_policy and policy_overlay, nil when there is none or it does not read.
func (s *Server) storedPresetGrants(r *http.Request, name string) []types.GrantSpec {
	p, err := s.cfg.Store.GetLaunchPreset(r.Context(), name)
	if err != nil {
		return nil
	}
	v, err := presetReadView(p)
	if err != nil {
		return nil
	}
	var held []types.GrantSpec
	if v.Request.InlinePolicy != nil {
		held = append(held, v.Request.InlinePolicy.EligibleGrants...)
	}
	return append(held, rawEligibleGrants(v.Request.PolicyOverlay)...)
}

// handlePutPreset creates or replaces a preset by name. A body identical to
// the stored row writes nothing and keeps the version, so no audit row
// either; every write that lands is audited with the request it stored, which
// is the only record of what an older version (a run's preset_version)
// contained once the row has moved on.
func (s *Server) handlePutPreset(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	var req presetRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if !s.validatePresetRequest(w, r, name, req) {
		return
	}
	raw, err := json.Marshal(req.Request)
	if err != nil {
		writeServerError(w, r, "encode preset", err)
		return
	}
	slices.Sort(req.UserTypes)
	saved, write, err := s.cfg.Store.PutLaunchPreset(r.Context(), types.LaunchPreset{
		Name: name, Description: req.Description, UserTypes: slices.Compact(req.UserTypes),
		Request: raw, CreatedBy: principalFromRequest(r),
	})
	if err != nil {
		writeServerError(w, r, "put preset", err)
		return
	}
	status := http.StatusOK
	if write != store.PresetUnchanged {
		action := "preset.update"
		if write == store.PresetCreated {
			action, status = "preset.create", http.StatusCreated
		}
		s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
			action, saved.Name, "success", mustJSON(map[string]any{
				"version": saved.Version, "user_types": saved.UserTypes, "request": saved.Request,
			})))
	}
	v, err := presetReadView(saved)
	if err != nil {
		writeServerError(w, r, "decode preset", err)
		return
	}
	writeJSON(w, status, v)
}

// handleDeletePreset removes a preset. Runs launched from it keep their
// preset and preset_version.
func (s *Server) handleDeletePreset(w http.ResponseWriter, r *http.Request) {
	p, err := s.cfg.Store.DeleteLaunchPreset(r.Context(), chi.URLParam(r, "name"))
	if notFoundIf(w, err, "preset", reasonPresetNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "delete preset", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"preset.delete", p.Name, "success", mustJSON(map[string]any{"version": p.Version})))
	w.WriteHeader(http.StatusNoContent)
}

// decodeRunRequest is the create-run body decode both doors share (POST /runs
// and /runs/preflight): the strict decode, then the preset expansion, so every
// gate after it sees the explicit request a preset stands for and nothing
// else. Writes its own error and returns false once it has responded.
func (s *Server) decodeRunRequest(w http.ResponseWriter, r *http.Request, req *createRunRequest) bool {
	if !decodeStrict(w, r, req) {
		return false
	}
	if !s.expandRunPreset(w, r, req) {
		return false
	}
	recordAskedRequest(r, *req)
	// A runner id in braces, urn:uuid: or 32-hex form parses but is not the form the revoke pass and the
	// sweep match on a queued run, so it is queued in the canonical one. An id that does not parse is left
	// for the placement gate to refuse.
	if id, err := uuid.Parse(req.RunnerID); err == nil {
		req.RunnerID = id.String()
	}
	if s.multiAgentTasksOffRefusal(*req).write(s, w, r) {
		return false
	}
	// After the preset, which can bring its own request: a new client's carriers
	// are refused or projected onto the legacy fields here, before any gate reads them.
	return !applyRunMode(req).write(s, w, r)
}

// expandRunPreset replaces a preset launch with the stored request, keeping
// only the caller's per-launch title, task and wall preset, and stamps the preset name and
// the version it expanded. A preset the caller's type may not launch answers
// the same 422 as an unknown one.
func (s *Server) expandRunPreset(w http.ResponseWriter, r *http.Request, req *createRunRequest) bool {
	if req.Preset == "" {
		if req.PresetVersion != 0 {
			writeErrorReason(w, http.StatusBadRequest, reasonPresetVersionNoName, "preset_version needs preset")
			return false
		}
		return true
	}
	if extra := slices.DeleteFunc(setRunFields(*req), func(f string) bool { return presetLaunchFields[f] }); len(extra) > 0 {
		writeErrorReason(w, http.StatusBadRequest, reasonPresetField, fmt.Sprintf(
			"%s cannot be combined with a preset: a preset launch sets only title, task and wall_preset", extra[0]))
		return false
	}
	p, err := s.cfg.Store.GetLaunchPreset(r.Context(), req.Preset)
	if errors.Is(err, store.ErrNotFound) || err == nil && !s.presetLaunchOpenTo(r, p) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonPresetUnknown, fmt.Sprintf(
			"preset %q does not exist or is not open to you", req.Preset))
		return false
	}
	if err != nil {
		writeServerError(w, r, "get preset", err)
		return false
	}
	if req.PresetVersion != 0 && req.PresetVersion != p.Version {
		writeErrorReason(w, http.StatusConflict, reasonPresetVersionMoved, fmt.Sprintf(
			"preset %q is at version %d, not %d", p.Name, p.Version, req.PresetVersion))
		return false
	}
	v, err := presetView(p)
	if err != nil {
		writeServerError(w, r, "decode preset", err)
		return false
	}
	if presetRunModeRefusal(v.Request).write(s, w, r) {
		return false
	}
	title, task, correlation, wall := req.Title, req.Task, req.CorrelationID, req.WallPreset
	runClient, runEnvironment := req.Client, req.Environment
	*req = v.Request
	req.Title, req.Task, req.CorrelationID, req.WallPreset = title, task, correlation, wall
	req.Client, req.Environment = runClient, runEnvironment
	req.Preset, req.PresetVersion = p.Name, p.Version
	return true
}
