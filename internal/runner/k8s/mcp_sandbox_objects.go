// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"fmt"
	"maps"
	"path"
	"reflect"
	"strconv"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// The objects of an MCP server's sandbox: names, labels, NetworkPolicies, Services, EndpointSlices and the two
// pods (mcp_sandbox.go makes and ends them).
const (
	mcpNamePrefix       = runner.MCPSandboxNamePrefix // every MCP pod name starts with it; Exec, Attach and ExecStream refuse it
	mcpContainerName    = "mcp"                       // the MCP pod's one container: Start waits on its readiness
	mcpHostPort         = 8765                        // wardyn-mcp-host's listener
	mcpProxyHostname    = "wardyn-mcp-proxy"
	mcpHostImagePath    = "/usr/local/bin/wardyn-mcp-host" // where the proxy image carries the binary
	mcpSecretPresentKey = "wardyn-mcp-present"             // the one key of the MCP Secret the MCP pod mounts
	mcpCleanupBound     = 30 * time.Second                 // a failed Create's or Start's cleanup, past the caller's deadline

	mcpHostVolume     = "wardyn-mcp-host"
	mcpPresentVolume  = "wardyn-mcp-present"
	mcpPresentDir     = "/var/run/wardyn-mcp-present"
	mcpInstallInit    = "install-mcp-host"
	mcpHostSizeLimit  = 64 << 20 // a static Go binary
	mcpRelayPortName  = "relay"
	mcpHostPortName   = "mcp"
	mcpServicePrefix  = "wardyn-proxy-svc-" // the prefix the chart's admission policies hold wardynd's Service writes to
	mcpProxyNoProxyIs = "wardyn-mcp-proxy,localhost,127.0.0.1,::1"
)

func mcpSuffix(runID uuid.UUID, ordinal int) string {
	return runID.String() + "-" + strconv.Itoa(ordinal)
}

func mcpPodName(id runner.MCPSandboxID) string {
	return mcpNamePrefix + mcpSuffix(id.RunID, id.Ordinal)
}
func mcpProxyPodName(id runner.MCPSandboxID) string {
	return mcpNamePrefix + "proxy-" + mcpSuffix(id.RunID, id.Ordinal)
}

// The Secret, the two policies and the two Services are named by the server's rank, which is bounded, so the
// run's teardown can name every Service and slice (mcpSliceNames, deleteMCPServices); the pods are named by
// its ordinal.
func mcpSecretName(id runner.MCPSandboxID) string {
	return mcpNamePrefix + "cfg-" + mcpSuffix(id.RunID, id.Rank)
}
func mcpNetPolName(id runner.MCPSandboxID) string {
	return mcpNamePrefix + "netpol-" + mcpSuffix(id.RunID, id.Rank)
}
func mcpProxyNetPolName(id runner.MCPSandboxID) string {
	return mcpNamePrefix + "proxy-netpol-" + mcpSuffix(id.RunID, id.Rank)
}
func mcpRelayPolicyName(runID uuid.UUID) string {
	return mcpNamePrefix + "relay-netpol-" + runID.String()
}
func mcpDenyPolicyName(runID uuid.UUID) string {
	return mcpNamePrefix + "deny-netpol-" + runID.String()
}

// mcpProxySvcName and mcpHostSvcName name the two Services, and their EndpointSlices, of the server at rank.
func mcpProxySvcName(runID uuid.UUID, rank int) string {
	return mcpServicePrefix + runID.String() + "-mp" + strconv.Itoa(rank)
}
func mcpHostSvcName(runID uuid.UUID, rank int) string {
	return mcpServicePrefix + runID.String() + "-mh" + strconv.Itoa(rank)
}

// mcpSliceNames are the EndpointSlice names of the run's MCP ranks 0 to runner.MCPSandboxMax-1, of the proxy
// Services alone when proxyOnly is set.
func mcpSliceNames(runID uuid.UUID, proxyOnly bool) []string {
	var out []string
	for n := range runner.MCPSandboxMax {
		out = append(out, mcpProxySvcName(runID, n))
		if !proxyOnly {
			out = append(out, mcpHostSvcName(runID, n))
		}
	}
	return out
}

// mcpLabels is the labels of one ordinal's object of component: the run's, then the ordinal.
func mcpLabels(runID uuid.UUID, ordinal int, component string, extra map[string]string) map[string]string {
	l := wardynLabels(runID, component, extra)
	l[labelMCPOrdinal] = strconv.Itoa(ordinal)
	return l
}

// mcpSelector selects one ordinal's pods of component.
func mcpSelector(runID uuid.UUID, ordinal int, component string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: mcpLabels(runID, ordinal, component, nil)}
}

// mcpPodsSelector is the label selector of the run's MCP pods and MCP proxy pods, of one ordinal when ordinal >= 0.
func mcpPodsSelector(runID uuid.UUID, ordinal int) string {
	sel := labelRun + "=" + runID.String() + "," + labelComponent + " in (" + componentMCP + "," + componentMCPProxy + ")"
	if ordinal >= 0 {
		sel += "," + labelMCPOrdinal + "=" + strconv.Itoa(ordinal)
	}
	return sel
}

func tcpPort(p int32) networkingv1.NetworkPolicyPort {
	return networkingv1.NetworkPolicyPort{Protocol: protoPtr(corev1.ProtocolTCP), Port: intOrStrPtr(intstr.FromInt32(p))}
}

// mcpDenyPolicy selects every MCP pod and MCP proxy pod of the run and allows nothing. NetworkPolicies add
// up, so a pod also selected by its ordinal's two policies gets exactly what they allow, and a pod whose
// ordinal policies are gone, or not made yet, gets no traffic at all. Only the run's teardown deletes it.
func mcpDenyPolicy(ns string, runID uuid.UUID, labels map[string]string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mcpDenyPolicyName(runID), Namespace: ns, Labels: wardynLabels(runID, componentMCPDeny, labels)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{labelRun: runID.String()},
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key: labelComponent, Operator: metav1.LabelSelectorOpIn, Values: []string{componentMCP, componentMCPProxy},
				}},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		},
	}
}

// mcpRelayPolicy lets the run's agent proxy reach the run's MCP proxies on the relay port, and nothing more.
func mcpRelayPolicy(ns string, runID uuid.UUID, relayPort int32, labels map[string]string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mcpRelayPolicyName(runID), Namespace: ns, Labels: wardynLabels(runID, componentMCPRelay, labels)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: wardynLabels(runID, componentProxy, nil)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				Ports: []networkingv1.NetworkPolicyPort{tcpPort(relayPort)},
				To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: wardynLabels(runID, componentMCPProxy, nil)}}},
			}},
		},
	}
}

// mcpPodPolicy holds the MCP pod of one ordinal to its own proxy: in from it on wardyn-mcp-host's port, out to
// it on the proxy's and DNS ports only.
func mcpPodPolicy(ns string, id runner.MCPSandboxID, labels map[string]string) *networkingv1.NetworkPolicy {
	proxyPeer := []networkingv1.NetworkPolicyPeer{{PodSelector: mcpSelector(id.RunID, id.Ordinal, componentMCPProxy)}}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mcpNetPolName(id), Namespace: ns, Labels: mcpLabels(id.RunID, id.Ordinal, componentMCP, labels)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: *mcpSelector(id.RunID, id.Ordinal, componentMCP),
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{Ports: []networkingv1.NetworkPolicyPort{tcpPort(mcpHostPort)}, From: proxyPeer}},
			Egress:      []networkingv1.NetworkPolicyEgressRule{{Ports: agentToProxyPorts(), To: proxyPeer}},
		},
	}
}

// mcpProxyPolicy is the MCP proxy of one ordinal: in from its MCP pod on the proxy's and DNS ports and from the
// run's agent proxy on the relay port; out by the agent proxy's own plan (proxyEgress) and to its MCP pod on
// wardyn-mcp-host's port.
func mcpProxyPolicy(ns string, id runner.MCPSandboxID, relayPort int32, proxyEgress []networkingv1.NetworkPolicyEgressRule, labels map[string]string) *networkingv1.NetworkPolicy {
	mcpPeer := []networkingv1.NetworkPolicyPeer{{PodSelector: mcpSelector(id.RunID, id.Ordinal, componentMCP)}}
	egress := append(append([]networkingv1.NetworkPolicyEgressRule{}, proxyEgress...),
		networkingv1.NetworkPolicyEgressRule{Ports: []networkingv1.NetworkPolicyPort{tcpPort(mcpHostPort)}, To: mcpPeer})
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mcpProxyNetPolName(id), Namespace: ns, Labels: mcpLabels(id.RunID, id.Ordinal, componentMCPProxy, labels)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: *mcpSelector(id.RunID, id.Ordinal, componentMCPProxy),
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{Ports: agentToProxyPorts(), From: mcpPeer},
				{
					Ports: []networkingv1.NetworkPolicyPort{tcpPort(relayPort)},
					From:  []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: wardynLabels(id.RunID, componentProxy, nil)}}},
				},
			},
			Egress: egress,
		},
	}
}

// mcpProxyServicePorts are the MCP proxy Service's ports: the agent proxy Service's three, plus the relay port.
func mcpProxyServicePorts(relayPort int32) []corev1.ServicePort {
	return append(keepServicePorts(), corev1.ServicePort{
		Name: mcpRelayPortName, Protocol: corev1.ProtocolTCP, Port: relayPort, TargetPort: intstr.FromInt32(relayPort),
	})
}

// mcpHostServicePorts is the host Service's one port, wardyn-mcp-host's.
func mcpHostServicePorts() []corev1.ServicePort {
	return []corev1.ServicePort{{Name: mcpHostPortName, Protocol: corev1.ProtocolTCP, Port: mcpHostPort, TargetPort: intstr.FromInt32(mcpHostPort)}}
}

// mcpService is one of the server's Services, with no selector: Wardyn alone names its endpoint.
func mcpService(ns, name string, id runner.MCPSandboxID, component string, ports []corev1.ServicePort, labels map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: mcpLabels(id.RunID, id.Ordinal, component, labels)},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Ports: ports},
	}
}

// mcpServiceOurs reports whether svc, found under one of the server's Service names, is that Service: a ClusterIP
// Service with an address, no selector and no external IPs, labelled for the run, the component and the ordinal.
func mcpServiceOurs(svc *corev1.Service, id runner.MCPSandboxID, component string) bool {
	return svc.Spec.Type == corev1.ServiceTypeClusterIP && len(svc.Spec.Selector) == 0 && len(svc.Spec.ExternalIPs) == 0 &&
		svc.Spec.ClusterIP != "" && svc.Spec.ClusterIP != corev1.ClusterIPNone &&
		svc.Labels[labelRun] == id.RunID.String() && svc.Labels[labelComponent] == component &&
		svc.Labels[labelMCPOrdinal] == strconv.Itoa(id.Ordinal)
}

// mcpSlicePorts are an EndpointSlice's ports for a Service's.
func mcpSlicePorts(ports []corev1.ServicePort) []discoveryv1.EndpointPort {
	out := make([]discoveryv1.EndpointPort, 0, len(ports))
	for _, p := range ports {
		name, proto, port := p.Name, p.Protocol, p.TargetPort.IntVal
		out = append(out, discoveryv1.EndpointPort{Name: &name, Protocol: &proto, Port: &port})
	}
	return out
}

// writeMCPEndpoints points svc's EndpointSlice at ip, or at nothing when ip is "", creating the slice on its first
// write: Start alone calls it. It is writeKeepEndpoints' algorithm for an MCP Service: a slice already as wanted is
// not written again, an address of the other family is refused, and it uses get, create and update only.
func (d *Driver) writeMCPEndpoints(ctx context.Context, ns string, svc *corev1.Service, ip string) error {
	eps := d.clientset.DiscoveryV1().EndpointSlices(ns)
	existing, err := eps.Get(ctx, svc.Name, metav1.GetOptions{})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: read the MCP EndpointSlice %s: %w", svc.Name, err)
	}
	labels := maps.Clone(svc.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[discoveryv1.LabelServiceName] = svc.Name
	labels[discoveryv1.LabelManagedBy] = "wardyn.dev"
	var endpoints []discoveryv1.Endpoint
	if ip != "" {
		endpoints = []discoveryv1.Endpoint{{Addresses: []string{ip}, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}}}
	}
	ports := mcpSlicePorts(svc.Spec.Ports)
	if isNotFound(err) {
		family := addressFamily(svc.Spec.ClusterIP)
		if ip != "" && addressFamily(ip) != family {
			return fmt.Errorf("k8s: the MCP pod's address %s is not of the %s family of the Service %s", ip, family, svc.Name)
		}
		slice := &discoveryv1.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Name: svc.Name, Namespace: ns, Labels: labels, OwnerReferences: ownedByService(svc)},
			AddressType: family,
			Ports:       ports,
			Endpoints:   endpoints,
		}
		if _, err := eps.Create(ctx, slice, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("k8s: create the MCP EndpointSlice %s: %w", svc.Name, err)
		}
		return nil
	}
	if ip != "" && addressFamily(ip) != existing.AddressType {
		return fmt.Errorf("k8s: the MCP pod's address %s is not of the %s family of the EndpointSlice %s", ip, existing.AddressType, svc.Name)
	}
	if reflect.DeepEqual(existing.Labels, labels) && reflect.DeepEqual(existing.Ports, ports) && reflect.DeepEqual(existing.Endpoints, endpoints) {
		return nil
	}
	existing.Labels, existing.Ports, existing.Endpoints = labels, ports, endpoints
	if _, err := eps.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("k8s: update the MCP EndpointSlice %s: %w", svc.Name, err)
	}
	return nil
}

// emptyMCPSlices takes every endpoint out of the named EndpointSlices. A missing slice is already empty, and
// none is ever created here, so no Service or port list is needed. It uses get and update only.
func (d *Driver) emptyMCPSlices(ctx context.Context, ns string, names ...string) error {
	eps := d.clientset.DiscoveryV1().EndpointSlices(ns)
	for _, name := range names {
		s, err := eps.Get(ctx, name, metav1.GetOptions{})
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("k8s: read the MCP EndpointSlice %s: %w", name, err)
		}
		if len(s.Endpoints) == 0 {
			continue
		}
		s.Endpoints = nil
		if _, err := eps.Update(ctx, s, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("k8s: empty the MCP EndpointSlice %s: %w", name, err)
		}
	}
	return nil
}

// mcpContainerEnv is the MCP container's plain environment: the server's own variables, Wardyn's platform
// variables, and last, so they win, the proxy variables that point it at its own proxy.
func mcpContainerEnv(spec runner.MCPSandboxSpec) map[string]string {
	env := maps.Clone(spec.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, spec.PlatformEnv)
	proxyURL := "http://" + mcpProxyHostname + ":" + strconv.Itoa(runner.ProxyListenPort)
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		env[k] = proxyURL
	}
	env["NO_PROXY"], env["no_proxy"] = mcpProxyNoProxyIs, mcpProxyNoProxyIs
	return env
}

// addMCPContainerVolumes adds vols to pod and mounts to its mcp container.
func addMCPContainerVolumes(pod *corev1.Pod, vols []corev1.Volume, mounts []corev1.VolumeMount) {
	pod.Spec.Volumes = append(pod.Spec.Volumes, vols...)
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == mcpContainerName {
			pod.Spec.Containers[i].VolumeMounts = append(pod.Spec.Containers[i].VolumeMounts, mounts...)
		}
	}
}

// buildMCPProxyPod is the server's proxy pod, not yet created: the run's proxy pod's shape under the server's own
// name, component, ordinal and Secret.
func (d *Driver) buildMCPProxyPod(ns string, spec runner.MCPSandboxSpec, controlPlaneURL string, cpPin *corev1.HostAlias) (*corev1.Pod, error) {
	id := spec.ID
	pod, err := d.buildProxyPod(proxyPodInputs{
		RunID: id.RunID, Name: mcpProxyPodName(id), Component: componentMCPProxy, Namespace: ns, SecretName: mcpSecretName(id),
		Deadline: d.podDeadline(spec.Resources.LifetimeCap), ControlPlaneURL: controlPlaneURL,
		Azure: false, Labels: withClassLabel(spec.Labels, id.Class), CPPin: cpPin,
	})
	if err != nil {
		return nil, err
	}
	pod.Labels[labelMCPOrdinal] = strconv.Itoa(id.Ordinal)
	return pod, nil
}

// buildMCPPod is the server's pod, not yet created: the run's image hardened as the agent is, with wardyn-mcp-host
// copied in by an init container from the proxy image, its one resolver and its one proxy its own proxy Service,
// no service-account token and no mount but its own: the host binary, its scratch, its own files from its own
// Secret, and the presence volume that keeps it from starting once that Secret is gone.
func (d *Driver) buildMCPPod(ctx context.Context, ns string, spec runner.MCPSandboxSpec, proxyClusterIP string) (*corev1.Pod, error) {
	id := spec.ID
	hostDir := path.Dir(runner.MCPHostPath)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: mcpPodName(id), Namespace: ns},
		Spec: corev1.PodSpec{
			ActiveDeadlineSeconds:        d.podDeadline(spec.Resources.LifetimeCap),
			RestartPolicy:                corev1.RestartPolicyNever, // only the control plane restarts a server, and it counts each restart
			AutomountServiceAccountToken: boolPtr(false),
			EnableServiceLinks:           boolPtr(false),
			HostAliases:                  []corev1.HostAlias{{IP: proxyClusterIP, Hostnames: []string{mcpProxyHostname}}},
			DNSPolicy:                    corev1.DNSNone,
			DNSConfig:                    &corev1.PodDNSConfig{Nameservers: []string{proxyClusterIP}},
			InitContainers: []corev1.Container{{
				Name:    mcpInstallInit,
				Image:   d.cfg.ProxyImage,
				Command: []string{mcpHostImagePath, "-install-to", hostDir},
				VolumeMounts: []corev1.VolumeMount{
					{Name: mcpHostVolume, MountPath: hostDir},
					// the presence reference: this pod starts only while its Secret exists
					{Name: mcpPresentVolume, MountPath: mcpPresentDir, ReadOnly: true},
				},
				SecurityContext:          restrictedSecurityContext(),
				Resources:                proxyResources(false),
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			}},
			Containers: []corev1.Container{{
				Name:            mcpContainerName,
				Image:           spec.Image,
				Command:         []string{runner.MCPHostPath},
				Env:             append(envVars(mcpContainerEnv(spec)), secretEnvVarsFrom(mcpSecretName(id), spec.SecretEnv)...),
				VolumeMounts:    []corev1.VolumeMount{{Name: mcpHostVolume, MountPath: hostDir, ReadOnly: true}},
				SecurityContext: agentSecurityContext(),
				Resources:       resourceRequirements(spec.Resources),
			}},
			Volumes: []corev1.Volume{
				{Name: mcpHostVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: resource.NewQuantity(mcpHostSizeLimit, resource.BinarySI),
				}}},
				{Name: mcpPresentVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: mcpSecretName(id),
					Items:      []corev1.KeyToPath{{Key: mcpSecretPresentKey, Path: "present"}},
					Optional:   boolPtr(false),
				}}},
			},
		},
	}
	scratchVols, scratchMounts := ephemeralScratchVolumes(spec.Resources.DiskMiB, false)
	addMCPContainerVolumes(pod, scratchVols, scratchMounts)
	fileVols, fileMounts := managedFileVolumesFrom(mcpSecretName(id), spec.ManagedFiles)
	addMCPContainerVolumes(pod, fileVols, fileMounts)
	secretVols, stage, secretMount, wipe := agentSecretVolumesFrom(mcpSecretName(id), spec.ManagedFiles, spec.Image, resourceRequirements(spec.Resources))
	if stage != nil {
		pod.Spec.Volumes = append(pod.Spec.Volumes, secretVols...)
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, *stage)
		main := &pod.Spec.Containers[0]
		main.VolumeMounts = append(main.VolumeMounts, secretMount)
		main.Command = wipeAfterReadCommand(main.Command, wipe)
	}
	applyAgentSecretFSGroup(pod, spec.ManagedFiles)
	runtimeClassName, _, err := d.resolveRuntimeClassName(ctx, id.Class)
	if err != nil {
		return nil, err
	}
	if runtimeClassName != "" {
		pod.Spec.RuntimeClassName = &runtimeClassName
	}
	if d.cfg.ImagePullSecret != "" {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: d.cfg.ImagePullSecret}}
	}
	placement, err := d.placement.withArches(spec.ImageArches)
	if err != nil {
		return nil, err
	}
	placement.apply(pod, id.RunID, componentMCP, withClassLabel(spec.Labels, id.Class))
	pod.Labels[labelMCPOrdinal] = strconv.Itoa(id.Ordinal) // after the placement, so no operator pod label replaces it
	return pod, nil
}
