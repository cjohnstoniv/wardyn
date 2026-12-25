// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// The objects a run's proxied extra containers are reached through (ReserveExtraRoutes): per extra a Service whose
// address is the route, and per run two NetworkPolicies, one on the extra pods and one on the run's proxy pod. They
// are made before the proxy config is stored, and carry the run's label, so teardown and the orphan sweep find them.

var _ runner.ExtraRouteReserver = (*Driver)(nil)

var (
	errProxiedExtrasServerOnly   = errors.New("k8s: a proxied extra container runs only on a Kubernetes server deployment, never on a registered runner")
	errProxiedExtrasUnsupported  = errors.New("k8s: a proxied extra container is not supported here")
	errProxiedExtrasTooMany      = errors.New("k8s: too many proxied extra containers")
	errExtraServiceNotOurs       = errors.New("k8s: a Service under a proxied extra container's Service name is not the one Wardyn made for it")
	errExtraServiceAddress       = errors.New("k8s: this cluster gives Services an address a proxied extra container's route cannot use")
	errExtraNetworkPolicyNotOurs = errors.New("k8s: a NetworkPolicy under a proxied extra container's policy name is not the one Wardyn made for it")
)

// extraServiceMax is the API's maxRunContainers: an extra's index in the run's list (0 to 3) names its objects.
const extraServiceMax = 4

// extraSvcName is the Service, and the EndpointSlice, of the extra at index i. It is under the prefix the chart's
// admission policies admit Services and EndpointSlices under.
func extraSvcName(runID uuid.UUID, i int) string {
	return mcpServicePrefix + runID.String() + "-x" + strconv.Itoa(i)
}

// extraPodName is the pod of the extra at index i.
func extraPodName(runID uuid.UUID, i int) string {
	return "wardyn-extra-" + runID.String() + "-" + strconv.Itoa(i)
}

// extraNetPolName is the run's policy on its extra pods, and extraLinkNetPolName its second policy on its proxy pod.
func extraNetPolName(runID uuid.UUID) string { return "wardyn-extra-netpol-" + runID.String() }
func extraLinkNetPolName(runID uuid.UUID) string {
	return "wardyn-extra-link-netpol-" + runID.String()
}

// indexedExtra is a proxied extra and its index in the spec's list.
type indexedExtra struct {
	index int
	c     runner.ExtraContainer
}

// proxiedExtras are the spec's proxied extras, in order, each with its index in spec.Containers.
func proxiedExtras(spec runner.SandboxSpec) []indexedExtra {
	var out []indexedExtra
	for i, c := range spec.Containers {
		if c.Proxied() {
			out = append(out, indexedExtra{i, c})
		}
	}
	return out
}

// extraTCPPorts are the declared ports of the spec's proxied extras, each once, in order of first appearance.
func extraTCPPorts(spec runner.SandboxSpec) []networkingv1.NetworkPolicyPort {
	var seen []int
	var out []networkingv1.NetworkPolicyPort
	for _, e := range proxiedExtras(spec) {
		for _, p := range e.c.Ports {
			if !slices.Contains(seen, p) {
				seen = append(seen, p)
				out = append(out, tcpPort(int32(p)))
			}
		}
	}
	return out
}

// extraNetPol selects the run's extra pods: ingress only from the run's proxy pod on the extras' declared TCP ports,
// egress only to the run's proxy pod on agentToProxyPorts.
func extraNetPol(ns string, spec runner.SandboxSpec) *networkingv1.NetworkPolicy {
	proxyPeer := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: wardynLabels(spec.RunID, componentProxy, nil)}}}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: extraNetPolName(spec.RunID), Namespace: ns, Labels: wardynLabels(spec.RunID, componentExtra, spec.Labels)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: wardynLabels(spec.RunID, componentExtra, nil)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{Ports: extraTCPPorts(spec), From: proxyPeer}},
			Egress:      []networkingv1.NetworkPolicyEgressRule{{Ports: agentToProxyPorts(), To: proxyPeer}},
		},
	}
}

// extraLinkNetPol is a second policy on the run's proxy pod (mcpRelayPolicy's way): ingress from the run's extra
// pods on agentToProxyPorts, egress to them on their declared TCP ports.
func extraLinkNetPol(ns string, spec runner.SandboxSpec) *networkingv1.NetworkPolicy {
	extraPeer := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: wardynLabels(spec.RunID, componentExtra, nil)}}}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: extraLinkNetPolName(spec.RunID), Namespace: ns, Labels: wardynLabels(spec.RunID, componentExtra, spec.Labels)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: wardynLabels(spec.RunID, componentProxy, nil)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{Ports: agentToProxyPorts(), From: extraPeer}},
			Egress:      []networkingv1.NetworkPolicyEgressRule{{Ports: extraTCPPorts(spec), To: extraPeer}},
		},
	}
}

// proxiedNetPolRefusal says why a proxied extra's objects may not be made in ns, or nil. It is mcpNetPolRefusal's
// rule: NetworkPolicy is the only wall around the extra's pod, so only a namespace the canary proves enforced passes.
func (d *Driver) proxiedNetPolRefusal(ns string) error {
	state := netPolNotProven
	if v := d.netPol.Load(); v != nil {
		if n, ok := v.byNS[ns]; ok {
			state = n.state
		}
	}
	if state == netPolProven {
		return nil
	}
	return fmt.Errorf("k8s: refusing a proxied extra container in namespace %q: %w (%s); a proxied extra container runs only where NetworkPolicy is proven enforced", ns, errNetPolNotProven, state)
}

// proxiedExtrasShapeRefusal refuses extras the objects cannot name or expose: more than extraServiceMax, one whose index
// in the spec's list is extraServiceMax or more (its objects would be named past the ones teardown deletes), one that
// declares no port (a policy rule with no port admits every port), or a port outside 1-65535.
func proxiedExtrasShapeRefusal(extras []indexedExtra) error {
	if len(extras) > extraServiceMax {
		return fmt.Errorf("%w: %d, at most %d", errProxiedExtrasTooMany, len(extras), extraServiceMax)
	}
	for _, e := range extras {
		if e.index >= extraServiceMax {
			return fmt.Errorf("%w: %q is container %d of the run's list, at most %d", errProxiedExtrasTooMany, e.c.Name, e.index+1, extraServiceMax)
		}
		if len(e.c.Ports) == 0 {
			return fmt.Errorf("%w: %q declares no port", errProxiedExtrasUnsupported, e.c.Name)
		}
		for _, p := range e.c.Ports {
			if p < 1 || p > 65535 {
				return fmt.Errorf("%w: %q declares port %d, outside 1-65535", errProxiedExtrasUnsupported, e.c.Name, p)
			}
		}
	}
	return nil
}

// ReserveExtraRoutes makes the objects the spec's proxied extras are reached through, and returns their routes in
// order: the run's two policies, then a Service per extra. It creates no pod. Policies come before Services, so a
// surviving Service always has a policy the sweep finds. A run's teardown removes what it made. Objects from a failed
// reserve, or from a dispatch that fails before CreateSandbox, stay until the orphan sweep: no pod exists, so nothing
// is reachable.
func (d *Driver) ReserveExtraRoutes(ctx context.Context, _ string, spec runner.SandboxSpec) ([]proxy.ExtraRoute, error) {
	extras := proxiedExtras(spec)
	if len(extras) == 0 {
		return nil, nil
	}
	if err := d.proxiedExtrasHostRefusal(spec); err != nil {
		return nil, err
	}
	ns, err := d.createNamespace(spec)
	if err != nil {
		return nil, err
	}
	d.noteNamespace(spec.RunID, ns)
	if err := d.proxiedNetPolRefusal(ns); err != nil {
		return nil, err
	}
	if err := proxiedExtrasShapeRefusal(extras); err != nil {
		return nil, err
	}
	for _, np := range []*networkingv1.NetworkPolicy{extraNetPol(ns, spec), extraLinkNetPol(ns, spec)} {
		if err := d.ensureExtraNetPol(ctx, ns, np); err != nil {
			return nil, err
		}
	}
	routes := make([]proxy.ExtraRoute, 0, len(extras))
	for _, e := range extras {
		svc, err := d.ensureExtraService(ctx, ns, extraService(ns, spec, e), spec.RunID)
		if err != nil {
			return nil, err
		}
		addr, perr := netip.ParseAddr(svc.Spec.ClusterIP)
		if perr != nil {
			return nil, fmt.Errorf("%w: %s", errExtraServiceAddress, svc.Spec.ClusterIP)
		}
		for _, p := range e.c.Ports {
			if !proxy.RelayAddrOK(netip.AddrPortFrom(addr, uint16(p))) {
				return nil, fmt.Errorf("%w: %s; a proxied extra container needs a Service address that is not loopback, unspecified, multicast or link-local", errExtraServiceAddress, svc.Spec.ClusterIP)
			}
		}
		routes = append(routes, proxy.ExtraRoute{Name: e.c.Name, Addr: addr.String(), Ports: slices.Clone(e.c.Ports)})
	}
	return routes, nil
}

// ensureExtraNetPol creates np, or accepts the policy of its name when that one has the same labels and spec: a
// second reserve for the run reads what the first made. Anything else is refused. The read is a list by name, not a
// get: the runs-namespace Role grants networkpolicies list and no get.
func (d *Driver) ensureExtraNetPol(ctx context.Context, ns string, np *networkingv1.NetworkPolicy) error {
	nps := d.clientset.NetworkingV1().NetworkPolicies(ns)
	_, err := nps.Create(ctx, np, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("k8s: create the NetworkPolicy %s: %w", np.Name, err)
	}
	list, err := nps.List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + np.Name})
	if err != nil {
		return fmt.Errorf("k8s: read the NetworkPolicy %s: %w", np.Name, err)
	}
	for i := range list.Items {
		got := &list.Items[i]
		if got.Name != np.Name {
			continue
		}
		if !apiequality.Semantic.DeepEqual(got.Labels, np.Labels) || !apiequality.Semantic.DeepEqual(got.Spec, np.Spec) {
			return fmt.Errorf("%w: %s", errExtraNetworkPolicyNotOurs, np.Name)
		}
		return nil
	}
	return fmt.Errorf("k8s: read the NetworkPolicy %s: not found after the create reported it exists", np.Name)
}

// extraService is the ClusterIP Service, with no selector, of one proxied extra: a port named p<port> for each
// declared port, to the same number.
func extraService(ns string, spec runner.SandboxSpec, e indexedExtra) *corev1.Service {
	ports := make([]corev1.ServicePort, 0, len(e.c.Ports))
	for _, p := range e.c.Ports {
		ports = append(ports, corev1.ServicePort{Name: "p" + strconv.Itoa(p), Protocol: corev1.ProtocolTCP, Port: int32(p), TargetPort: intstr.FromInt32(int32(p))})
	}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: extraSvcName(spec.RunID, e.index), Namespace: ns, Labels: wardynLabels(spec.RunID, componentExtra, spec.Labels)},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Ports: ports},
	}
}

// extraServiceOurs reports whether got, found under svc's name, is that Service: ClusterIP with an address, no
// selector, no external IPs, labelled as Wardyn's extra object of the run, with the ports svc has.
func extraServiceOurs(got, svc *corev1.Service, runID uuid.UUID) bool {
	return got.Spec.Type == corev1.ServiceTypeClusterIP && len(got.Spec.Selector) == 0 && len(got.Spec.ExternalIPs) == 0 &&
		got.Spec.ClusterIP != "" && got.Spec.ClusterIP != corev1.ClusterIPNone &&
		extraServiceLabelled(got, runID) &&
		apiequality.Semantic.DeepEqual(got.Spec.Ports, svc.Spec.Ports)
}

// extraServiceLabelled reports whether got is labelled as Wardyn's extra object of the run.
func extraServiceLabelled(got *corev1.Service, runID uuid.UUID) bool {
	return got.Labels[labelManaged] == "true" && got.Labels[labelRun] == runID.String() && got.Labels[labelComponent] == componentExtra
}

// ensureExtraService creates svc, or reuses the Service of its name when that one is ours (a second reserve keeps
// the route's address), with its slice emptied: it may still name an old pod. It is ensureMCPService's steps for
// an extra's Service, whose labels carry no ordinal.
func (d *Driver) ensureExtraService(ctx context.Context, ns string, svc *corev1.Service, runID uuid.UUID) (*corev1.Service, error) {
	services := d.clientset.CoreV1().Services(ns)
	created, err := services.Create(ctx, svc, metav1.CreateOptions{})
	if err == nil {
		if created.Spec.ClusterIP == "" || created.Spec.ClusterIP == corev1.ClusterIPNone {
			return nil, fmt.Errorf("k8s: the Service %s has no ClusterIP", svc.Name)
		}
		return created, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("k8s: create the Service %s: %w", svc.Name, err)
	}
	got, err := services.Get(ctx, svc.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: read the Service %s: %w", svc.Name, err)
	}
	if !extraServiceOurs(got, svc, runID) {
		return nil, fmt.Errorf("%w: %s", errExtraServiceNotOurs, svc.Name)
	}
	if err := d.emptyMCPSlices(ctx, ns, got.Name); err != nil {
		return nil, err
	}
	return got, nil
}

// runHasExtras reports whether the run has proxied extra objects: its policies, which Reserve makes before any
// Service and teardown deletes last. A failed list reads as true: every extra step of teardown tolerates objects
// that are not there.
func (d *Driver) runHasExtras(ctx context.Context, ns string, runID uuid.UUID) bool {
	list, err := d.clientset.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labelRun + "=" + runID.String() + "," + labelComponent + "=" + componentExtra,
	})
	if err != nil {
		slog.Warn("wardynd: k8s substrate: could not tell whether the run has proxied extra containers; teardown removes them as if it had", slog.String("run_id", runID.String()), slog.Any("err", err))
		return true
	}
	return len(list.Items) > 0
}

// deleteExtraServices deletes the run's extra Services, for every index. Each is read first and deleted by its UID
// only when it is labelled as this run's: a Service Reserve refused, or one put in the run's place, stays. Their
// slices go with the run's.
func (d *Driver) deleteExtraServices(ctx context.Context, ns string, runID uuid.UUID) error {
	services := d.clientset.CoreV1().Services(ns)
	for i := range extraServiceMax {
		name := extraSvcName(runID, i)
		got, err := services.Get(ctx, name, metav1.GetOptions{})
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read the extra container's Service %s: %w", name, err)
		}
		if !extraServiceLabelled(got, runID) {
			slog.Warn("wardynd: k8s substrate: teardown left a Service that is not this run's under an extra container's name",
				slog.String("namespace", ns), slog.String("service", name))
			continue
		}
		err = services.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &got.UID}})
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("delete the extra container's Service %s: %w", name, err)
		}
	}
	return nil
}
