// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// A run's proxied extra containers (runner.ExtraContainer.Proxied) each run in a pod of their own, made here after the
// run's proxy is Ready and before the agent pod, and pointed at once the agent runs: the extra's Service (extra_netpol.go)
// is the route the run's proxy holds, and its EndpointSlice names the pod. The pod has the agent pod's fences and
// security context, the proxy's variables, its own size, and no volume: no work folder, no drive, no Secret.

var errExtraRouteMismatch = errors.New("k8s: a proxied extra container's Service is not the route the run's proxy holds")

// extraPod is one proxied extra container's pod as created: its name, uid, its container's name and the Service it is
// reached through.
type extraPod struct {
	name, uid, container string
	svc                  *corev1.Service
}

// extraPodFences are the pod-level fields buildExtraPod copies from the agent pod. TestBuildExtraPodCopiesEveryFence
// holds the list to the agent pod: a field the agent pod sets that is neither here nor an agent-only field fails it.
var extraPodFences = []string{"AutomountServiceAccountToken", "EnableServiceLinks", "HostAliases", "DNSPolicy", "DNSConfig",
	"RestartPolicy", "ActiveDeadlineSeconds", "RuntimeClassName", "NodeSelector", "Affinity", "Tolerations",
	"ImagePullSecrets", "HostUsers", "SecurityContext", "PriorityClassName"}

// buildExtraPod is extra i's pod: owned by the run's proxy pod, with every pod-level fence copied from the built agent
// pod (extraPodFences), the agent container's security context, only the proxy's variables, its own size and no volume.
// Its labels and annotations come from the placement as the agent's do, so none of the agent's own marks (recording,
// enforce, keep) is on it. Pure: no API call.
func (d *Driver) buildExtraPod(agent, proxyPod *corev1.Pod, spec runner.SandboxSpec, i int, env map[string]string) *corev1.Pod {
	c := spec.Containers[i]
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: extraPodName(spec.RunID, i), Namespace: agent.Namespace, OwnerReferences: ownedByPod(proxyPod)}}
	d.placement.apply(pod, spec.RunID, componentExtra, withClassLabel(spec.Labels, spec.ConfinementClass))
	keep := map[string]string{}
	for _, k := range extraContainerEnvKeys {
		if v, ok := env[k]; ok {
			keep[k] = v
		}
	}
	ports := make([]corev1.ContainerPort, 0, len(c.Ports))
	for _, p := range c.Ports {
		ports = append(ports, corev1.ContainerPort{ContainerPort: int32(p), Protocol: corev1.ProtocolTCP})
	}
	pod.Spec.Containers = []corev1.Container{{
		Name:            c.Name,
		Image:           c.Image,
		Command:         slices.Clone(c.Command),
		Ports:           ports,
		Env:             envVars(keep),
		SecurityContext: agentSecurityContext(),
		Resources:       resourceRequirements(runner.Resources{CPUMillis: c.CPUMillis, MemoryMiB: c.MemoryMiB, DiskMiB: spec.Resources.DiskMiB}),
	}}
	from, to := reflect.ValueOf(agent.Spec.DeepCopy()).Elem(), reflect.ValueOf(&pod.Spec).Elem()
	for _, name := range extraPodFences {
		if f := to.FieldByName(name); f.IsValid() {
			f.Set(from.FieldByName(name))
		}
	}
	return pod
}

// proxiedExtrasHostRefusal is what a proxied extra needs of this driver, and what ReserveExtraRoutes and CreateSandbox's
// preflight both refuse: a server deployment on the plain pod backend, not kernel-enforced, with the run's Service, and
// no more extras than the API allows.
func (d *Driver) proxiedExtrasHostRefusal(spec runner.SandboxSpec) error {
	switch {
	case d.runnerMode():
		return errProxiedExtrasServerOnly
	case d.cfg.AgentSandbox:
		return fmt.Errorf("%w: the agent-sandbox backend is on", errProxiedExtrasUnsupported)
	case spec.KernelEnforce:
		return fmt.Errorf("%w: the run is kernel-enforced", errProxiedExtrasUnsupported)
	case !d.makesRunService():
		return fmt.Errorf("%w: this server makes no Service for a run", errProxiedExtrasUnsupported)
	}
	return nil
}

// proxiedExtrasPreflight refuses, before anything exists, what ReserveExtraRoutes refuses and a proxied extra that
// declares no port.
func (d *Driver) proxiedExtrasPreflight(spec runner.SandboxSpec) error {
	extras := proxiedExtras(spec)
	if len(extras) == 0 {
		return nil
	}
	if err := d.proxiedExtrasHostRefusal(spec); err != nil {
		return err
	}
	if len(extras) > extraServiceMax {
		return fmt.Errorf("%w: %d, at most %d", errProxiedExtrasTooMany, len(extras), extraServiceMax)
	}
	for _, e := range extras {
		if len(e.c.Ports) == 0 {
			return fmt.Errorf("%w: %q declares no port", errProxiedExtrasUnsupported, e.c.Name)
		}
	}
	return nil
}

// createExtraPods creates each proxied extra's pod, owned by proxyPod, and returns them with their Services. A Service
// that is not the one reserved for the extra, or whose address is not the route the run's proxy config holds, is
// refused: the proxy enforces the config that was stored.
func (d *Driver) createExtraPods(ctx context.Context, ns string, spec runner.SandboxSpec, agent, proxyPod *corev1.Pod) ([]extraPod, error) {
	extras := proxiedExtras(spec)
	if len(extras) == 0 {
		return nil, nil
	}
	if spec.GateAgent { // a held start does not hold these pods yet
		return nil, fmt.Errorf("%w: a held start does not host them yet", errProxiedExtrasUnsupported)
	}
	env := d.withRunnerTrustedCA(spec.Env)
	out := make([]extraPod, 0, len(extras))
	for _, e := range extras {
		svc, err := d.clientset.CoreV1().Services(ns).Get(ctx, extraSvcName(spec.RunID, e.index), metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("k8s: read the Service of proxied extra container %q: %w", e.c.Name, err)
		}
		if !extraServiceOurs(svc, extraService(ns, spec, e), spec.RunID) {
			return nil, fmt.Errorf("%w: %s", errExtraServiceNotOurs, svc.Name)
		}
		if !extraRouteHeld(spec.ProxyConfig.ExtraRoutes, e.c, svc.Spec.ClusterIP) {
			return nil, fmt.Errorf("%w: %q", errExtraRouteMismatch, e.c.Name)
		}
		created, err := d.createPod(ctx, spec.RunID, componentExtra, d.buildExtraPod(agent, proxyPod, spec, e.index, env))
		if err != nil {
			return nil, fmt.Errorf("k8s: create the pod of proxied extra container %q: %w", e.c.Name, err)
		}
		out = append(out, extraPod{name: created.Name, uid: string(created.UID), container: e.c.Name, svc: svc})
	}
	return out, nil
}

// extraRouteHeld reports whether routes hold the extra at addr (its Service's address) with its declared ports.
func extraRouteHeld(routes []proxy.ExtraRoute, c runner.ExtraContainer, addr string) bool {
	ip, err := netip.ParseAddr(addr)
	return err == nil && slices.ContainsFunc(routes, func(r proxy.ExtraRoute) bool {
		return r.Name == c.Name && r.Addr == ip.String() && slices.Equal(r.Ports, c.Ports)
	})
}

// startExtraPods waits for each extra's container to run, then points the extra's Service at its pod: the slice that
// makes the route reach it is written only for a pod that is up. A pod that fails, or the clock's bound, ends it with an
// error naming the extra.
func (d *Driver) startExtraPods(ctx context.Context, clock *startClock, ns string, pods []extraPod, onWaiting func(string)) error {
	for _, p := range pods {
		if err := d.waitContainerRunning(ctx, clock, ns, p.name, p.container, onWaiting); err != nil {
			return fmt.Errorf("k8s: proxied extra container %q never started: %w", p.container, err)
		}
		pod, err := d.readPod(ctx, ns, p.name)
		if err != nil {
			return fmt.Errorf("k8s: read the pod of proxied extra container %q: %w", p.container, err)
		}
		if pod.Status.PodIP == "" {
			return fmt.Errorf("k8s: proxied extra container %q is running with no pod address", p.container)
		}
		if err := d.writeMCPEndpoints(ctx, ns, p.svc, pod.Status.PodIP); err != nil {
			return err
		}
	}
	return nil
}
