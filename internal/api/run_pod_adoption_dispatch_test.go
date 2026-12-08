// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const adoptNamespace = "team-a"

// adoptStore is the gate rig's store with a pod-adoption row, and a record of what the dispatch wrote on it.
type adoptStore struct {
	*gateStore
	mu      sync.Mutex
	row     *types.RunPodAdoption
	bound   []string // pod name + "/" + pod uid, per bind
	refused []string // the refusal kept, per RefuseRunPodAdoption
}

func (s *adoptStore) RunPodAdoption(context.Context, uuid.UUID) (*types.RunPodAdoption, error) {
	return s.row, nil
}

func (s *adoptStore) BindRunPodAdoption(_ context.Context, _ uuid.UUID, pod, uid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bound = append(s.bound, pod+"/"+uid)
	return nil
}

func (s *adoptStore) RefuseRunPodAdoption(_ context.Context, _ uuid.UUID, refusal string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused = append(s.refused, refusal)
	return nil
}

// adoptedGateRig is the held-start rig for an adopted run: its row carries a hash, the runner's sandbox names a
// pod, and the store keeps the bind.
func adoptedGateRig(t *testing.T) (*gateRig, *adoptStore, types.AgentRun) {
	t.Helper()
	g := newGateRig(t, "", true)
	row := &types.RunPodAdoption{Namespace: adoptNamespace, TicketSHA256: make([]byte, 32), Containers: []types.RunAdoptedContainer{{Name: "app", Image: adoptedImage, CPUMillis: 100, MemoryMiB: 128}}}
	st := &adoptStore{gateStore: g.st, row: row}
	g.srv.cfg.Store = st
	g.sb.AdoptedPod = "app-pod"
	run := g.d.run
	run.PodAdoption = row
	return g, st, run
}

func adoptionAuditData(t *testing.T, g *gateRig, outcome string) map[string]any {
	t.Helper()
	ev := findAudit(g.d.audit.snapshot(), g.d.run.ID, "run.pod_adoption", outcome)
	if ev == nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// waitFake is the gate fake whose Wait answers at once with an exit code, and says which ref it was asked about.
type waitFake struct {
	*gateFake
	waited chan string
}

func (w *waitFake) Wait(_ context.Context, ref string) (int, error) {
	w.waited <- ref
	return 0, nil
}

// TestAdoptedRunDispatchesThroughGatedRelease_PG: an adopted run's release goes through the held-start path as it
// is: the fake records ReleaseGate and AwaitGatedStart, the row is bound to the pod, run.pod_adoption success
// carries no ticket and no hash, and the start hands the pod to the completion watcher, whose Wait is asked for
// the sandbox's ref. (The rig stands in for Postgres.)
func TestAdoptedRunDispatchesThroughGatedRelease_PG(t *testing.T) {
	g, st, run := adoptedGateRig(t)
	if !g.srv.releaseGatedStart(context.Background(), g.createCtx, run, &g.sb, g.start, dispatchParams{}) {
		t.Fatal("releaseGatedStart = false, want the held pod released")
	}
	if r, a, _ := g.rn.counts(); r != 1 || a != 1 {
		t.Errorf("releases, awaits = %d, %d; want 1, 1", r, a)
	}
	if want := []string{"app-pod/pod-uid-1"}; fmt.Sprint(st.bound) != fmt.Sprint(want) {
		t.Errorf("bound = %v, want %v", st.bound, want)
	}
	data := adoptionAuditData(t, g, "success")
	if data == nil {
		t.Fatal("no run.pod_adoption success row")
	}
	for k, want := range map[string]any{"namespace": adoptNamespace, "pod": "app-pod", "pod_uid": "pod-uid-1", "policy_generation": float64(1)} {
		if data[k] != want {
			t.Errorf("success row %s = %v, want %v", k, data[k], want)
		}
	}
	if cs, _ := data["containers"].([]any); len(cs) != 1 {
		t.Errorf("success row containers = %v, want the one declared", data["containers"])
	}
	for _, k := range []string{"ticket", "ticket_sha256", "hash"} {
		if _, ok := data[k]; ok {
			t.Errorf("success row carries %s", k)
		}
	}
	// The start: no harness, the watcher follows the pod.
	wf := &waitFake{gateFake: g.rn, waited: make(chan string, 1)}
	g.srv.cfg.Runner = wf
	g.setState(types.RunRunning)
	g.srv.startAdopted(context.Background(), run, g.sb.Ref, nil)
	select {
	case ref := <-wf.waited:
		if ref != g.sb.Ref {
			t.Errorf("Wait was asked for %q, want %q", ref, g.sb.Ref)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the completion watcher never waited on the pod")
	}
}

// TestAdoptedRunRefusedPodFailsRun_PG: a create refused with ErrAdoptionRefused maps to pod_adoption_refused with the
// hint that names the field, the row's refusal is kept, and run.pod_adoption failure names the namespace and field.
func TestAdoptedRunRefusedPodFailsRun_PG(t *testing.T) {
	g, st, run := adoptedGateRig(t)
	err := fmt.Errorf("k8s: governed namespace %q: %w", adoptNamespace, &runner.AdoptionRefusal{Field: "spec.containers[0].image", Pod: "app-pod"})
	hint, reason := createFailureHint(run, err)
	if reason != reasonPodAdoptionRefused {
		t.Errorf("reason = %q, want %q", reason, reasonPodAdoptionRefused)
	}
	if want := "the pod your platform created for this run did not match it: spec.containers[0].image. Wardyn did not start it."; hint != want {
		t.Errorf("hint = %q, want %q", hint, want)
	}
	g.srv.recordPodAdoptionFailure(context.Background(), run, err)
	if fmt.Sprint(st.refused) != "[spec.containers[0].image]" {
		t.Errorf("refusals kept = %v, want the field", st.refused)
	}
	data := adoptionAuditData(t, g, "failure")
	if data["namespace"] != adoptNamespace || data["field"] != "spec.containers[0].image" || data["pod"] != "app-pod" {
		t.Errorf("failure row = %v, want namespace, field and pod", data)
	}
	// No pod appeared before the deadline: no field and no pod, and the hint names the namespace.
	deadline := fmt.Errorf("k8s: no pod: %w", &runner.AdoptionRefusal{})
	hint, _ = createFailureHint(run, deadline)
	if want := "no pod carrying this run's ticket appeared in " + adoptNamespace + " before the start deadline"; hint != want {
		t.Errorf("deadline hint = %q, want %q", hint, want)
	}
	if _, reason := createFailureHint(run, errors.New("the sandbox could not be created")); reason == reasonPodAdoptionRefused {
		t.Error("an error that is no refusal mapped to pod_adoption_refused")
	}
}

// TestAdoptedRunReleaseDriftAudited_PG: the runner refuses the release because the pod changed since it was
// checked (an AdoptionRefusal joined with ErrGateNotReleased): the run fails, and the refusal is audited with the
// namespace, field and pod and kept on the row.
func TestAdoptedRunReleaseDriftAudited_PG(t *testing.T) {
	g, st, run := adoptedGateRig(t)
	g.rn.releaseErr = fmt.Errorf("%w: %w", runner.ErrGateNotReleased, &runner.AdoptionRefusal{Field: "spec.containers[0].image", Pod: "app-pod"})
	ok := g.srv.releaseGatedStart(context.Background(), g.createCtx, run, &g.sb, g.start, dispatchParams{})
	g.wantFailedRelease(t, ok, "not_released", 1, 0)
	if row := g.createRow(t); row["reason"] != reasonPodAdoptionRefused {
		t.Errorf("run.create failure reason = %v, want %s", row["reason"], reasonPodAdoptionRefused)
	}
	data := adoptionAuditData(t, g, "failure")
	if data["namespace"] != adoptNamespace || data["field"] != "spec.containers[0].image" || data["pod"] != "app-pod" {
		t.Errorf("run.pod_adoption failure row = %v, want namespace, field and pod", data)
	}
	if fmt.Sprint(st.refused) != "[spec.containers[0].image]" {
		t.Errorf("RefuseRunPodAdoption calls = %v, want the field", st.refused)
	}
	if len(st.bound) != 0 {
		t.Errorf("a refused release bound %v", st.bound)
	}
}

// TestGateHonouredAdoption: an adopted run asks for a hold, so a pod held under a gate is honoured and one with no gate
// is not; a held pod for a run that asked for none is still refused.
func TestGateHonouredAdoption(t *testing.T) {
	for _, c := range []struct {
		name    string
		adopted bool
		uid     string
		want    bool
	}{
		{"adopted, no gate", true, "", false},
		{"adopted, gated", true, "pod-uid-1", true},
		{"not adopted, gated", false, "pod-uid-1", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGateRig(t, "", true)
			var spec runner.SandboxSpec
			if c.adopted {
				spec.PodAdoption = &runner.PodAdoption{Namespace: adoptNamespace}
			}
			sb := g.sb
			sb.GateUID = c.uid
			if got := g.srv.gateHonoured(context.Background(), g.d.run, spec, sb); got != c.want {
				t.Errorf("gateHonoured = %v, want %v", got, c.want)
			}
		})
	}
}

// adoptCapsRunner is a runner that publishes a pod-adoption capability.
type adoptCapsRunner struct {
	*fakeRunner
	support *runner.PodAdoptionSupport
}

func (a *adoptCapsRunner) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	c, err := a.fakeRunner.Capabilities(ctx)
	c.PodAdoption = a.support
	return c, err
}

func adoptSupport(ready bool, refusal string) *runner.PodAdoptionSupport {
	return &runner.PodAdoptionSupport{Namespaces: []runner.PodAdoptionNamespace{{Name: adoptNamespace, Ready: ready, Refusal: refusal}}}
}

// TestAdoptedCreateLiveWhenNamespaceReady_PG: with the capability listing a ready namespace the create answers 201; a
// namespace that is not ready answers 422 carrying its refusal; a pooled placement is refused too.
func TestAdoptedCreateLiveWhenNamespaceReady_PG(t *testing.T) {
	srv, _ := adoptionReadyServer(t)
	srv.adoptionReady = nil
	srv.cfg.Runner = &adoptCapsRunner{fakeRunner: &fakeRunner{}, support: adoptSupport(true, "")}
	if w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody); w.Code != http.StatusCreated {
		t.Fatalf("ready namespace: %d %s, want 201", w.Code, w.Body)
	}
	srv.cfg.Runner = &adoptCapsRunner{fakeRunner: &fakeRunner{}, support: adoptSupport(false, "the admission policy is missing")}
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody)
	wantFieldUnavailable(t, w.Code, w.Body.Bytes(), "workload.namespace", "the admission policy is missing")
	ok, why := srv.podAdoptionReady(context.Background(), runPlacement{pooled: true}, adoptNamespace)
	if ok || why == "" {
		t.Errorf("pooled placement: ready = %v (%q), want a refusal", ok, why)
	}
	if ok, why = srv.podAdoptionReady(context.Background(), runPlacement{}, "elsewhere"); ok || why == "" {
		t.Errorf("a namespace the substrate does not list: ready = %v (%q), want a refusal", ok, why)
	}
}

// TestSetupPodAdoptionRows: one row per governed namespace, ok when ready and a warning with the refusal when not,
// and none while no namespace is governed.
func TestSetupPodAdoptionRows(t *testing.T) {
	rows := func(sup *runner.PodAdoptionSupport) []SetupCheck {
		return capsServer(&adoptCapsRunner{fakeRunner: &fakeRunner{}, support: sup}).podAdoptionSetupRows(context.Background())
	}
	if got := rows(nil); len(got) != 0 {
		t.Errorf("no governed namespace gave rows %+v", got)
	}
	ready := rows(adoptSupport(true, ""))
	if len(ready) != 1 || ready[0].ID != "k8s_pod_adoption:"+adoptNamespace || ready[0].Status != "ok" {
		t.Errorf("ready row = %+v, want one ok row for the namespace", ready)
	}
	not := rows(adoptSupport(false, "the admission policy is missing"))
	if len(not) != 1 || not[0].Status != "warn" || not[0].Blocking || !strings.Contains(not[0].Detail, "the admission policy is missing") {
		t.Errorf("not-ready row = %+v, want a non-blocking warning carrying the refusal", not)
	}
}

// TestAdoptedRunDoorRefusals_PG: each per-run route that would act inside the pod, or replace the run's proxy while
// the pod's NetworkPolicy still names the old one, answers 422 request_field_unavailable for an adopted run.
func TestAdoptedRunDoorRefusals_PG(t *testing.T) {
	srv, pg := adoptionReadyServer(t)
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("create answer %s: %v", w.Body, err)
	}
	before := runCount(t, pg)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/pause", ""},
		{http.MethodPost, "/resume", ""},
		{http.MethodPost, "/move", `{"to":"cloud"}`},
		{http.MethodPost, "/revive", ""},
		{http.MethodPost, "/exec", `{"argv":["true"]}`},
		{http.MethodPost, "/computer-folder/bring-back", ""},
		{http.MethodPatch, "/egress", `{"remove_hosts":["example.com"]}`},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			w := do(t, srv, c.method, "/api/v1/runs/"+created.ID+c.path, adminToken, c.body)
			var b errorBody
			if w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.Reason != reasonRequestFieldUnavailable {
				t.Fatalf("answer %d %s, want 422 %s", w.Code, w.Body, reasonRequestFieldUnavailable)
			}
		})
	}
	if after := runCount(t, pg); after != before {
		t.Errorf("runs went from %d to %d", before, after)
	}
}
