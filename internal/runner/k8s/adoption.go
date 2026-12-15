// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Governed namespaces (Config.AdoptionNamespaces): pods a platform's own controller creates there are held at
// admission by the chart's admission policies, checked against a run the caller made first, and released only if
// they match. Wardyn never edits such a pod; the one change it makes is removing its own scheduling gate. This file
// holds the names every part of that path shares, the boot checks, and the per-namespace readiness answer.

const (
	// adoptionGate is the scheduling gate every governed pod carries until Wardyn has checked it. It is distinct
	// from the agent-sandbox gate and the readback gate, so the agent-sandbox policies (bound to the runs
	// namespace) and the governed-namespace policies (bound to the governed one) never match one pod's gate.
	adoptionGate = "wardyn.dev/adopt"
	// adoptionTicketAnnotation carries the run's ticket on a governed pod.
	adoptionTicketAnnotation = "wardyn.dev/run-ticket"
	// componentAdopted is the wardyn.component value of a governed pod and of the NetworkPolicy written for it.
	componentAdopted = "adopted"
	// componentAdoption is the wardyn.component value of a governed namespace's own default-deny NetworkPolicy, which
	// belongs to no run.
	componentAdoption = "adoption"

	// adoptionDefaultDenyName is the NetworkPolicy wardynd keeps in every governed namespace: it selects every
	// pod and allows nothing.
	adoptionDefaultDenyName = "wardyn-adoption-default-deny"
	// adoptedNetPolPrefix starts the name of a run's NetworkPolicy in a governed namespace.
	adoptedNetPolPrefix = "wardyn-adopted-netpol-"

	// msgAdoptionCreateRefused is the first message of the chart's pod-create admission policy, the one that
	// refuses a pod without the gate. It must equal that message byte for byte: readiness proves the admission chain
	// by reading it back from a refused dry-run create. The policy is
	// deploy/helm/wardyn/templates/pod-adoption-policy.yaml.
	msgAdoptionCreateRefused = "a pod created in a Wardyn governed namespace must carry the wardyn.dev/adopt scheduling gate"

	// adoptionNotChecked answers a namespace whose readiness was never read, or not within adoptionStale.
	adoptionNotChecked = "the namespace has not been checked yet"
)

// adoptedNetPolName is the name of a run's NetworkPolicy in its governed namespace.
func adoptedNetPolName(id uuid.UUID) string { return adoptedNetPolPrefix + id.String() }

// adoptionEnvConfigMapName is the run's proxy environment, which the governed pod reads through envFrom.
func adoptionEnvConfigMapName(id uuid.UUID) string { return "wardyn-run-" + id.String() + "-env" }

// adoptionCAConfigMapName is the run's CA bundle, which the governed pod may mount.
func adoptionCAConfigMapName(id uuid.UUID) string { return "wardyn-run-" + id.String() + "-ca" }

// adoptionPolicyNames are the four admission policies the chart renders for the governed namespaces, each with a
// binding of the same name. prefix is Config.AdoptionPolicyPrefix.
func adoptionPolicyNames(prefix string) []string {
	return []string{
		prefix + "-adoption-pod-create",
		prefix + "-adoption-pod-ungate",
		prefix + "-adoption-pod-released",
		prefix + "-adoption-netpol",
	}
}

// adoptedNetPolSpec is the one spec a run's NetworkPolicy in a governed namespace may have: it selects the run's
// governed pod, allows egress only to that run's proxy pod in runsNS on the ports an agent pod uses, and allows no
// ingress. checkAdoptedNetPol holds a policy in the namespace to exactly this.
func adoptedNetPolSpec(id uuid.UUID, runsNS string) networkingv1.NetworkPolicySpec {
	return networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: wardynLabels(id, componentAdopted, nil)},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		Ingress:     []networkingv1.NetworkPolicyIngressRule{},
		Egress: []networkingv1.NetworkPolicyEgressRule{{
			Ports: agentToProxyPorts(),
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{labelNamespaceName: runsNS}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: wardynLabels(id, componentProxy, nil)},
			}},
		}},
	}
}

// labelNamespaceName is the label Kubernetes puts on every namespace, naming it.
const labelNamespaceName = "kubernetes.io/metadata.name"

var (
	// errAdoptionNetPol: a governed pod's only egress control is NetworkPolicy, so boot needs the canary's proof.
	errAdoptionNetPol = errors.New("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES runs only where the egress canary proved NetworkPolicy enforced in every runs namespace")
	// errAdoptionRunner: wardyn-runnerd holds no governed pods.
	errAdoptionRunner = errors.New("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES is for wardynd; wardyn-runnerd does not hold governed pods, so unset it")
)

// checkAdoptionConfig refuses a governed-namespace setting under which holding and checking a pod cannot be
// trusted. It reads only cfg, so New runs it before any API call. An empty list always passes.
func checkAdoptionConfig(cfg Config) error {
	if len(cfg.AdoptionNamespaces) == 0 {
		return nil
	}
	if cfg.RunnerID != "" {
		return errAdoptionRunner
	}
	seen := make(map[string]bool, len(cfg.AdoptionNamespaces))
	for _, ns := range cfg.AdoptionNamespaces {
		switch {
		case len(validation.IsDNS1123Label(ns)) > 0:
			return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES entry %q is not a namespace name (lowercase letters, digits and '-', at most 63 characters); correct the entry", ns)
		case seen[ns]:
			return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES lists %q twice; list each namespace once", ns)
		case slices.Contains(cfg.Namespaces, ns):
			return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES entry %q is also a runs namespace; a governed namespace must be dedicated to governed pods, so remove it from one list", ns)
		case cfg.ControlPlanePeer != nil && cfg.ControlPlanePeer.Namespace == ns:
			return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES entry %q is wardynd's own namespace (WARDYN_K8S_CONTROL_PLANE_NAMESPACE); a governed namespace must be dedicated to governed pods, so remove it from one setting", ns)
		}
		seen[ns] = true
	}
	if cfg.AdoptionPolicyPrefix == "" {
		return errors.New("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES needs WARDYN_K8S_ADOPTION_POLICY_PREFIX, the prefix of the chart's admission policies; set it or empty the namespace list")
	}
	switch {
	case cfg.AllowUnenforcedNetPol:
		return errors.New("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES runs only where NetworkPolicy is proven enforced; unset WARDYN_K8S_ALLOW_UNENFORCED_NETPOL")
	case cfg.AckAmbientDefaultDeny:
		return errors.New("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES runs only where NetworkPolicy is proven enforced; unset WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY")
	}
	return nil
}

// adoptionNSAccess is every verb wardynd needs in a governed namespace.
var adoptionNSAccess = []authzv1.ResourceAttributes{
	{Resource: "pods", Verb: "get"},
	{Resource: "pods", Verb: "list"},
	{Resource: "pods", Verb: "watch"},
	{Resource: "pods", Verb: "create"},
	{Resource: "pods", Verb: "patch"},
	{Resource: "pods", Verb: "delete"},
	{Resource: "pods", Verb: "deletecollection"},
	{Resource: "configmaps", Verb: "get"},
	{Resource: "configmaps", Verb: "list"},
	{Resource: "configmaps", Verb: "create"},
	{Resource: "configmaps", Verb: "delete"},
	{Resource: "configmaps", Verb: "deletecollection"},
	{Group: "networking.k8s.io", Resource: "networkpolicies", Verb: "get"},
	{Group: "networking.k8s.io", Resource: "networkpolicies", Verb: "list"},
	{Group: "networking.k8s.io", Resource: "networkpolicies", Verb: "create"},
	{Group: "networking.k8s.io", Resource: "networkpolicies", Verb: "delete"},
	{Group: "networking.k8s.io", Resource: "networkpolicies", Verb: "deletecollection"},
}

// adoptionAccess lists every access review boot makes: adoptionNSAccess in each governed namespace, then the
// cluster-scoped reads, by name as the chart's ClusterRole grants them: each governed namespace's own object (its
// Pod Security labels), and the four admission policies and their bindings.
func adoptionAccess(cfg Config) []authzv1.ResourceAttributes {
	var out []authzv1.ResourceAttributes
	for _, ns := range cfg.AdoptionNamespaces {
		for _, ra := range adoptionNSAccess {
			ra.Namespace = ns
			out = append(out, ra)
		}
		out = append(out, authzv1.ResourceAttributes{Resource: "namespaces", Verb: "get", Name: ns})
	}
	for _, name := range adoptionPolicyNames(cfg.AdoptionPolicyPrefix) {
		out = append(out,
			authzv1.ResourceAttributes{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies", Verb: "get", Name: name},
			authzv1.ResourceAttributes{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicybindings", Verb: "get", Name: name})
	}
	return out
}

// bootAdoption refuses to boot for a service account missing any verb in adoptionAccess, naming the verb and the
// namespace. A review that fails to run refuses too.
func bootAdoption(ctx context.Context, cs kubernetes.Interface, cfg Config) error {
	for _, ra := range adoptionAccess(cfg) {
		where := fmt.Sprintf("in %q", ra.Namespace)
		if ra.Namespace == "" {
			where = fmt.Sprintf("cluster-wide (name %q)", ra.Name)
		}
		if err := reviewAdoptionAccess(ctx, cs, ra, where); err != nil {
			return err
		}
	}
	// list on a Cilium or Calico policy kind is held only where the API server serves the kind: the readiness check
	// reads those policies only then.
	for _, k := range adoptionExtraPolicyKinds {
		served, err := adoptionPolicyKindServed(cs, k)
		if err != nil {
			return fmt.Errorf("k8s: refusing to boot: could not tell whether the API server serves %s: %w", k.name, err)
		}
		if !served {
			continue
		}
		for _, ns := range cfg.AdoptionNamespaces {
			ra := authzv1.ResourceAttributes{Namespace: ns, Group: k.gvr.Group, Resource: k.gvr.Resource, Verb: "list"}
			if err := reviewAdoptionAccess(ctx, cs, ra, fmt.Sprintf("in %q", ns)); err != nil {
				return err
			}
		}
	}
	return nil
}

// reviewAdoptionAccess asks the API server whether this service account holds ra, and refuses when it does not or
// the review cannot run. where says in which namespace or at which name, for the refusal.
func reviewAdoptionAccess(ctx context.Context, cs kubernetes.Interface, ra authzv1.ResourceAttributes, where string) error {
	review := &authzv1.SelfSubjectAccessReview{Spec: authzv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &ra}}
	got, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("k8s: refusing to boot: could not review the governed-namespace permissions %s: %w", where, err)
	}
	if !got.Status.Allowed {
		return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_ADOPTION_NAMESPACES needs %s on %s %s, which this service account does not hold",
			ra.Verb, strings.TrimSuffix(ra.Resource+"."+ra.Group, "."), where)
	}
	return nil
}

// adoptionPolicyKind is a namespaced policy kind of a network plugin that adds allows the way a NetworkPolicy does.
type adoptionPolicyKind struct {
	name string // for a message
	gvr  schema.GroupVersionResource
}

// adoptionExtraPolicyKinds are the plugin policy kinds the chart's netpol policy also holds to wardynd in a governed
// namespace. Wardyn writes none of them, so any object of one is foreign.
var adoptionExtraPolicyKinds = []adoptionPolicyKind{
	{"CiliumNetworkPolicy", schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumnetworkpolicies"}},
	{"Calico NetworkPolicy", schema.GroupVersionResource{Group: "crd.projectcalico.org", Version: "v1", Resource: "networkpolicies"}},
}

// adoptionPolicyKindServed reports whether the API server serves kind k. A group version it does not know is not
// served; any other discovery failure is an error, so a namespace is never read as clear on a failed lookup.
func adoptionPolicyKindServed(cs kubernetes.Interface, k adoptionPolicyKind) (bool, error) {
	list, err := cs.Discovery().ServerResourcesForGroupVersion(k.gvr.GroupVersion().String())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, r := range list.APIResources {
		if r.Name == k.gvr.Resource {
			return true, nil
		}
	}
	return false, nil
}

// splitAdoptionNamespaces reads WARDYN_K8S_ADOPTION_NAMESPACES: comma-separated, each entry trimmed, empties
// dropped, order kept.
func splitAdoptionNamespaces(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Vars, not consts, only so tests can shorten them.
var (
	// adoptionRecheckTTL is how often every governed namespace is read again.
	adoptionRecheckTTL = 30 * time.Second
	// adoptionStale is how old an answer may be and still count: the loop is expected to replace it every
	// adoptionRecheckTTL, so one that is not replaced for three rounds means the loop is stuck.
	adoptionStale = 90 * time.Second
	// adoptionCheckBound bounds one namespace's checks.
	adoptionCheckBound = 5 * time.Second
)

// adoptionNSState is the last answer for one governed namespace.
type adoptionNSState struct {
	ready     bool
	refusal   string
	checkedAt time.Time
}

// adoptionReadiness is the last answer per governed namespace. mu is held only to copy or replace an entry, never
// across a network call.
type adoptionReadiness struct {
	mu   sync.Mutex
	byNS map[string]adoptionNSState
	// canary is the last egress canary verdict per namespace, kept apart from byNS: a readiness pass replaces byNS
	// entries whole, and the canary is renewed by a loop of its own (adoption_proofs.go).
	canary map[string]adoptionCanaryResult
}

// adoptionReady says whether new runs may use governed namespace ns, and if not why. It never waits on the
// network. A namespace that was never read, or whose answer is older than adoptionStale, is not ready.
func (d *Driver) adoptionReady(ns string) (bool, string) {
	d.adoption.mu.Lock()
	st, ok := d.adoption.byNS[ns]
	d.adoption.mu.Unlock()
	if !ok || d.now().Sub(st.checkedAt) > adoptionStale {
		return false, adoptionNotChecked
	}
	return st.ready, st.refusal
}

// podAdoptionSupport is what Classes publishes for pods a platform creates: each governed namespace with its cached
// readiness answer, and the RuntimeClass name the platform's controller puts in the pod for each class offered. The
// names are the pins Classes has just read the cluster for (a class that failed that read is not in classes), so
// nothing here calls the cluster. Nil when no namespace is governed.
func (d *Driver) podAdoptionSupport(classes []types.ConfinementClass) *runner.PodAdoptionSupport {
	if len(d.cfg.AdoptionNamespaces) == 0 {
		return nil
	}
	out := &runner.PodAdoptionSupport{RuntimeClassNames: make(map[types.ConfinementClass]string, len(classes))}
	for _, ns := range d.cfg.AdoptionNamespaces {
		ready, why := d.adoptionReady(ns)
		n := runner.PodAdoptionNamespace{Name: ns, Ready: ready}
		if !ready {
			n.Refusal = why
		}
		out.Namespaces = append(out.Namespaces, n)
	}
	for _, c := range classes {
		out.RuntimeClassNames[c] = "" // the default class names none
		if c != types.CC1 {
			out.RuntimeClassNames[c] = d.cfg.ConfinementRuntimes[c]
		}
	}
	return out
}

// refreshAdoptionNamespace reads ns once and stores the answer, logging a change of readiness once. A read cut
// short by ctx is no evidence and stores nothing.
func (d *Driver) refreshAdoptionNamespace(ctx context.Context, ns string) {
	refusal := d.checkAdoptionNamespace(ctx, ns)
	if ctx.Err() != nil {
		return
	}
	d.storeAdoptionNamespace(ns, refusal)
}

// storeAdoptionNamespace keeps the answer for ns now: ready for an empty refusal, otherwise not ready with it, as a
// readiness pass that found the refusal would. A change of readiness is logged once. A release the API server refused
// stores one too, so no later run is accepted into a namespace that cannot release its pods until the next pass reads it.
func (d *Driver) storeAdoptionNamespace(ns, refusal string) {
	next := adoptionNSState{ready: refusal == "", refusal: refusal, checkedAt: d.now()}
	d.adoption.mu.Lock()
	if d.adoption.byNS == nil {
		d.adoption.byNS = make(map[string]adoptionNSState)
	}
	prev, seen := d.adoption.byNS[ns]
	d.adoption.byNS[ns] = next
	d.adoption.mu.Unlock()
	switch {
	case next.ready && (!seen || !prev.ready):
		slog.Info("wardynd: k8s substrate: governed namespace is ready for runs", slog.String("namespace", ns))
	case !next.ready && (!seen || prev.ready):
		slog.Warn("wardynd: k8s substrate: governed namespace is not ready, so no new run can use it: "+refusal, slog.String("namespace", ns))
	}
}

// startAdoptionRecheck starts the loop that reads every governed namespace at once and then each
// adoptionRecheckTTL, and the loop that runs each one's egress canary at once and then each canaryRecheckInterval.
// Close ends both.
func (d *Driver) startAdoptionRecheck() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	canaryDone := make(chan struct{})
	d.stopAdoption = func() {
		cancel()
		<-done
		<-canaryDone
	}
	interval, canaryInterval := adoptionRecheckTTL, canaryRecheckInterval
	go func() {
		defer close(canaryDone)
		d.adoptionCanaryLoop(ctx, canaryInterval)
	}()
	go func() {
		defer close(done)
		d.recheckAdoption(ctx)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				d.recheckAdoption(ctx)
			}
		}
	}()
}

// recheckAdoption reads each governed namespace once.
func (d *Driver) recheckAdoption(ctx context.Context) {
	for _, ns := range d.cfg.AdoptionNamespaces {
		if ctx.Err() != nil {
			return
		}
		d.refreshAdoptionNamespace(ctx, ns)
	}
}

// checkAdoptionNamespace is why governed namespace ns cannot take a run, or "". It stops at the first failed check.
func (d *Driver) checkAdoptionNamespace(ctx context.Context, ns string) string {
	ctx, cancel := context.WithTimeout(ctx, adoptionCheckBound)
	defer cancel()
	for _, check := range []func(context.Context, string) string{
		d.adoptionPodSecurity,
		d.ensureAdoptionDefaultDeny,
		d.adoptionNetPols,
		d.adoptionPods,
		d.adoptionProofs,
	} {
		if why := check(ctx, ns); why != "" {
			return why
		}
	}
	return ""
}

// adoptionPodSecurity requires the namespace to enforce Pod Security level restricted at the latest version. The
// check reads the namespace directly: it does not depend on Config.ReadNamespaceLabels.
func (d *Driver) adoptionPodSecurity(ctx context.Context, ns string) string {
	obj, err := d.clientset.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err != nil {
		return "could not read the namespace: " + err.Error()
	}
	if got := obj.Labels[labelPSSEnforce]; got != "restricted" {
		return fmt.Sprintf("the namespace must carry %s=restricted (it is %q)", labelPSSEnforce, got)
	}
	if v := obj.Labels[labelPSSEnforceVersion]; v != "" && v != "latest" {
		return fmt.Sprintf("the namespace pins %s to %q; remove the label or set it to latest", labelPSSEnforceVersion, v)
	}
	return ""
}

// adoptionDefaultDeny is the NetworkPolicy ensureAdoptionDefaultDeny creates.
func adoptionDefaultDeny(ns string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      adoptionDefaultDenyName,
			Namespace: ns,
			Labels:    map[string]string{labelManaged: "true", labelComponent: componentAdoption},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		},
	}
}

// isAdoptionDefaultDeny reports whether spec selects every pod, covers both directions and allows nothing.
func isAdoptionDefaultDeny(spec networkingv1.NetworkPolicySpec) bool {
	return len(spec.PodSelector.MatchLabels) == 0 && len(spec.PodSelector.MatchExpressions) == 0 &&
		len(spec.Ingress) == 0 && len(spec.Egress) == 0 && len(spec.PolicyTypes) == 2 &&
		slices.Contains(spec.PolicyTypes, networkingv1.PolicyTypeIngress) &&
		slices.Contains(spec.PolicyTypes, networkingv1.PolicyTypeEgress)
}

// ensureAdoptionDefaultDeny creates the namespace's default-deny NetworkPolicy when it is missing, and fails when
// one exists with any other spec. It never updates one.
func (d *Driver) ensureAdoptionDefaultDeny(ctx context.Context, ns string) string {
	np := d.clientset.NetworkingV1().NetworkPolicies(ns)
	got, err := np.Get(ctx, adoptionDefaultDenyName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if got, err = np.Create(ctx, adoptionDefaultDeny(ns), metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
			got, err = np.Get(ctx, adoptionDefaultDenyName, metav1.GetOptions{})
		}
	}
	if err != nil {
		return "could not ensure the default-deny NetworkPolicy: " + err.Error()
	}
	if !isAdoptionDefaultDeny(got.Spec) {
		return "the default-deny NetworkPolicy was changed"
	}
	return ""
}

// adoptionNetPols fails on the first NetworkPolicy in the namespace that Wardyn did not write: any but the
// default-deny and the run policies named adoptedNetPolPrefix, and any run policy that is not exactly what Wardyn
// writes (a policy made before the chart's admission policy was bound could open egress). The Cilium and Calico
// policy kinds follow the same rule.
func (d *Driver) adoptionNetPols(ctx context.Context, ns string) string {
	list, err := d.clientset.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "could not list NetworkPolicies: " + err.Error()
	}
	items := list.Items
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	for i := range items {
		np := &items[i]
		if np.Name == adoptionDefaultDenyName {
			continue
		}
		if !strings.HasPrefix(np.Name, adoptedNetPolPrefix) || !d.isAdoptedNetPol(np) {
			return fmt.Sprintf("NetworkPolicy %s is not one Wardyn wrote", np.Name)
		}
	}
	return d.adoptionPluginPolicies(ctx, ns)
}

// adoptionPluginPolicies fails on the first Cilium or Calico namespaced policy in the namespace, wherever the API
// server serves the kind. Wardyn writes none, and the chart's netpol policy holds new ones to wardynd, so one found
// was made before that policy was bound and could open egress past the run's proxy.
func (d *Driver) adoptionPluginPolicies(ctx context.Context, ns string) string {
	for _, k := range adoptionExtraPolicyKinds {
		served, err := adoptionPolicyKindServed(d.clientset, k)
		if err != nil {
			return fmt.Sprintf("could not tell whether the API server serves %s: %v", k.name, err)
		}
		if !served {
			continue
		}
		dyn, err := newDynamicClient(d.restConfig)
		if err != nil {
			return fmt.Sprintf("could not list %s: %v", k.name, err)
		}
		list, err := dyn.Resource(k.gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Sprintf("could not list %s: %v", k.name, err)
		}
		if len(list.Items) == 0 {
			continue
		}
		first := list.Items[0].GetName()
		for _, it := range list.Items[1:] {
			first = min(first, it.GetName())
		}
		return fmt.Sprintf("%s %s is not one Wardyn wrote", k.name, first)
	}
	return ""
}

// isAdoptedNetPol reports whether np is exactly the policy Wardyn writes for the run its name carries: a UUID
// suffix, the managed, component and run labels, and adoptedNetPolSpec for some runs namespace.
func (d *Driver) isAdoptedNetPol(np *networkingv1.NetworkPolicy) bool {
	suffix := strings.TrimPrefix(np.Name, adoptedNetPolPrefix)
	id, err := uuid.Parse(suffix)
	if err != nil || id.String() != suffix {
		return false
	}
	if np.Labels[labelManaged] != "true" || np.Labels[labelComponent] != componentAdopted || np.Labels[labelRun] != suffix {
		return false
	}
	for _, runsNS := range d.cfg.Namespaces {
		if apiequality.Semantic.DeepEqual(np.Spec, adoptedNetPolSpec(id, runsNS)) {
			return true
		}
	}
	return false
}

// adoptionPods fails on the first pod in the namespace that is neither a governed pod nor the namespace's egress
// canary: the namespace is dedicated to governed pods.
func (d *Driver) adoptionPods(ctx context.Context, ns string) string {
	pods := d.clientset.CoreV1().Pods(ns)
	for _, sel := range []string{
		labelComponent + " notin (" + componentAdopted + "," + componentCanary + ")",
		"!" + labelComponent, // names a pod with no component label outright
	} {
		list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: sel})
		if err != nil {
			return "could not list pods: " + err.Error()
		}
		if len(list.Items) == 0 {
			continue
		}
		p := slices.MinFunc(list.Items, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
		if c, ok := p.Labels[labelComponent]; ok {
			return fmt.Sprintf("pod %s is not a governed pod (its %s label is %q)", p.Name, labelComponent, c)
		}
		return fmt.Sprintf("pod %s carries no %s label, so it is not a governed pod", p.Name, labelComponent)
	}
	return ""
}
