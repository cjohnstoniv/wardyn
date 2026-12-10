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
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// User namespaces (pod.spec.hostUsers: false) are opt-in: WARDYN_K8S_USER_NAMESPACES, off by default. On, Wardyn sets
// hostUsers: false itself on a CC1 run's agent pod (so on its extra containers and its ephemeral exec container) and
// on its proxy pod, and only where a probe pod has shown that this cluster honours it. The probe is a throwaway pod
// that asks for hostUsers: false, mounts the volume types a run uses and runs wardyn-proxy -userns-probe, which exits 0
// only if its id maps are a user namespace's and every volume takes a write. Three things can fail it, and each is
// the operator's to fix: the API server (a version or feature gate that drops the field, caught by reading the pod
// back), the node runtime (containerd 2.0+ with runc 1.2+, or CRI-O with crun, on Linux 6.3+), and the volume type
// (an idmapped mount of the filesystem). userns is CC1 only: a CC2 or CC3 runtime brings its own isolation and a VM
// has its own kernel. The agent-sandbox template guard still refuses a template that sets hostUsers; Wardyn's own
// pod carries it, and the read-back holds the controller's pod to it.
//
// Fail closed, never quiet. A boot probe that fails refuses to boot, since the operator asked for the setting. A run
// whose drive's storage class does not qualify is refused with that class named, rather than started without it.

// componentUserNSProbe labels the probe pods; the probe container shares the canary's container name so the same
// status reads apply.
const (
	componentUserNSProbe = "userns-probe"
	userNSProbeClaimSize = "64Mi"
	// userNSRetryAfter is how long a failed storage-class verdict stands: after it the next run probes the class again,
	// so a class fixed on the cluster is not refused until wardynd restarts.
	userNSRetryAfter = 10 * time.Minute
)

// userNSProbeTimeout is how long a probe pod may take to show a verdict (a var so a test can shorten it).
var userNSProbeTimeout = 2 * time.Minute

// ErrUserNamespacesUnqualified wraps every refusal that comes from the probe: boot, or a run's storage class.
var ErrUserNamespacesUnqualified = errors.New("user namespaces are not qualified on this cluster")

// errUserNSSPIFFE refuses user namespaces beside the SPIRE mount: the proxy pod's CSI volume is a volume type no probe
// here covers, so the pair is not qualified.
var errUserNSSPIFFE = fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_USER_NAMESPACES and the SPIRE Workload API mount (WARDYN_K8S_SPIFFE_CSI_DRIVER) are not offered together: %w (the proxy pod's CSI volume is not probed)", ErrUserNamespacesUnqualified)

// userNSVerdict is one probe's outcome: ok, or why not.
type userNSVerdict struct {
	ok  bool
	why string
	at  time.Time // when it was recorded; a failed verdict past userNSRetryAfter reads as absent
	// transient marks a failure that says nothing about the cluster (a cancelled dispatch, a read error on the probe
	// pod): it is returned to the run that hit it and never kept.
	transient bool
	// nodes are the nodes this verdict qualified: the node the probe pod ran on. A run that carries hostUsers: false is
	// held to them (requireNodes), since a pass says nothing about a node nobody probed.
	nodes []string
	// pin is the nodes a drive-class probe was held to (the base probe's). A verdict whose pin is no longer the base
	// probe's nodes was taken against a node that is gone, and reads as absent.
	pin []string
}

// userNSKey names what a probe qualified: the namespace, the RuntimeClass the run's agent pod uses, the architectures
// its image is limited to (they narrow the nodes it can land on), and for a drive the storage class of its volume
// ("" is the cluster default), managed (a fresh claim the pod gets fsGroup on) or not (a pre-provisioned share, which
// never does). The boot probe is the key with only a namespace: the deployment's placement and the default runtime,
// which is also the proxy pod's. Each distinct key is its own probe, run under that RuntimeClass and placement, and the
// run is held to the nodes that probe qualified.
type userNSKey struct {
	ns, rc, arches, class string
	claim, managed        bool
}

// userNSVerdicts is the driver's record of its probes. Boot writes the namespaces' own; a run's other identities add
// theirs the first time one asks. A pass stands until restart, unless the node it qualified is seen gone (liveVerdict);
// a failure stands userNSRetryAfter.
type userNSVerdicts struct {
	mu     sync.Mutex
	v      map[userNSKey]userNSVerdict
	flight map[userNSKey]*sync.Mutex // one probe at a time per key, so concurrent cold dispatches share it
	// booted is the namespaces whose boot probe passed: the operator's setting was qualified there once. It is kept apart
	// from v, the latest probe's result, which a lost node, a transient failure or an expiry may empty. A booted
	// namespace with no (or an expired) verdict is probed again, and refused while that fails.
	booted map[string]bool
}

func (u *userNSVerdicts) authorise(ns string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.booted == nil {
		u.booted = map[string]bool{}
	}
	u.booted[ns] = true
}

func (u *userNSVerdicts) authorised(ns string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.booted[ns]
}

// lockKey takes k's single-flight lock and returns its release. A waiter then finds the verdict the holder kept.
func (u *userNSVerdicts) lockKey(k userNSKey) func() {
	u.mu.Lock()
	if u.flight == nil {
		u.flight = map[userNSKey]*sync.Mutex{}
	}
	m := u.flight[k]
	if m == nil {
		m = &sync.Mutex{}
		u.flight[k] = m
	}
	u.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func (u *userNSVerdicts) get(k userNSKey) (userNSVerdict, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	v, ok := u.v[k]
	if ok && !v.ok && time.Since(v.at) > userNSRetryAfter {
		return userNSVerdict{}, false
	}
	return v, ok
}

func (u *userNSVerdicts) forget(k userNSKey) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.v, k)
}

func (u *userNSVerdicts) set(k userNSKey, v userNSVerdict) {
	if v.transient {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.v == nil {
		u.v = map[userNSKey]userNSVerdict{}
	}
	v.at = time.Now()
	u.v[k] = v
}

// userNSProbePod is the probe pod for one run of the probe, not yet placed. claim is nil for the base probe and the
// storage class of a generic ephemeral volume otherwise ("" asks for the cluster default), which the control plane
// of the cluster creates and deletes with the pod, so Wardyn needs no claim verbs for it.
func userNSProbePod(name, ns, image string, claim *string, managed bool) *corev1.Pod {
	dirs := []string{"/probe/disk", "/probe/mem", "ro:/probe/info"}
	vols := []corev1.Volume{
		{Name: "disk", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "mem", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
		{Name: "info", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{
			{Path: "name", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
		}}}},
	}
	mounts := []corev1.VolumeMount{
		{Name: "disk", MountPath: "/probe/disk"}, {Name: "mem", MountPath: "/probe/mem"},
		{Name: "info", MountPath: "/probe/info", ReadOnly: true},
	}
	if claim != nil {
		var class *string
		if *claim != "" {
			class = claim
		}
		// A managed claim is written, under the fsGroup the run's pod carries (a fresh volume's root is not the agent's);
		// a pre-provisioned share is only listed, since a run never gets an fsGroup on it and a write is not this probe's
		// question.
		if managed {
			dirs = append(dirs, "/probe/claim")
		} else {
			dirs = append(dirs, "ro:/probe/claim")
		}
		vols = append(vols, corev1.Volume{Name: "claim", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
			VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: class,
				Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(userNSProbeClaimSize)}},
			}},
		}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "claim", MountPath: "/probe/claim"})
	}
	var podSC *corev1.PodSecurityContext
	if claim != nil && managed {
		podSC = managedDrivePodContext()
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			SecurityContext:              podSC,
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: boolPtr(false),
			EnableServiceLinks:           boolPtr(false),
			HostUsers:                    boolPtr(false),
			Volumes:                      vols,
			Containers: []corev1.Container{{
				Name:                     canaryContainerName,
				Image:                    image,
				Args:                     []string{"-userns-probe", strings.Join(dirs, ",")},
				VolumeMounts:             mounts,
				SecurityContext:          agentSecurityContext(), // the agent container's own, uid 1000 included
				Resources:                canaryResources(),
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			}},
		},
	}
}

// userNSRead is what a probe pod's state says: done when the container ended or can never start, ok only when the
// cluster kept hostUsers: false on the pod and the probe exited 0.
func userNSRead(pod *corev1.Pod) (v userNSVerdict, done bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != canaryContainerName {
			continue
		}
		if t := cs.State.Terminated; t != nil {
			switch {
			case pod.Spec.HostUsers == nil || *pod.Spec.HostUsers:
				return userNSVerdict{why: "the API server dropped hostUsers: false from the probe pod (the cluster needs Kubernetes 1.30+ with the UserNamespacesSupport feature gate, GA in 1.36)"}, true
			case t.ExitCode == 0:
				return userNSVerdict{ok: true}, true
			default:
				return userNSVerdict{why: fmt.Sprintf("the probe exited %d: %s", t.ExitCode, strings.TrimSpace(t.Message))}, true
			}
		}
		if w := cs.State.Waiting; w != nil && terminalWaitingReasons[w.Reason] {
			return userNSVerdict{why: fmt.Sprintf("the probe container could not start (%s): %s", w.Reason, w.Message)}, true
		}
	}
	if pod.Status.Phase == corev1.PodFailed {
		return userNSVerdict{why: fmt.Sprintf("the node refused the probe pod (%s): %s", pod.Status.Reason, pod.Status.Message)}, true
	}
	return userNSVerdict{}, false
}

// probeUserNS runs one probe pod in ns, with the deployment's own placement, and returns its verdict. Every way
// it can fail to get a verdict is a failed verdict: an unqualified cluster never reads as qualified.
func (d *Driver) probeUserNS(ctx context.Context, key userNSKey, claim *string, pin []string) userNSVerdict {
	ns := key.ns
	id := uuid.New()
	name := "wardyn-userns-probe-" + id.String()
	pod := userNSProbePod(name, ns, d.cfg.ProxyImage, claim, key.managed)
	if d.cfg.ImagePullSecret != "" {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: d.cfg.ImagePullSecret}}
	}
	if key.rc != "" {
		pod.Spec.RuntimeClassName = &key.rc
	}
	var arches []string
	if key.arches != "" {
		arches = strings.Split(key.arches, ",")
	}
	placement, err := d.placement.withArches(arches)
	if err != nil {
		return userNSVerdict{why: err.Error()}
	}
	placement.apply(pod, id, componentUserNSProbe, nil)
	requireNodes(pod, pin) // a class probe runs on a node the run's base probe already qualified
	pod.Labels = d.stampRunner(pod.Labels)
	defer deleteCanaryObject(func(ctx context.Context) error {
		return d.clientset.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{})
	})
	var uid k8stypes.UID
	if err := createCanaryObject(ctx, func(ctx context.Context) error {
		created, err := d.clientset.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
		if created != nil {
			uid = created.UID
		}
		return err
	}); err != nil {
		// Only an admission refusal is a verdict on the cluster; any other create error (a timeout, a throttle, a
		// dropped connection) says nothing about it and is not kept.
		refused := apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
		return userNSVerdict{why: fmt.Sprintf("create the probe pod: %v", err), transient: ctx.Err() != nil || !refused}
	}
	var out userNSVerdict
	var readErr error
	b := d.podBell(ns, name)
	defer b.stop()
	err = pollUntil(ctx, b, k8sPollInterval, userNSProbeTimeout, func(pollCtx context.Context) (bool, error) {
		got, gerr := d.clientset.CoreV1().Pods(ns).Get(pollCtx, name, metav1.GetOptions{})
		if gerr != nil {
			readErr = gerr
			return false, gerr
		}
		v, done := userNSRead(got)
		if done && v.ok {
			if got.Spec.NodeName == "" {
				v = userNSVerdict{why: "the probe pod passed but reports no node, so no node can be named as qualified"}
			} else {
				v.nodes = []string{got.Spec.NodeName}
			}
		}
		out = v
		return done, nil
	})
	if err != nil {
		why := fmt.Sprintf("the probe pod gave no verdict within %s: %v", userNSProbeTimeout, err)
		if ctx.Err() == nil && readErr == nil {
			// A runtime that cannot start the pod leaves it in ContainerCreating while the kubelet retries, so the
			// kubelet's own reason is the useful part.
			if reason := d.probeSandboxFailure(ctx, ns, name, uid); reason != "" {
				why = fmt.Sprintf("the probe pod could not start; the cluster reported FailedCreatePodSandBox: %s; %s", reason, why)
			}
		}
		return userNSVerdict{why: why, transient: ctx.Err() != nil || readErr != nil}
	}
	return out
}

// probeSandboxFailureMax bounds the cluster's message kept in a verdict.
const probeSandboxFailureMax = 400

// probeSandboxFailure is the message of the latest FailedCreatePodSandBox event the cluster reports for the probe pod,
// quoted and cut for display, or "" when there is none, the pod's UID is unknown or the events cannot be read. It is
// only a clearer reason for a verdict that already failed at the timeout: Events are supplemental diagnostics, and
// anything holding events: create in the namespace can write one, so it never decides the verdict. An event counts only
// when it names this pod by name and UID (as pullingFromEvents does), and its text is shown as reported, with control
// characters replaced and whitespace folded.
func (d *Driver) probeSandboxFailure(ctx context.Context, ns, pod string, uid k8stypes.UID) string {
	if uid == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sel := fields.Set{"involvedObject.kind": "Pod", "involvedObject.name": pod, "involvedObject.uid": string(uid), "reason": "FailedCreatePodSandBox"}.AsSelector().String()
	evs, err := d.clientset.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: sel})
	if err != nil {
		slog.Debug("wardynd: k8s substrate: cannot read the user namespace probe pod's events", slog.String("pod", pod), slog.Any("err", err))
		return ""
	}
	var last *corev1.Event
	for i := range evs.Items {
		e := &evs.Items[i]
		// The selector narrows the read server-side; every field is checked again, since a fake or a proxying apiserver may ignore it.
		if e.InvolvedObject.Kind != "Pod" || e.InvolvedObject.Name != pod || e.InvolvedObject.UID != uid || e.Reason != "FailedCreatePodSandBox" {
			continue
		}
		if last == nil || !eventTime(*e).Before(eventTime(*last)) {
			last = e
		}
	}
	if last == nil {
		return ""
	}
	msg := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return ' '
		}
		return r
	}, last.Message)), " ")
	if len(msg) > probeSandboxFailureMax {
		msg = strings.ToValidUTF8(msg[:probeSandboxFailureMax], "") + "..."
	}
	return strconv.Quote(msg)
}

// bootUserNS is New's probe, run only with WARDYN_K8S_USER_NAMESPACES on: one base probe per runs namespace. A
// failure refuses to boot, naming the namespace, the placement it ran under and the reason.
func (d *Driver) bootUserNS(ctx context.Context) error {
	if !d.cfg.UserNamespaces {
		return nil
	}
	for _, ns := range d.cfg.Namespaces {
		v := d.probeUserNS(ctx, userNSKey{ns: ns}, nil, nil)
		d.userNS.set(userNSKey{ns: ns}, v)
		if v.ok {
			d.userNS.authorise(ns)
		}
		if !v.ok {
			return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_USER_NAMESPACES is on and %w: namespace %s: %s", ErrUserNamespacesUnqualified, ns, v.why)
		}
	}
	slog.Info("wardynd: k8s user namespaces qualified: CC1 agent and proxy pods run with hostUsers=false", slog.Any("namespaces", d.cfg.Namespaces))
	return nil
}

// userNSPlan is userNSFor's answer: whether the run's pods carry hostUsers: false and, if so, the nodes the agent pod
// may be scheduled onto, which are the ones its qualification probes ran on.
type userNSPlan struct {
	on    bool
	nodes []string
}

// userNSFor says whether a run's agent and proxy pods carry hostUsers: false, or refuses the run. It is off, with
// no error, wherever the setting is off or not for this run: userns is CC1 only, and a VM is CC3. Otherwise the run
// needs a probe under its own RuntimeClass and placement (the boot probe, when that is the default's), and each drive's
// storage class probed on a node that probe qualified: a volume type the node cannot idmap fails the pod at start.
func (d *Driver) userNSFor(ctx context.Context, ns string, enforced types.ConfinementClass, runtimeClassName string, spec runner.SandboxSpec) (userNSPlan, error) {
	if !d.cfg.UserNamespaces || enforced != types.CC1 || spec.MachineKind.Normalize() != "" {
		return userNSPlan{}, nil
	}
	boot := userNSKey{ns: ns}
	if !d.userNS.authorised(ns) {
		return userNSPlan{}, fmt.Errorf("k8s: %w: namespace %q was not qualified at boot", ErrUserNamespacesUnqualified, ns)
	}
	// Absent, expired or lost-node: probed again here. The run is refused while that fails, and the next one tries again.
	if v := d.liveVerdict(ctx, boot, nil); !v.ok || len(v.nodes) == 0 {
		why := v.why
		if v.ok {
			why = "the probe qualified no node"
		}
		return userNSPlan{}, fmt.Errorf("k8s: %w: namespace %q has no qualified node for the proxy pod: %s", ErrUserNamespacesUnqualified, ns, why)
	}
	// The probe runs where the agent pod will be required (CreateSandbox's withArches(podArches(spec))): under
	// kernel.enforce that is the qualified architecture, not the image's. The import plan reaches here too.
	arches, err := podArches(spec)
	if err != nil {
		return userNSPlan{}, err
	}
	base := userNSKey{ns: ns, rc: runtimeClassName, arches: strings.Join(arches, ",")}
	bv := d.liveVerdict(ctx, base, nil)
	if !bv.ok || len(bv.nodes) == 0 {
		why := bv.why
		if bv.ok {
			why = "the probe qualified no node"
		}
		return userNSPlan{}, fmt.Errorf("k8s: %w: %s: %s", ErrUserNamespacesUnqualified, d.inNamespace(ns, errors.New(base.describe())), why)
	}
	nodes := bv.nodes
	for i := range spec.Drives {
		class, err := d.driveClaimClass(ctx, ns, &spec.Drives[i])
		if err != nil {
			return userNSPlan{}, err
		}
		key := base
		key.class, key.claim, key.managed = class, true, spec.Drives[i].Backend.Kind() == types.DriveKindManaged
		v := d.liveVerdict(ctx, key, bv.nodes)
		if !v.ok {
			return userNSPlan{}, fmt.Errorf("k8s: %w: drive %q uses storage class %q: %s", ErrUserNamespacesUnqualified, spec.Drives[i].DriveName, class, v.why)
		}
		if nodes = intersect(nodes, v.nodes); len(nodes) == 0 {
			return userNSPlan{}, fmt.Errorf("k8s: %w: drive %q uses storage class %q, which no node qualified for this run's other drives", ErrUserNamespacesUnqualified, spec.Drives[i].DriveName, class)
		}
	}
	return userNSPlan{on: true, nodes: nodes}, nil
}

// describe names what a key qualifies, for a refusal: the RuntimeClass (none for CC1 today) and any architecture limit.
func (k userNSKey) describe() string {
	out := "the agent pod's placement"
	if k.rc != "" {
		out += ", RuntimeClass " + k.rc
	}
	if k.arches != "" {
		out += ", image limited to " + k.arches
	}
	return out
}

func intersect(a, b []string) []string {
	var out []string
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// requireNodes narrows pod to the named nodes with required node affinity on the node's own name (matchFields
// metadata.name), not its kubernetes.io/hostname label, which may differ. The API refuses a node field selector with
// more than one value, so there is one single-valued requirement per node, as a term of its own. Each is ANDed into a
// copy of every term the placement set, so no OR branch escapes it; a term with no requirements matches no node and
// is left out as it is, as withArches leaves it. A pod with no required terms gets one per node. No nodes leaves the
// pod as it is.
func requireNodes(pod *corev1.Pod, nodes []string) {
	if len(nodes) == 0 {
		return
	}
	reqFor := func(n string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{n}}
	}
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.NodeAffinity == nil {
		pod.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := pod.Spec.Affinity.NodeAffinity
	var terms []corev1.NodeSelectorTerm
	if na.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		terms = na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	}
	var out []corev1.NodeSelectorTerm
	for _, t := range terms {
		if len(t.MatchExpressions) == 0 && len(t.MatchFields) == 0 {
			out = append(out, t) // matches no node, and is kept as it is
			continue
		}
		for _, n := range nodes {
			c := *t.DeepCopy()
			c.MatchFields = append(c.MatchFields, reqFor(n))
			out = append(out, c)
		}
	}
	if len(terms) == 0 {
		for _, n := range nodes {
			out = append(out, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{reqFor(n)}})
		}
	}
	na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: out}
}

// proxyNodes are the nodes the proxy pod is held to: the ones the boot probe, which shares its placement, qualified.
func (d *Driver) proxyNodes(ns string) ([]string, error) {
	v, ok := d.userNS.get(userNSKey{ns: ns})
	if !ok || !v.ok || len(v.nodes) == 0 {
		return nil, fmt.Errorf("k8s: %w: namespace %q has no qualified node for the proxy pod", ErrUserNamespacesUnqualified, ns)
	}
	return v.nodes, nil
}

// verdictFor is the kept verdict for one qualification key, probing it if there is none. Concurrent cold dispatches of
// the same key share one probe: the others wait on it, then read what it kept. A transient failure is not kept. A
// drive's probe runs on one of the pin nodes.
func (d *Driver) verdictFor(ctx context.Context, key userNSKey, pin []string) userNSVerdict {
	unlock := d.userNS.lockKey(key)
	defer unlock()
	if v, ok := d.userNS.get(key); ok && slices.Equal(v.pin, pin) {
		return v
	}
	var claim *string
	if key.claim {
		claim = &key.class
	}
	v := d.probeUserNS(ctx, key, claim, pin)
	v.pin = slices.Clone(pin)
	d.userNS.set(key, v)
	return v
}

// liveVerdict is verdictFor, except that where the runner may read nodes (k8s.readNodes) a pass whose node is gone or
// no longer schedulable is dropped and probed again, so a drained node does not hold every run Pending until restart.
// Without that read there is nothing to check against: a pass stands until wardynd restarts.
func (d *Driver) liveVerdict(ctx context.Context, key userNSKey, pin []string) userNSVerdict {
	v := d.verdictFor(ctx, key, pin)
	if !v.ok || !d.cfg.ReadNodes {
		return v
	}
	nodes, state := d.cachedNodes(ctx)
	if state != runner.ReadOK {
		return v
	}
	for _, n := range nodes {
		if n.healthy && slices.Contains(v.nodes, n.name) {
			return v
		}
	}
	d.userNS.forget(key)
	return d.verdictFor(ctx, key, pin)
}

// driveClaimClass is the storage class a drive's claim comes from: a managed claim's own ("" the cluster default),
// a pre-provisioned one's as the cluster reports it. A pre-provisioned claim with no class sits on a volume whose
// type Wardyn cannot probe, so it is refused here rather than guessed at.
func (d *Driver) driveClaimClass(ctx context.Context, ns string, drive *types.DriveMount) (string, error) {
	if drive.Backend != types.DriveBackendK8sPVCStatic {
		return drive.StorageClass, nil
	}
	claim, err := d.clientset.CoreV1().PersistentVolumeClaims(ns).Get(ctx, drive.ObjectName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("k8s: user namespaces: read drive claim %q: %w", drive.ObjectName, err)
	}
	if claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName == "" {
		return "", fmt.Errorf("k8s: %w: drive claim %q names no storage class, so its volume type cannot be probed", ErrUserNamespacesUnqualified, drive.ObjectName)
	}
	return *claim.Spec.StorageClassName, nil
}

// refreshBoot gives a replacement proxy a current boot verdict: absent, expired or on a lost node, it is probed again,
// so the proxy is pinned to a node that exists. A namespace that did not pass its boot probe is left alone.
func (d *Driver) refreshBoot(ctx context.Context, ns string) {
	if d.userNS.authorised(ns) {
		d.liveVerdict(ctx, userNSKey{ns: ns}, nil)
	}
}

// agentUserNS is whether the run's agent pod (or, with the agent-sandbox backend, its Sandbox's template) carries
// hostUsers: false, so a replacement proxy pod takes the same setting. Always false, with no read, while the
// deployment has user namespaces off.
func (d *Driver) agentUserNS(ctx context.Context, ns string, runID uuid.UUID) (bool, error) {
	if !d.cfg.UserNamespaces {
		return false, nil
	}
	if !d.cfg.AgentSandbox {
		pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, agentPodName(runID), metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("k8s: read the agent pod: %w", err)
		}
		return pod.Spec.HostUsers != nil && !*pod.Spec.HostUsers, nil
	}
	sb, err := d.dynamic.Resource(sandboxesGVR).Namespace(ns).Get(ctx, agentPodName(runID), metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("k8s: keep: read the agent's Sandbox: %w", err)
	}
	off, found, err := unstructured.NestedBool(sb.Object, "spec", "podTemplate", "spec", "hostUsers")
	if err != nil {
		return false, fmt.Errorf("k8s: keep: read the agent Sandbox's hostUsers: %w", err)
	}
	return found && !off, nil
}

// hardenAgentPod applies the agent pod's opt-in hardening: hostUsers: false when userNSFor allowed it, and the
// read-only root when the image is verified for it.
func (d *Driver) hardenAgentPod(pod *corev1.Pod, userNS userNSPlan, image string) {
	if userNS.on {
		withHostUsersOff(pod)
	}
	d.applyReadOnlyRoot(pod, image)
}

// withHostUsersOff sets hostUsers: false on pod, Wardyn's own setting on its own pod.
func withHostUsersOff(pod *corev1.Pod) { pod.Spec.HostUsers = boolPtr(false) }
