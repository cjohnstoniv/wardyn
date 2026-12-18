// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// What an adopted run's pod must carry, as the platform's controller writes it. These repeat the names in
// internal/runner/k8s/adoption.go: this package does not import the Kubernetes driver, so the two are kept equal
// by hand, and the driver's tests read the same values.
const (
	podAdoptionGate             = "wardyn.dev/adopt"
	podAdoptionTicketAnnotation = "wardyn.dev/run-ticket"
	podAdoptionLabelManaged     = "wardyn.managed"
	podAdoptionLabelComponent   = "wardyn.component"
	podAdoptionLabelRunID       = "wardyn.run-id"
	podAdoptionComponent        = "adopted"
)

// The three states of GET /runs/{id}'s adoption view.
const (
	adoptionWaiting = "waiting"
	adoptionBound   = "bound"
	adoptionRefused = "refused"
)

// adoptionTicketBytes is the ticket's size before encoding.
const adoptionTicketBytes = 32

// podAdoptionSupport is the pod-adoption capability this server's own substrate publishes: nil when it publishes none,
// when no substrate is wired or when its capabilities cannot be read now, each of which is no governed namespace.
func (s *Server) podAdoptionSupport(ctx context.Context) *runner.PodAdoptionSupport {
	if s.cfg.Runner == nil {
		return nil
	}
	caps, err := s.cfg.Runner.Capabilities(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: could not read the substrate's pod adoption capability", "error", err)
		return nil
	}
	return caps.PodAdoption
}

// podAdoptionReady says whether a pod in namespace can be adopted on the run's placement for the run's enforced class.
// It is true only when the placement is this server's own Kubernetes substrate (unpooled, or a pool's remote-hosted kind,
// which is this server's own executors; never a runner, which cannot hold a pod in a governed namespace), that
// substrate lists namespace as governed and the namespace is ready, and the
// substrate serves class: a class another substrate takes (Docker, say) has no RuntimeClass name here, and the pod the
// platform creates could not be held for it. Otherwise the sentence names which of those failed, and for a namespace
// that is not ready it carries the refusal. A class of "" is read as CC1, as the substrate routing does. A test sets
// adoptionReady to answer in place of all of it.
func (s *Server) podAdoptionReady(ctx context.Context, place runPlacement, namespace string, class types.ConfinementClass) (bool, string) {
	if s.adoptionReady != nil {
		return s.adoptionReady(ctx, place, namespace)
	}
	if place.pooled && place.placement != types.PlacementRemote {
		return false, "an adopted run runs on this server's own Kubernetes cluster, not on a runner"
	}
	if class == "" {
		class = types.CC1
	}
	sup := s.podAdoptionSupport(ctx)
	if sup == nil || len(sup.Namespaces) == 0 {
		return false, "this server's Kubernetes cluster has no governed namespace for adopted pods (set k8s.adoption.namespaces)"
	}
	for _, n := range sup.Namespaces {
		if n.Name != namespace {
			continue
		}
		if !n.Ready {
			return false, fmt.Sprintf("governed namespace %q is not ready for adopted pods: %s", namespace, n.Refusal)
		}
		// A missing key is a class this cluster does not serve; CC1's name is "" and is present.
		if _, served := sup.RuntimeClassNames[class]; !served {
			return false, fmt.Sprintf("this server's Kubernetes cluster does not serve confinement class %s for adopted pods, so a pod in %q could not be held for it. Ask for a class it serves", class, namespace)
		}
		return true, ""
	}
	return false, fmt.Sprintf("%q is not a governed namespace of this server; its governed namespaces are: %s", namespace, podAdoptionNamespaces(sup))
}

// podAdoptionRuntimeClass is the RuntimeClass name the platform puts in the pod for the run's enforced class, from the
// capability podAdoptionReady reads; "" while none is published or the class has none.
func (s *Server) podAdoptionRuntimeClass(ctx context.Context, class types.ConfinementClass) string {
	if sup := s.podAdoptionSupport(ctx); sup != nil {
		return sup.RuntimeClassNames[class]
	}
	return ""
}

// newAdoptionTicket reads a ticket: 32 random bytes, base64url without padding (43 characters). The store keeps
// only the SHA-256 of those 43 ASCII bytes (the string as written, not the raw bytes), and the runner's check
// hashes the same way.
func newAdoptionTicket(src io.Reader) (ticket string, hash []byte, err error) {
	raw := make([]byte, adoptionTicketBytes)
	if _, err := io.ReadFull(src, raw); err != nil {
		return "", nil, fmt.Errorf("read an adoption ticket: %w", err)
	}
	ticket = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(ticket))
	return ticket, sum[:], nil
}

// adoptedBudgetRefusal refuses an adopted pod whose containers ask for more than the run's applied size. It takes
// each container out of what is left and refuses the first that does not fit, so it never adds request values
// together and nothing can wrap. Unlike extra containers, no agent shares the size, so there is no floor.
func adoptedBudgetRefusal(containers []types.RunAdoptedContainer, applied *types.ResourceLimits) *runRefusal {
	var cpu, mem int
	if applied != nil {
		cpu, mem = applied.CPUMillis, applied.MemoryMiB
	}
	for _, c := range containers {
		if c.CPUMillis > cpu || c.MemoryMiB > mem {
			ref := runError(http.StatusUnprocessableEntity, reasonRunContainersOverBudget, fmt.Sprintf(
				"The adopted container %q asks for %d millicores and %d MiB, and %d and %d of this run's size are left. Lower the containers' resources or raise the run's.",
				c.Name, c.CPUMillis, c.MemoryMiB, cpu, mem))
			ref.body.Field = "workload.containers"
			return ref
		}
		cpu, mem = cpu-c.CPUMillis, mem-c.MemoryMiB
	}
	return nil
}

// adoptedGrantsRefusal refuses an adopted run whose resolved policy carries any credential grant. The request's own
// carriers (inline_policy.eligible_grants, policy_id, policy_overlay, an override's secrets) are refused by name in
// adoptedRequestRefusal; this is what is left, whatever else put a grant in the policy (the organisation's default, a
// component, an override or the boundary), so it names the inline policy only when that is where the grants are, and
// otherwise the policy. The pod is the platform's and Wardyn cannot see inside it, so a credential Wardyn holds is
// never made reachable from it.
func adoptedGrantsRefusal(req createRunRequest, spec types.RunPolicySpec) *runRefusal {
	if len(spec.EligibleGrants) == 0 {
		return nil
	}
	field := "policy"
	if req.InlinePolicy != nil && len(req.InlinePolicy.EligibleGrants) > 0 {
		field = "inline_policy"
	}
	ref := runError(http.StatusUnprocessableEntity, reasonRequestFieldUnavailable, fmt.Sprintf(
		"%s is not available on an adopted run as it stands: the policy this run resolves to carries %d credential grant(s), and Wardyn puts no credential where it cannot see, which includes a pod your platform created.",
		field, len(spec.EligibleGrants)))
	ref.body.Field = field
	return ref
}

// adoptedRedirectRefusal refuses an adopted run whose policy reaches a host that a redirect of the organisation fronts
// with a credential: dispatch adds that credential to the run's proxy (planArtifactRedirect), and a pod the platform
// created cannot be given one, so the run would fail at dispatch with nothing the person could act on. It reads the
// rows tokenedRedirects reads for dispatch. nil when the organisation has no such redirect or the policy reaches none
// of the hosts.
func (s *Server) adoptedRedirectRefusal(r *http.Request, req createRunRequest, spec types.RunPolicySpec) *runRefusal {
	if s.cfg.Store == nil {
		return nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		return runServerError("read site config", err)
	}
	if len(sc.EgressRedirects) == 0 {
		return nil
	}
	lane, on := resolveADOEntraRun(sc, spec.WorkspaceRepos, req.Repo, adoLaneOwnerOf(r))
	tokened, err := s.tokenedRedirects(r.Context(), spec, sc, resolvedLaneHosts(lane, on))
	if err != nil {
		return ownershipUnreadable()
	}
	if len(tokened) == 0 {
		return nil
	}
	have := artifactRunHostSet(spec.AllowedDomains)
	reached := tokened[0].host
	for _, h := range redirectPublicHosts(sc.EgressRedirects[tokened[0].index]) {
		if runReachesAny(have, []string{h}) {
			reached = h
			break
		}
	}
	ref := runError(http.StatusUnprocessableEntity, reasonRequestFieldUnavailable, fmt.Sprintf(
		"policy is not available on an adopted run as it stands: it reaches %s, which your organisation redirects through a mirror that needs a credential, and a pod your platform created cannot be given that credential; ask an administrator to change the redirect, or drop %s from the policy.",
		reached, reached))
	ref.body.Field = "policy"
	return ref
}

// stepPodAdoption checks an adopted run's terms and keeps them on the fold: the placement can hold the pod at once, the
// organisation and the run's own layers ask for no recording and no recording-only output, the proxy is proven before the pod starts, and the containers fit the
// run's size. At create it also reads the ticket, whose hash the run row stores and whose plain form rides the 201
// once. Image admission is stepContainerAdmission's, after every cheaper gate. A run that is not adopted passes.
func (s *Server) stepPodAdoption(f *runFold, _ *foldRecorder) bool {
	if !isAdoptedRun(*f.req) {
		return true
	}
	w := f.req.Workload
	refuseAt := func(field, msg string) bool {
		ref := runError(http.StatusUnprocessableEntity, reasonRequestFieldUnavailable, msg)
		ref.body.Field = field
		return !ref.write(s, f.w, f.r)
	}
	refuse := func(msg string) bool { return refuseAt("workload.namespace", msg) }
	if adoptedGrantsRefusal(*f.req, f.spec).write(s, f.w, f.r) {
		return false
	}
	if f.place.pooled && f.place.placement != types.PlacementRemote {
		return refuse("an adopted run runs on this server's own Kubernetes cluster; its runner pool would place it on a runner, which cannot hold a pod in your namespace")
	}
	// Only the create's 201 carries the ticket, and a run that waits in its pool's queue is answered without one.
	if f.queued {
		return refuse("an adopted run cannot wait in its runner pool's queue, because its ticket is answered only when it is created; its pool caps its runs at once or has no room for it now")
	}
	if ok, why := s.podAdoptionReady(f.r.Context(), f.place, w.Namespace, f.enforced); !ok {
		return refuse(why)
	}
	// The create's own walls read does not see the launch's wall preset, so its recording level is read here.
	if r := wallPresetRecording(f.source.wallPreset); r != nil && r.Rank() > types.RecordingOff.Rank() {
		return refuse(adoptedRecordingRefusalMsg(types.RecordingFloorWalls))
	}
	choice, refusal := s.createRecordingChoice(f.r.Context(), f.r, f.spec.Recording, f.place, f.ceiling, f.policyID == nil, includedHarnessIDs(*f.req))
	if refusal.write(s, f.w, f.r) {
		return false
	}
	if src := choice.FloorSource(); src != "" {
		return refuse(adoptedRecordingRefusalMsg(src))
	}
	if msg := adoptedRecordingLevelRefusal(choice); msg != "" && s.cfg.RecordingStore != nil { // a server that keeps no recordings records no run, whatever the level
		return refuseAt("recording", msg)
	}
	var outputFloor types.RecordingOutput
	if !f.ceiling.Operator {
		outputFloor = f.ceiling.Spec.RecordingOutput
	}
	if msg := adoptedRecordingOutputRefusal(f.spec, outputFloor); msg != "" {
		return refuseAt("recording_output", msg)
	}
	if s.adoptedRedirectRefusal(f.r, *f.req, f.spec).write(s, f.w, f.r) {
		return false
	}
	if !s.cfg.StartAfterReadback {
		return refuse("adopted pods need WARDYN_START_AFTER_READBACK on, so the run's proxy is proven before the pod starts")
	}
	adopted := &types.RunPodAdoption{Namespace: w.Namespace, Containers: make([]types.RunAdoptedContainer, len(w.Containers))}
	for i, c := range w.Containers {
		adopted.Containers[i] = types.RunAdoptedContainer{Name: c.Name, Image: c.Image, CPUMillis: c.CPUMillis, MemoryMiB: c.MemoryMiB}
	}
	if adoptedBudgetRefusal(adopted.Containers, f.spec.Resources).write(s, f.w, f.r) {
		return false
	}
	if f.mode == foldCreate {
		var err error
		if f.adoptionTicket, adopted.TicketSHA256, err = newAdoptionTicket(rand.Reader); err != nil {
			writeServerError(f.w, f.r, "create an adoption ticket", err)
			return false
		}
	}
	f.adopted = adopted
	return true
}

// adoptionView is the adopted run's view for GET /runs/{id} and the 201: where its pod stands and what the pod
// must carry. It never holds the ticket or its hash.
func (s *Server) adoptionView(ctx context.Context, runID uuid.UUID, class types.ConfinementClass, a types.RunPodAdoption) *client.RunAdoption {
	state := adoptionWaiting
	switch {
	case a.Refusal != "":
		state = adoptionRefused
	case a.PodUID != "":
		state = adoptionBound
	}
	containers := make([]client.AdoptedContainer, len(a.Containers))
	for i, c := range a.Containers {
		containers[i] = client.AdoptedContainer{Name: c.Name, Image: c.Image, CPUMillis: c.CPUMillis, MemoryMiB: c.MemoryMiB}
	}
	return &client.RunAdoption{
		Namespace: a.Namespace, State: state, Pod: a.PodName, Refusal: a.Refusal,
		PodRequirements: &client.AdoptionPodRequirements{
			SchedulingGate: podAdoptionGate,
			Labels: map[string]string{
				podAdoptionLabelManaged:   "true",
				podAdoptionLabelComponent: podAdoptionComponent,
				podAdoptionLabelRunID:     runID.String(),
			},
			TicketAnnotation: podAdoptionTicketAnnotation,
			RuntimeClassName: s.podAdoptionRuntimeClass(ctx, class),
			EnvConfigMap:     "wardyn-run-" + runID.String() + "-env",
			CAConfigMap:      "wardyn-run-" + runID.String() + "-ca",
			Containers:       containers,
		},
	}
}

// runPodAdoptionReader reads a run's pod adoption; none is nil, nil. The Postgres store has it.
type runPodAdoptionReader interface {
	RunPodAdoption(ctx context.Context, runID uuid.UUID) (*types.RunPodAdoption, error)
}

// runAdoptionOf is the adoption view of a stored run, nil for a run that adopts no pod. A background run is the
// only kind that can; a read that fails leaves the view out and says so in the log, as the other optional parts of
// the run read do.
func (s *Server) runAdoptionOf(ctx context.Context, run types.AgentRun) *client.RunAdoption {
	rd, ok := s.cfg.Store.(runPodAdoptionReader)
	if !ok || !run.BackgroundOnly() {
		return nil
	}
	a, err := rd.RunPodAdoption(ctx, run.ID)
	if err != nil {
		slog.WarnContext(ctx, "api: could not read the run's pod adoption", "run_id", run.ID, "error", err)
		return nil
	}
	if a == nil {
		return nil
	}
	return s.adoptionView(ctx, run.ID, run.ConfinementClass, *a)
}

// stampPodAdoption writes an adopted run's terms on its run.create datum: the namespace and each container's
// admitted image, size and verdict. Never the ticket or its hash.
func stampPodAdoption(data map[string]any, a *types.RunPodAdoption) {
	if a == nil {
		return
	}
	cs := make([]map[string]any, 0, len(a.Containers))
	for _, c := range a.Containers {
		cs = append(cs, map[string]any{"name": c.Name, "image": c.Image, "cpu_millis": c.CPUMillis,
			"memory_mib": c.MemoryMiB, "image_admission": c.ImageAdmission})
	}
	data["pod_adoption"] = map[string]any{"namespace": a.Namespace, "containers": cs}
}
