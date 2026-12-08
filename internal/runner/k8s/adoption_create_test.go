// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const adoptedTestUID = "adopted-uid-1"

// createRig is a ready governed namespace beside the runs namespace, and a spec for a governed run whose pod the test
// plays the platform's controller for.
type createRig struct {
	*adoptionRig
	spec  runner.SandboxSpec
	terms adoptionTerms
}

func newCreateRig(t *testing.T) *createRig {
	t.Helper()
	gateShortTeardownWait(t)
	r := newAdoptionRig(t, restricted())
	installDeleteCollectionSupport(t, r.c.cs)
	installProxyIPReactor(t, r.c.cs, "10.244.0.9")
	proveClasses(r.d)
	r.d.refreshAdoptionNamespace(context.Background(), adoptionTestNS)
	if ok, why := r.d.adoptionReady(adoptionTestNS); !ok {
		t.Fatalf("the governed namespace is not ready: %s", why)
	}
	spec := testSandboxSpec()
	spec.Resources.DiskMiB = 0 // a pod with no disk limit to check
	spec.Env["NO_PROXY"] = "10.0.0.0/8"
	terms := adoptTestTerms()
	terms.RunID, terms.RuntimeClassName = spec.RunID, ""
	spec.PodAdoption = &runner.PodAdoption{Namespace: adoptionTestNS, TicketSHA256: terms.TicketSHA256, Containers: terms.Containers}
	return &createRig{adoptionRig: r, spec: spec, terms: terms}
}

// platformPod is the pod the platform's controller creates for the run: held by the gate, as the chart's policies
// leave it.
func (r *createRig) platformPod(name, uid string) *corev1.Pod {
	p := adoptTestPod(r.terms)
	p.Name, p.Namespace, p.UID = name, adoptionTestNS, k8stypes.UID(uid)
	return p
}

func (r *createRig) putPod(t *testing.T, p *corev1.Pod) {
	t.Helper()
	if _, err := r.c.cs.CoreV1().Pods(adoptionTestNS).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// changePod changes the stored governed pod, as the API server does on a write.
func (r *createRig) changePod(t *testing.T, name string, mutate func(*corev1.Pod)) {
	t.Helper()
	obj, err := r.c.cs.Tracker().Get(podsGVR, adoptionTestNS, name)
	if err != nil {
		t.Fatalf("get the governed pod: %v", err)
	}
	p := obj.(*corev1.Pod).DeepCopy()
	mutate(p)
	if err := r.c.cs.Tracker().Update(podsGVR, p, adoptionTestNS); err != nil {
		t.Fatalf("update the governed pod: %v", err)
	}
}

// bind creates the platform's pod, then the run, and answers the held sandbox. The stored pod carries a
// resourceVersion, which the fake keeps none of.
func (r *createRig) bind(t *testing.T, mutate func(*corev1.Pod)) runner.Sandbox {
	t.Helper()
	p := r.platformPod("platform-pod", adoptedTestUID)
	if mutate != nil {
		mutate(p)
	}
	r.putPod(t, p)
	sb, err := r.d.CreateSandbox(context.Background(), r.spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	r.changePod(t, p.Name, func(p *corev1.Pod) { p.ResourceVersion = "100" })
	return sb
}

func (r *createRig) rel(sb runner.Sandbox) runner.GateRelease {
	return runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: 3}
}

func (r *createRig) entry() *adoptedEntry {
	v, _ := r.d.adoptions.Load(r.spec.RunID)
	e, _ := v.(*adoptedEntry)
	return e
}

func (r *createRig) netPolIn(ns, name string) (*networkingv1.NetworkPolicy, error) {
	return r.c.cs.NetworkingV1().NetworkPolicies(ns).Get(context.Background(), name, metav1.GetOptions{})
}

// podsOfRun counts the run's governed pods that are left.
func (r *createRig) podsOfRun(t *testing.T) int {
	t.Helper()
	pods, err := r.c.cs.CoreV1().Pods(adoptionTestNS).List(context.Background(), metav1.ListOptions{LabelSelector: adoptedPodSelector(r.spec.RunID)})
	if err != nil {
		t.Fatal(err)
	}
	return len(pods.Items)
}

// tornDown fails the test unless the run's governed pods, NetworkPolicy and ConfigMaps are all gone.
func (r *createRig) tornDown(t *testing.T) {
	t.Helper()
	if n := r.podsOfRun(t); n != 0 {
		t.Errorf("%d governed pods left, want none", n)
	}
	if _, err := r.netPolIn(adoptionTestNS, adoptedNetPolName(r.spec.RunID)); !apierrors.IsNotFound(err) {
		t.Errorf("the governed NetworkPolicy is still there (err %v)", err)
	}
	cms, err := r.c.cs.CoreV1().ConfigMaps(adoptionTestNS).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, cm := range cms.Items {
		if cm.Labels[labelRun] == r.spec.RunID.String() {
			t.Errorf("ConfigMap %q is still there", cm.Name)
		}
	}
}

// patchesOfGovernedPods are the patches sent to pods of the governed namespace.
func patchesOfGovernedPods(calls []string) int {
	n := 0
	for _, c := range calls {
		if c == "patch pods "+adoptionTestNS {
			n++
		}
	}
	return n
}

func wantRefusal(t *testing.T, err error, field string) {
	t.Helper()
	var ref *runner.AdoptionRefusal
	if !errors.As(err, &ref) || !errors.Is(err, runner.ErrAdoptionRefused) {
		t.Fatalf("err = %v, want an *AdoptionRefusal", err)
	}
	if ref.Field != field {
		t.Errorf("refusal field = %q, want %q (%v)", ref.Field, field, err)
	}
}

func TestCreateAdoptedRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*createRig)
		want string
	}{
		{"runner mode", func(r *createRig) { r.d.cfg.RunnerID = "runner-1" }, "wardyn-runnerd"},
		{"no governed namespaces", func(r *createRig) { r.d.cfg.AdoptionNamespaces = nil }, "lists no governed namespaces"},
		{"a namespace that is not listed", func(r *createRig) { r.spec.PodAdoption.Namespace = "team-z" }, `namespace "team-z" is not a governed namespace`},
		{"a namespace that is not ready", func(r *createRig) {
			r.d.adoption.mu.Lock()
			r.d.adoption.byNS[adoptionTestNS] = adoptionNSState{refusal: "a policy is missing", checkedAt: r.d.now()}
			r.d.adoption.mu.Unlock()
		}, "is not ready for runs: a policy is missing"},
		{"a namespace never read", func(r *createRig) {
			r.d.adoption.mu.Lock()
			delete(r.d.adoption.byNS, adoptionTestNS)
			r.d.adoption.mu.Unlock()
		}, "is not ready for runs: " + adoptionNotChecked},
		{"a held agent", func(r *createRig) { r.spec.GateAgent = true }, "cannot also hold its agent pod"},
		{"extra containers", func(r *createRig) { r.spec.Containers = []runner.ExtraContainer{{Name: "x"}} }, "cannot add containers"},
		{"drives", func(r *createRig) { r.spec.Drives = []types.DriveMount{{Target: "/work"}} }, "cannot mount a drive"},
		{"mounts", func(r *createRig) { r.spec.Mounts = []runner.Mount{{Source: "/a", Target: "/b"}} }, "cannot add mounts"},
		{"managed files", func(r *createRig) { r.spec.ManagedFiles = []runner.ManagedFile{{Path: "/etc/x"}} }, "cannot place managed files"},
		{"secret environment", func(r *createRig) { r.spec.SecretEnv = map[string]string{"K": "v"} }, "cannot pass it secret environment"},
		{"a machine", func(r *createRig) { r.spec.MachineKind = types.MachineLinuxVM }, "cannot be a machine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCreateRig(t)
			tc.mod(r)
			_, _, _, err := r.d.createPreflight(context.Background(), r.spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("createPreflight = %v, want an error containing %q", err, tc.want)
			}
		})
	}

	t.Run("nothing is created", func(t *testing.T) {
		r := newCreateRig(t)
		r.spec.SecretEnv = map[string]string{"K": "v"}
		r.c.cs.ClearActions()
		if _, err := r.d.CreateSandbox(context.Background(), r.spec); err == nil {
			t.Fatal("CreateSandbox succeeded")
		}
		for _, a := range r.c.cs.Actions() {
			if a.GetVerb() == "create" {
				t.Errorf("a refused run still created a %s", a.GetResource().Resource)
			}
		}
	})
}

func TestCreateAdoptedObjects(t *testing.T) {
	for _, withCA := range []bool{false, true} {
		name := "no CA"
		if withCA {
			name = "with a CA"
		}
		t.Run(name, func(t *testing.T) {
			r := newCreateRig(t)
			if withCA {
				r.spec.Env[mitmCAPEMEnv] = "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"
			}
			id := r.spec.RunID
			sb := r.bind(t, nil)

			if sb.GateUID != adoptedTestUID || sb.AdoptedPod != "platform-pod" || sb.Ref != agentPodName(id) || sb.Where != nil {
				t.Errorf("sandbox = %+v, want GateUID %q, AdoptedPod platform-pod, Ref %q, no Where", sb, adoptedTestUID, agentPodName(id))
			}
			if _, err := r.c.cs.CoreV1().Pods(testNamespace).Get(context.Background(), agentPodName(id), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Errorf("an agent pod exists in the runs namespace (err %v)", err)
			}

			// The run's proxy lets the governed pod in, beside its own agent.
			proxyNP, err := r.netPolIn(testNamespace, proxyNetPolName(id))
			if err != nil {
				t.Fatal(err)
			}
			wantPeer := networkingv1.NetworkPolicyPeer{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{labelNamespaceName: adoptionTestNS}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: wardynLabels(id, componentAdopted, nil)},
			}
			if from := proxyNP.Spec.Ingress[0].From; len(from) != 2 || !apiequality.Semantic.DeepEqual(from[1], wantPeer) {
				t.Errorf("proxy ingress peers = %+v, want the agent's and %+v", from, wantPeer)
			}

			// The governed pod's own policy: the one spec the namespace's checks accept, which reaches only the proxy.
			np, err := r.netPolIn(adoptionTestNS, adoptedNetPolName(id))
			if err != nil {
				t.Fatal(err)
			}
			if !r.d.isAdoptedNetPol(np) {
				t.Errorf("the created policy is not one isAdoptedNetPol accepts: %+v", np)
			}
			if !apiequality.Semantic.DeepEqual(np.Spec, adoptedNetPolSpec(id, testNamespace)) {
				t.Errorf("policy spec = %+v, want adoptedNetPolSpec", np.Spec)
			}
			if got := np.Spec.Egress[0].To; len(got) != 1 ||
				!reflect.DeepEqual(got[0].PodSelector.MatchLabels, wardynLabels(id, componentProxy, nil)) ||
				got[0].NamespaceSelector.MatchLabels[labelNamespaceName] != testNamespace {
				t.Errorf("egress peers = %+v, want only the run's proxy in %q", got, testNamespace)
			}

			// The environment ConfigMap holds exactly the proxy variables, NO_PROXY and the run id.
			env, err := r.c.cs.CoreV1().ConfigMaps(adoptionTestNS).Get(context.Background(), adoptionEnvConfigMapName(id), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			url := "http://" + net.JoinHostPort("10.96.7.7", strconv.Itoa(runner.ProxyListenPort))
			want := map[string]string{
				"HTTP_PROXY": url, "HTTPS_PROXY": url, "http_proxy": url, "https_proxy": url,
				"NO_PROXY": "10.0.0.0/8", "no_proxy": "10.0.0.0/8", "WARDYN_RUN_ID": id.String(),
			}
			if !reflect.DeepEqual(env.Data, want) {
				t.Errorf("environment ConfigMap = %v, want %v", env.Data, want)
			}

			ca, err := r.c.cs.CoreV1().ConfigMaps(adoptionTestNS).Get(context.Background(), adoptionCAConfigMapName(id), metav1.GetOptions{})
			switch {
			case withCA && err != nil:
				t.Errorf("no CA ConfigMap: %v", err)
			case withCA && ca.Data["ca.pem"] != r.spec.Env[mitmCAPEMEnv]:
				t.Errorf("CA ConfigMap = %v", ca.Data)
			case !withCA && !apierrors.IsNotFound(err):
				t.Errorf("a CA ConfigMap exists with no CA (err %v)", err)
			}
		})
	}
}

// TestCreateAdoptedConfigMapExists: a ConfigMap of the run's name that is already there fails the run and is not
// changed.
func TestCreateAdoptedConfigMapExists(t *testing.T) {
	r := newCreateRig(t)
	id := r.spec.RunID
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: adoptionEnvConfigMapName(id), Namespace: adoptionTestNS},
		Data:       map[string]string{"HTTPS_PROXY": "http://elsewhere:3128"},
	}
	if _, err := r.c.cs.CoreV1().ConfigMaps(adoptionTestNS).Create(context.Background(), planted, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	r.putPod(t, r.platformPod("platform-pod", adoptedTestUID))
	calls := recordCalls(r.c.cs, nil)

	_, err := r.d.CreateSandbox(context.Background(), r.spec)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("CreateSandbox = %v, want a refusal for the existing ConfigMap", err)
	}
	got, gerr := r.c.cs.CoreV1().ConfigMaps(adoptionTestNS).Get(context.Background(), planted.Name, metav1.GetOptions{})
	if gerr != nil || !reflect.DeepEqual(got.Data, planted.Data) {
		t.Errorf("the existing ConfigMap = %v, %v; want it untouched", got, gerr)
	}
	if slices.Contains(calls(), "update configmaps "+adoptionTestNS) {
		t.Error("an existing ConfigMap was updated")
	}
	if n := patchesOfGovernedPods(calls()); n != 0 {
		t.Errorf("%d patches sent, want none", n)
	}
}

func TestBindAdoptedPodWaitsThenVerifies(t *testing.T) {
	r := newCreateRig(t)
	calls := recordCalls(r.c.cs, nil)
	type result struct {
		sb  runner.Sandbox
		err error
	}
	done := make(chan result, 1)
	go func() {
		sb, err := r.d.CreateSandbox(context.Background(), r.spec)
		done <- result{sb, err}
	}()

	// The environment ConfigMap is written before the wait begins; no pod exists yet.
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(calls(), "create configmaps "+adoptionTestNS) {
		if time.Now().After(deadline) {
			t.Fatal("the run never reached its wait for the pod")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case res := <-done:
		t.Fatalf("CreateSandbox returned before any pod existed: %+v, %v", res.sb, res.err)
	case <-time.After(300 * time.Millisecond):
	}

	r.putPod(t, r.platformPod("platform-pod", adoptedTestUID))
	res := <-done
	if res.err != nil {
		t.Fatalf("CreateSandbox: %v", res.err)
	}
	if res.sb.GateUID != adoptedTestUID || res.sb.AdoptedPod != "platform-pod" {
		t.Errorf("sandbox = %+v, want the platform pod's UID and name", res.sb)
	}
	if n := patchesOfGovernedPods(calls()); n != 0 {
		t.Errorf("%d patches sent before the release, want none", n)
	}
	if e := r.entry(); e == nil || e.uid != adoptedTestUID {
		t.Errorf("entry = %+v, want one for the bound pod", e)
	}
}

func TestBindAdoptedPodRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *createRig)
		field string
	}{
		{"a ticket held by two pods", func(t *testing.T, r *createRig) {
			r.putPod(t, r.platformPod("pod-a", "uid-a"))
			r.putPod(t, r.platformPod("pod-b", "uid-b"))
		}, "metadata.annotations[" + adoptionTicketAnnotation + "]"},
		{"a wrong image", func(t *testing.T, r *createRig) {
			p := r.platformPod("pod-a", "uid-a")
			p.Spec.Containers[0].Image = "registry.example/other@sha256:" + strings.Repeat("c", 64)
			r.putPod(t, p)
		}, "spec.containers[0].image"},
		{"a namespace that fails its fresh read", func(t *testing.T, r *createRig) {
			// The cached answer still says ready: only the read made after the pod appeared sees the label gone.
			if _, err := r.c.cs.CoreV1().Namespaces().Update(context.Background(),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: adoptionTestNS}}, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			r.putPod(t, r.platformPod("pod-a", "uid-a"))
		}, ""},
		{"no pod before the start deadline", func(t *testing.T, r *createRig) {
			r.d.cfg.StartTimeout = time.Second
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCreateRig(t)
			tc.setup(t, r)
			calls := recordCalls(r.c.cs, nil)
			_, err := r.d.CreateSandbox(context.Background(), r.spec)
			wantRefusal(t, err, tc.field)
			if n := patchesOfGovernedPods(calls()); n != 0 {
				t.Errorf("%d patches sent, want none", n)
			}
			if r.entry() != nil {
				t.Error("an entry was stored for a refused pod")
			}
			r.tornDown(t)
		})
	}
}

func TestReleaseAdoptedPatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gates []corev1.PodSchedulingGate
		want  []string // op, path and value of each op, in order
	}{
		{"only our gate", []corev1.PodSchedulingGate{{Name: adoptionGate}}, []string{
			`test /metadata/uid "` + adoptedTestUID + `"`,
			`test /metadata/resourceVersion "100"`,
			`test /spec/schedulingGates [{"name":"wardyn.dev/adopt"}]`,
			`remove /spec/schedulingGates `,
		}},
		{"another gate kept", []corev1.PodSchedulingGate{{Name: "other.example/gate"}, {Name: adoptionGate}}, []string{
			`test /metadata/uid "` + adoptedTestUID + `"`,
			`test /metadata/resourceVersion "100"`,
			`test /spec/schedulingGates [{"name":"other.example/gate"},{"name":"wardyn.dev/adopt"}]`,
			`replace /spec/schedulingGates [{"name":"other.example/gate"}]`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCreateRig(t)
			sb := r.bind(t, func(p *corev1.Pod) { p.Spec.SchedulingGates = tc.gates })
			r.c.cs.ClearActions()
			if err := r.d.ReleaseGate(context.Background(), r.rel(sb)); err != nil {
				t.Fatalf("ReleaseGate = %v, want nil", err)
			}
			var got []string
			for _, a := range r.c.cs.Actions() {
				pa, ok := a.(clienttesting.PatchAction)
				if !ok || a.GetNamespace() != adoptionTestNS {
					continue
				}
				var ops []struct {
					Op, Path string
					Value    json.RawMessage
				}
				if err := json.Unmarshal(pa.GetPatch(), &ops); err != nil {
					t.Fatalf("decode the patch: %v", err)
				}
				if got != nil {
					t.Fatal("more than one patch")
				}
				for _, o := range ops {
					got = append(got, o.Op+" "+o.Path+" "+string(o.Value))
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("patch ops = %q, want %q", got, tc.want)
			}
			for _, op := range got {
				if strings.Contains(op, "annotations") {
					t.Errorf("the patch writes an annotation: %s", op)
				}
			}
			obj, _ := r.c.cs.Tracker().Get(podsGVR, adoptionTestNS, "platform-pod")
			p := obj.(*corev1.Pod)
			if hasAdoptionGate(p) || len(p.Spec.SchedulingGates) != len(tc.gates)-1 {
				t.Errorf("stored gates = %+v, want ours removed and the rest kept", p.Spec.SchedulingGates)
			}
			if e := r.entry(); e == nil || !e.released {
				t.Error("the entry does not show the release")
			}
			if again := r.d.ReleaseGate(context.Background(), r.rel(sb)); again == nil || errors.Is(again, runner.ErrGateNotReleased) {
				t.Errorf("a second release = %v, want an error that is not ErrGateNotReleased", again)
			}
		})
	}
}

// TestReleaseAdoptedDriftRefuses: a pod whose image changed between the bind and the release is not released, the
// refusal names the field, and the run is torn down.
func TestReleaseAdoptedDriftRefuses(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	r.changePod(t, "platform-pod", func(p *corev1.Pod) {
		p.Spec.Containers[0].Image = "registry.example/other@sha256:" + strings.Repeat("d", 64)
	})
	calls := recordCalls(r.c.cs, nil)

	err := r.d.ReleaseGate(context.Background(), r.rel(sb))
	if !errors.Is(err, runner.ErrGateNotReleased) {
		t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
	}
	wantRefusal(t, err, "spec.containers[0].image")
	if errors.Is(err, runner.ErrGateHoldLost) {
		t.Error("a pod that kept its hold was reported as a lost hold")
	}
	var ref *runner.AdoptionRefusal
	if errors.As(err, &ref) && ref.Pod != "platform-pod" {
		t.Errorf("refusal pod = %q, want platform-pod", ref.Pod)
	}
	if n := patchesOfGovernedPods(calls()); n != 0 {
		t.Errorf("%d patches sent, want none", n)
	}
	r.tornDown(t)
	if r.entry() != nil {
		t.Error("the entry outlived a completed teardown")
	}
}

func TestReleaseAdoptedUIDChangeRefuses(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	r.changePod(t, "platform-pod", func(p *corev1.Pod) { p.UID = "replacement-uid" })
	err := r.d.ReleaseGate(context.Background(), r.rel(sb))
	if !errors.Is(err, runner.ErrGateNotReleased) {
		t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
	}
	wantRefusal(t, err, "metadata.uid")
}

// TestReleaseAdoptedRequiresNamespaceReady: a namespace that stopped being ready between the bind and the release
// holds the pod, and no patch is sent. The release reads the namespace fresh: the cached answer still says ready.
// The refusal is an *runner.AdoptionRefusal with no field beside ErrGateNotReleased, as at the bind.
func TestReleaseAdoptedRequiresNamespaceReady(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	if ok, _ := r.d.adoptionReady(adoptionTestNS); !ok {
		t.Fatal("the cached answer is not ready")
	}
	if _, err := r.c.cs.CoreV1().Namespaces().Update(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: adoptionTestNS}}, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	calls := recordCalls(r.c.cs, nil)

	err := r.d.ReleaseGate(context.Background(), r.rel(sb))
	if !errors.Is(err, runner.ErrGateNotReleased) || !strings.Contains(err.Error(), "restricted") {
		t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased carrying the namespace's refusal", err)
	}
	wantRefusal(t, err, "")
	if n := patchesOfGovernedPods(calls()); n != 0 {
		t.Errorf("%d patches sent, want none", n)
	}
}

// TestReleaseAdoptedRequiresNetPol: a run whose own NetworkPolicy is gone from the governed namespace is not released.
func TestReleaseAdoptedRequiresNetPol(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	if err := r.c.cs.Tracker().Delete(netpolGVR, adoptionTestNS, adoptedNetPolName(r.spec.RunID)); err != nil {
		t.Fatal(err)
	}
	calls := recordCalls(r.c.cs, nil)

	err := r.d.ReleaseGate(context.Background(), r.rel(sb))
	if !errors.Is(err, runner.ErrGateNotReleased) || !strings.Contains(err.Error(), adoptedNetPolName(r.spec.RunID)) {
		t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased naming the NetworkPolicy", err)
	}
	wantRefusal(t, err, "")
	if n := patchesOfGovernedPods(calls()); n != 0 {
		t.Errorf("%d patches sent, want none", n)
	}
	r.tornDown(t)
}

// TestCreateAdoptedNetPolRemovedDuringWait: the run's NetworkPolicy removed while the run waited for the pod refuses
// the bind, so the pod the platform made later is not bound.
func TestCreateAdoptedNetPolRemovedDuringWait(t *testing.T) {
	r := newCreateRig(t)
	r.putPod(t, r.platformPod("platform-pod", adoptedTestUID))
	var once sync.Once
	r.c.cs.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == adoptionTestNS {
			once.Do(func() { _ = r.c.cs.Tracker().Delete(netpolGVR, adoptionTestNS, adoptedNetPolName(r.spec.RunID)) })
		}
		return false, nil, nil
	})
	_, err := r.d.CreateSandbox(context.Background(), r.spec)
	wantRefusal(t, err, "")
	if err == nil || !strings.Contains(err.Error(), "NetworkPolicy") {
		t.Fatalf("CreateSandbox = %v, want a refusal naming the NetworkPolicy", err)
	}
	if r.entry() != nil {
		t.Error("an entry was stored for a refused pod")
	}
	r.tornDown(t)
}

// TestReleaseAdoptedHoldLost: a pod of the bound UID that has lost its hold may have run. The answer is
// ErrGateHoldLost beside the refusal, not a plain "not released", and nothing is patched.
func TestReleaseAdoptedHoldLost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.Pod)
		field  string
	}{
		{"the gate is gone", func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }, "spec.schedulingGates"},
		{"a node is bound", func(p *corev1.Pod) { p.Spec.NodeName = "node-1" }, "spec.nodeName"},
		{"the phase moved on", func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning }, "status.phase"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCreateRig(t)
			sb := r.bind(t, nil)
			r.changePod(t, "platform-pod", tc.mutate)
			calls := recordCalls(r.c.cs, nil)

			err := r.d.ReleaseGate(context.Background(), r.rel(sb))
			if !errors.Is(err, runner.ErrGateHoldLost) {
				t.Fatalf("ReleaseGate = %v, want ErrGateHoldLost", err)
			}
			wantRefusal(t, err, tc.field)
			if n := patchesOfGovernedPods(calls()); n != 0 {
				t.Errorf("%d patches sent, want none", n)
			}
			r.tornDown(t)
		})
	}
}

// TestReleaseAdoptedOverlap: while one release is in its patch, a second release answers errGateBusy and tears
// nothing down; the first still succeeds. An await that overlaps a call answers errGateBusy too.
func TestReleaseAdoptedOverlap(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	started, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.c.cs.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != adoptionTestNS {
			return false, nil, nil
		}
		once.Do(func() { close(started) })
		<-unblock
		return false, nil, nil
	})
	first := make(chan error, 1)
	go func() { first <- r.d.ReleaseGate(context.Background(), r.rel(sb)) }()
	<-started

	second := r.d.ReleaseGate(context.Background(), r.rel(sb))
	if !errors.Is(second, errGateBusy) || errors.Is(second, runner.ErrGateNotReleased) {
		t.Errorf("an overlapping ReleaseGate = %v, want errGateBusy", second)
	}
	if _, err := r.d.AwaitGatedStart(context.Background(), r.rel(sb), nil); !errors.Is(err, errGateBusy) {
		t.Errorf("an overlapping AwaitGatedStart = %v, want errGateBusy", err)
	}
	close(unblock)
	if err := <-first; err != nil {
		t.Fatalf("the first ReleaseGate = %v, want nil", err)
	}
	if n := r.podsOfRun(t); n != 1 {
		t.Errorf("%d governed pods left, want the released one", n)
	}
	if e := r.entry(); e == nil || !e.released {
		t.Error("the entry does not show the release")
	}
}

// TestReleaseAdoptedForbiddenInvalidates: a 403 on the release patch is a refusal that is remembered for the pod's
// governed namespace, as a failed readiness check leaves it, so no later run is accepted there until the namespace is
// read again; it does not turn off the held start of runs with extra containers, which patch pods elsewhere.
func TestReleaseAdoptedForbiddenInvalidates(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	if ready, why := r.d.adoptionReady(adoptionTestNS); !ready {
		t.Fatalf("namespace before the release: not ready (%q), want ready", why)
	}
	heldBefore := r.d.gatedStartReason()
	r.c.cs.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != adoptionTestNS {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "platform-pod", errors.New("denied"))
	})
	err := r.d.ReleaseGate(context.Background(), r.rel(sb))
	if !errors.Is(err, runner.ErrGateNotReleased) {
		t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
	}
	if ready, why := r.d.adoptionReady(adoptionTestNS); ready || !strings.Contains(why, "refused to patch pods") {
		t.Errorf("namespace after the 403: ready = %v (%q), want not ready with the refusal", ready, why)
	}
	if why := r.d.gatedStartReason(); why != heldBefore {
		t.Errorf("gated start reason = %q, want it left as it was (%q): the held start of runs with extra containers is not this namespace's", why, heldBefore)
	}
}

// TestTeardownAdoptedEntryNamespaceLookupFails: a run with an entry has its pods ended even when the lookup of its
// namespace fails.
func TestTeardownAdoptedEntryNamespaceLookupFails(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	r.c.cs.PrependReactor("get", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == adoptionTestNS {
			return true, nil, errors.New("the API server did not answer")
		}
		return false, nil, nil
	})
	_ = r.d.KillSandbox(context.Background(), sb.Ref)
	if n := r.podsOfRun(t); n != 0 {
		t.Errorf("%d governed pods left, want none", n)
	}
	if _, err := r.c.cs.Tracker().Get(netpolGVR, adoptionTestNS, adoptedNetPolName(r.spec.RunID)); !apierrors.IsNotFound(err) {
		t.Errorf("the governed NetworkPolicy is still there (err %v)", err)
	}
}

// TestReleaseAdoptedLostAnswer: a patch whose answer is lost is settled by one fresh read.
func TestReleaseAdoptedLostAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		// apply runs in the patch's reactor, which may only use the tracker.
		apply   func(*createRig)
		unread  bool
		wantNil bool
		wantNot bool // ErrGateNotReleased
	}{
		{"the gate is gone", func(r *createRig) {
			obj, _ := r.c.cs.Tracker().Get(podsGVR, adoptionTestNS, "platform-pod")
			p := obj.(*corev1.Pod).DeepCopy()
			p.Spec.SchedulingGates = nil
			_ = r.c.cs.Tracker().Update(podsGVR, p, adoptionTestNS)
		}, false, true, false},
		{"the pod is still held", func(*createRig) {}, false, false, true},
		{"the pod cannot be read", func(*createRig) {}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCreateRig(t)
			sb := r.bind(t, nil)
			var mu sync.Mutex
			patched := false
			r.c.cs.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.GetNamespace() != adoptionTestNS {
					return false, nil, nil
				}
				tc.apply(r)
				mu.Lock()
				patched = true
				mu.Unlock()
				return true, nil, errors.New("connection reset by peer")
			})
			if tc.unread {
				r.c.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
					mu.Lock()
					defer mu.Unlock()
					if patched && a.GetNamespace() == adoptionTestNS {
						return true, nil, errors.New("the API server did not answer")
					}
					return false, nil, nil
				})
			}
			err := r.d.ReleaseGate(context.Background(), r.rel(sb))
			switch {
			case tc.wantNil && err != nil:
				t.Fatalf("ReleaseGate = %v, want nil", err)
			case tc.wantNot && !errors.Is(err, runner.ErrGateNotReleased):
				t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
			case !tc.wantNil && !tc.wantNot && (err == nil || errors.Is(err, runner.ErrGateNotReleased)):
				t.Fatalf("ReleaseGate = %v, want an unknown outcome that is not ErrGateNotReleased", err)
			}
		})
	}
}

func TestAwaitAdopted(t *testing.T) {
	running := func(p *corev1.Pod) {
		p.Spec.NodeName = "node-1"
		p.Status.Phase = corev1.PodRunning
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: p.Spec.Containers[0].Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	}
	for _, tc := range []struct {
		name     string
		change   func(*testing.T, *createRig)
		wantNode string
		wantErr  string
		gone     bool
	}{
		{"running", func(t *testing.T, r *createRig) { r.changePod(t, "platform-pod", running) }, "node-1", "", false},
		{"succeeded before it was seen running", func(t *testing.T, r *createRig) {
			r.changePod(t, "platform-pod", func(p *corev1.Pod) { p.Spec.NodeName, p.Status.Phase = "node-1", corev1.PodSucceeded })
		}, "node-1", "", false},
		{"failed", func(t *testing.T, r *createRig) {
			r.changePod(t, "platform-pod", func(p *corev1.Pod) {
				p.Status.Phase = corev1.PodFailed
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: p.Spec.Containers[0].Name,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}}}
			})
		}, "", "OOMKilled", false},
		{"deleted", func(t *testing.T, r *createRig) {
			if err := r.c.cs.Tracker().Delete(podsGVR, adoptionTestNS, "platform-pod"); err != nil {
				t.Fatal(err)
			}
		}, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCreateRig(t)
			sb := r.bind(t, nil)
			if err := r.d.ReleaseGate(context.Background(), r.rel(sb)); err != nil {
				t.Fatalf("ReleaseGate = %v", err)
			}
			tc.change(t, r)
			var reasons []string
			where, err := r.d.AwaitGatedStart(context.Background(), r.rel(sb), func(s string) { reasons = append(reasons, s) })
			switch {
			case tc.gone:
				if !errors.Is(err, runner.ErrGateGone) {
					t.Fatalf("AwaitGatedStart = %v, want ErrGateGone", err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("AwaitGatedStart = %v, want an error carrying %q", err, tc.wantErr)
				}
			default:
				if err != nil || where == nil || where.Node != tc.wantNode {
					t.Fatalf("AwaitGatedStart = %+v, %v; want node %q", where, err, tc.wantNode)
				}
				if r.entry() != nil {
					t.Error("the entry was not handed off")
				}
				if len(reasons) == 0 {
					t.Error("onWaiting was never told why the pod was waiting")
				}
				return
			}
			r.tornDown(t) // every error tears the run down
		})
	}
}

// TestAwaitAdoptedNotReleased: an await for a pod this process did not release tears nothing down.
func TestAwaitAdoptedNotReleased(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	if _, err := r.d.AwaitGatedStart(context.Background(), r.rel(sb), nil); !errors.Is(err, runner.ErrGateGone) {
		t.Fatalf("AwaitGatedStart = %v, want ErrGateGone", err)
	}
	if n := r.podsOfRun(t); n != 1 {
		t.Errorf("%d governed pods left, want the held one", n)
	}
}

// TestTeardownEndsAdoptedEntry: a teardown marks the entry ending first and removes it once it completes; a release
// after that finds no entry.
func TestTeardownEndsAdoptedEntry(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	e := r.entry()
	if err := r.d.KillSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatalf("KillSandbox = %v", err)
	}
	e.mu.Lock()
	ending := e.ending
	e.mu.Unlock()
	if !ending {
		t.Error("the teardown did not mark the entry ending")
	}
	if r.entry() != nil {
		t.Error("the entry outlived a completed teardown")
	}
	r.tornDown(t)
	if err := r.d.ReleaseGate(context.Background(), r.rel(sb)); err == nil {
		t.Error("ReleaseGate after a teardown answered nil")
	}
}

// TestAdoptedEntryForOtherPods: an entry answers only for the pod it bound, so a release for any other pod falls
// through to the held agent pod's code.
func TestAdoptedEntryForOtherPods(t *testing.T) {
	r := newCreateRig(t)
	sb := r.bind(t, nil)
	rel := r.rel(sb)
	if _, e := r.d.adoptedEntryFor(rel); e == nil {
		t.Fatal("no entry for the bound pod")
	}
	other := rel
	other.PodUID = "another-uid"
	if _, e := r.d.adoptedEntryFor(other); e != nil {
		t.Error("an entry answered for another pod's UID")
	}
	if _, e := r.d.adoptedEntryFor(runner.GateRelease{Ref: "not-an-agent-pod", PodUID: rel.PodUID}); e != nil {
		t.Error("an entry answered for a ref that is not an agent pod's")
	}
}
