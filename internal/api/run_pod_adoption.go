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

// podAdoptionReady says whether a pod in namespace can be adopted on the run's placement: the control-plane
// Kubernetes substrate publishes the capability with this namespace ready. It is a seam: no substrate publishes
// the capability yet, so it answers no, and a test sets adoptionReady to reach the checks behind it.
func (s *Server) podAdoptionReady(ctx context.Context, place runPlacement, namespace string) (bool, string) {
	if s.adoptionReady != nil {
		return s.adoptionReady(ctx, place, namespace)
	}
	return false, "this server does not run adopted pods yet"
}

// podAdoptionRuntimeClass is the runtime class the platform names in the pod for the run's enforced class, from
// the same published capability as podAdoptionReady; "" while none is published.
func (s *Server) podAdoptionRuntimeClass(_ context.Context, _ types.ConfinementClass) string {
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

// stepPodAdoption checks an adopted run's terms and keeps them on the fold: the placement can hold the pod, the
// organisation does not require recording, the proxy is proven before the pod starts, and the containers fit the
// run's size. At create it also reads the ticket, whose hash the run row stores and whose plain form rides the 201
// once. Image admission is stepContainerAdmission's, after every cheaper gate. A run that is not adopted passes.
func (s *Server) stepPodAdoption(f *runFold, _ *foldRecorder) bool {
	if !isAdoptedRun(*f.req) {
		return true
	}
	w := f.req.Workload
	refuse := func(msg string) bool {
		ref := runError(http.StatusUnprocessableEntity, reasonRequestFieldUnavailable, msg)
		ref.body.Field = "workload.namespace"
		return !ref.write(s, f.w, f.r)
	}
	if f.place.pooled {
		return refuse("an adopted run runs on this server's own Kubernetes cluster; its runner pool would place it on a runner, which cannot hold a pod in your namespace")
	}
	if ok, why := s.podAdoptionReady(f.r.Context(), f.place, w.Namespace); !ok {
		return refuse(why)
	}
	choice, refusal := s.createRecordingChoice(f.r.Context(), f.r, f.spec.Recording, f.place, f.ceiling, f.policyID == nil, includedHarnessIDs(*f.req))
	if refusal.write(s, f.w, f.r) {
		return false
	}
	if locked := choice.Org != nil && choice.Org.Locked && choice.Org.OrgLevel().Rank() > types.RecordingOff.Rank(); choice.Required || locked {
		return refuse("your organisation requires session recording, which Wardyn cannot do inside a pod it did not create")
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
