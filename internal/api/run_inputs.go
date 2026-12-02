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

	"github.com/cjohnstoniv/wardyn/internal/runner"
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
	runInputsUnsupported  = "Inputs reach a background run's task in a container sandbox"
	runInputsExecLessMsg  = "Inputs need a sandbox runtime that can run a command beside the task, and this one cannot (krun)"
	runInputsSubstrateMsg = "Inputs need a Docker or Kubernetes sandbox, and this server's sandboxes are neither: pass the data another way"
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

// refSubstrateNamer is the orchestrator's answer to which substrate holds a created sandbox.
type refSubstrateNamer interface {
	SubstrateNameOfRef(ctx context.Context, ref string) (string, error)
}

// substrateName is the local substrate a run of class, bound to executor ("" for none), lands on. With no executor
// named it asks where the class routes by default, so an implicit choice is judged as an explicit one is, and a pool's
// pinned executor decides over the deployment's aggregate resolution. A runner that does not name routes is judged by
// its own name.
func (s *Server) substrateName(ctx context.Context, executor string, class types.ConfinementClass) (string, error) {
	if n, ok := s.cfg.Runner.(substrateNamer); ok {
		return n.SubstrateNameFor(ctx, executor, class)
	}
	return s.cfg.Runner.Name(), nil
}

// substrateStagesInputs reports whether a run of class, bound to executor, lands on a local substrate that is known and
// stages inputs: Docker or Kubernetes (runner.SubstrateStagesInputs), an allowlist, so any other name, and a substrate
// that does not name itself, is refused. An answer that cannot be had is a refusal, never a pass. It is a pre-claim
// screen: refStagesInputs decides on the sandbox actually created.
func (s *Server) substrateStagesInputs(ctx context.Context, executor string, class types.ConfinementClass) bool {
	if s.cfg.Runner == nil {
		return false
	}
	name, err := s.substrateName(ctx, executor, class)
	return err == nil && runner.SubstrateStagesInputs(name)
}

// refStagesInputs reports whether the sandbox ref, as created, is on the substrate the run was placed on before it was
// claimed (run.InputSubstrate, which runInputsPlaceable carried here) and that substrate stages inputs. The expected
// name is never read again after the create, so a resolver that changed with the create cannot agree with itself: any
// reroute refuses, even to another substrate that stages. A run with no carried name, and a ref no substrate holds,
// refuse too.
func (s *Server) refStagesInputs(ctx context.Context, run types.AgentRun, ref string) bool {
	want := run.InputSubstrate
	if s.cfg.Runner == nil || !runner.SubstrateStagesInputs(want) {
		return false
	}
	got := s.cfg.Runner.Name()
	if n, ok := s.cfg.Runner.(refSubstrateNamer); ok {
		var err error
		if got, err = n.SubstrateNameOfRef(ctx, ref); err != nil {
			return false
		}
	}
	return got == want
}

// runInputsPlacementRefusal is the gate's answer for where an unpooled run would go: a local substrate that stages
// inputs, or a refusal. A pooled run is judged by placement itself (placementDemand.inputs), candidate by candidate, so
// create and preflight agree whatever run id the choice later hashes and a pool with one capable member places there.
func (s *Server) runInputsPlacementRefusal(ctx context.Context, class types.ConfinementClass, place runPlacement) *runRefusal {
	if place.pooled {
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
	if req.Interactive || (req.MachineKind != "" && req.MachineKind != "container") || strings.TrimSpace(req.Task) == "" {
		return runError(http.StatusUnprocessableEntity, reasonRunInputUnsupported, runInputsUnsupported)
	}
	if refusal := s.runInputsPlacementRefusal(ctx, run.ConfinementClass, place); refusal != nil {
		return refusal
	}
	// A run placed on one local substrate or one runner is judged here on its runtime: an exec-less one (krun) has no
	// exec to stage through, and a lookup that cannot say refuses. A pool's candidates were judged in placement.
	if !place.pooled && s.inputsExecLess(ctx, run) {
		return runError(http.StatusUnprocessableEntity, reasonRunInputUnsupported, runInputsExecLessMsg)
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

// moveInputsRefusal refuses to move a run that has inputs, whichever substrate holds it: they are in memory in its sandbox
// and would not move with it. A count that cannot be read refuses the move.
func (s *Server) moveInputsRefusal(ctx context.Context, run types.AgentRun) (*moveRefusal, error) {
	ris, ok := s.runInputStore()
	if !ok {
		return nil, nil
	}
	n, err := ris.RunInputCount(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return refuseMove(http.StatusConflict, reasonMoveInputs, "A run with inputs cannot be moved: its inputs are in memory in its sandbox and would not move with it"), nil
	}
	return nil, nil
}
