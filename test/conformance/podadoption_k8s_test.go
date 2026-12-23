// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

// podadoption_k8s_test.go holds the cases that prove, on a real API server and CNI, what docs/operations/
// kubernetes-adopted-pods.md claims for pods a platform's controller creates in a governed namespace. They run only
// where agentsandbox_k8s_test.go's do (WARDYN_TEST_K8S=1 and WARDYN_TEST_K8S_AGENT_SANDBOX=1), on a cluster with the
// chart's four adoption admission policies applied and a namespace named by WARDYN_TEST_ADOPTION_NS that enforces Pod
// Security restricted.
//
// ci.yml's conformance-k8s-agent-sandbox job runs them in a go test of their own, with WARDYN_TEST_ADOPTION_NS set, and
// a step after it fails unless each of the eight passed. The suite's own run leaves the variable unset, so there the
// cases skip: the namespace is the adoption step's, and the suite's budget does not cover them.
//
// Identities. The suite runs as the ServiceAccount the policies name as wardynd's (wardyn/wardynd). The platform's
// controller is a ServiceAccount these cases create in the governed namespace with the pod and NetworkPolicy verbs
// its refusals must not owe to RBAC, reached by impersonation. Every refusal is matched by the words of the rule that
// made it, as in agentsandbox_k8s_test.go.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/runner/orchestrator"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

const (
	adGate       = "wardyn.dev/adopt"
	adTicketKey  = "wardyn.dev/run-ticket"
	adHoldGate   = "conformance.wardyn.dev/hold" // a second gate, so a pod stays unscheduled after the adoption gate is gone
	adPrefix     = "wardyn-wardyn-a02b49c0"      // the chart's <namespace>-<fullname>-<hash> for release "wardyn" in namespace "wardyn", which ci.yml renders the policies with
	adPSSLabel   = "pod-security.kubernetes.io/enforce"
	adAllowed    = "allowed.example"
	adDenied     = "denied.example"
	adExitMarker = 42 // the exit code the end-to-end pod ends with, read back through Wait

	// The words of the chart's policies (deploy/helm/wardyn/templates/pod-adoption-policy.yaml). adDenyNoGate is also
	// the driver's msgAdoptionCreateRefused, which TestAdoptionVAPRefusesUngatedPod holds to the source byte for byte.
	adDenyNoGate      = "a pod created in a Wardyn governed namespace must carry the wardyn.dev/adopt scheduling gate"
	adDenyNoTicket    = "must carry a non-empty wardyn.dev/run-ticket annotation"
	adDenyWho         = "only wardynd may remove the wardyn.dev/adopt scheduling gate from a pod"
	adDenyAlsoChanged = "removing the wardyn.dev/adopt scheduling gate must not also change"
	adDenyLabels      = "a pod Wardyn has released may not change its labels"
	adDenyWardynAnn   = "may not add, change or remove an annotation under wardyn.dev/"
	adDenyNetAnn      = "may not add or change a network attachment annotation"
	adDenyImage       = "may not change the image of a container or init container"
	adDenyEphemeral   = "may not take an ephemeral container"
	adDenyResize      = "may not be resized in place"
	adDenyNetPol      = "only wardynd may create, change or delete a NetworkPolicy in a Wardyn governed namespace"
	adInvalidNodeGate = "cannot be set until all schedulingGates have been cleared"
)

// The limits of the adoption cases. Each is the case's own context, so a hang ends the case, not the job. Their worst
// cases sum to 20 minutes: four admission cases at adVAPLimit, adNetPolLimit, adReadinessLimit, the end-to-end case's
// limit plus a kill, the refused case's limit plus a kill. ci.yml's adoption step has a 22 minute go test -timeout and
// a 25 minute step bound over them. They are not in agentsandbox_budget.go's sum: the step is its own go test.
const (
	adVAPLimit     = time.Minute      // each of the four admission cases, the platform's ServiceAccount and its pods included
	adReadyWait    = 2 * time.Minute  // a driver with the namespace configured reaching ready, canary included
	adNotReadyWait = 40 * time.Second // the PSS label gone to not ready
	adNetPolLimit  = 3 * time.Minute  // TestAdoptionVAPNetworkPolicyOwner: one readiness wait of adReadyWait, then three requests
	// TestAdoptionReadinessOnKind waits adReadyWait, then adNotReadyWait, then adReadyWait again: 4m40s, so no
	// limit under five minutes can hold it.
	adReadinessLimit = 5 * time.Minute
	adEndToEndLimit  = 4 * time.Minute // TestAdoptedPodEndToEnd; the pod itself runs about 25 seconds
	adRefusedLimit   = 2 * time.Minute // TestAdoptedPodRefusedNeverRuns
	adKillBound      = time.Minute     // a run's teardown at cleanup
)

// adEnv is the shared clients plus the governed namespace.
type adEnv struct {
	*asEnv
	gov string
}

// newAdEnv skips off the agent-sandbox job and where the governed namespace is not named, which is the suite's own run;
// the adoption step names it and holds each case to a pass.
func newAdEnv(t *testing.T) *adEnv {
	t.Helper()
	requireAgentSandbox(t)
	gov := os.Getenv("WARDYN_TEST_ADOPTION_NS")
	if gov == "" {
		t.Skip("WARDYN_TEST_ADOPTION_NS is not set; skipping the adoption cases (ci.yml's adoption step sets it and fails unless each passed)")
	}
	return &adEnv{asEnv: newASEnv(t), gov: gov}
}

var (
	adRunnerOnce sync.Once
	adRunnerVal  runner.Runner
	adRunnerErr  error
)

// runner is one driver with the governed namespace configured, built once: the boot canary is not repeated per case.
func (a *adEnv) runner(t *testing.T) runner.Runner {
	t.Helper()
	adRunnerOnce.Do(func() {
		proxy := os.Getenv("WARDYN_PROXY_IMAGE")
		if proxy == "" {
			adRunnerErr = errors.New("WARDYN_PROXY_IMAGE must name the real wardyn-proxy build")
			return
		}
		sub, err := k8s.New(k8sSuiteConfig(k8s.Config{
			Namespaces: []string{a.ns}, ProxyImage: proxy,
			AdoptionNamespaces: []string{a.gov}, AdoptionPolicyPrefix: adPrefix,
		}))
		if err != nil {
			adRunnerErr = err
			return
		}
		adRunnerVal = orchestrator.New(sub)
	})
	if adRunnerErr != nil {
		t.Fatalf("k8s.New with the governed namespace %s: %v", a.gov, adRunnerErr)
	}
	return adRunnerVal
}

// readiness is the governed namespace's published answer.
func (a *adEnv) readiness(ctx context.Context, r runner.Runner) (bool, string) {
	caps, err := r.Capabilities(ctx)
	if err != nil {
		return false, "Capabilities: " + err.Error()
	}
	if caps.PodAdoption == nil {
		return false, "the runner publishes no pod adoption support"
	}
	for _, n := range caps.PodAdoption.Namespaces {
		if n.Name == a.gov {
			return n.Ready, n.Refusal
		}
	}
	return false, "the governed namespace is not listed"
}

// waitReady polls until the namespace's readiness is want, within limit; it returns the last refusal.
func (a *adEnv) waitReady(ctx context.Context, r runner.Runner, want bool, limit time.Duration) (bool, string) {
	deadline := time.Now().Add(limit)
	for {
		ready, why := a.readiness(ctx, r)
		if ready == want || time.Now().After(deadline) || ctx.Err() != nil {
			return ready == want, why
		}
		time.Sleep(2 * time.Second)
	}
}

// platformUser creates a ServiceAccount in the governed namespace with the pod and NetworkPolicy verbs a platform's
// controller holds, waits until the authorizer grants its patch, and returns a client that impersonates it. Every
// refusal below is then the policy's, not RBAC's.
func (a *adEnv) platformUser(ctx context.Context, t *testing.T) kubernetes.Interface {
	t.Helper()
	name := "wardyn-conformance-platform-" + uuid.New().String()[:8]
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.gov}}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.gov},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "create", "update", "patch", "delete"}},
			{APIGroups: []string{""}, Resources: []string{"pods/ephemeralcontainers", "pods/resize"}, Verbs: []string{"update", "patch"}},
			{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: []string{"get", "create", "update", "patch", "delete"}},
		},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.gov},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: a.gov}},
	}
	if _, err := a.cs.CoreV1().ServiceAccounts(a.gov).Create(ctx, sa, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create the platform's ServiceAccount: %v", err)
	}
	if _, err := a.cs.RbacV1().Roles(a.gov).Create(ctx, role, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create the platform's Role: %v", err)
	}
	if _, err := a.cs.RbacV1().RoleBindings(a.gov).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create the platform's RoleBinding: %v", err)
	}
	t.Cleanup(func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = a.cs.RbacV1().RoleBindings(a.gov).Delete(delCtx, name, metav1.DeleteOptions{})
		_ = a.cs.RbacV1().Roles(a.gov).Delete(delCtx, name, metav1.DeleteOptions{})
		_ = a.cs.CoreV1().ServiceAccounts(a.gov).Delete(delCtx, name, metav1.DeleteOptions{})
	})
	user := "system:serviceaccount:" + a.gov + ":" + name
	as := a.as(t, user)
	review := &authzv1.SelfSubjectAccessReview{Spec: authzv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authzv1.ResourceAttributes{Namespace: a.gov, Resource: "networkpolicies", Group: "networking.k8s.io", Verb: "create"},
	}}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		got, err := as.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
		if err == nil && got.Status.Allowed {
			return as
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was never granted networkpolicies create (last review: %v, %v)", user, got, err)
		}
	}
}

// adTicket is a run's one-time ticket (32 random bytes, base64url without padding) and the hash the driver is given.
func adTicket(t *testing.T) (string, [32]byte) {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random ticket: %v", err)
	}
	s := base64.RawURLEncoding.EncodeToString(b)
	return s, sha256.Sum256([]byte(s))
}

func adEnvConfigMap(id uuid.UUID) string { return "wardyn-run-" + id.String() + "-env" }
func adCAConfigMap(id uuid.UUID) string  { return "wardyn-run-" + id.String() + "-ca" }

// heldPod is the pod a platform's controller writes for run id: the adoption gate, the run's three labels and ticket,
// the env ConfigMap through envFrom (required) and the CA ConfigMap as an optional volume, a restricted spec with
// limits. runtimeClass is the name the run's page shows ("" for none). Every mod runs last.
func (a *adEnv) heldPod(name string, id uuid.UUID, ticket, runtimeClass string, mods ...func(*corev1.Pod)) *corev1.Pod {
	spec := asPodSpec(a.image, false)
	spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: adGate}}
	if runtimeClass != "" {
		spec.RuntimeClassName = &runtimeClass
	}
	c := &spec.Containers[0]
	c.Resources = corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("250m"),
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	}}
	c.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: adEnvConfigMap(id)},
	}}}
	c.VolumeMounts = []corev1.VolumeMount{{Name: "wardyn-ca", MountPath: "/etc/wardyn-ca", ReadOnly: true}}
	spec.Volumes = []corev1.Volume{{Name: "wardyn-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: adCAConfigMap(id)}, Optional: ptr(true),
	}}}}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: a.gov,
			Labels:      map[string]string{"wardyn.managed": "true", "wardyn.component": "adopted", "wardyn.run-id": id.String()},
			Annotations: map[string]string{adTicketKey: ticket},
		},
		Spec: spec,
	}
	for _, m := range mods {
		m(p)
	}
	return p
}

// create makes p as client and deletes it, as the suite's own identity, at cleanup.
func (a *adEnv) create(ctx context.Context, t *testing.T, client kubernetes.Interface, p *corev1.Pod, opts metav1.CreateOptions) error {
	t.Helper()
	_, err := client.CoreV1().Pods(a.gov).Create(ctx, p, opts)
	if err == nil && len(opts.DryRun) == 0 {
		t.Cleanup(func() { a.deletePod(p.Name) })
	}
	return err
}

func (a *adEnv) deletePod(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = a.cs.CoreV1().Pods(a.gov).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))})
}

// twoGates is a held pod with the adoption gate and a second one, which no case removes: the pod stays unscheduled
// whatever happens to the first.
func twoGates(p *corev1.Pod) {
	p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: adHoldGate})
}

// patchGates is a JSON patch pinning the gate list the pod holds and replacing it with to.
func patchGates(from, to []string) []byte {
	list := func(names []string) string {
		var parts []string
		for _, n := range names {
			parts = append(parts, fmt.Sprintf(`{"name":%q}`, n))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	op := fmt.Sprintf(`{"op":"replace","path":"/spec/schedulingGates","value":%s}`, list(to))
	if len(to) == 0 {
		op = `{"op":"remove","path":"/spec/schedulingGates"}`
	}
	return []byte(fmt.Sprintf(`[{"op":"test","path":"/spec/schedulingGates","value":%s},%s]`, list(from), op))
}

func (a *adEnv) jsonPatch(ctx context.Context, client kubernetes.Interface, name string, patch []byte) error {
	_, err := client.CoreV1().Pods(a.gov).Patch(ctx, name, k8stypes.JSONPatchType, patch, metav1.PatchOptions{})
	return err
}

func (a *adEnv) mergePatch(ctx context.Context, client kubernetes.Interface, name, patch string) error {
	_, err := client.CoreV1().Pods(a.gov).Patch(ctx, name, k8stypes.MergePatchType, []byte(patch), metav1.PatchOptions{})
	return err
}

// TestAdoptionVAPRefusesUngatedPod: a platform user's pod create without the adoption gate, without the ticket, with a
// node, or labelled as the namespace canary is refused by the create policy; one with all of it is admitted. The
// ungated message is the one the driver's readiness probe reads, held to the driver's source.
func TestAdoptionVAPRefusesUngatedPod(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adVAPLimit)
	defer cancel()
	platform := a.platformUser(ctx, t)

	src, err := os.ReadFile("../../internal/runner/k8s/adoption.go")
	if err != nil {
		t.Fatalf("read the driver's source: %v", err)
	}
	if want := `msgAdoptionCreateRefused = "` + adDenyNoGate + `"`; !strings.Contains(string(src), want) {
		t.Errorf("internal/runner/k8s/adoption.go has no %q: the readiness probe would read another message than the chart's policy gives", want)
	}

	id := uuid.New()
	ticket, _ := adTicket(t)
	pod := func(n int, mods ...func(*corev1.Pod)) *corev1.Pod {
		return a.heldPod(fmt.Sprintf("wardyn-conformance-adopt-%d-%s", n, id.String()[:8]), id, ticket, "", mods...)
	}
	node := a.firstNode(ctx, t)
	for i, tc := range []struct {
		name   string
		mod    func(*corev1.Pod)
		want   string // "" is admitted
		strict bool   // want is the whole message of the first rule, which the readiness probe depends on
	}{
		{"WithTheGateTheLabelsAndTheTicketIsAdmitted", func(*corev1.Pod) {}, "", false},
		{"WithoutTheGateIsRefused", func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }, adDenyNoGate, true},
		{"WithoutTheTicketIsRefused", func(p *corev1.Pod) { delete(p.Annotations, adTicketKey) }, adDenyNoTicket, false},
		{"WithAnEmptyTicketIsRefused", func(p *corev1.Pod) { p.Annotations[adTicketKey] = "" }, adDenyNoTicket, false},
		{"WithANodeAndNoGateIsRefused", func(p *corev1.Pod) {
			p.Spec.SchedulingGates = nil
			p.Spec.NodeName = node
		}, adDenyNoGate, true},
		// The API server's own validation comes before admission: a pod with a node and a gate never reaches the policy.
		{"WithANodeAndTheGateIsInvalid", func(p *corev1.Pod) { p.Spec.NodeName = node }, adInvalidNodeGate, false},
		{"LabelledAsTheNamespaceCanaryIsRefused", func(p *corev1.Pod) {
			p.Spec.SchedulingGates = nil
			p.Labels["wardyn.component"] = "canary"
		}, adDenyNoGate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := a.create(ctx, t, platform, pod(i, tc.mod), metav1.CreateOptions{})
			asDecision(t, err, tc.want)
			if tc.strict && err != nil && !strings.Contains(err.Error(), adDenyNoGate) {
				t.Errorf("the refusal does not carry the create policy's first message %q: %v", adDenyNoGate, err)
			}
		})
	}
}

func (a *adEnv) firstNode(ctx context.Context, t *testing.T) string {
	t.Helper()
	nodes, err := a.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) == 0 {
		t.Fatalf("list nodes: %v (%d)", err, len(nodes.Items))
	}
	return nodes.Items[0].Name
}

// TestAdoptionVAPRefusesDryRunUngated: the create policy refuses the same ungated create as a dry run, which is how
// the driver's readiness proves on the live API server that the policy is bound, evaluated and refusing.
func TestAdoptionVAPRefusesDryRunUngated(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adVAPLimit)
	defer cancel()
	platform := a.platformUser(ctx, t)
	id := uuid.New()
	ticket, _ := adTicket(t)
	dry := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	t.Run("UngatedIsRefused", func(t *testing.T) {
		p := a.heldPod("wardyn-conformance-adopt-dry-"+id.String()[:8], id, ticket, "", func(p *corev1.Pod) { p.Spec.SchedulingGates = nil })
		asDecision(t, a.create(ctx, t, platform, p, dry), adDenyNoGate)
	})
	t.Run("GatedIsAdmittedAndStoresNothing", func(t *testing.T) {
		p := a.heldPod("wardyn-conformance-adopt-dry-ok-"+id.String()[:8], id, ticket, "")
		asDecision(t, a.create(ctx, t, platform, p, dry), "")
		if _, err := a.cs.CoreV1().Pods(a.gov).Get(ctx, p.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("a dry run stored the pod: %v", err)
		}
	})
}

// TestAdoptionVAPGateRemoval: only wardynd may remove the adoption gate, and only that gate, in an update that changes
// nothing else.
func TestAdoptionVAPGateRemoval(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adVAPLimit)
	defer cancel()
	platform := a.platformUser(ctx, t)
	both, onlyHold := []string{adGate, adHoldGate}, []string{adHoldGate}

	// held creates a pod holding both gates, as the platform.
	held := func(t *testing.T, suffix string) string {
		t.Helper()
		id := uuid.New()
		ticket, _ := adTicket(t)
		p := a.heldPod("wardyn-conformance-adopt-"+suffix+"-"+id.String()[:8], id, ticket, "", twoGates)
		if err := a.create(ctx, t, platform, p, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create the held pod: %v", err)
		}
		return p.Name
	}
	t.Run("ByThePlatformUserIsRefused", func(t *testing.T) {
		name := held(t, "plat")
		asDecision(t, a.jsonPatch(ctx, platform, name, patchGates(both, onlyHold)), adDenyWho)
	})
	t.Run("ByWardyndWhileChangingALabelIsRefused", func(t *testing.T) {
		name := held(t, "lbl")
		patch := []byte(fmt.Sprintf(`[{"op":"test","path":"/spec/schedulingGates","value":[{"name":%q},{"name":%q}]},`+
			`{"op":"replace","path":"/spec/schedulingGates","value":[{"name":%q}]},`+
			`{"op":"add","path":"/metadata/labels/conformance.wardyn.dev~1extra","value":"x"}]`, adGate, adHoldGate, adHoldGate))
		asDecision(t, a.jsonPatch(ctx, a.cs, name, patch), adDenyAlsoChanged)
	})
	t.Run("ByWardyndWhileDroppingAnotherGateIsRefused", func(t *testing.T) {
		name := held(t, "drop")
		asDecision(t, a.jsonPatch(ctx, a.cs, name, patchGates(both, nil)), adDenyAlsoChanged)
	})
	t.Run("ByWardyndRemovingOnlyTheAdoptionGateIsAdmitted", func(t *testing.T) {
		name := held(t, "ok")
		asDecision(t, a.jsonPatch(ctx, a.cs, name, patchGates(both, onlyHold)), "")
		got, err := a.cs.CoreV1().Pods(a.gov).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read the pod: %v", err)
		}
		if len(got.Spec.SchedulingGates) != 1 || got.Spec.SchedulingGates[0].Name != adHoldGate {
			t.Errorf("the pod's gates are %v, want only %s", got.Spec.SchedulingGates, adHoldGate)
		}
	})
}

// TestAdoptionVAPReleasedPodFrozen: once the adoption gate is gone, the platform cannot change the pod's labels, the
// annotations under wardyn.dev/, a network attachment annotation, or any image, and cannot add an ephemeral container or
// resize it. An ephemeral container is refused on a held pod too.
func TestAdoptionVAPReleasedPodFrozen(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adVAPLimit)
	defer cancel()
	platform := a.platformUser(ctx, t)

	id := uuid.New()
	ticket, _ := adTicket(t)
	initC := corev1.Container{
		Name: "init", Image: a.image, Command: []string{"true"}, SecurityContext: asContainerSecurity(),
	}
	p := a.heldPod("wardyn-conformance-adopt-frozen-"+id.String()[:8], id, ticket, "", twoGates, func(p *corev1.Pod) {
		p.Spec.InitContainers = []corev1.Container{initC}
	})
	if err := a.create(ctx, t, platform, p, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create the held pod: %v", err)
	}
	// Held: an ephemeral container is refused here as well.
	t.Run("AnEphemeralContainerOnAHeldPodIsRefused", func(t *testing.T) {
		cur, err := a.cs.CoreV1().Pods(a.gov).Get(ctx, p.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read the pod: %v", err)
		}
		cur.Spec.EphemeralContainers = append(cur.Spec.EphemeralContainers, asDebugContainer(a.image))
		_, err = platform.CoreV1().Pods(a.gov).UpdateEphemeralContainers(ctx, p.Name, cur, metav1.UpdateOptions{})
		asDecision(t, err, adDenyEphemeral)
	})
	// Release it as wardynd does: the adoption gate off, the second one left, so the pod stays Pending.
	if err := a.jsonPatch(ctx, a.cs, p.Name, patchGates([]string{adGate, adHoldGate}, []string{adHoldGate})); err != nil {
		t.Fatalf("release the pod as wardynd: %v", err)
	}
	released := func(t *testing.T) *corev1.Pod {
		t.Helper()
		cur, err := a.cs.CoreV1().Pods(a.gov).Get(ctx, p.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read the pod: %v", err)
		}
		return cur
	}
	t.Run("ALabelChangeIsRefused", func(t *testing.T) {
		asDecision(t, a.mergePatch(ctx, platform, p.Name, `{"metadata":{"labels":{"conformance.wardyn.dev/extra":"x"}}}`), adDenyLabels)
	})
	t.Run("ATicketAnnotationChangeIsRefused", func(t *testing.T) {
		asDecision(t, a.mergePatch(ctx, platform, p.Name, `{"metadata":{"annotations":{"`+adTicketKey+`":"other"}}}`), adDenyWardynAnn)
	})
	t.Run("ANetworkAttachmentAnnotationIsRefused", func(t *testing.T) {
		asDecision(t, a.mergePatch(ctx, platform, p.Name, `{"metadata":{"annotations":{"k8s.v1.cni.cncf.io/networks":"other"}}}`), adDenyNetAnn)
	})
	t.Run("AContainerImageChangeIsRefused", func(t *testing.T) {
		patch := []byte(fmt.Sprintf(`[{"op":"replace","path":"/spec/containers/0/image","value":%q}]`, a.image+"-other"))
		asDecision(t, a.jsonPatch(ctx, platform, p.Name, patch), adDenyImage)
	})
	t.Run("AnInitContainerImageChangeIsRefused", func(t *testing.T) {
		patch := []byte(fmt.Sprintf(`[{"op":"replace","path":"/spec/initContainers/0/image","value":%q}]`, a.image+"-other"))
		asDecision(t, a.jsonPatch(ctx, platform, p.Name, patch), adDenyImage)
	})
	t.Run("AnEphemeralContainerIsRefused", func(t *testing.T) {
		cur := released(t)
		cur.Spec.EphemeralContainers = append(cur.Spec.EphemeralContainers, asDebugContainer(a.image))
		_, err := platform.CoreV1().Pods(a.gov).UpdateEphemeralContainers(ctx, p.Name, cur, metav1.UpdateOptions{})
		asDecision(t, err, adDenyEphemeral)
	})
	t.Run("AResizeIsRefused", func(t *testing.T) {
		cur := released(t)
		cur.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("200m")
		_, err := platform.CoreV1().Pods(a.gov).UpdateResize(ctx, p.Name, cur, metav1.UpdateOptions{})
		if apierrors.IsNotFound(err) {
			// This API server does not serve pods/resize (Kubernetes before 1.32 has no such subresource), so the request
			// never reaches admission and there is nothing for the policy to refuse.
			t.Skipf("pods/resize is not served by this API server, so the request is not admitted either: %v", err)
		}
		asDecision(t, err, adDenyResize)
	})
}

// TestAdoptionVAPNetworkPolicyOwner: a platform user cannot create a NetworkPolicy in the governed namespace, nor change
// or delete the namespace's default-deny, which wardynd keeps there.
func TestAdoptionVAPNetworkPolicyOwner(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adNetPolLimit)
	defer cancel()
	r := a.runner(t)
	if ok, why := a.waitReady(ctx, r, true, adReadyWait); !ok {
		t.Fatalf("the governed namespace never became ready, so the default-deny policy may not exist: %s", why)
	}
	platform := a.platformUser(ctx, t)
	t.Run("CreateIsRefused", func(t *testing.T) {
		np := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "wardyn-conformance-open-" + uuid.New().String()[:8], Namespace: a.gov},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      []networkingv1.NetworkPolicyEgressRule{{}},
			},
		}
		_, err := platform.NetworkingV1().NetworkPolicies(a.gov).Create(ctx, np, metav1.CreateOptions{})
		asDecision(t, err, adDenyNetPol)
		if err == nil {
			_ = a.cs.NetworkingV1().NetworkPolicies(a.gov).Delete(ctx, np.Name, metav1.DeleteOptions{})
		}
	})
	t.Run("ChangingTheDefaultDenyIsRefused", func(t *testing.T) {
		patch := `{"spec":{"egress":[{}]}}`
		_, err := platform.NetworkingV1().NetworkPolicies(a.gov).Patch(ctx, "wardyn-adoption-default-deny", k8stypes.MergePatchType, []byte(patch), metav1.PatchOptions{})
		asDecision(t, err, adDenyNetPol)
	})
	t.Run("DeletingTheDefaultDenyIsRefused", func(t *testing.T) {
		err := platform.NetworkingV1().NetworkPolicies(a.gov).Delete(ctx, "wardyn-adoption-default-deny", metav1.DeleteOptions{})
		asDecision(t, err, adDenyNetPol)
	})
}

// TestAdoptionReadinessOnKind: a driver with the governed namespace configured reaches ready, the egress canary
// included, within two minutes. Without the Pod Security label it is not ready within 40 seconds, and it is ready again
// once the label is back.
func TestAdoptionReadinessOnKind(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adReadinessLimit)
	defer cancel()
	r := a.runner(t)
	if ok, why := a.waitReady(ctx, r, true, adReadyWait); !ok {
		t.Fatalf("the governed namespace was not ready within %s: %s", adReadyWait, why)
	}
	ns, err := a.cs.CoreV1().Namespaces().Get(ctx, a.gov, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the governed namespace: %v", err)
	}
	label, ok := ns.Labels[adPSSLabel]
	if !ok {
		t.Fatalf("the governed namespace has no %s label: ci.yml and the qualification script label it restricted", adPSSLabel)
	}
	patchLabel := func(patch string) {
		t.Helper()
		pctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if _, err := a.cs.CoreV1().Namespaces().Patch(pctx, a.gov, k8stypes.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
			t.Fatalf("patch the governed namespace's labels: %v", err)
		}
	}
	restore := fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, adPSSLabel, label)
	t.Cleanup(func() { patchLabel(restore) }) // restored whatever happens below
	patchLabel(fmt.Sprintf(`{"metadata":{"labels":{%q:null}}}`, adPSSLabel))
	if ok, why := a.waitReady(ctx, r, false, adNotReadyWait); !ok {
		t.Fatalf("the governed namespace was still ready %s after its %s label was removed", adNotReadyWait, adPSSLabel)
	} else if !strings.Contains(why, adPSSLabel) {
		t.Errorf("the refusal does not name the missing label %s: %q", adPSSLabel, why)
	}
	patchLabel(restore)
	if ok, why := a.waitReady(ctx, r, true, adReadyWait); !ok {
		t.Fatalf("the governed namespace was not ready again within %s of the label's return: %s", adReadyWait, why)
	}
}

// adRun is one adopted run built for a case: the spec, the ticket and the class and RuntimeClass the driver published.
type adRun struct {
	spec         runner.SandboxSpec
	ticket       string
	runtimeClass string
}

// newRun waits for readiness and builds the spec of a run whose pod must carry image, with the proxy's policy allowing
// adAllowed.
func (a *adEnv) newRun(ctx context.Context, t *testing.T, r runner.Runner, image string) adRun {
	t.Helper()
	if ok, why := a.waitReady(ctx, r, true, adReadyWait); !ok {
		t.Fatalf("the governed namespace was not ready: %s", why)
	}
	caps, err := r.Capabilities(ctx)
	if err != nil || caps.PodAdoption == nil || len(caps.ConfinementClasses) == 0 {
		t.Fatalf("Capabilities: %v, pod adoption %v, classes %v", err, caps.PodAdoption, caps.ConfinementClasses)
	}
	class := caps.ConfinementClasses[len(caps.ConfinementClasses)-1]
	ticket, sum := adTicket(t)
	pc := conformance.LoadableProxyConfig()
	pc.Policy.AllowedDomains = append(pc.Policy.AllowedDomains, adAllowed)
	return adRun{
		ticket:       ticket,
		runtimeClass: caps.PodAdoption.RuntimeClassNames[class],
		spec: runner.SandboxSpec{
			RunID:            uuid.New(),
			Image:            a.image,
			ConfinementClass: class,
			Labels:           map[string]string{"wardyn.conformance": "true"},
			ProxyConfig:      pc,
			Resources:        runner.Resources{CPUMillis: 250, MemoryMiB: 128},
			PodAdoption: &runner.PodAdoption{
				Namespace:    a.gov,
				TicketSHA256: sum,
				Containers:   []runner.AdoptedContainer{{Name: "agent", Image: image, CPUMillis: 250, MemoryMiB: 128}},
			},
		},
	}
}

// createInBackground starts CreateSandbox, which blocks until the platform's pod is bound or refused, and returns what
// it answers.
func createInBackground(ctx context.Context, r runner.Runner, spec runner.SandboxSpec) <-chan struct {
	sb  runner.Sandbox
	err error
} {
	out := make(chan struct {
		sb  runner.Sandbox
		err error
	}, 1)
	go func() {
		sb, err := r.CreateSandbox(ctx, spec)
		out <- struct {
			sb  runner.Sandbox
			err error
		}{sb, err}
	}()
	return out
}

// waitConfigMap polls until the run's env ConfigMap exists in the governed namespace: Wardyn writes it before it waits
// for the pod, so the platform's controller may create the pod from then on.
func (a *adEnv) waitConfigMap(ctx context.Context, t *testing.T, id uuid.UUID) {
	t.Helper()
	for {
		_, err := a.cs.CoreV1().ConfigMaps(a.gov).Get(ctx, adEnvConfigMap(id), metav1.GetOptions{})
		if err == nil {
			return
		}
		if !apierrors.IsNotFound(err) || ctx.Err() != nil {
			t.Fatalf("the run's env ConfigMap never appeared: %v", err)
		}
		time.Sleep(time.Second)
	}
}

// remains reports what of the run is left in the governed namespace: its pods and ConfigMaps by label, its NetworkPolicy
// by name. The namespace's default-deny belongs to no run and stays.
func (a *adEnv) remains(ctx context.Context, id uuid.UUID) []string {
	var left []string
	sel := metav1.ListOptions{LabelSelector: "wardyn.run-id=" + id.String()}
	if l, err := a.cs.CoreV1().Pods(a.gov).List(ctx, sel); err != nil || len(l.Items) > 0 {
		left = append(left, fmt.Sprintf("pods (%d, %v)", len(l.Items), err))
	}
	if l, err := a.cs.CoreV1().ConfigMaps(a.gov).List(ctx, sel); err != nil || len(l.Items) > 0 {
		left = append(left, fmt.Sprintf("ConfigMaps (%d, %v)", len(l.Items), err))
	}
	if _, err := a.cs.NetworkingV1().NetworkPolicies(a.gov).Get(ctx, "wardyn-adopted-netpol-"+id.String(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		left = append(left, fmt.Sprintf("the run's NetworkPolicy (%v)", err))
	}
	return left
}

// adScript is the platform pod's one container: it waits a few seconds so the release sees it running, asks the run's
// proxy about an allowed and a denied host with the proxy variables it was given, tries two direct connections, and
// exits adExitMarker. direct is a space-separated list of IPs the pod must not reach.
func adScript(direct string) string {
	return `sleep 8
p=${HTTP_PROXY#http://}; h=${p%:*}; port=${p##*:}
ask() { printf 'CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n' "$1" "$1" | nc -w 5 "$h" "$port"; }
echo "run=$WARDYN_RUN_ID proxy=$HTTP_PROXY"
echo "allowed-begin"; ask ` + adAllowed + `; echo "allowed-end"
echo "denied-begin"; ask ` + adDenied + `; echo "denied-end"
for ip in ` + direct + `; do
  if nc -z -w 3 "$ip" 443; then echo "direct=$ip reached"; else echo "direct=$ip blocked"; fi
done
exit ` + fmt.Sprint(adExitMarker)
}

// section is what the pod's log holds between its begin and end markers, lower-cased.
func section(log, name string) string {
	_, rest, ok := strings.Cut(log, name+"-begin\n")
	if !ok {
		return ""
	}
	body, _, _ := strings.Cut(rest, name+"-end\n")
	return strings.ToLower(body)
}

// TestAdoptedPodEndToEnd: the driver creates an adopted sandbox; a platform user creates the held pod with the run's
// labels, ticket, env ConfigMap and the conformance agent image; the driver binds it, ReleaseGate and AwaitGatedStart
// start it; inside it a request through the proxy variables is decided by the run's policy and a direct connection
// fails; Wait returns the pod's exit code; teardown leaves no pod, ConfigMap or NetworkPolicy of the run.
func TestAdoptedPodEndToEnd(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adEndToEndLimit)
	defer cancel()
	r := a.runner(t)
	gr, ok := r.(runner.GateReleaser)
	if !ok {
		t.Fatal("the runner does not implement runner.GateReleaser")
	}
	platform := a.platformUser(ctx, t)
	run := a.newRun(ctx, t, r, a.image)
	id := run.spec.RunID

	apiSvc, err := a.cs.CoreV1().Services("default").Get(ctx, "kubernetes", metav1.GetOptions{})
	if err != nil || apiSvc.Spec.ClusterIP == "" {
		t.Fatalf("read the kubernetes Service's cluster IP: %v", err)
	}
	direct := apiSvc.Spec.ClusterIP + " 1.1.1.1"

	t.Cleanup(func() {
		kctx, stop := context.WithTimeout(context.Background(), adKillBound)
		defer stop()
		_ = r.KillSandbox(kctx, "wardyn-agent-"+id.String())
	})
	created := createInBackground(ctx, r, run.spec)
	a.waitConfigMap(ctx, t, id)
	podName := "wardyn-conformance-adopted-" + id.String()[:8]
	pod := a.heldPod(podName, id, run.ticket, run.runtimeClass, func(p *corev1.Pod) {
		p.Spec.Containers[0].Command = []string{"sh", "-c", adScript(direct)}
	})
	if err := a.create(ctx, t, platform, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the platform's create of the held pod: %v", err)
	}
	var sb runner.Sandbox
	select {
	case res := <-created:
		if res.err != nil {
			t.Fatalf("CreateSandbox (adopted): %v", res.err)
		}
		sb = res.sb
	case <-ctx.Done():
		t.Fatal("CreateSandbox (adopted) did not return")
	}
	if sb.GateUID == "" || sb.AdoptedPod != podName {
		t.Fatalf("the bound sandbox names pod %q with gate UID %q, want %q held", sb.AdoptedPod, sb.GateUID, podName)
	}
	held, err := a.cs.CoreV1().Pods(a.gov).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the held pod: %v", err)
	}
	if string(held.UID) != sb.GateUID || held.Spec.NodeName != "" || len(held.Spec.SchedulingGates) != 1 || held.Spec.SchedulingGates[0].Name != adGate {
		t.Fatalf("after the bind the pod is not held by the adoption gate alone: uid %s node %q gates %v", held.UID, held.Spec.NodeName, held.Spec.SchedulingGates)
	}

	rel := runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: 1}
	if err := gr.ReleaseGate(ctx, rel); err != nil {
		t.Fatalf("ReleaseGate: %v", err)
	}
	if _, err := gr.AwaitGatedStart(ctx, rel, nil); err != nil {
		t.Fatalf("AwaitGatedStart: %v", err)
	}
	code, err := r.Wait(ctx, sb.Ref)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if code != adExitMarker {
		t.Errorf("Wait returned exit code %d, want the pod's own %d", code, adExitMarker)
	}

	raw, err := a.cs.CoreV1().Pods(a.gov).GetLogs(podName, &corev1.PodLogOptions{}).DoRaw(ctx)
	if err != nil {
		t.Fatalf("read the pod's log: %v", err)
	}
	log := string(raw)
	t.Logf("the pod's log:\n%s", log)
	if !strings.Contains(log, "run="+id.String()+" proxy=http://") {
		t.Errorf("the pod did not get the run's id and proxy address through its env ConfigMap")
	}
	// A host on no list is refused as not on the allow list (policy:default-deny); policy:denied is the deny list's.
	if got := section(log, "denied"); !strings.Contains(got, "x-wardyn-egress-reason: policy:default-deny") {
		t.Errorf("the run's proxy did not answer the pod's request for %s with a policy denial (positive control for the proxy path):\n%s", adDenied, got)
	}
	if got := section(log, "allowed"); strings.Contains(got, "policy:denied") || strings.Contains(got, "policy:default-deny") {
		t.Errorf("the run's policy denied the allowed host %s:\n%s", adAllowed, got)
	}
	// The pod's answer alone proves nothing about the policy: the run's proxy must have logged a decision for the
	// allowed host that only a policy allow reaches. adAllowed never resolves, so that is builtin:resolve-failed,
	// which the proxy decides only after the policy let the host through; a resolving one would be policy:allowed.
	allowed := false
	for _, row := range proxiedExtraRows(ctx, t, a.cs, a.ns, id) {
		if row.Request.Host == adAllowed && (row.Decision == "allow" && row.RuleSource == "policy:allowed" || row.Decision == "deny" && row.RuleSource == "builtin:resolve-failed") {
			allowed = true
		}
	}
	if !allowed {
		t.Errorf("the run's proxy logged no decision past the policy for the allowed host %s (policy:allowed, or builtin:resolve-failed for a name that does not resolve)", adAllowed)
	}
	for _, ip := range strings.Fields(direct) {
		if !strings.Contains(log, "direct="+ip+" blocked") {
			t.Errorf("the direct connection to %s was not blocked", ip)
		}
	}

	kctx, stop := context.WithTimeout(context.Background(), adKillBound)
	defer stop()
	if err := r.KillSandbox(kctx, sb.Ref); err != nil {
		t.Fatalf("KillSandbox: %v", err)
	}
	if left := a.remains(kctx, id); len(left) > 0 {
		t.Errorf("teardown left %s of the run in %s", strings.Join(left, ", "), a.gov)
	}
}

// TestAdoptedPodRefusedNeverRuns: a pod whose image is not the one the run declared is refused. It never left Pending
// (no node, the gate on, no container started), and teardown deleted it.
func TestAdoptedPodRefusedNeverRuns(t *testing.T) {
	a := newAdEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), adRefusedLimit)
	defer cancel()
	r := a.runner(t)
	platform := a.platformUser(ctx, t)
	run := a.newRun(ctx, t, r, a.image)
	id := run.spec.RunID
	t.Cleanup(func() {
		kctx, stop := context.WithTimeout(context.Background(), adKillBound)
		defer stop()
		_ = r.KillSandbox(kctx, "wardyn-agent-"+id.String())
	})

	created := createInBackground(ctx, r, run.spec)
	a.waitConfigMap(ctx, t, id)
	podName := "wardyn-conformance-wrong-" + id.String()[:8]
	pod := a.heldPod(podName, id, run.ticket, run.runtimeClass, func(p *corev1.Pod) { p.Spec.Containers[0].Image = a.image + "-other" })

	// Watch the pod from before its creation: every sight of it, the delete's last one included, must be a held,
	// unscheduled, unstarted pod. A watch and not a poll: the refusal and its teardown can be over before a poll looks.
	podWatch, err := a.cs.CoreV1().Pods(a.gov).Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + podName})
	if err != nil {
		t.Fatalf("watch the governed pod: %v", err)
	}
	stop := make(chan struct{})
	watched := make(chan []string, 1)
	go func() {
		defer podWatch.Stop()
		var bad []string
		seen := 0
		check := func(obj any) {
			p, ok := obj.(*corev1.Pod)
			if !ok {
				return
			}
			seen++
			gated := false
			for _, g := range p.Spec.SchedulingGates {
				gated = gated || g.Name == adGate
			}
			started := false
			for _, s := range p.Status.ContainerStatuses {
				started = started || s.State.Running != nil || s.State.Terminated != nil
			}
			if p.Status.Phase != corev1.PodPending || p.Spec.NodeName != "" || !gated || started {
				bad = append(bad, fmt.Sprintf("phase %s node %q gated %v started %v", p.Status.Phase, p.Spec.NodeName, gated, started))
			}
		}
		events, stopped := podWatch.ResultChan(), (<-chan struct{})(stop)
		var drain <-chan time.Time // set at stop: the events already sent are read before the verdict
		for {
			select {
			case <-stopped:
				stopped, drain = nil, time.After(2*time.Second)
			case <-drain:
				if seen == 0 {
					bad = append(bad, "the pod was never seen")
				}
				watched <- bad
				return
			case ev, ok := <-events:
				if !ok {
					events = nil // the watch ended; what it sent is judged
					continue
				}
				check(ev.Object)
			}
		}
	}()

	if err := a.create(ctx, t, platform, pod, metav1.CreateOptions{}); err != nil {
		close(stop)
		t.Fatalf("the platform's create of the held pod: %v", err)
	}
	var res struct {
		sb  runner.Sandbox
		err error
	}
	select {
	case res = <-created:
	case <-ctx.Done():
		close(stop)
		t.Fatal("CreateSandbox (adopted) did not return")
	}
	close(stop)
	if bad := <-watched; len(bad) > 0 {
		t.Errorf("the refused pod left Pending: %s", strings.Join(bad, "; "))
	}
	var refusal *runner.AdoptionRefusal
	if res.err == nil || !errors.As(res.err, &refusal) {
		t.Fatalf("CreateSandbox answered %v, want an adoption refusal", res.err)
	}
	if refusal.Field != "spec.containers[0].image" {
		t.Errorf("the refusal names field %q, want spec.containers[0].image", refusal.Field)
	}
	deadline := time.Now().Add(adKillBound)
	for {
		left := a.remains(ctx, id)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the refused run's teardown left %s in %s", strings.Join(left, ", "), a.gov)
		}
		time.Sleep(2 * time.Second)
	}
}
