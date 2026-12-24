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
	"time"

	"github.com/google/uuid"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/enforcegate"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// kernel.enforce: on (WARDYN_K8S_KERNEL_ENFORCE). Each such run's agent pod gets its own Tetragon
// TracingPolicyNamespaced, selected to that pod alone by podSelector and owned by it, so the garbage collector
// removes it with the pod. Tetragon does the enforcing in the kernel; Wardyn writes the policy, checks in the pod that
// it took effect before anything of the run's starts, and stops the run if it stops taking effect. Every check runs
// Wardyn's own verifier (internal/enforcegate), shipped in the wardyn-proxy image, never the run's image or its
// shell, and reports by exit code.
//
// The check executes a sentinel file the policy denies without posting an event (Override plus NoPost): an exec that
// fails with EPERM proves Tetragon loaded the policy, matched this container and overrode the hook on this kernel
// (fmod_ret on a security_ hook, 5.7 and later, with a non-zero error). A kernel or Tetragon that cannot do that never
// denies it, and the run is refused.

// tracingPoliciesNamespacedGVR is Tetragon's namespaced policy (cilium.io/v1alpha1, Tetragon v1.8.0).
var tracingPoliciesNamespacedGVR = schema.GroupVersionResource{Group: "cilium.io", Version: "v1alpha1", Resource: "tracingpoliciesnamespaced"}

const (
	// labelKernelEnforce marks an agent pod created under kernel.enforce, so Exec gates the agent's command and Wait
	// watches the policy without any in-memory state.
	labelKernelEnforce = "wardyn.kernel-enforce"
	// enforceVolumeName projects the sentinel from the run's Secret; enforceCheckName is the pod's first init container,
	// which installs the verifier into enforceBinVolume for the agent's container.
	enforceVolumeName  = "wardyn-enforce"
	enforceCheckName   = "wardyn-enforce-check"
	enforceSentinelDir = "/run/wardyn-enforce"
	enforceBinVolume   = "wardyn-enforce-bin"
	enforceBinDir      = "/run/wardyn-enforce-bin"
	// enforceVerifier is the verifier's path in the wardyn-proxy image (deploy/compose/Dockerfile.proxy).
	enforceVerifier = "/usr/local/bin/" + enforcegate.BinaryName
)

// enforceSentinel is the sentinel's content: a script that runs wherever the policy is not enforcing and a shell
// exists, and fails to start (ENOENT) where none does; neither is EPERM.
const enforceSentinel = "#!/bin/sh\nexit 0\n"

// enforceSentinelPath is the sentinel where the pod's containers see it.
const enforceSentinelPath = enforceSentinelDir + "/" + groundtruth.EnforceSentinelName

var (
	errKernelEnforceSession = errors.New("kernel.enforce: a session runs only in the agent's container while it runs, where the policy is watched")
	errKernelEnforceNoProxy = errors.New("k8s: kernel.enforce: on is refused: its verifier ships in the wardyn-proxy image, and none is set")
	errKernelEnforceOff     = errors.New("k8s: kernel.enforce: on is refused: this deployment has WARDYN_K8S_KERNEL_ENFORCE off")
	errKernelEnforceRunner  = errors.New("k8s: refusing to boot: WARDYN_K8S_KERNEL_ENFORCE runs only on the server's own cluster, not under wardyn-runnerd")
)

// kernelEnforceAccess are the verbs the runs Role grants under k8s.kernelEnforce.enabled.
var kernelEnforceAccess = []authzv1.ResourceAttributes{
	{Group: tracingPoliciesNamespacedGVR.Group, Resource: tracingPoliciesNamespacedGVR.Resource, Verb: "create"},
	{Group: tracingPoliciesNamespacedGVR.Group, Resource: tracingPoliciesNamespacedGVR.Resource, Verb: "get"},
}

// kernelEnforceRefusal is why spec's kernel.enforce: on cannot be honoured here, or nil (also when it is off). It
// reads only the spec and the driver's config, so it runs before anything of the run exists. Only a plain CC1 run
// whose image runs on the qualified architecture qualifies:
// a gVisor, Kata or VM guest never reaches the host kernel's hooks, an interactive run's agent runs in the main
// container, extra containers start with the pod, run inputs are staged by an exec the enforced pod refuses, and an agent-sandbox pod is made by a controller.
func (d *Driver) kernelEnforceRefusal(spec runner.SandboxSpec) error {
	if !spec.KernelEnforce {
		return nil
	}
	why := ""
	switch {
	case !d.cfg.KernelEnforce:
		return errKernelEnforceOff
	case d.cfg.ProxyImage == "":
		return errKernelEnforceNoProxy
	case spec.MachineKind.Normalize() != "" || spec.ConfinementClass != types.CC1:
		why = "it applies to CC1 only"
	case spec.Interactive:
		why = "it does not cover an interactive run"
	case len(spec.Containers) > 0 || spec.GateAgent:
		why = "it does not cover extra containers"
	case d.cfg.AgentSandbox:
		why = "it does not cover WARDYN_K8S_AGENT_SANDBOX"
	case spec.ProxyConfig.RunInputs || spec.InputBytes > 0:
		why = "it does not cover run inputs"
	case len(spec.ImageArches) > 0 && !slices.Contains(spec.ImageArches, enforcegate.QualifiedArch):
		why = "the image does not run on " + enforcegate.QualifiedArch + ", the one architecture it is qualified on"
	default:
		return nil
	}
	return fmt.Errorf("k8s: kernel.enforce: on is refused: %s", why)
}

// addEnforceSentinel puts the sentinel in the run's Secret data, making the map when it is nil, and returns it.
func addEnforceSentinel(data map[string][]byte, spec runner.SandboxSpec) map[string][]byte {
	if spec.KernelEnforce {
		if data == nil {
			data = map[string][]byte{}
		}
		data[groundtruth.EnforceSentinelName] = []byte(enforceSentinel)
	}
	return data
}

// enforceArches is the architectures the agent pod may be placed on: under kernel.enforce only the qualified one,
// a required node constraint, so on a cluster of several architectures the pod lands on that one or not at all.
func enforceArches(spec runner.SandboxSpec) []string {
	if !spec.KernelEnforce {
		return spec.ImageArches
	}
	return []string{enforcegate.QualifiedArch}
}

// enforceAgentPod marks the agent pod, projects the sentinel and the verifier's directory into the main container
// (an ephemeral container copies its mounts) and puts the attach check first among the init containers, ahead of
// anything that runs the image's code. The check runs the verifier from the wardyn-proxy image. It returns pod.
// The mark (enforcedPod, which Exec and Wait gate on) comes from spec alone: off removes one a run's or the
// operator's own labels carried in. Call it after placement, which replaces the pod's labels.
func (d *Driver) enforceAgentPod(pod *corev1.Pod, spec runner.SandboxSpec) *corev1.Pod {
	if !spec.KernelEnforce {
		delete(pod.Labels, labelKernelEnforce)
		return pod
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[labelKernelEnforce] = "true"
	mode := int32(0o555)
	vols := []corev1.Volume{
		{Name: enforceVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: secretName(spec.RunID),
			Items:      []corev1.KeyToPath{{Key: groundtruth.EnforceSentinelName, Path: groundtruth.EnforceSentinelName, Mode: &mode}},
		}}},
		{Name: enforceBinVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	sentinel := corev1.VolumeMount{Name: enforceVolumeName, MountPath: enforceSentinelDir, ReadOnly: true}
	addMainContainerVolumes(pod, vols, []corev1.VolumeMount{sentinel, {Name: enforceBinVolume, MountPath: enforceBinDir, ReadOnly: true}})
	check := corev1.Container{
		Name:                     enforceCheckName,
		Image:                    d.cfg.ProxyImage,
		Command:                  []string{enforceVerifier, "check", "-sentinel", enforceSentinelPath, "-install", enforceBinDir},
		SecurityContext:          agentSecurityContext(),
		Resources:                *pod.Spec.Containers[0].Resources.DeepCopy(), // the agent's: see the init containers in CreateSandbox
		VolumeMounts:             []corev1.VolumeMount{sentinel, {Name: enforceBinVolume, MountPath: enforceBinDir}},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	pod.Spec.InitContainers = slices.Insert(pod.Spec.InitContainers, 0, check)
	return pod
}

// enforcedPod reports whether pod was created under kernel.enforce.
func enforcedPod(pod *corev1.Pod) bool { return pod.Labels[labelKernelEnforce] == "true" }

// enforceCmd runs an agent command under the verifier's gate, installed by the attach check: PID 1 of the agent's
// container, it checks the policy there before the agent starts and while it runs (enforcegate.Gate).
func enforceCmd(argv []string) []string {
	return append([]string{enforceBinDir + "/" + enforcegate.BinaryName, "gate", "-sentinel", enforceSentinelPath, "--"}, argv...)
}

// gatedCmd is the agent command that cmd runs under the gate (enforceCmd), or cmd itself when no gate wraps it.
func gatedCmd(cmd []string) []string {
	if i := slices.Index(cmd, "--"); i > 0 && cmd[0] == enforceBinDir+"/"+enforcegate.BinaryName {
		return cmd[i+1:]
	}
	return cmd
}

// enforceLost reports whether an enforced run's policy is lost, with the exit code Wait then reports. Lost is the
// agent's container exiting enforcegate.ExitLost, or the run's policy gone from the API (a read that fails any
// other way is not a loss; the gate in the pod still checks). A pod not under kernel.enforce is never lost. A lost
// pod is torn down by the runner (enforceTeardown) before lost is reported; err is set only when ctx ends first.
// The next Wait acts on the loss only while the pod exists: a delete that completes in between ends the run with
// no kernel_enforce_lost reason.
func (d *Driver) enforceLost(ctx context.Context, ns string, pod *corev1.Pod) (code int, lost bool, err error) {
	if pod == nil || !enforcedPod(pod) || d.enforceDyn == nil {
		return 0, false, nil
	}
	lost = slices.ContainsFunc(pod.Status.EphemeralContainerStatuses, func(cs corev1.ContainerStatus) bool {
		return cs.Name == execContainerName && cs.State.Terminated != nil && cs.State.Terminated.ExitCode == enforcegate.ExitLost
	})
	if !lost {
		_, gerr := d.enforceDyn.Resource(tracingPoliciesNamespacedGVR).Namespace(ns).Get(ctx, groundtruth.EnforcePolicyPrefix+pod.Labels[labelRun], metav1.GetOptions{})
		lost = apierrors.IsNotFound(gerr)
	}
	if !lost {
		return 0, false, nil
	}
	slog.Warn("wardynd: kernel.enforce: the run's Tetragon policy stopped taking effect; deleting its agent pod",
		slog.String("pod", pod.Name), slog.String("namespace", ns))
	if err := d.enforceTeardown(ctx, ns, pod); err != nil {
		return 0, false, fmt.Errorf("kernel.enforce: tear down the agent pod after a lost policy: %w", err)
	}
	return enforcegate.ExitLost, true, nil
}

// enforceRetryWait is the pause between a teardown's tries: a delete that failed, or a pod not yet gone.
var enforceRetryWait = time.Second

// enforceTeardown deletes the observed pod, conditional on its UID, and returns once a read shows it gone: not
// found, or a pod of another UID under its name. The delete keeps a grace period, so the apiserver drops the pod
// only once the kubelet has stopped its containers, and every process in them with them. A delete that fails
// (a Conflict too, which alone does not show the observed pod gone) is sent again on the next try once the read
// shows that pod still there; a sent delete is sent again every 30 tries; only ctx ends the wait.
func (d *Driver) enforceTeardown(ctx context.Context, ns string, pod *corev1.Pod) error {
	uid := pod.UID
	opts := metav1.DeleteOptions{GracePeriodSeconds: int64Ptr(1), Preconditions: &metav1.Preconditions{UID: &uid}}
	pods := d.clientset.CoreV1().Pods(ns)
	for since := -1; ; since++ {
		if since < 0 || since >= 30 { // not yet sent, the last try failed, or sent 30 tries ago
			since = 0
			if err := pods.Delete(ctx, pod.Name, opts); apierrors.IsNotFound(err) {
				return nil
			} else if err != nil { // a Conflict included: whether the observed pod is gone is the read's to say
				slog.Warn("wardynd: kernel.enforce: delete the agent pod after a lost policy; retrying", slog.String("pod", pod.Name), slog.Any("err", err))
				since = -2
			}
		}
		got, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || err == nil && got.UID != uid {
			return nil
		}
		t := time.NewTimer(enforceRetryWait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// createAgentPod creates the run's agent pod (not a held one) and, under kernel.enforce, its policy.
func (d *Driver) createAgentPod(ctx context.Context, spec runner.SandboxSpec, pod *corev1.Pod) error {
	created, err := d.createPod(ctx, spec.RunID, componentAgent, pod)
	if err != nil {
		return fmt.Errorf("k8s: create agent pod: %w", err)
	}
	return d.attachEnforcePolicy(ctx, spec, created)
}

// enforceCreateTries and enforceCreateWait bound the wait for an earlier attempt's policy, of the same name, to go
// with that attempt's pod: the policy is owned by the pod, so the garbage collector removes it, and wardynd may not.
const (
	enforceCreateTries = 10
	enforceCreateWait  = time.Second
)

// attachEnforcePolicy creates the run's policy, owned by its agent pod. The pod's init container is what confirms
// the attach; until it does nothing else of the pod starts. A policy of the same name left by an earlier attempt is
// waited out a bounded time, never replaced.
func (d *Driver) attachEnforcePolicy(ctx context.Context, spec runner.SandboxSpec, agent *corev1.Pod) error {
	if !spec.KernelEnforce {
		return nil
	}
	if d.enforceDyn == nil {
		return errKernelEnforceOff
	}
	pol := enforcePolicy(agent, spec.RunID)
	for try := 1; ; try++ {
		_, err := d.enforceDyn.Resource(tracingPoliciesNamespacedGVR).Namespace(agent.Namespace).Create(ctx, pol, metav1.CreateOptions{})
		if err == nil {
			return nil
		}
		if !apierrors.IsAlreadyExists(err) || try >= enforceCreateTries {
			return fmt.Errorf("k8s: kernel.enforce: create the run's TracingPolicyNamespaced: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("k8s: kernel.enforce: create the run's TracingPolicyNamespaced: %w", ctx.Err())
		case <-time.After(enforceCreateWait):
		}
	}
}

// enforcePolicy is the run's TracingPolicyNamespaced. One kprobe on the exec check, two selectors: the sentinel,
// denied with no event (the attach and loss checks), and the loader names, denied with an event the ingest records
// as kernel.enforce.blocked. kprobe_multi is off for it, since Tetragon overrides a security_ hook only without it,
// and the policy is in enforce mode whatever Tetragon's default.
func enforcePolicy(agent *corev1.Pod, runID uuid.UUID) *unstructured.Unstructured {
	sel := func(values []string, noPost bool) map[string]any {
		actions := []any{map[string]any{"action": "Override", "argError": int64(-1)}}
		if noPost {
			actions = append(actions, map[string]any{"action": "NoPost"})
		}
		return map[string]any{
			"matchArgs":    []any{map[string]any{"index": int64(0), "operator": "Postfix", "values": toAny(values)}},
			"matchActions": actions,
		}
	}
	labels := map[string]any{}
	for k, v := range wardynLabels(runID, componentAgent, nil) {
		labels[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": tracingPoliciesNamespacedGVR.GroupVersion().String(),
		"kind":       "TracingPolicyNamespaced",
		"metadata": map[string]any{
			"name":      groundtruth.EnforcePolicyPrefix + runID.String(),
			"namespace": agent.Namespace,
			"labels":    labels,
			"ownerReferences": []any{map[string]any{
				"apiVersion": "v1", "kind": "Pod", "name": agent.Name, "uid": string(agent.UID),
			}},
		},
		"spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": map[string]any{labelRun: runID.String(), labelComponent: componentAgent}},
			"options": []any{
				map[string]any{"name": "disable-kprobe-multi", "value": "true"},
				map[string]any{"name": "policy-mode", "value": "enforce"},
			},
			"kprobes": []any{map[string]any{
				"call":      groundtruth.EnforceHook,
				"syscall":   false,
				"message":   groundtruth.EnforceLoaderMessage,
				"args":      []any{map[string]any{"index": int64(0), "type": "linux_binprm"}},
				"selectors": []any{sel([]string{"/" + groundtruth.EnforceSentinelName}, true), sel(groundtruth.EnforceLoaderSuffixes, false)},
			}},
		},
	}}
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// bootKernelEnforce refuses to boot with the switch on under wardyn-runnerd, on a cluster that does not serve
// cilium.io/v1alpha1 tracingpoliciesnamespaced (Tetragon's CRD), or for a service account that may not create them
// in a runs namespace; otherwise it builds the dynamic client the policies are written with.
func bootKernelEnforce(ctx context.Context, cs kubernetes.Interface, d *Driver) error {
	if d.cfg.RunnerID != "" {
		return errKernelEnforceRunner
	}
	gv := tracingPoliciesNamespacedGVR.GroupVersion().String()
	list, err := cs.Discovery().ServerResourcesForGroupVersion(gv)
	if err != nil || !slices.ContainsFunc(list.APIResources, func(r metav1.APIResource) bool { return r.Name == tracingPoliciesNamespacedGVR.Resource }) {
		return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_KERNEL_ENFORCE is on, but the cluster does not serve %s %s (install Tetragon): %v",
			gv, tracingPoliciesNamespacedGVR.Resource, err)
	}
	for _, ns := range d.cfg.Namespaces {
		for _, ra := range kernelEnforceAccess {
			ra.Namespace = ns
			review := &authzv1.SelfSubjectAccessReview{Spec: authzv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &ra}}
			got, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
			if err != nil {
				return fmt.Errorf("k8s: refusing to boot: could not review the kernel.enforce permissions in %q: %w", ns, err)
			}
			if !got.Status.Allowed {
				return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_KERNEL_ENFORCE needs %s on %s in %q, which this service account does not hold",
					ra.Verb, ra.Resource, ns)
			}
		}
	}
	dyn, err := newDynamicClient(d.restConfig)
	if err != nil {
		return fmt.Errorf("k8s: kernel.enforce: build the dynamic client: %w", err)
	}
	d.enforceDyn = dyn
	return nil
}

// enforcedSessionRefusal is why an Attach or ExecStream into container of pod is refused, or nil. On a pod under
// kernel.enforce only the agent's own container, while it runs, is watched: its gate is PID 1 there, and a lost
// policy ends everything in it. The main container has no watch, so a session is refused there, before the agent
// starts and after it ends.
func enforcedSessionRefusal(pod *corev1.Pod, container string) error {
	if !enforcedPod(pod) || container == execContainerName && agentContainerRunning(pod) {
		return nil
	}
	return errKernelEnforceSession
}

// agentContainerRunning reports whether the agent's exec container is running.
func agentContainerRunning(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.EphemeralContainerStatuses, func(cs corev1.ContainerStatus) bool {
		return cs.Name == execContainerName && cs.State.Running != nil
	})
}
