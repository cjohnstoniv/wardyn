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
// the pod is the platform's, so Wardyn adds no managed file, drive, mount, extra container or machine to it. It runs
// after every writer of the spec, which is why it strips rather than leaves each writer to skip: a file_secret file
// and an MCP server's files join the spec late. What it dropped is logged, since a run that asked for one of them
// should hear why it did not arrive. A credential is never stripped but refused: a run whose spec carries any
// (adoptedCredentials) is failed, since the person must hear that Wardyn will not put one where it cannot see. False
// when the run failed.
func (s *Server) applyPodAdoption(ctx context.Context, spec *runner.SandboxSpec, run types.AgentRun) bool {
	a := run.PodAdoption
	if a == nil {
		return true
	}
	if held := adoptedCredentials(*spec); len(held) > 0 {
		s.failAdoptedCredentials(ctx, run, held)
		return false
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
		{"managed files", len(spec.ManagedFiles) > 0}, {"drives", len(spec.Drives) > 0},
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
	spec.ManagedFiles, spec.Drives, spec.Mounts, spec.Containers, spec.MachineKind = nil, nil, nil, nil, ""
	return true
}

// adoptedCredentials names what in spec gives the run a credential Wardyn holds: its secret environment, and every
// runner.ProxyConfig field that carries one (a grant the proxy injects, brokers or mints with). An adopted run takes
// none, since the pod's egress goes only through its proxy and Wardyn cannot see inside the pod. UpstreamProxyURL
// and the policy's LLM inspection are not here: they are the proxy's own outbound settings, which no request from
// the pod can read or spend. TestAdoptedCredentialsNamesEveryCredentialField pins the list to the one the scrub keeps.
func adoptedCredentials(spec runner.SandboxSpec) []string {
	pc := spec.ProxyConfig
	var held []string
	for _, c := range []struct {
		name string
		set  bool
	}{
		{"SecretEnv", len(spec.SecretEnv) > 0},
		{"Injection", len(pc.Injection) > 0}, {"GitGrants", len(pc.GitGrants) > 0}, {"PATGrants", len(pc.PATGrants) > 0},
		{"ADOGrant", pc.ADOGrant != nil}, {"AzureGates", len(pc.AzureGates) > 0}, {"GitHubAPI", pc.GitHubAPI != nil},
		{"AzureARM", pc.AzureARM != nil}, {"AWSSigV4", pc.AWSSigV4 != nil}, {"KubeAPI", pc.KubeAPI != nil},
		{"BrokeredPATGrantIDs", len(pc.BrokeredPATGrantIDs) > 0}, {"ResidentMints", len(pc.ResidentMints) > 0},
		{"HarnessCredentials", len(pc.HarnessCredentials) > 0}, {"ViaOrgRoutes", len(pc.ViaOrgRoutes) > 0},
		{"MCPServers", len(pc.MCPServers) > 0}, {"LLMHeaders", len(pc.LLMHeaders) > 0}, {"GatewayIdentity", len(pc.GatewayIdentity) > 0},
		{"LLMSecretHeaders", len(pc.LLMSecretHeaders) > 0}, {"DesktopSignins", pc.DesktopSignins},
	} {
		if c.set {
			held = append(held, c.name)
		}
	}
	return held
}

// adoptedCredentialsHint is the failure hint of an adopted run that carried a credential into its dispatch.
const adoptedCredentialsHint = "This run was not launched: it adopts a pod your platform created, and Wardyn puts no credential where it cannot see, but this run carried credential grants. Launch it again with no credential grants in its policy."

// adoptedSettingsCredentialHint is the hint when what the run carried is a credential the organisation's settings add to
// its proxy (an artifact repository redirect with a token), which the person did not grant and cannot remove.
const adoptedSettingsCredentialHint = "This run was not launched: it adopts a pod your platform created, and Wardyn puts no credential where it cannot see, but your organisation's settings add a credential " +
	"to a host this run's policy reaches. Ask an administrator to change that setting, or launch the run again with a policy that does not reach that host."

// adoptedCredentialsHintFor is the failure hint for an adopted run that carried what (adoptedCredentials names it): the
// settings sentence when every credential held is one the organisation's settings add (a proxy injection, the Azure
// DevOps gate its sign-in lane sets, the gateway identity or the gateway headers of a provider, plain or secret-backed),
// the grants sentence otherwise, so a run that also holds a credential the person chose is told to remove it.
func adoptedCredentialsHintFor(what []string) string {
	if len(what) > 0 && !slices.ContainsFunc(what, func(w string) bool {
		return w != "Injection" && w != "ADOGrant" && w != "GatewayIdentity" && w != "LLMHeaders" && w != "LLMSecretHeaders"
	}) {
		return adoptedSettingsCredentialHint
	}
	return adoptedCredentialsHint
}

// dispatchGrantRows reads the run's stored credential grants, once, for dispatch. A run that adopts a pod holds none:
// one found (a row written by another path than the create door, which refuses them) fails the run before anything
// is built from it. False when the run failed.
func (s *Server) dispatchGrantRows(ctx context.Context, run types.AgentRun) ([]types.CredentialGrant, bool) {
	rows, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	if err != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStep(ctx, auditStepListRunGrants, err, slog.String("run_id", run.ID.String()))})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "This run was not launched: its credential grants could not be read. Launch it again.")
		return nil, false
	}
	if run.PodAdoption != nil && len(rows) > 0 {
		s.failAdoptedCredentials(ctx, run, []string{"grants"})
		return nil, false
	}
	return rows, true
}

// failAdoptedCredentials fails an adopted run that carries credentials (what names them), with the run.create failure
// row, and the run.pod_adoption failure row and the adoption row's refusal the person's view reads. No sandbox
// exists yet, so none is stopped.
func (s *Server) failAdoptedCredentials(ctx context.Context, run types.AgentRun, what []string) {
	hint := adoptedCredentialsHintFor(what)
	s.failAndRevoke(ctx, run.ID, types.RunStarting, hint)
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure", mustJSON(map[string]any{
		"error":  auditStep(ctx, auditStepAdoptedCredentials, errors.New("an adopted run carries credentials: "+strings.Join(what, ", ")), slog.String("run_id", run.ID.String())),
		"reason": reasonPodAdoptionRefused, "credentials": what})))
	s.keepPodAdoptionFailure(ctx, run, map[string]any{"namespace": run.PodAdoption.Namespace, "credentials": what}, hint)
}

// adoptedRecordingRefusalMsg is the sentence of an adopted run refused because a layer makes its recording a minimum,
// at create and again at dispatch (src is that layer, types.RecordingChoice.FloorSource).
func adoptedRecordingRefusalMsg(src types.RecordingFloorSource) string {
	switch src {
	case types.RecordingFloorOrgLocked:
		return "your organisation sets a session recording level and does not let a run turn it off" + adoptedRecordingCannot
	case types.RecordingFloorCeiling:
		return "your governance profile sets a minimum session recording level for this run" + adoptedRecordingCannot
	case types.RecordingFloorWalls:
		return "your walls set a minimum session recording level for this run" + adoptedRecordingCannot
	}
	return "your organisation requires session recording" + adoptedRecordingCannot
}

// adoptedRecordingCannot ends every sentence that refuses an adopted run for its recording.
const adoptedRecordingCannot = ", which Wardyn cannot do inside a pod it did not create"

// Why a run's recording level resolves above off with no floor behind it (chosenRecordingLevel).
const (
	chosenLevelPolicy           = "policy"
	chosenLevelOrgDefaultMember = "org_default_member"
	chosenLevelOrgDefault       = "org_default"
)

// chosenRecordingLevel is why choice's level resolves above off with no floor behind it: the run's own policy
// level ("policy"), or the level the organisation chose as the default, under a member's own policy that may not
// go under it ("org_default_member") or not ("org_default"). "" when the level is off. The level an organisation
// that chose none gives is nobody's choice and reads as off.
func chosenRecordingLevel(choice types.RecordingChoice) string {
	if choice.Org == nil || choice.Org.Level == "" {
		choice.Org = &types.SiteRecording{Level: types.RecordingOff}
	}
	if choice.Resolve().Rank() <= types.RecordingOff.Rank() {
		return ""
	}
	if choice.Policy.Rank() > types.RecordingOff.Rank() {
		return chosenLevelPolicy
	}
	if choice.MemberAuthored && choice.Ceiling == "" {
		return chosenLevelOrgDefaultMember
	}
	return chosenLevelOrgDefault
}

// adoptedRecordingLevelRefusal is the sentence of an adopted run whose recording level resolves above off with no
// floor behind it: its policy's own level, or the level the organisation chose as the default for runs that choose
// none. The run cannot be recorded, so it is refused rather than started unrecorded under a row that reads as if its
// level were off. "" when the level is off. The level an organisation that chose none gives (terminal) is nobody's
// choice, so it is read as off here: otherwise no adopted run could start without saying so.
func adoptedRecordingLevelRefusal(choice types.RecordingChoice) string {
	switch chosenRecordingLevel(choice) {
	case chosenLevelPolicy:
		return "this run's policy sets a session recording level above off" + adoptedRecordingCannot + ". Set recording to off in the policy."
	case chosenLevelOrgDefaultMember:
		return "your organisation's default session recording level is above off, and a member's own policy cannot go under it" + adoptedRecordingCannot + ". Ask your organisation to change its default, or use a governance profile that chooses a level."
	case chosenLevelOrgDefault:
		return "your organisation's default session recording level is above off" + adoptedRecordingCannot + ". Set recording to off in the policy, or ask your organisation to change its default."
	}
	return ""
}

// adoptedRecordingOutputRefusal is the sentence of an adopted run whose output is to be kept in its recording only: its
// policy's recording_output, raised to the floor of a ceiling that binds the run (floor, "" when none binds it), as
// applyRecordingOutput resolves it. The run cannot be recorded, so its output could be kept nowhere it may be, and it is
// refused whether or not the server keeps recordings. "" when its output streams.
func adoptedRecordingOutputRefusal(policy types.RunPolicySpec, floor types.RecordingOutput) string {
	switch {
	case policy.RecordingOutput.AtLeast("") == types.RecordingOutputOnly: // an unknown value reads as recording-only
		return "this run's policy keeps its output in its recording only" + adoptedRecordingCannot + ". Set recording_output to stream in the policy."
	case policy.RecordingOutput.AtLeast(floor) == types.RecordingOutputOnly:
		return "your governance profile keeps a run's output in its recording only" + adoptedRecordingCannot + ". Use a governance profile that lets the output stream."
	}
	return ""
}

// adoptedRecordingOff settles recording for an adopted run: its pod is not one Wardyn starts, so no recorder runs in
// it and no output tail is opened. The run's recording choice is resolved as any run's is (recordingChoice, with the
// owner's walls' floor and the requirement read now, not as the create read it): a run something makes a minimum
// level of recording for cannot be recorded, so it fails here as the create refuses it, and so does a run whose
// policy or organisation default chooses a level above off (adoptedRecordingLevelRefusal), and so does one whose output
// its policy or its ceiling, read now, keeps in its recording only (adoptedRecordingOutputRefusal). Otherwise the run is marked
// as not recorded for the reason that fits, rather than left reading as a recorded run that has no recording:
// org_off when the organisation keeps no recordings, policy_off when it does and nothing chose a level. False when
// the run failed.
func (s *Server) adoptedRecordingOff(ctx context.Context, run *types.AgentRun, spec *runner.SandboxSpec, policy types.RunPolicySpec,
	c dispatchCeiling, site types.SiteConfig, siteErr error) bool {
	floor, err := s.wallsRecordingFloor(ctx, *run, nil)
	if err != nil {
		operation, sentence := recordingFloorReadFailure(err)
		slog.ErrorContext(ctx, "wardynd: "+operation+" for the recording floor; the run is refused", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, sentence)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": operation})))
		return false
	}
	choice := recordingChoice(*run, policy, c, site, siteErr, floor)
	_, choice.Required, _ = s.recordingRequired(ctx, *run) // a requirement that cannot be read counts as one
	if src := choice.FloorSource(); src != "" {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, adoptedRecordingRefusalMsg(src))
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure",
			mustJSON(map[string]any{"reason": reasonPodAdoptionRefused, "recording_floor": string(src)})))
		return false
	}
	if msg := adoptedRecordingLevelRefusal(choice); msg != "" && s.cfg.RecordingStore != nil { // a server that keeps no recordings records no run, whatever the level
		s.failAndRevoke(ctx, run.ID, types.RunStarting, msg)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure",
			mustJSON(map[string]any{"reason": reasonPodAdoptionRefused, "recording_level": string(choice.Resolve())})))
		return false
	}
	var outputFloor types.RecordingOutput
	if c.recordingBound {
		outputFloor = c.recordingOutput
	}
	if msg := adoptedRecordingOutputRefusal(policy, outputFloor); msg != "" {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, msg)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure",
			mustJSON(map[string]any{"reason": reasonPodAdoptionRefused, "recording_output": string(types.RecordingOutputOnly)})))
		return false
	}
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
// appear, "" when the caller does not know it. Four refusals read differently: no pod appeared; more than one carried
// the run's ticket (no pod named: a pod that names the ticket's field is one whose ticket changed, a mismatch); the
// governed namespace, or the run's own NetworkPolicy in it, was not ready (the refusal names a pod and no field); and
// the pod did not match the run (it names the field).
func podAdoptionRefusalHint(ar *runner.AdoptionRefusal, namespace string) string {
	switch {
	case ar == nil || (ar.Field == "" && ar.Pod == ""):
		if namespace == "" {
			namespace = "its governed namespace"
		}
		return fmt.Sprintf("no pod carrying this run's ticket appeared in %s before the start deadline", namespace)
	case ar.Field == podAdoptionContestedField && ar.Pod == "":
		return "more than one pod carries this run's ticket, so Wardyn did not choose one. Wardyn did not start any of them."
	case ar.Field == "":
		return "the governed namespace, or this run's network policy in it, was not ready for the pod your platform created for this run. Wardyn did not start it."
	}
	return "the pod your platform created for this run did not match it: " + ar.Field + ". Wardyn did not start it."
}

// podAdoptionContestedField is the field of the refusal of a ticket more than one pod carries.
const podAdoptionContestedField = "metadata.annotations[" + podAdoptionTicketAnnotation + "]"

// adoptionFailureHint is podAdoptionRefusalHint for err, which is a pod that left Wardyn's hold before it was
// released when err says so: its containers may have run, which no other refusal can say.
func adoptionFailureHint(err error, ar *runner.AdoptionRefusal, namespace string) string {
	if errors.Is(err, runner.ErrGateHoldLost) {
		return "the pod your platform created for this run left Wardyn's hold before it was released (" + ar.Field + "); its containers may have run."
	}
	return podAdoptionRefusalHint(ar, namespace)
}

// createFailureHint is sandboxCreateFailure for a run's own create or release: the hint of a refused governed pod
// names the namespace the run's pod was to appear in.
func createFailureHint(run types.AgentRun, err error) (hint, reason string) {
	hint, reason = sandboxCreateFailure(err)
	if ar := (*runner.AdoptionRefusal)(nil); reason == reasonPodAdoptionRefused && run.PodAdoption != nil && errors.As(err, &ar) {
		hint = adoptionFailureHint(err, ar, run.PodAdoption.Namespace)
	}
	return hint, reason
}

// recordPodAdoptionFailure keeps why a governed pod was refused: the adoption row's refusal, and a run.pod_adoption
// failure row with the namespace, the pod's field that did not match and the pod, each when known, and the release's
// gate (as the run.create row names it) when the caller has one, "" otherwise. Nothing for an error that is not a
// refusal. Never the ticket.
func (s *Server) recordPodAdoptionFailure(ctx context.Context, run types.AgentRun, err error, gate string) {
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
	if gate != "" {
		data["gate"] = gate
	}
	refusal := ar.Field
	if refusal == "" || errors.Is(err, runner.ErrGateHoldLost) {
		refusal = adoptionFailureHint(err, ar, namespace)
	}
	s.keepPodAdoptionFailure(ctx, run, data, refusal)
}

// keepPodAdoptionFailure writes the adoption row's refusal and a run.pod_adoption failure row carrying data.
func (s *Server) keepPodAdoptionFailure(ctx context.Context, run types.AgentRun, data map[string]any, refusal string) {
	if w, ok := s.cfg.Store.(runPodAdoptionWriter); ok {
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
// nil for any other run. door names the route, as the caller's sentence does. A read that fails refuses the door with
// internal_error, the reason every failed store read answers with, as the run cannot be shown not to be adopted.
func (s *Server) adoptedRunDoorRefusal(ctx context.Context, run types.AgentRun, door string) *runRefusal {
	rd, ok := s.cfg.Store.(runPodAdoptionReader)
	if !ok || !run.BackgroundOnly() {
		return nil
	}
	a, err := rd.RunPodAdoption(ctx, run.ID)
	if err != nil {
		slog.WarnContext(ctx, "api: could not read the run's pod adoption for a door", "run_id", run.ID, "door", door, "error", err)
		return runError(http.StatusInternalServerError, reasonInternalError, "This run's pod adoption could not be read, so "+door+" is not available now. Try again.")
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

// adoptedReviveRefusal is adoptedRunDoorRefusal for a revive, as the reviveError its callers answer.
func (s *Server) adoptedReviveRefusal(ctx context.Context, run types.AgentRun) *reviveError {
	rf := s.adoptedRunDoorRefusal(ctx, run, "revive")
	if rf == nil {
		return nil
	}
	return reviveRefused(rf.status, rf.body.Reason, rf.body.Error)
}
