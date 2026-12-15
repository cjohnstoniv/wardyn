// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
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
	g := newGateRig(t, store.ProxyStartExpected, true)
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
	if !g.srv.releaseGatedStart(context.Background(), g.createCtx, run, &g.sb, g.start, dispatchParams{}, nil) {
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
	g.srv.recordPodAdoptionFailure(context.Background(), run, err, "")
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
	ok := g.srv.releaseGatedStart(context.Background(), g.createCtx, run, &g.sb, g.start, dispatchParams{}, nil)
	g.wantFailedRelease(t, ok, "not_released", 1, 0)
	if row := g.createRow(t); row["reason"] != reasonPodAdoptionRefused {
		t.Errorf("run.create failure reason = %v, want %s", row["reason"], reasonPodAdoptionRefused)
	}
	data := adoptionAuditData(t, g, "failure")
	if data["namespace"] != adoptNamespace || data["field"] != "spec.containers[0].image" || data["pod"] != "app-pod" || data["gate"] != "not_released" {
		t.Errorf("run.pod_adoption failure row = %v, want namespace, field, pod and gate not_released", data)
	}
	if fmt.Sprint(st.refused) != "[spec.containers[0].image]" {
		t.Errorf("RefuseRunPodAdoption calls = %v, want the field", st.refused)
	}
	if len(st.bound) != 0 {
		t.Errorf("a refused release bound %v", st.bound)
	}
}

// TestAdoptedRunReleaseHoldLostAudited_PG: the pod left Wardyn's hold before the release (ErrGateHoldLost joined with
// the refusal, as the driver answers it): the run.pod_adoption failure row carries gate not_held as the run.create row
// does, and the run's hint and the row's refusal say the containers may have run, never that Wardyn did not start it.
func TestAdoptedRunReleaseHoldLostAudited_PG(t *testing.T) {
	g, st, run := adoptedGateRig(t)
	g.rn.releaseErr = fmt.Errorf("k8s: release gate: %w: %w (spec.schedulingGates): %w", runner.ErrGateNotReleased, runner.ErrGateHoldLost,
		&runner.AdoptionRefusal{Field: "spec.schedulingGates", Pod: "app-pod"})
	ok := g.srv.releaseGatedStart(context.Background(), g.createCtx, run, &g.sb, g.start, dispatchParams{}, nil)
	g.wantFailedRelease(t, ok, "not_held", 1, 0)
	data := adoptionAuditData(t, g, "failure")
	if data["gate"] != "not_held" || data["namespace"] != adoptNamespace || data["field"] != "spec.schedulingGates" {
		t.Errorf("run.pod_adoption failure row = %v, want gate not_held, the namespace and the field", data)
	}
	if hint := g.d.st.FailureHint(); !strings.Contains(hint, "left Wardyn's hold") || !strings.Contains(hint, "may have run") || strings.Contains(hint, "did not start") {
		t.Errorf("failure hint = %q, want the hold lost and that the containers may have run", hint)
	}
	if len(st.refused) != 1 || !strings.Contains(st.refused[0], "may have run") {
		t.Errorf("RefuseRunPodAdoption calls = %v, want the hold-lost sentence", st.refused)
	}
}

// TestPodAdoptionRefusalHints: each of the four refusals reads as what it is.
func TestPodAdoptionRefusalHints(t *testing.T) {
	for _, tc := range []struct {
		name string
		ar   *runner.AdoptionRefusal
		want string
	}{
		{"no pod", &runner.AdoptionRefusal{}, "no pod carrying this run's ticket appeared in team-a before the start deadline"},
		{"a contested ticket", &runner.AdoptionRefusal{Field: "metadata.annotations[wardyn.dev/run-ticket]"}, "more than one pod carries this run's ticket"},
		{"a namespace or network policy not ready", &runner.AdoptionRefusal{Pod: "app-pod"}, "network policy in it, was not ready"},
		{"a mismatch", &runner.AdoptionRefusal{Field: "spec.containers[0].image", Pod: "app-pod"}, "did not match it: spec.containers[0].image"},
		{"a pod whose ticket changed", &runner.AdoptionRefusal{Field: "metadata.annotations[wardyn.dev/run-ticket]", Pod: "app-pod"}, "did not match it: metadata.annotations[wardyn.dev/run-ticket]"},
	} {
		if got := podAdoptionRefusalHint(tc.ar, adoptNamespace); !strings.Contains(got, tc.want) {
			t.Errorf("%s: hint = %q, want it to contain %q", tc.name, got, tc.want)
		}
	}
}

// grantAdoptStore is dispatchTestStore with a pod-adoption row.
type grantAdoptStore struct {
	*dispatchTestStore
	row *types.RunPodAdoption
}

func (s *grantAdoptStore) RunPodAdoption(context.Context, uuid.UUID) (*types.RunPodAdoption, error) {
	return s.row, nil
}

// TestAdoptedRunWithStoredGrantFailsDispatch: a grant row the create door did not write, on an adopted run, fails the
// run at dispatch with the credential sentence and the run.create and run.pod_adoption failure rows; no sandbox is
// created.
func TestAdoptedRunWithStoredGrantFailsDispatch(t *testing.T) {
	rn := &killRaceRunner{fakeRunner: &fakeRunner{}}
	srv, base, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
	run.Experience = types.ExperienceBackground
	base.grants = []types.CredentialGrant{{ID: uuid.New(), RunID: run.ID, Spec: types.GrantSpec{Kind: types.GrantAPIKey}}}
	srv.cfg.Store = &grantAdoptStore{dispatchTestStore: base, row: &types.RunPodAdoption{Namespace: adoptNamespace, TicketSHA256: make([]byte, 32),
		Containers: []types.RunAdoptedContainer{{Name: "app", Image: adoptedImage, CPUMillis: 100, MemoryMiB: 128}}}}
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "t", Image: "wardyn/claude-code:latest", Policy: types.RunPolicySpec{MinConfinementClass: types.CC1}})
	rn.mu.Lock()
	creates := rn.createCalls
	rn.mu.Unlock()
	if creates != 0 || base.State() != types.RunFailed || base.FailureHint() != adoptedCredentialsHint {
		t.Errorf("creates = %d, state %s, hint %q; want no create, FAILED and the credential sentence", creates, base.State(), base.FailureHint())
	}
	ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure")
	if ev == nil || !strings.Contains(string(ev.Data), reasonPodAdoptionRefused) || !strings.Contains(string(ev.Data), `"credentials":["grants"]`) {
		t.Errorf("run.create failure row = %v, want reason %s and credentials [grants]", ev, reasonPodAdoptionRefused)
	}
	if ev := findAudit(audit.snapshot(), run.ID, "run.pod_adoption", "failure"); ev == nil || !strings.Contains(string(ev.Data), `"namespace":"`+adoptNamespace+`"`) {
		t.Errorf("run.pod_adoption failure row = %v, want the namespace", ev)
	}
}

// dispatchAdopted runs dispatchRun for a pending adopted background run that has no stored grant rows, with p, and
// returns the runner, the store, the audit recorder and the run.
func dispatchAdopted(t *testing.T, p dispatchParams) (*fakeRunner, *dispatchTestStore, *recRecorder, types.AgentRun) {
	t.Helper()
	fr := &fakeRunner{}
	srv, base, audit, run := dispatchTeardownFixture(t, fr, types.RunPending)
	run.Experience = types.ExperienceBackground
	srv.cfg.Store = &grantAdoptStore{dispatchTestStore: base, row: &types.RunPodAdoption{Namespace: adoptNamespace, TicketSHA256: make([]byte, 32),
		Containers: []types.RunAdoptedContainer{{Name: "app", Image: adoptedImage, CPUMillis: 100, MemoryMiB: 128}}}}
	p.RunToken, p.Image = "run-token", "wardyn/claude-code:latest"
	p.Policy.MinConfinementClass = types.CC1
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), p)
	return fr, base, audit, run
}

// TestAdoptedRunWithAProxyCredentialFailsDispatch: with no grant row, a credential that joins the run's proxy during
// dispatch (here an injection, as a component authors) fails the run at applyPodAdoption with the credential sentence
// and the run.create failure row naming it; no sandbox is created. The backstop is not the grant-row check's.
func TestAdoptedRunWithAProxyCredentialFailsDispatch(t *testing.T) {
	fr, st, audit, run := dispatchAdopted(t, dispatchParams{
		Policy:     types.RunPolicySpec{AllowedDomains: []string{"kept.example"}},
		Injections: []runner.InjectionGrant{componentRule("kept.example")},
		Components: componentDispatch{MITMHosts: []string{"kept.example:443"}},
	})
	if fr.createCalls != 0 || st.State() != types.RunFailed || st.FailureHint() != adoptedSettingsCredentialHint {
		t.Errorf("creates = %d, state %s, hint %q; want no create, FAILED and the settings credential sentence", fr.createCalls, st.State(), st.FailureHint())
	}
	if ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure"); ev == nil || !strings.Contains(string(ev.Data), reasonPodAdoptionRefused) || !strings.Contains(string(ev.Data), `"Injection"`) {
		t.Errorf("run.create failure row = %v, want reason %s and the Injection field named", ev, reasonPodAdoptionRefused)
	}
}

// TestAdoptedCredentialsHintFor: a proxy injection, an Azure DevOps gate, a gateway identity or gateway headers alone is a
// credential the organisation adds, and the hint says so rather than telling the person to remove grants they never chose; a stored grant, a secret
// environment, or either of those beside an organisation's credential, keeps the grants sentence.
func TestAdoptedCredentialsHintFor(t *testing.T) {
	for _, tc := range []struct {
		what []string
		want string
	}{
		{[]string{"Injection"}, adoptedSettingsCredentialHint},
		{[]string{"ADOGrant"}, adoptedSettingsCredentialHint},
		{[]string{"Injection", "ADOGrant"}, adoptedSettingsCredentialHint},
		{[]string{"GatewayIdentity"}, adoptedSettingsCredentialHint},
		{[]string{"LLMHeaders"}, adoptedSettingsCredentialHint},
		{[]string{"LLMHeaders", "GatewayIdentity"}, adoptedSettingsCredentialHint},
		{[]string{"SecretEnv", "GatewayIdentity"}, adoptedCredentialsHint},
		{[]string{"SecretEnv", "LLMHeaders"}, adoptedCredentialsHint},
		{[]string{"SecretEnv", "Injection"}, adoptedCredentialsHint},
		{[]string{"ADOGrant", "GitGrants"}, adoptedCredentialsHint},
		{[]string{"grants"}, adoptedCredentialsHint},
		{[]string{"grants", "Injection"}, adoptedCredentialsHint},
		{[]string{"SecretEnv"}, adoptedCredentialsHint},
	} {
		if got := adoptedCredentialsHintFor(tc.what); got != tc.want {
			t.Errorf("%v: hint %q, want %q", tc.what, got, tc.want)
		}
	}
	if !strings.Contains(adoptedSettingsCredentialHint, "your organisation's settings add a credential") || strings.Contains(adoptedSettingsCredentialHint, "no credential grants") {
		t.Errorf("the settings hint %q must name the organisation's settings and not tell the person to remove grants", adoptedSettingsCredentialHint)
	}
}

// TestAdoptedRunCleanDispatchCreatesOnce: an adopted run that carries no credential goes through every step of dispatch
// to its one CreateSandbox, with the adoption terms on the spec. A step that always set a checked field would fail it.
func TestAdoptedRunCleanDispatchCreatesOnce(t *testing.T) {
	fr, st, _, _ := dispatchAdopted(t, dispatchParams{})
	if fr.createCalls != 1 {
		t.Fatalf("CreateSandbox calls = %d (state %s, hint %q), want 1", fr.createCalls, st.State(), st.FailureHint())
	}
	if pa := fr.lastSpec.PodAdoption; pa == nil || pa.Namespace != adoptNamespace || fr.lastSpec.GateAgent {
		t.Errorf("the created spec's adoption = %+v, gate agent %v; want the namespace and no agent gate", pa, fr.lastSpec.GateAgent)
	}
}

// TestAdoptedCredentialsNamesEveryCredentialField: adoptedCredentials answers each credential field of
// runner.ProxyConfig that the scrub's census names, set alone, except the proxy's own outbound proxy; and no other
// field. A new credential field must be classified in both.
func TestAdoptedCredentialsNamesEveryCredentialField(t *testing.T) {
	ct := reflect.TypeFor[runner.ProxyConfig]()
	exempt := map[string]bool{"UpstreamProxyURL": true} // the proxy's own outbound setting, which no request from the pod can spend
	for i := range ct.NumField() {
		f := ct.Field(i)
		if f.Name == "Policy" {
			continue
		}
		var spec runner.SandboxSpec
		reflect.ValueOf(&spec.ProxyConfig).Elem().Field(i).Set(setValueOf(t, f.Type))
		want := slices.Contains(proxyCredentialFields, f.Name) && !exempt[f.Name]
		got := adoptedCredentials(spec)
		if want != (len(got) == 1 && got[0] == f.Name) || (!want && len(got) != 0) {
			t.Errorf("runner.ProxyConfig.%s set alone: adoptedCredentials = %v, want [%s] = %v", f.Name, got, f.Name, want)
		}
	}
	if got := adoptedCredentials(runner.SandboxSpec{SecretEnv: map[string]string{"K": "v"}}); !slices.Equal(got, []string{"SecretEnv"}) {
		t.Errorf("a secret environment: %v, want [SecretEnv]", got)
	}
	if got := adoptedCredentials(runner.SandboxSpec{}); len(got) != 0 {
		t.Errorf("an empty spec: %v, want none", got)
	}
}

// TestAdoptedRecordingOffResolvesTheChoice: the dispatch backstop resolves the run's recording choice, walls included.
// A walls floor (here a wall preset's) above off fails the run with the same sentence create gives; a run nothing makes
// a minimum is marked policy_off when the organisation keeps recordings and org_off when it keeps none.
func TestAdoptedRecordingOffResolvesTheChoice(t *testing.T) {
	terminal := types.RecordingTerminal
	t.Run("a walls floor fails the run", func(t *testing.T) {
		srv, st, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
		srv.cfg.RecordingStore = fsRecordingStore(t)
		run.WallPreset = &types.WallPresetOnRun{Spec: types.PersonalWallsSpec{Recording: &terminal}}
		var spec runner.SandboxSpec
		if srv.adoptedRecordingOff(context.Background(), &run, &spec, types.RunPolicySpec{}, dispatchCeiling{}, types.SiteConfig{}, nil) {
			t.Fatal("adoptedRecordingOff = true under a walls recording floor, want the run failed")
		}
		if st.State() != types.RunFailed || st.FailureHint() != adoptedRecordingRefusalMsg(types.RecordingFloorWalls) || spec.Record != nil {
			t.Errorf("state %s, hint %q, record %v; want FAILED with the walls sentence and no recording decision", st.State(), st.FailureHint(), spec.Record)
		}
		if ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure"); ev == nil || !strings.Contains(string(ev.Data), `"recording_floor":"walls"`) {
			t.Errorf("run.create failure row = %v, want recording_floor walls", ev)
		}
	})
	t.Run("a level the policy or the organisation chooses fails the run", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			policy types.RunPolicySpec
			site   types.SiteConfig
			want   string
		}{
			{"the policy's own level", types.RunPolicySpec{Recording: types.RecordingTerminal}, types.SiteConfig{}, "this run's policy sets a session recording level"},
			{"the organisation's unlocked default", types.RunPolicySpec{}, types.SiteConfig{Recording: &types.SiteRecording{Level: types.RecordingTerminal}}, "your organisation's default session recording level"},
		} {
			srv, st, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
			srv.cfg.RecordingStore = fsRecordingStore(t)
			var spec runner.SandboxSpec
			if srv.adoptedRecordingOff(context.Background(), &run, &spec, tc.policy, dispatchCeiling{}, tc.site, nil) {
				t.Fatalf("%s: adoptedRecordingOff = true, want the run failed", tc.name)
			}
			if st.State() != types.RunFailed || !strings.Contains(st.FailureHint(), tc.want) || spec.Record != nil || run.NotRecorded != "" {
				t.Errorf("%s: state %s, hint %q, record %v, not_recorded %q; want FAILED naming %q and no recording decision", tc.name, st.State(), st.FailureHint(), spec.Record, run.NotRecorded, tc.want)
			}
			if ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure"); ev == nil || !strings.Contains(string(ev.Data), `"recording_level":"terminal"`) ||
				!strings.Contains(string(ev.Data), reasonPodAdoptionRefused) {
				t.Errorf("%s: run.create failure row = %v, want reason %s and recording_level terminal", tc.name, ev, reasonPodAdoptionRefused)
			}
		}
	})
	t.Run("nothing requires it", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			store  bool
			wantNR types.RunNotRecorded
		}{{"the organisation keeps recordings", true, types.NotRecordedPolicyOff}, {"it keeps none", false, types.NotRecordedOrgOff}} {
			srv, st, _, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
			if tc.store {
				srv.cfg.RecordingStore = fsRecordingStore(t)
			}
			var spec runner.SandboxSpec
			if !srv.adoptedRecordingOff(context.Background(), &run, &spec, types.RunPolicySpec{}, dispatchCeiling{}, types.SiteConfig{}, nil) {
				t.Fatalf("%s: adoptedRecordingOff = false (state %s, hint %q)", tc.name, st.State(), st.FailureHint())
			}
			if run.NotRecorded != tc.wantNR || spec.Record == nil || *spec.Record {
				t.Errorf("%s: not_recorded %q, record %v; want %q and the runner asked not to record", tc.name, run.NotRecorded, spec.Record, tc.wantNR)
			}
		}
	})
}

// TestAdoptedRecordingOffRefusesRecordingOnlyOutput: the dispatch backstop refuses an adopted run whose output its policy,
// or a ceiling that binds it (read now, so one tightened after the create), keeps in its recording only, whether or not
// the server keeps recordings and with no recording level chosen; an operator's ceiling binds no one and streaming passes.
func TestAdoptedRecordingOffRefusesRecordingOnlyOutput(t *testing.T) {
	only := types.RecordingOutputOnly
	for _, tc := range []struct {
		name    string
		policy  types.RunPolicySpec
		ceiling dispatchCeiling
		store   bool
		want    string // "" passes
	}{
		{"the policy asks, no level chosen", types.RunPolicySpec{RecordingOutput: only}, dispatchCeiling{}, true, "this run's policy keeps its output in its recording only"},
		{"the policy asks, no recording store", types.RunPolicySpec{RecordingOutput: only}, dispatchCeiling{}, false, "this run's policy keeps its output in its recording only"},
		{"a tightened ceiling binds the run", types.RunPolicySpec{RecordingOutput: types.RecordingOutputStream}, dispatchCeiling{recordingBound: true, recordingOutput: only}, true, "your governance profile keeps a run's output in its recording only"},
		{"a tightened ceiling, no recording store", types.RunPolicySpec{}, dispatchCeiling{recordingBound: true, recordingOutput: only}, false, "your governance profile keeps a run's output in its recording only"},
		{"an operator's ceiling binds no one", types.RunPolicySpec{}, dispatchCeiling{recordingOutput: only}, true, ""},
		{"the output streams", types.RunPolicySpec{RecordingOutput: types.RecordingOutputStream}, dispatchCeiling{recordingBound: true, recordingOutput: types.RecordingOutputStream}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
			if tc.store {
				srv.cfg.RecordingStore = fsRecordingStore(t)
			}
			var spec runner.SandboxSpec
			ok := srv.adoptedRecordingOff(context.Background(), &run, &spec, tc.policy, tc.ceiling, types.SiteConfig{}, nil)
			if tc.want == "" {
				if !ok || spec.Record == nil || *spec.Record {
					t.Fatalf("adoptedRecordingOff = %v, record %v (state %s, hint %q); want the run to go on unrecorded", ok, spec.Record, st.State(), st.FailureHint())
				}
				return
			}
			if ok || st.State() != types.RunFailed || !strings.Contains(st.FailureHint(), tc.want) || spec.Record != nil || run.NotRecorded != "" {
				t.Fatalf("ok %v, state %s, hint %q, record %v, not_recorded %q; want FAILED naming %q and no recording decision", ok, st.State(), st.FailureHint(), spec.Record, run.NotRecorded, tc.want)
			}
			if ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure"); ev == nil || !strings.Contains(string(ev.Data), `"recording_output":"recording-only"`) ||
				!strings.Contains(string(ev.Data), reasonPodAdoptionRefused) {
				t.Errorf("run.create failure row = %v, want reason %s and recording_output recording-only", ev, reasonPodAdoptionRefused)
			}
		})
	}
}

// TestAdoptedRecordingLevelRefusal: a level the policy or the organisation's default chooses above off is refused, whoever
// chose it; off chosen, or nothing chosen (the level an organisation that chose none gives is nobody's choice), is not.
func TestAdoptedRecordingLevelRefusal(t *testing.T) {
	terminal, off := types.RecordingTerminal, types.RecordingOff
	for _, tc := range []struct {
		name   string
		choice types.RecordingChoice
		want   string // "" passes
	}{
		{"nothing chosen", types.RecordingChoice{}, ""},
		{"an organisation that chose none, a member's own policy", types.RecordingChoice{MemberAuthored: true, Org: &types.SiteRecording{}}, ""},
		{"the policy chooses off", types.RecordingChoice{Policy: off}, ""},
		{"the organisation chooses off", types.RecordingChoice{Org: &types.SiteRecording{Level: off}}, ""},
		{"the policy chooses terminal", types.RecordingChoice{Policy: terminal}, "this run's policy sets a session recording level"},
		{"the organisation's default is terminal", types.RecordingChoice{Org: &types.SiteRecording{Level: terminal}}, "your organisation's default session recording level"},
		{"a member cannot opt out of the organisation's default", types.RecordingChoice{Policy: off, MemberAuthored: true, Org: &types.SiteRecording{Level: terminal}}, "a member's own policy cannot go under it"},
	} {
		got := adoptedRecordingLevelRefusal(tc.choice)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: refusal %q, want %q", tc.name, got, tc.want)
		}
	}
	// Policy off is what the member already has: the sentence must not ask for it, and the other source keeps its advice.
	member := adoptedRecordingLevelRefusal(types.RecordingChoice{Policy: off, MemberAuthored: true, Org: &types.SiteRecording{Level: terminal}})
	if strings.Contains(member, "Set recording to off") {
		t.Errorf("a member whose policy is already off was told %q", member)
	}
	if org := adoptedRecordingLevelRefusal(types.RecordingChoice{Org: &types.SiteRecording{Level: terminal}}); !strings.Contains(org, "Set recording to off in the policy") {
		t.Errorf("an organisation default that a policy can opt out of lost its advice: %q", org)
	}
}

// TestAdoptedRecordingLevelNeedsAStore: a server that keeps no recordings records no run, so no level refuses at dispatch;
// a floor still does.
func TestAdoptedRecordingLevelNeedsAStore(t *testing.T) {
	srv, st, _, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
	var spec runner.SandboxSpec
	site := types.SiteConfig{Recording: &types.SiteRecording{Level: types.RecordingTerminal}}
	if !srv.adoptedRecordingOff(context.Background(), &run, &spec, types.RunPolicySpec{Recording: types.RecordingTerminal}, dispatchCeiling{}, site, nil) {
		t.Fatalf("adoptedRecordingOff = false with no recording store (state %s, hint %q), want the run to go on", st.State(), st.FailureHint())
	}
	if run.NotRecorded != types.NotRecordedOrgOff || spec.Record == nil || *spec.Record {
		t.Errorf("not_recorded %q, record %v; want org_off and the runner asked not to record", run.NotRecorded, spec.Record)
	}
	srv, st, _, run = dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
	locked := types.SiteConfig{Recording: &types.SiteRecording{Level: types.RecordingTerminal, Locked: true}}
	if srv.adoptedRecordingOff(context.Background(), &run, &spec, types.RunPolicySpec{}, dispatchCeiling{}, locked, nil) || st.State() != types.RunFailed {
		t.Errorf("a locked organisation level with no store: state %s, want the run failed by its floor", st.State())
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
			g := newGateRig(t, store.ProxyStartExpected, true)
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
	return &runner.PodAdoptionSupport{Namespaces: []runner.PodAdoptionNamespace{{Name: adoptNamespace, Ready: ready, Refusal: refusal}},
		RuntimeClassNames: map[types.ConfinementClass]string{types.CC1: ""}}
}

// TestAdoptedCreateLiveWhenNamespaceReady_PG: with the capability listing a ready namespace the create answers 201; a
// namespace that is not ready answers 422 carrying its refusal; a pool that places the run on a runner is refused too.
// The harness's pool places it on this server's own executor.
func TestAdoptedCreateLiveWhenNamespaceReady_PG(t *testing.T) {
	srv, _ := adoptionReadyServer(t)
	srv.adoptionReady = nil
	// The harness's floor is CC2 and the fake offers up to CC3, which an untouched launch gets: the substrate serves both.
	ready := adoptSupport(true, "")
	ready.RuntimeClassNames[types.CC2], ready.RuntimeClassNames[types.CC3] = "gvisor", "kata"
	srv.cfg.Runner = &adoptCapsRunner{fakeRunner: &fakeRunner{}, support: ready}
	if w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody); w.Code != http.StatusCreated {
		t.Fatalf("ready namespace: %d %s, want 201", w.Code, w.Body)
	}
	srv.cfg.Runner = &adoptCapsRunner{fakeRunner: &fakeRunner{}, support: adoptSupport(false, "the admission policy is missing")}
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody)
	wantFieldUnavailable(t, w.Code, w.Body.Bytes(), "workload.namespace", "the admission policy is missing")
	ok, why := srv.podAdoptionReady(context.Background(), runPlacement{pooled: true, placement: types.PlacementLocal}, adoptNamespace, types.CC1)
	if ok || why == "" {
		t.Errorf("a pool that places the run on a runner: ready = %v (%q), want a refusal", ok, why)
	}
	if ok, why = srv.podAdoptionReady(context.Background(), runPlacement{}, "elsewhere", types.CC1); ok || why == "" {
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
	for _, r := range slices.Concat(rows(adoptSupport(true, "")), rows(adoptSupport(false, "the admission policy is missing"))) {
		assertSetupCheckBlocking(t, r)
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
	id, err := uuid.Parse(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The create answers PENDING and its start runs detached: it writes the run's proxy config, creates the sandbox,
	// records its ref, and here the run then fails (hosted CI saw FAILED 0.12s in). Snapshot once that start is done, so a
	// change seen below is a door's, not the start's.
	srv.WaitBackground()
	runBefore, err := pg.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// Seed the stored policy the egress door would edit, so that comparing it is not comparing two empty reads.
	srv.cfg.RunConfigKey = make([]byte, kek.DEKSize)
	if err := srv.keepRunProxyConfig(context.Background(), id, runner.ProxyConfig{Policy: types.RunPolicySpec{
		AllowedDomains: []string{"example.com", "kept.example"}, DeniedDomains: []string{"denied.example"}}}); err != nil {
		t.Fatal(err)
	}
	policyBefore, err := srv.loadRunProxyConfig(context.Background(), id)
	if err != nil || !strings.Contains(string(policyBefore), "example.com") || !strings.Contains(string(policyBefore), "denied.example") {
		t.Fatalf("seeded policy read back as %s (%v), want the allowed and denied domains", policyBefore, err)
	}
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
	// The run itself is as it was: its state, sandbox, policy, and pause and lost marks.
	runAfter, err := pg.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if runAfter.State != runBefore.State || runAfter.SandboxRef != runBefore.SandboxRef ||
		!reflect.DeepEqual(runAfter.PausedReason, runBefore.PausedReason) || !reflect.DeepEqual(runAfter.LostAt, runBefore.LostAt) ||
		runAfter.RunnerTarget != runBefore.RunnerTarget {
		t.Errorf("a refused door changed the run: state %s -> %s, sandbox %q -> %q, paused %v -> %v, lost %v -> %v",
			runBefore.State, runAfter.State, runBefore.SandboxRef, runAfter.SandboxRef,
			runBefore.PausedReason, runAfter.PausedReason, runBefore.LostAt, runAfter.LostAt)
	}
	// The stored policy (its allowed and denied domains) is as it was: the egress door's edit never reached it.
	if after, err := srv.loadRunProxyConfig(context.Background(), id); err != nil || !bytes.Equal(after, policyBefore) {
		t.Errorf("a refused door changed the run's stored policy (read: %v):\nbefore %s\nafter  %s", err, policyBefore, after)
	}
}

// TestReviveRunProxyRefusesAnAdoptedRun: the one function that replaces a run's proxy refuses a run that adopts a pod
// by itself, whichever door called it, before it reads anything of the deployment.
func TestReviveRunProxyRefusesAnAdoptedRun(t *testing.T) {
	srv, base, _, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunRunning)
	run.Experience = types.ExperienceBackground
	srv.cfg.Store = &grantAdoptStore{dispatchTestStore: base, row: &types.RunPodAdoption{Namespace: adoptNamespace}}
	_, rerr := srv.reviveRunProxy(context.Background(), run, types.ActorSystem, "wardynd", false)
	if rerr == nil || rerr.status != http.StatusUnprocessableEntity || rerr.reason != reasonRequestFieldUnavailable {
		t.Fatalf("reviveRunProxy of an adopted run = %+v, want 422 %s", rerr, reasonRequestFieldUnavailable)
	}
}

// TestChosenRecordingLevel: why a run's level resolves above off with no floor behind it, one case per result; the
// level an organisation that chose none gives is nobody's choice and reads as off.
func TestChosenRecordingLevel(t *testing.T) {
	terminal, off := types.RecordingTerminal, types.RecordingOff
	for _, tc := range []struct {
		name   string
		choice types.RecordingChoice
		want   string
	}{
		{"nothing chosen", types.RecordingChoice{}, ""},
		{"the policy chooses off", types.RecordingChoice{Policy: off}, ""},
		{"an implicit default", types.RecordingChoice{MemberAuthored: true, Org: &types.SiteRecording{}}, ""},
		{"the policy chooses terminal", types.RecordingChoice{Policy: terminal}, chosenLevelPolicy},
		{"the organisation's default is terminal", types.RecordingChoice{Org: &types.SiteRecording{Level: terminal}}, chosenLevelOrgDefault},
		{"a member cannot opt out of the organisation's default", types.RecordingChoice{Policy: off, MemberAuthored: true, Org: &types.SiteRecording{Level: terminal}},
			chosenLevelOrgDefaultMember},
	} {
		if got := chosenRecordingLevel(tc.choice); got != tc.want {
			t.Errorf("%s: chosenRecordingLevel = %q, want %q", tc.name, got, tc.want)
		}
	}
}
