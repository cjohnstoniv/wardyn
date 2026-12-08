// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runPodAdoptionWriter is what the dispatch of an adopted run writes on its adoption row. The Postgres store has it.
type runPodAdoptionWriter interface {
	BindRunPodAdoption(ctx context.Context, runID uuid.UUID, podName, podUID string) error
	RefuseRunPodAdoption(ctx context.Context, runID uuid.UUID, refusal string) error
}

// loadPodAdoption reads the adoption row of a run stored as a background run, the only kind that has one, and puts
// it on run. A read that fails fails the run: it never goes on to build a plain, ungoverned spec. False when it
// did, with the run already failed.
func (s *Server) loadPodAdoption(ctx context.Context, run *types.AgentRun) bool {
	rd, ok := s.cfg.Store.(runPodAdoptionReader)
	if !ok || !run.BackgroundOnly() {
		return true
	}
	a, err := rd.RunPodAdoption(ctx, run.ID)
	if err != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure",
			mustJSON(map[string]any{"error": auditStep(ctx, auditStepReadPodAdoption, err, slog.String("run_id", run.ID.String()))})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "This run was not launched: its pod adoption could not be read. Launch it again.")
		return false
	}
	run.PodAdoption = a
	return true
}

// applyPodAdoption puts an adopted run's terms on its spec and takes off everything the driver refuses beside them:
// the pod is the platform's, so Wardyn adds no secret environment, managed file, drive, mount, extra container or
// machine to it. It runs after every writer of the spec, which is why it strips rather than leaves each writer to
// skip: a file_secret file and an MCP server's files join the spec late. What it dropped is logged, since a run
// that asked for one of them should hear why it did not arrive.
func applyPodAdoption(spec *runner.SandboxSpec, run types.AgentRun) {
	a := run.PodAdoption
	if a == nil {
		return
	}
	terms := &runner.PodAdoption{Namespace: a.Namespace, Containers: make([]runner.AdoptedContainer, len(a.Containers))}
	copy(terms.TicketSHA256[:], a.TicketSHA256)
	for i, c := range a.Containers {
		terms.Containers[i] = runner.AdoptedContainer{Name: c.Name, Image: c.Image, CPUMillis: int64(c.CPUMillis), MemoryMiB: int64(c.MemoryMiB)}
	}
	var dropped []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"secret environment", len(spec.SecretEnv) > 0}, {"managed files", len(spec.ManagedFiles) > 0}, {"drives", len(spec.Drives) > 0},
		{"mounts", len(spec.Mounts) > 0}, {"extra containers", len(spec.Containers) > 0}, {"machine kind", spec.MachineKind.Normalize() != ""},
	} {
		if f.set {
			dropped = append(dropped, f.name)
		}
	}
	if len(dropped) > 0 {
		slog.Warn("wardynd: an adopted run's pod is the platform's, so these were not delivered", slog.String("run_id", run.ID.String()), slog.Any("dropped", dropped))
	}
	spec.PodAdoption, spec.GateAgent = terms, false
	spec.SecretEnv, spec.ManagedFiles, spec.Drives, spec.Mounts, spec.Containers, spec.MachineKind = nil, nil, nil, nil, nil, ""
}

// adoptedRecordingOff settles recording for an adopted run: its pod is not one Wardyn starts, so no recorder runs in
// it and no output tail is opened. The run is marked as not recorded, for the reason that fits, rather than left
// reading as a recorded run that has no recording. An organisation that requires recording never reaches here: the
// create refused the run. False when the run failed.
func (s *Server) adoptedRecordingOff(ctx context.Context, run *types.AgentRun, spec *runner.SandboxSpec) bool {
	off := false
	spec.Record = &off
	if s.cfg.RecordingStore == nil {
		run.NotRecorded = types.NotRecordedOrgOff
		return s.keepRunNotRecorded(ctx, *run, "")
	}
	run.RecordingLevel, run.NotRecorded = types.RecordingOff, types.NotRecordedPolicyOff
	if !s.keepRunRecordingOff(ctx, *run) {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, createRunInternalError)
		return false
	}
	return true
}

// podAdoptionRefusalHint is the failure hint of a refused governed pod. namespace is where the run's pod was to
// appear, "" when the caller does not know it.
func podAdoptionRefusalHint(ar *runner.AdoptionRefusal, namespace string) string {
	switch {
	case ar == nil || (ar.Field == "" && ar.Pod == ""):
		if namespace == "" {
			namespace = "its governed namespace"
		}
		return fmt.Sprintf("no pod carrying this run's ticket appeared in %s before the start deadline", namespace)
	case ar.Field == "":
		return "the governed namespace was not ready for the pod your platform created for this run. Wardyn did not start it."
	}
	return "the pod your platform created for this run did not match it: " + ar.Field + ". Wardyn did not start it."
}

// createFailureHint is sandboxCreateFailure for a run's own create or release: the hint of a refused governed pod
// names the namespace the run's pod was to appear in.
func createFailureHint(run types.AgentRun, err error) (hint, reason string) {
	hint, reason = sandboxCreateFailure(err)
	if ar := (*runner.AdoptionRefusal)(nil); reason == reasonPodAdoptionRefused && run.PodAdoption != nil && errors.As(err, &ar) {
		hint = podAdoptionRefusalHint(ar, run.PodAdoption.Namespace)
	}
	return hint, reason
}

// recordPodAdoptionFailure keeps why a governed pod was refused: the adoption row's refusal, and a run.pod_adoption
// failure row with the namespace, the pod's field that did not match and the pod, each when known. Nothing for an
// error that is not a refusal. Never the ticket.
func (s *Server) recordPodAdoptionFailure(ctx context.Context, run types.AgentRun, err error) {
	var ar *runner.AdoptionRefusal
	if !errors.Is(err, runner.ErrAdoptionRefused) || !errors.As(err, &ar) {
		return
	}
	data := map[string]any{}
	namespace := ""
	if run.PodAdoption != nil {
		namespace = run.PodAdoption.Namespace
		data["namespace"] = namespace
	}
	if ar.Field != "" {
		data["field"] = ar.Field
	}
	if ar.Pod != "" {
		data["pod"] = ar.Pod
	}
	if w, ok := s.cfg.Store.(runPodAdoptionWriter); ok {
		refusal := ar.Field
		if refusal == "" {
			refusal = podAdoptionRefusalHint(ar, namespace)
		}
		if werr := w.RefuseRunPodAdoption(ctx, run.ID, refusal); werr != nil {
			slog.WarnContext(ctx, "api: could not keep why the run's pod was refused", "run_id", run.ID, "error", werr)
		}
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.pod_adoption", run.ID.String(), "failure", mustJSON(data)))
}

// bindAdoptedPod is the release's last step for an adopted run: the row is bound to the pod the runner released and
// run.pod_adoption success says so, with the policy generation the release was made under. A bind that fails is
// logged and does not fail the run: the pod is already released and the row is bookkeeping.
func (s *Server) bindAdoptedPod(ctx context.Context, run types.AgentRun, sb runner.Sandbox, generation int) {
	if sb.AdoptedPod == "" || run.PodAdoption == nil {
		return
	}
	if w, ok := s.cfg.Store.(runPodAdoptionWriter); ok {
		if err := w.BindRunPodAdoption(ctx, run.ID, sb.AdoptedPod, sb.GateUID); err != nil {
			slog.ErrorContext(ctx, "api: could not bind the run's adoption to its released pod", "run_id", run.ID, "pod", sb.AdoptedPod, "error", err)
		}
	}
	containers := make([]map[string]any, len(run.PodAdoption.Containers))
	for i, c := range run.PodAdoption.Containers {
		containers[i] = map[string]any{"name": c.Name, "image": c.Image}
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.pod_adoption", run.ID.String(), "success", mustJSON(map[string]any{
		"namespace": run.PodAdoption.Namespace, "pod": sb.AdoptedPod, "pod_uid": sb.GateUID, "policy_generation": generation, "containers": containers,
	})))
}

// startAdopted is the start of an adopted run: nothing to launch, since the platform's own containers started when the
// pod was released. It persists the main-process sentinel as an exec-less start does, so a restart reads the run's
// liveness from its pod, and hands the run to the completion watcher, whose Wait follows the pod to its end. A run
// whose sentinel cannot be kept fails, as a run whose agent exec id cannot be kept does.
func (s *Server) startAdopted(ctx context.Context, run types.AgentRun, ref string, onStarted func()) {
	if onStarted != nil {
		onStarted()
	}
	err := s.cfg.Store.SetRunAgentExecID(ctx, run.ID, mainProcessExecID)
	if err != nil {
		err = s.cfg.Store.SetRunAgentExecID(ctx, run.ID, mainProcessExecID) // idempotent; the usual failure is a connection blip
	}
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: could not persist the adopted run's main process id; failing the run", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		s.stopSandboxOrAudit(ctx, run.ID, ref, "run.pod_adoption")
		s.failAndRevoke(ctx, run.ID, types.RunRunning, "the pod started but the run could not be tracked")
		return
	}
	s.startCompletionWatcher(run.ID, ref, "")
}

// adoptedRunDoorRefusal refuses a door that acts on a run's pod or its proxy, for a run that adopts a pod. Pause,
// resume, move and exec act inside a sandbox Wardyn did not make. Revive and a live egress edit replace the run's
// proxy while the pod's NetworkPolicy still names the old one. Bring-back ends a computer folder the run never had.
// nil for any other run. door names the route, as the caller's sentence does. A read that fails refuses the door, as
// the run cannot be shown not to be adopted.
func (s *Server) adoptedRunDoorRefusal(ctx context.Context, run types.AgentRun, door string) *runRefusal {
	rd, ok := s.cfg.Store.(runPodAdoptionReader)
	if !ok || !run.BackgroundOnly() {
		return nil
	}
	a, err := rd.RunPodAdoption(ctx, run.ID)
	if err != nil {
		slog.WarnContext(ctx, "api: could not read the run's pod adoption for a door", "run_id", run.ID, "door", door, "error", err)
		return runError(http.StatusServiceUnavailable, reasonRequestFieldUnavailable, "This run's pod adoption could not be read, so "+door+" is not available now. Try again.")
	}
	if a == nil {
		return nil
	}
	return runError(http.StatusUnprocessableEntity, reasonRequestFieldUnavailable,
		"This run adopts a pod your platform created, so "+door+" is not available: Wardyn holds and checks that pod and routes its egress, and starts, pauses and moves nothing in it.")
}

// firstRefusal is the first refusal that is not nil.
func firstRefusal(refusals ...*runRefusal) *runRefusal {
	for _, r := range refusals {
		if r != nil {
			return r
		}
	}
	return nil
}

// podAdoptionSetupRows is one k8s_pod_adoption check per governed namespace: ok when it is ready, otherwise a
// warning with its refusal. Nothing when this server's substrate publishes no governed namespace. Never Blocking:
// the rest of Wardyn works without it.
func (s *Server) podAdoptionSetupRows(ctx context.Context) []SetupCheck {
	sup := s.podAdoptionSupport(ctx)
	if sup == nil {
		return nil
	}
	rows := make([]SetupCheck, 0, len(sup.Namespaces))
	for _, n := range sup.Namespaces {
		row := SetupCheck{ID: "k8s_pod_adoption:" + n.Name, Label: "Platform pods in namespace " + n.Name, Status: "ok",
			Detail: "Pods your platform creates in " + n.Name + " are held, checked against their run and released."}
		if !n.Ready {
			row.Status = "warn"
			row.Detail = "Namespace " + n.Name + " is not ready for adopted runs: " + n.Refusal + ". A run that adopts a pod there is refused when it is created."
			row.Fix = "Apply the namespace's admission policies and labels from the Helm chart's k8s.adoption values. Wardyn checks again every 30 seconds, so no restart is needed."
		}
		rows = append(rows, row)
	}
	return rows
}

// podAdoptionNamespaces lists the governed namespaces of sup, for a refusal that names where a pod can be adopted.
func podAdoptionNamespaces(sup *runner.PodAdoptionSupport) string {
	names := make([]string, len(sup.Namespaces))
	for i, n := range sup.Namespaces {
		names[i] = n.Name
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}
