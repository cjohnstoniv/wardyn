// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// Inputs to a run by reference (features.run_inputs): a caller uploads bytes once, names the id in POST /runs
// "inputs", and the server stages each into a memory-backed folder in the sandbox before the task starts
// (run_inputs_stage.go). The task's own cap (maxRunTaskLen) is not raised: the task is one argv string.
const (
	maxRunInputBytes        = 8 << 20
	maxRunInputsPerRun      = 4
	maxRunInputBytesPerRun  = 16 << 20
	maxUnboundRunInputs     = 32
	maxUnboundRunInputBytes = 64 << 20
	runInputUnboundTTL      = time.Hour
	defaultRunInputName     = "input"

	runInputsOffMsg       = "Run inputs are off: an admin turns on features.run_inputs in the site config"
	runInputsDelegatedMsg = "A portal's delegated token cannot give a run inputs"
	runInputsUnsupported  = "Inputs reach a background run's task in a container sandbox on this server only"
	runInputsSubstrateMsg = "Inputs are not supported on this server's Kubernetes sandboxes yet: use a Docker server, or pass the data another way"
	runInputsUnavailMsg   = "An input is not yours, is already used by a run, or has expired; upload it again"
)

var runInputNameRE = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$`)

func init() {
	registerSiteFeature(featureRunInputs, siteFeatureHook{available: func() bool { return true }})
}

func (s *Server) runInputStore() (store.RunInputStore, bool) {
	ris, ok := s.cfg.Store.(store.RunInputStore)
	return ris, ok
}

// substrateNamer is the orchestrator's answer to which local substrate a sandbox lands on.
type substrateNamer interface {
	SubstrateNameFor(ctx context.Context, executor string, class types.ConfinementClass) (string, error)
}

// stagingSubstrate is the one substrate name that can stage inputs: the Docker driver, whose runtimes (runc, gVisor,
// Kata) all repeat an exec. Any other name, known or not, refuses, so a substrate added later is refused until it is
// listed here with its own proof.
const stagingSubstrate = "docker"

// refSubstrateNamer is the orchestrator's answer to which substrate holds a created sandbox.
type refSubstrateNamer interface {
	SubstrateNameOfRef(ctx context.Context, ref string) (string, error)
}

// substrateStagesInputs reports whether a run of class, bound to executor ("" for none), lands on the Docker
// substrate. With no executor named it asks where the class routes by default, so an implicit choice is judged as an
// explicit one is, and a pool's pinned executor decides over the deployment's aggregate resolution. An answer that
// cannot be had, or a name that is not Docker, is a refusal. It is a pre-claim screen: refStagesInputs decides on the
// sandbox actually created.
func (s *Server) substrateStagesInputs(ctx context.Context, executor string, class types.ConfinementClass) bool {
	if s.cfg.Runner == nil {
		return false
	}
	if n, ok := s.cfg.Runner.(substrateNamer); ok {
		name, err := n.SubstrateNameFor(ctx, executor, class)
		return err == nil && name == stagingSubstrate
	}
	return s.cfg.Runner.Name() == stagingSubstrate
}

// refStagesInputs reports whether the sandbox ref, as created, is on the Docker substrate. Staging runs only on this
// answer, so a capability change between the pre-claim screen and the create, which can route the run elsewhere,
// ends the run before anything is staged into a container the task will not run in.
func (s *Server) refStagesInputs(ctx context.Context, ref string) bool {
	if s.cfg.Runner == nil {
		return false
	}
	if n, ok := s.cfg.Runner.(refSubstrateNamer); ok {
		name, err := n.SubstrateNameOfRef(ctx, ref)
		return err == nil && name == stagingSubstrate
	}
	return s.cfg.Runner.Name() == stagingSubstrate
}

// runInputsPlacementRefusal is the gate's answer for where the run would go: a pool that could place it on a
// registered runner, or on the Kubernetes substrate, or an unpooled run that routes to Kubernetes. A pool is judged
// by every target it could take, so create and preflight agree whatever run id the choice later hashes.
func (s *Server) runInputsPlacementRefusal(ctx context.Context, class types.ConfinementClass, place runPlacement) *runRefusal {
	if place.pooled {
		for _, t := range place.able(class) {
			if t.runnerID != nil {
				return runError(http.StatusUnprocessableEntity, reasonRunInputUnsupported, runInputsUnsupported)
			}
			if t.executor != stagingSubstrate {
				return runError(http.StatusUnprocessableEntity, reasonRunInputsSubstrate, runInputsSubstrateMsg)
			}
		}
		return nil
	}
	if !s.substrateStagesInputs(ctx, "", class) {
		return runError(http.StatusUnprocessableEntity, reasonRunInputsSubstrate, runInputsSubstrateMsg)
	}
	return nil
}

// handleUploadRunInput serves POST /run-inputs?name=<name>: the raw body is stored for its uploader alone.
func (s *Server) handleUploadRunInput(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "read site config", err)
		return
	}
	if !siteFeatureOn(sc, featureRunInputs) {
		writeErrorReason(w, http.StatusForbidden, reasonRunInputsOff, runInputsOffMsg)
		return
	}
	ris, ok := s.runInputStore()
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonRunInputsUnavail, "this store keeps no run inputs")
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = defaultRunInputName
	}
	if !runInputNameRE.MatchString(name) {
		writeErrorReason(w, http.StatusBadRequest, reasonRunInputNameInvalid, "name is 1 to 128 letters, digits, dots, dashes and underscores, and starts with a letter, digit, dash or underscore")
		return
	}
	data, ok := readCappedBody(w, r, maxRunInputBytes, "run input")
	if !ok {
		return
	}
	if len(data) == 0 {
		writeErrorReason(w, http.StatusBadRequest, reasonRunInputEmpty, "the run input is empty")
		return
	}
	sum := sha256.Sum256(data)
	actorType, owner := actorFromRequest(r)
	in, err := ris.InsertRunInput(ctx, store.RunInput{Owner: owner, Name: name, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
		ExpiresAt: s.cfg.Now().UTC().Add(runInputUnboundTTL)}, data, maxUnboundRunInputs, maxUnboundRunInputBytes)
	if errors.Is(err, store.ErrRunInputQuota) {
		writeErrorReason(w, http.StatusTooManyRequests, reasonRunInputQuota, "you hold the most run inputs no run has used yet; delete one or wait for it to expire")
		return
	}
	if err != nil {
		writeServerError(w, r, "store run input", err)
		return
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorType, owner, "run.input.upload", in.ID.String(), "success", mustJSON(map[string]any{"size": in.Size})))
	writeJSON(w, http.StatusCreated, client.RunInput{ID: in.ID, Name: in.Name, Size: in.Size, SHA256: in.SHA256, ExpiresAt: in.ExpiresAt})
}

// handleDeleteRunInput serves DELETE /run-inputs/{id}: the uploader's own input no run has used. Another person's,
// a used one and an unknown id are one answer.
func (s *Server) handleDeleteRunInput(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run input")
	if !ok {
		return
	}
	ris, ok := s.runInputStore()
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonRunInputsUnavail, "this store keeps no run inputs")
		return
	}
	actorType, owner := actorFromRequest(r)
	in, found, err := ris.DeleteRunInput(r.Context(), owner, id)
	if err != nil {
		writeServerError(w, r, "delete run input", err)
		return
	}
	if !found {
		writeErrorReason(w, http.StatusNotFound, reasonRunInputNotFound, "no such run input")
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorType, owner, "run.input.delete", id.String(), "success", mustJSON(map[string]any{"size": in.Size})))
	w.WriteHeader(http.StatusNoContent)
}

// runInputsRefusal is the create and preflight gate for a request naming inputs, answered before any lookup of an
// id. run carries the creator (CreatedBy) and the runner placement has already bound (RunnerID).
func (s *Server) runInputsRefusal(ctx context.Context, req createRunRequest, run types.AgentRun, place runPlacement) *runRefusal {
	if len(req.Inputs) == 0 {
		return nil
	}
	if delegatedRequest(ctx) {
		return runError(http.StatusForbidden, reasonRunInputsDelegated, runInputsDelegatedMsg)
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return runServerError("read site config", err)
	}
	if !siteFeatureOn(sc, featureRunInputs) {
		return runError(http.StatusUnprocessableEntity, reasonRunInputsOff, runInputsOffMsg)
	}
	ids := map[uuid.UUID]bool{}
	for _, id := range req.Inputs {
		ids[id] = true
	}
	if len(req.Inputs) > maxRunInputsPerRun || len(ids) != len(req.Inputs) {
		return runError(http.StatusUnprocessableEntity, reasonRunInputInvalid, "A run takes at most 4 different inputs")
	}
	if req.Interactive || (req.MachineKind != "" && req.MachineKind != "container") || req.RunnerID != "" || req.RunnerPoolID != "" ||
		strings.TrimSpace(req.Task) == "" {
		return runError(http.StatusUnprocessableEntity, reasonRunInputUnsupported, runInputsUnsupported)
	}
	if refusal := s.runInputsPlacementRefusal(ctx, run.ConfinementClass, place); refusal != nil {
		return refusal
	}
	ris, ok := s.runInputStore()
	if !ok {
		return runError(http.StatusNotImplemented, reasonRunInputsUnavail, "this store keeps no run inputs")
	}
	got, err := ris.GetRunInputsUnbound(ctx, run.CreatedBy, req.Inputs)
	if err != nil {
		return runServerError("read run inputs", err)
	}
	if len(got) != len(req.Inputs) {
		return runError(http.StatusUnprocessableEntity, reasonRunInputUnavailable, runInputsUnavailMsg)
	}
	var total int64
	names := map[string]bool{}
	for _, in := range got {
		total += in.Size
		names[in.Name] = true
	}
	if total > maxRunInputBytesPerRun {
		return runError(http.StatusUnprocessableEntity, reasonRunInputInvalid, "A run's inputs total at most 16 MiB")
	}
	if len(names) != len(got) {
		return runError(http.StatusUnprocessableEntity, reasonRunInputNameDup, "Two of the run's inputs have the same name")
	}
	return nil
}

// writeRunInputUnavailable answers a run insert that found a named input taken or expired since the gate.
func writeRunInputUnavailable(w http.ResponseWriter) {
	writeErrorReason(w, http.StatusUnprocessableEntity, reasonRunInputUnavailable, runInputsUnavailMsg)
}
