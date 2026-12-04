// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// kernel.enforce: on (WARDYN_K8S_KERNEL_ENFORCE). Each such run's agent pod gets its own Tetragon
// TracingPolicyNamespaced, selected to that pod alone by podSelector and owned by it, so the garbage collector
// removes it with the pod. Tetragon does the enforcing in the kernel; Wardyn writes the policy, checks in the pod that
// it took effect before anything of the run's starts, and stops the run if it stops taking effect.
//
// The check executes a sentinel file the policy denies without posting an event (Override plus NoPost): an exec that
// fails with EPERM proves Tetragon loaded the policy, matched this container and overrode the hook on this kernel
// (fmod_ret on a security_ hook, 5.7 and later, with a non-zero error). A kernel or Tetragon that cannot do that never
// denies it, and the run is refused.

// tracingPoliciesNamespacedGVR is Tetragon's namespaced policy (cilium.io/v1alpha1, Tetragon v1.8.0).
var tracingPoliciesNamespacedGVR = schema.GroupVersionResource{Group: "cilium.io", Version: "v1alpha1", Resource: "tracingpoliciesnamespaced"}

const (
	// labelKernelEnforce marks an agent pod created under kernel.enforce, so Exec wraps the agent's command without
	// any in-memory state.
	labelKernelEnforce = "wardyn.kernel-enforce"
	// enforceVolumeName projects the sentinel from the run's Secret; enforceCheckName is the pod's first init container.
	enforceVolumeName  = "wardyn-enforce"
	enforceCheckName   = "wardyn-enforce-check"
	enforceSentinelDir = "/run/wardyn-enforce"
	// enforceAttachSecs bounds the wait for Tetragon to load the policy and match the pod's container.
	enforceAttachSecs = "120"
	// enforceWatchSecs is how often the agent's container re-checks the policy while the agent runs.
	enforceWatchSecs = "2"
	// enforceLostExit is the agent container's exit code when the policy stopped taking effect.
	enforceLostExit = "99"
)

// enforceSentinel is the sentinel's content: a script that succeeds wherever the policy is not enforcing.
const enforceSentinel = "#!/bin/sh\nexit 0\n"

// enforceDeniedFn is the shell function both checks use: it succeeds only when the sentinel's exec is refused with
// EPERM (shell status 126 and strerror's "Operation not permitted"). A sentinel that runs, or fails any other way
// (a noexec mount's EACCES included), is not a denial.
const enforceDeniedFn = `s=` + enforceSentinelDir + `/` + groundtruth.EnforceSentinelName + `
denied() { o=$("$s" 2>&1); r=$?; [ "$r" = 126 ] || return 1; case "$o" in *"not permitted"*) return 0;; esac; return 1; }
i=0
until denied; do
  i=$((i+1))
  if [ "$i" -ge ` + enforceAttachSecs + ` ]; then echo "wardyn: kernel.enforce: the run's Tetragon policy did not take effect in this container within ` + enforceAttachSecs + `s (Tetragon absent, the policy not loaded, or a kernel without fmod_ret on security_ hooks); the run is refused" >&2; exit 1; fi
  sleep 1
done
`

// enforceCheckScript is the init container's command: the attach check, before any other container of the pod starts.
const enforceCheckScript = enforceDeniedFn + `echo "wardyn: kernel.enforce: the policy is enforcing in this pod"
`

// enforceAgentScript wraps the agent's command in its own container: the same check for that container, then the
// agent, watched every enforceWatchSecs. A check that fails while the agent runs kills it and the container exits
// enforceLostExit, which ends the run. TERM is passed on to the agent.
const enforceAgentScript = enforceDeniedFn + `"$@" &
c=$!
trap 'kill -TERM "$c" 2>/dev/null' TERM INT
( while kill -0 "$c" 2>/dev/null; do sleep ` + enforceWatchSecs + `; if ! denied; then echo "wardyn: kernel.enforce: the run's Tetragon policy stopped taking effect; the run is stopped" >&2; kill -KILL "$c" 2>/dev/null; exit ` + enforceLostExit + `; fi; done ) &
w=$!
wait "$c"; r=$?
while kill -0 "$c" 2>/dev/null; do wait "$c"; r=$?; done
kill "$w" 2>/dev/null; wait "$w"; [ "$?" = ` + enforceLostExit + ` ] && exit ` + enforceLostExit + `
exit "$r"
`

var (
	errKernelEnforceOff    = errors.New("k8s: kernel.enforce: on is refused: this deployment has WARDYN_K8S_KERNEL_ENFORCE off")
	errKernelEnforceRunner = errors.New("k8s: refusing to boot: WARDYN_K8S_KERNEL_ENFORCE runs only on the server's own cluster, not under wardyn-runnerd")
)

// kernelEnforceAccess are the verbs the runs Role grants under k8s.kernelEnforce.enabled.
var kernelEnforceAccess = []authzv1.ResourceAttributes{
	{Group: tracingPoliciesNamespacedGVR.Group, Resource: tracingPoliciesNamespacedGVR.Resource, Verb: "create"},
}

// kernelEnforceRefusal is why spec's kernel.enforce: on cannot be honoured here, or nil (also when it is off). It
// reads only the spec and the switch, so it runs before anything of the run exists. Only a plain CC1 run qualifies:
// a gVisor, Kata or VM guest never reaches the host kernel's hooks, an interactive run's agent runs in the main
// container, extra containers start with the pod, and an agent-sandbox pod is made by a controller.
func (d *Driver) kernelEnforceRefusal(spec runner.SandboxSpec) error {
	if !spec.KernelEnforce {
		return nil
	}
	why := ""
	switch {
	case !d.cfg.KernelEnforce:
		return errKernelEnforceOff
	case spec.MachineKind.Normalize() != "" || spec.ConfinementClass != types.CC1:
		why = "it applies to CC1 only"
	case spec.Interactive:
		why = "it does not cover an interactive run"
	case len(spec.Containers) > 0 || spec.GateAgent:
		why = "it does not cover extra containers"
	case d.cfg.AgentSandbox:
		why = "it does not cover WARDYN_K8S_AGENT_SANDBOX"
	default:
		return nil
	}
	return fmt.Errorf("k8s: kernel.enforce: on is refused: %s", why)
}

// addEnforceSentinel puts the sentinel in the run's Secret data.
func addEnforceSentinel(data map[string][]byte, spec runner.SandboxSpec) {
	if spec.KernelEnforce {
		data[groundtruth.EnforceSentinelName] = []byte(enforceSentinel)
	}
}

// enforceAgentPod marks the agent pod, projects the sentinel into the main container (an ephemeral container copies
// its mounts) and puts the attach check first among the init containers, ahead of any that runs the image's code.
func enforceAgentPod(pod *corev1.Pod, spec runner.SandboxSpec) {
	if !spec.KernelEnforce {
		return
	}
	pod.Labels[labelKernelEnforce] = "true"
	mode := int32(0o555)
	vol := corev1.Volume{Name: enforceVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: secretName(spec.RunID),
		Items:      []corev1.KeyToPath{{Key: groundtruth.EnforceSentinelName, Path: groundtruth.EnforceSentinelName, Mode: &mode}},
	}}}
	mount := corev1.VolumeMount{Name: enforceVolumeName, MountPath: enforceSentinelDir, ReadOnly: true}
	addMainContainerVolumes(pod, []corev1.Volume{vol}, []corev1.VolumeMount{mount})
	check := corev1.Container{
		Name:                     enforceCheckName,
		Image:                    spec.Image,
		Command:                  []string{"sh", "-c", enforceCheckScript},
		SecurityContext:          agentSecurityContext(),
		Resources:                resourceRequirements(spec.Resources),
		VolumeMounts:             []corev1.VolumeMount{mount},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	pod.Spec.InitContainers = slices.Insert(pod.Spec.InitContainers, 0, check)
}

// enforcedPod reports whether pod was created under kernel.enforce.
func enforcedPod(pod *corev1.Pod) bool { return pod.Labels[labelKernelEnforce] == "true" }

// enforceCmd wraps an agent command in enforceAgentScript.
func enforceCmd(argv []string) []string {
	return append([]string{"sh", "-c", enforceAgentScript, "wardyn-enforce"}, argv...)
}

// attachEnforcePolicy creates the run's policy, owned by its agent pod. The pod's init container is what confirms
// the attach; until it does nothing else of the pod starts.
func (d *Driver) attachEnforcePolicy(ctx context.Context, spec runner.SandboxSpec, agent *corev1.Pod) error {
	if !spec.KernelEnforce {
		return nil
	}
	if d.enforceDyn == nil {
		return errKernelEnforceOff
	}
	pol := enforcePolicy(agent, spec.RunID)
	if _, err := d.enforceDyn.Resource(tracingPoliciesNamespacedGVR).Namespace(agent.Namespace).Create(ctx, pol, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("k8s: kernel.enforce: create the run's TracingPolicyNamespaced: %w", err)
	}
	return nil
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
