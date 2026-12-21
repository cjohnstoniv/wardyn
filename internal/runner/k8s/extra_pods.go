// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// A run's proxied extra containers (runner.ExtraContainer.Proxied) each run in a pod of their own, made here after the
// run's proxy is Ready and before the agent pod, and pointed at once the agent runs: the extra's Service (extra_netpol.go)
// is the route the run's proxy holds, and its EndpointSlice names the pod. The pod has the agent pod's fences and
// security context, the proxy's variables, its own size, and no volume: no work folder, no drive, no Secret.

var errExtraRouteMismatch = errors.New("k8s: a proxied extra container's Service is not the route the run's proxy holds")

// extraPod is one proxied extra container's pod as created: its name, uid, its container's name, the images of its
// containers and init containers the create answered (a held pod's release checks them) and the Service it is reached
// through.
type extraPod struct {
	name, uid, container string
	images, initImages   []string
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
		Resources:       resourceRequirements(extraSizes(spec)[i]),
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

// proxiedExtrasPreflight refuses, before anything exists, what ReserveExtraRoutes refuses.
func (d *Driver) proxiedExtrasPreflight(spec runner.SandboxSpec) error {
	extras := proxiedExtras(spec)
	if len(extras) == 0 {
		return nil
	}
	if err := d.proxiedExtrasHostRefusal(spec); err != nil {
		return err
	}
	return proxiedExtrasShapeRefusal(extras)
}

// createExtraPods creates each proxied extra's pod, owned by proxyPod, and returns them with their Services. A held start
// (spec.GateAgent) creates them held, as the agent pod is. A Service that is not the one reserved for the extra, or
// whose address is not the route the run's proxy config holds, is refused: the proxy enforces the config that was stored.
func (d *Driver) createExtraPods(ctx context.Context, ns string, spec runner.SandboxSpec, agent, proxyPod *corev1.Pod) ([]extraPod, error) {
	extras := proxiedExtras(spec)
	if len(spec.ProxyConfig.ExtraRoutes) != len(extras) { // a route no proxied extra is behind is refused as one without a route is
		return nil, fmt.Errorf("%w: the proxy config holds %d routes for %d proxied extra containers", errExtraRouteMismatch, len(spec.ProxyConfig.ExtraRoutes), len(extras))
	}
	if len(extras) == 0 {
		return nil, nil
	}
	// The reserve proved NetworkPolicy and made the two policies, but a recheck since may have found the namespace
	// unenforced (CreateSandbox's own check lets that pass under AllowUnenforcedNetPol), and a policy may be gone: no
	// extra pod is made without its wall.
	if err := d.proxiedNetPolRefusal(ns); err != nil {
		return nil, err
	}
	for _, np := range []*networkingv1.NetworkPolicy{extraNetPol(ns, spec), extraLinkNetPol(ns, spec)} {
		if err := d.ensureExtraNetPol(ctx, ns, np); err != nil {
			return nil, err
		}
	}
	env := d.withRunnerTrustedCA(spec.Env)
	pods, svcs := make([]*corev1.Pod, len(extras)), make([]*corev1.Service, len(extras))
	for i, e := range extras {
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
		pods[i], svcs[i] = d.buildExtraPod(agent, proxyPod, spec, e.index, env), svc
		if spec.GateAgent { // held with the agent: released only when the agent's release is
			holdPod(pods[i])
		}
	}
	if spec.GateAgent { // every held pod's admission is read before any is made, as the agent's is
		for i, e := range extras {
			dry, err := d.clientset.CoreV1().Pods(ns).Create(ctx, pods[i], metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			if err == nil {
				err = gateHeldOf(dry, false, extraSubject(e.c.Name))
			}
			if err != nil {
				return nil, fmt.Errorf("k8s: create the pod of proxied extra container %q held (dry run): %w", e.c.Name, err)
			}
		}
	}
	out := make([]extraPod, 0, len(extras))
	for i, e := range extras {
		created, err := d.createPod(ctx, spec.RunID, componentExtra, pods[i])
		if err != nil {
			return nil, fmt.Errorf("k8s: create the pod of proxied extra container %q: %w", e.c.Name, err)
		}
		if spec.GateAgent {
			if err := gateHeldOf(created, true, extraSubject(e.c.Name)); err != nil {
				return nil, err
			}
		}
		out = append(out, extraPod{name: created.Name, uid: string(created.UID), container: e.c.Name,
			images: containerImages(created.Spec.Containers), initImages: containerImages(created.Spec.InitContainers), svc: svcs[i]})
	}
	return out, nil
}

// extraSubject names an extra's pod in a gate failure.
func extraSubject(container string) string {
	return fmt.Sprintf("the pod of proxied extra container %q", container)
}

// extraRouteHeld reports whether routes hold the extra at addr (its Service's address) with its declared ports.
func extraRouteHeld(routes []proxy.ExtraRoute, c runner.ExtraContainer, addr string) bool {
	ip, err := netip.ParseAddr(addr)
	return err == nil && slices.ContainsFunc(routes, func(r proxy.ExtraRoute) bool {
		return r.Name == c.Name && r.Addr == ip.String() && slices.Equal(r.Ports, c.Ports)
	})
}

// startExtraPods waits for each extra's container to run and its pod to read Ready, then points the extra's Service at
// its pod: the slice that makes the route reach it is written only for a pod that is up. A pod that fails, or the clock's
// bound, ends it with an error naming the extra.
func (d *Driver) startExtraPods(ctx context.Context, clock *startClock, ns string, pods []extraPod, onWaiting func(string)) error {
	for _, p := range pods {
		if err := d.waitContainerRunning(ctx, clock, ns, p.name, p.container, onWaiting); err != nil {
			return fmt.Errorf("k8s: proxied extra container %q never started: %w", p.container, err)
		}
		pod, err := d.waitExtraPodReady(ctx, clock, ns, p)
		if err != nil {
			return fmt.Errorf("k8s: proxied extra container %q is not Ready: %w", p.container, err)
		}
		ip := podIPOfFamily(pod, addressFamily(p.svc.Spec.ClusterIP)) // a dual-stack pod's address of the Service's family
		if ip == "" {
			return fmt.Errorf("k8s: proxied extra container %q is running with no pod address", p.container)
		}
		if err := d.writeMCPEndpoints(ctx, ns, p.svc, ip); err != nil {
			return err
		}
	}
	return nil
}

// waitExtraPodReady waits on clock until the pod of extra p has its Ready condition True, and returns that read. A pod
// that is not the one this run created, is being deleted or has ended fails the wait.
func (d *Driver) waitExtraPodReady(ctx context.Context, clock *startClock, ns string, p extraPod) (*corev1.Pod, error) {
	var ready *corev1.Pod
	var lastGetErr error
	b := d.podBell(ns, p.name)
	defer b.stop()
	err := clock.poll(ctx, b, func(pollCtx context.Context) (bool, bool, error) {
		pod, gerr := d.readPod(pollCtx, ns, p.name)
		if tolerateGetError(gerr, &lastGetErr) {
			return false, false, nil
		}
		if gerr != nil {
			return false, false, gerr
		}
		switch {
		case string(pod.UID) != p.uid:
			return false, false, errors.New("it is not the pod this run created (metadata.uid)")
		case pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded:
			return false, false, errors.New("its pod ended or is being deleted")
		}
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				ready = pod
				return true, false, nil
			}
		}
		return false, clock.observe(pod), nil
	})
	if err != nil {
		return nil, withLastGetError(err, lastGetErr)
	}
	return ready, nil
}

// extraGateReleasable reports the first field that shows a held extra pod is not the pod this process created and still
// holds, or "" when its release may go on. The checks are those of gateReleasable for the agent pod: the entry's UID, not
// being deleted, held by exactly the readback gate, hold not lost, Pending, the run's extra labels, the images the
// create recorded (init containers and containers) and the hold's time bound.
func (d *Driver) extraGateReleasable(pod *corev1.Pod, x extraPod, runID uuid.UUID, now time.Time) string {
	bound := pod.CreationTimestamp.Add(d.cfg.StartTimeout + d.cfg.CapacityWait + gateHoldSlack)
	switch {
	case string(pod.UID) != x.uid:
		return "metadata.uid"
	case pod.DeletionTimestamp != nil:
		return "metadata.deletionTimestamp"
	case len(pod.Spec.SchedulingGates) != 1 || pod.Spec.SchedulingGates[0].Name != readbackGate:
		return "spec.schedulingGates"
	}
	if field := gateHoldLost(pod); field != "" {
		return field
	}
	switch {
	case pod.Status.Phase != corev1.PodPending:
		return "status.phase"
	case !hasRunLabels(pod.Labels, runID, componentExtra):
		return "metadata.labels"
	case !slices.Equal(containerImages(pod.Spec.InitContainers), x.initImages):
		return "spec.initContainers"
	case !slices.Equal(containerImages(pod.Spec.Containers), x.images):
		return "spec.containers"
	case now.After(bound):
		return "the hold's time bound"
	}
	return ""
}

// releaseExtraPods removes the readback gate of each of the held run's extra pods, in order, before the agent's own
// release. One that is not as it was created, or whose patch is refused or unanswered, fails the release: the agent
// stays held, and the run's teardown removes every pod. sent is true once an extra's patch applied or went unanswered:
// from then on no error says the release did not apply (afterExtraSent).
func (d *Driver) releaseExtraPods(ctx context.Context, runID uuid.UUID, e *heldPod, gen int) (sent bool, err error) {
	for _, x := range e.extraPods {
		for attempt := 1; ; attempt++ {
			retry, patched, err := d.releaseExtraPod(ctx, runID, e, x, gen, attempt)
			sent = sent || patched
			if err != nil {
				return sent, afterExtraSent(sent, err)
			}
			if !retry {
				break
			}
		}
	}
	return sent, nil
}

// afterExtraSent is err once an extra's patch has applied or gone unanswered: the extra may be running, so a release
// failure no longer reads as one that provably did not apply.
func afterExtraSent(sent bool, err error) error {
	if !sent || !errors.Is(err, runner.ErrGateNotReleased) {
		return err
	}
	return fmt.Errorf("k8s: release gate: an extra pod's gate was removed, so the run may have started: %v", err)
}

// releaseExtraPod reads extra pod x, checks it (extraGateReleasable) and sends one release patch, under the entry's
// mutex from the check of ending until the patch answers. retry is a definite refusal of the patch with attempts left;
// patched is true when the patch applied or its answer is unknown.
func (d *Driver) releaseExtraPod(ctx context.Context, runID uuid.UUID, e *heldPod, x extraPod, gen, attempt int) (retry, patched bool, err error) {
	pod, err := d.readPod(ctx, e.ns, x.name)
	if err != nil {
		return false, false, notReleased("read the held extra pod %s: %w", x.name, err)
	}
	if field := d.extraGateReleasable(pod, x, runID, e.clock.now()); field != "" {
		if lost := gateHoldLost(pod); lost != "" && string(pod.UID) == x.uid {
			return false, false, holdLost(lost)
		}
		return false, false, notReleased("the held extra pod %s is not as it was created (%s)", x.name, field)
	}
	patch, err := releasePatch(x.uid, pod.ResourceVersion, gen)
	if err != nil {
		return false, false, notReleased("build the patch: %w", err)
	}
	e.mu.Lock()
	if e.ending { // a teardown began since the read: nothing of this extra was sent
		e.mu.Unlock()
		return false, false, notReleased("a teardown of the held run has begun")
	}
	_, perr := d.clientset.CoreV1().Pods(e.ns).Patch(ctx, x.name, k8stypes.JSONPatchType, patch, metav1.PatchOptions{})
	e.mu.Unlock()
	switch {
	case perr == nil:
		return false, true, nil
	case apierrors.IsInvalid(perr) || apierrors.IsConflict(perr):
		if attempt < ungateAttempts {
			return true, false, nil
		}
		return false, false, notReleased("the extra pod %s changed under every patch: %w", x.name, perr)
	case ungateRefused(perr):
		if apierrors.IsForbidden(perr) {
			d.invalidateGatedStart(fmt.Sprintf("the API server refused to patch pods in %q (a missing pods: patch grant or an admission policy)", e.ns))
		}
		return false, false, notReleased("the API server refused the release of the extra pod %s: %w", x.name, perr)
	}
	return false, true, fmt.Errorf("k8s: release gate: the release of the extra pod %s did not complete, so it may have applied: %w", x.name, perr)
}

// releasePatch is the JSON patch that releases a held pod: it tests the pod's uid, resourceVersion, gate and annotation,
// marks the pod released at policy generation gen and removes the gate.
func releasePatch(uid, resourceVersion string, gen int) ([]byte, error) {
	return json.Marshal([]jsonPatchOp{
		{Op: "test", Path: "/metadata/uid", Value: uid},
		{Op: "test", Path: "/metadata/resourceVersion", Value: resourceVersion},
		{Op: "test", Path: "/spec/schedulingGates", Value: []corev1.PodSchedulingGate{{Name: readbackGate}}},
		{Op: "test", Path: "/metadata/annotations/wardyn.dev~1readback-gate", Value: gateHeld},
		{Op: "replace", Path: "/metadata/annotations/wardyn.dev~1readback-gate", Value: gateReleasedPrefix + strconv.Itoa(gen)},
		{Op: "remove", Path: "/spec/schedulingGates"},
	})
}
