// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The create side of a governed run: CreateSandbox builds the run's proxy as for any run, opens it to the governed
// namespace, writes the run's NetworkPolicy and ConfigMaps there, then waits for the pod the platform's own
// controller creates, checks it and returns it held. Wardyn creates no pod of the run's own and writes nothing into
// the platform's pod.

// adoptedEntry is the cleanup and release identity of the governed pod a run bound, kept in Driver.adoptions from the
// bind until a teardown in this process completes or the pod's start is reported. ns, name, uid, terms and
// runtimeHandler are set once, before the entry is stored. The three flags are guarded by mu, which a release holds
// from its check of ending until its patch answers, so a teardown and a release never interleave. owner is the claim
// of the one release or await call that is in progress; it is a flag of its own because a release holds mu across its
// patch, and a second call must be answered while it does.
type adoptedEntry struct {
	ns, name, uid  string
	terms          adoptionTerms
	runtimeHandler string
	owner          atomic.Bool

	mu                             sync.Mutex
	released, patchUnknown, ending bool
}

// beginTeardown marks that a teardown of the pod has begun; a release in flight finishes first.
func (e *adoptedEntry) beginTeardown() {
	e.mu.Lock()
	e.ending = true
	e.mu.Unlock()
}

// claim takes the entry for one release or await call; false when another call owns it. The owner calls unclaim.
func (e *adoptedEntry) claim() bool { return e.owner.CompareAndSwap(false, true) }

func (e *adoptedEntry) unclaim() { e.owner.Store(false) }

// adoptionPreflight is the part of createPreflight for a run whose pod a platform creates: the first thing about the
// spec that a governed pod cannot have. The pod gets none of what these fields would add, because Wardyn writes
// nothing into it. A run that is not governed passes.
func (d *Driver) adoptionPreflight(spec runner.SandboxSpec) error {
	if spec.PodAdoption == nil {
		return nil
	}
	ns := spec.PodAdoption.Namespace
	switch {
	case d.runnerMode():
		return errors.New("k8s: a governed pod is held by wardynd; a wardyn-runnerd sandbox cannot hold one")
	case len(d.cfg.AdoptionNamespaces) == 0:
		return errors.New("k8s: this deployment lists no governed namespaces (WARDYN_K8S_ADOPTION_NAMESPACES), so a platform's pod cannot be held")
	case !slices.Contains(d.cfg.AdoptionNamespaces, ns):
		return fmt.Errorf("k8s: namespace %q is not a governed namespace of this deployment (WARDYN_K8S_ADOPTION_NAMESPACES)", ns)
	case spec.GateAgent:
		return errors.New("k8s: a governed pod is held by its own gate, so the run cannot also hold its agent pod until the proxy confirms its policy")
	case len(spec.Containers) > 0:
		return errors.New("k8s: a governed pod's containers are the platform's, so the run cannot add containers")
	case len(spec.Drives) > 0:
		return errors.New("k8s: a governed pod is written by the platform, so the run cannot mount a drive")
	case len(spec.Mounts) > 0:
		return errors.New("k8s: a governed pod is written by the platform, so the run cannot add mounts")
	case len(spec.ManagedFiles) > 0:
		return errors.New("k8s: a governed pod is written by the platform, so Wardyn cannot place managed files in it")
	case len(spec.SecretEnv) > 0:
		return errors.New("k8s: a governed pod is written by the platform, so Wardyn cannot pass it secret environment variables")
	case spec.MachineKind.Normalize() != "":
		return errors.New("k8s: a governed pod is a container pod, so the run cannot be a machine")
	}
	if ok, why := d.adoptionReady(ns); !ok {
		return fmt.Errorf("k8s: governed namespace %q is not ready for runs: %s", ns, why)
	}
	return nil
}

// adoptionTermsOf is what the run's pod must match: its id, its ticket's hash, the RuntimeClass the driver resolved
// for the run's class, the declared containers and the run's disk limit.
func adoptionTermsOf(spec runner.SandboxSpec, runtimeClassName string) adoptionTerms {
	return adoptionTerms{
		RunID:            spec.RunID,
		TicketSHA256:     spec.PodAdoption.TicketSHA256,
		RuntimeClassName: runtimeClassName,
		Containers:       spec.PodAdoption.Containers,
		DiskMiB:          spec.Resources.DiskMiB,
	}
}

// proxyIngressPeers are the peers the run's proxy NetworkPolicy lets in: its agent pod's labels in the runs
// namespace and, for a governed run, the governed pod's labels in the governed namespace.
func proxyIngressPeers(spec runner.SandboxSpec) []networkingv1.NetworkPolicyPeer {
	peers := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: wardynLabels(spec.RunID, componentAgent, nil)}}}
	if spec.PodAdoption != nil {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{labelNamespaceName: spec.PodAdoption.Namespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: wardynLabels(spec.RunID, componentAdopted, nil)},
		})
	}
	return peers
}

// adoptedNetPolObject is the run's NetworkPolicy in its governed namespace: exactly adoptedNetPolSpec for the runs
// namespace the run's proxy is in.
func adoptedNetPolObject(spec runner.SandboxSpec, runsNS string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      adoptedNetPolName(spec.RunID),
			Namespace: spec.PodAdoption.Namespace,
			Labels:    wardynLabels(spec.RunID, componentAdopted, spec.Labels),
		},
		Spec: adoptedNetPolSpec(spec.RunID, runsNS),
	}
}

// createAdoptedNetPol writes a governed run's own NetworkPolicy in its governed namespace, before the run's Secret, its
// proxy and its pod; teardown removes it last. A run that is not governed writes none.
func (d *Driver) createAdoptedNetPol(ctx context.Context, spec runner.SandboxSpec, runsNS string) error {
	if spec.PodAdoption == nil {
		return nil
	}
	ns := spec.PodAdoption.Namespace
	if _, err := d.clientset.NetworkingV1().NetworkPolicies(ns).Create(ctx, adoptedNetPolObject(spec, runsNS), metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("k8s: create the governed pod's NetworkPolicy in %q: %w", ns, err)
	}
	return nil
}

// adoptedNetPolRefusal is why the run's own NetworkPolicy in ns cannot be relied on, or "" when it is there as it was
// written. It is read fresh each time, so a policy removed while the run waited is seen.
func (d *Driver) adoptedNetPolRefusal(ctx context.Context, ns string, runID uuid.UUID) string {
	ctx, cancel := context.WithTimeout(ctx, adoptionCheckBound)
	defer cancel()
	name := adoptedNetPolName(runID)
	np, err := d.clientset.NetworkingV1().NetworkPolicies(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case isNotFound(err):
		return fmt.Sprintf("the run's NetworkPolicy %q is missing from governed namespace %q", name, ns)
	case err != nil:
		return fmt.Sprintf("the run's NetworkPolicy %q in governed namespace %q could not be read: %v", name, ns, err)
	case !d.isAdoptedNetPol(np):
		return fmt.Sprintf("the run's NetworkPolicy %q in governed namespace %q is not as it was written", name, ns)
	}
	return ""
}

// bindGoverned is CreateSandbox's end for a governed run, which has no agent pod of its own: once its proxy is Ready
// and routed it waits for the platform's pod. A failure rolls the run back through rollback. warm is the warm pool's
// outcome, and runSvc the run's Service, when it has one.
func (d *Driver) bindGoverned(ctx context.Context, ns string, runSvc *corev1.Service, warm string, rollback func(error) (runner.Sandbox, error), in adoptedBind) (runner.Sandbox, error) {
	// The rollback's teardown reads the run as governed by its NetworkPolicy, which a Kill during the wait may already
	// have removed: the run's pods and ConfigMaps in every governed namespace go first here, whatever that read finds.
	fail := func(err error) (runner.Sandbox, error) {
		zero := int64(0)
		// Bounded by each governed namespace's pod wait plus room for its deletes, not by the create's own context,
		// which may be what ended.
		tctx, cancel := context.WithTimeout(context.Background(),
			time.Duration(len(d.cfg.AdoptionNamespaces)+1)*(teardownWaitFor(&zero)+10*time.Second))
		defer cancel()
		if ownErr, otherErr := d.teardownAdoptedPods(tctx, in.spec.RunID, in.spec.PodAdoption.Namespace, &zero); ownErr != nil || otherErr != nil {
			slog.Error("wardynd: k8s substrate: CreateSandbox rollback could not remove the run's objects from the governed namespaces",
				slog.String("run_id", in.spec.RunID.String()), slog.String("create_err", err.Error()), slog.Any("teardown_err", errors.Join(ownErr, otherErr)))
		}
		return rollback(err)
	}
	if runSvc != nil && len(in.spec.Containers) == 0 { // createRunProxy waited for a run with extra containers, which this has none of
		var err error
		if in.proxyIP, err = d.pointRunService(ctx, in.clock, ns, in.spec, runSvc); err != nil {
			return fail(err)
		}
	}
	sb, err := d.bindAdoptedPod(ctx, in)
	if err != nil {
		return fail(err)
	}
	sb.WarmPool = warm
	return sb, nil
}

// adoptedBind is what bindAdoptedPod needs from the create that built the run's proxy.
type adoptedBind struct {
	clock                            *startClock
	spec                             runner.SandboxSpec
	enforced                         types.ConfinementClass
	runtimeClassName, runtimeHandler string
	proxySHA, proxyIP, proxyAddr     string
}

// adoptionEnv is the run's proxy environment in its governed namespace, which the platform's pod reads through
// envFrom. It holds only the proxy address, the run's NO_PROXY when it set one, and the run id: no other key of the
// spec's environment is copied.
func adoptionEnv(spec runner.SandboxSpec, proxyAddr string) map[string]string {
	url := "http://" + net.JoinHostPort(proxyAddr, strconv.Itoa(runner.ProxyListenPort))
	data := map[string]string{
		"HTTP_PROXY": url, "HTTPS_PROXY": url, "http_proxy": url, "https_proxy": url,
		"WARDYN_RUN_ID": spec.RunID.String(),
	}
	if v := spec.Env["NO_PROXY"]; v != "" {
		data["NO_PROXY"], data["no_proxy"] = v, v
	}
	return data
}

// createAdoptionConfigMaps writes the run's two ConfigMaps in its governed namespace, the second only when the run
// has a CA to hand out. Each is a plain Create: one that already exists fails the run rather than being updated or
// taken over, because nothing in the namespace stops another writer from having left attacker content in it.
func (d *Driver) createAdoptionConfigMaps(ctx context.Context, spec runner.SandboxSpec, proxyAddr string) error {
	ns, id := spec.PodAdoption.Namespace, spec.RunID
	type configMap struct {
		name string
		data map[string]string
	}
	cms := []configMap{{adoptionEnvConfigMapName(id), adoptionEnv(spec, proxyAddr)}}
	if ca := d.withRunnerTrustedCA(spec.Env)[mitmCAPEMEnv]; ca != "" {
		cms = append(cms, configMap{adoptionCAConfigMapName(id), map[string]string{"ca.pem": ca}})
	}
	for _, m := range cms {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: m.name, Namespace: ns, Labels: wardynLabels(id, componentAdopted, nil)},
			Data:       m.data,
		}
		if _, err := d.clientset.CoreV1().ConfigMaps(ns).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("k8s: ConfigMap %q already exists in governed namespace %q; Wardyn does not reuse one it did not just write: %w", m.name, ns, err)
			}
			return fmt.Errorf("k8s: create ConfigMap %q in governed namespace %q: %w", m.name, ns, err)
		}
	}
	return nil
}

// adoptionRefused is a refusal of a governed pod: sentence, then the typed refusal that the audit reads.
func adoptionRefused(field, pod, format string, args ...any) error {
	return fmt.Errorf("k8s: "+format+": %w", append(args, &runner.AdoptionRefusal{Field: field, Pod: pod})...)
}

// bindAdoptedPod is CreateSandbox's last step for a governed run, once its proxy is Ready and routed: the run's two
// ConfigMaps are written, then it waits on the start clock for the pod carrying the run's labels and ticket, checks
// the namespace and the pod again, stores the run's entry and returns the held sandbox. A refusal is an
// *runner.AdoptionRefusal; the caller tears the run down, which deletes the refused pod. No patch is sent here.
func (d *Driver) bindAdoptedPod(ctx context.Context, in adoptedBind) (runner.Sandbox, error) {
	spec := in.spec
	ns := spec.PodAdoption.Namespace
	if err := d.createAdoptionConfigMaps(ctx, spec, in.proxyAddr); err != nil {
		return runner.Sandbox{}, err
	}
	terms := adoptionTermsOf(spec, in.runtimeClassName)
	pod, err := d.awaitAdoptedPod(ctx, in.clock, ns, terms)
	if err != nil {
		return runner.Sandbox{}, err
	}
	if pod.Namespace != ns { // the list is of one namespace; the verifier carries none
		return runner.Sandbox{}, adoptionRefused("metadata.namespace", pod.Name, "the pod %q is not in governed namespace %q", pod.Name, ns)
	}
	// Readiness is read again here, not taken from the cached answer: the pod was created under the policies as they
	// stood, and the run must not be released into a namespace that has stopped holding them.
	if why := d.checkAdoptionNamespace(ctx, ns); why != "" {
		return runner.Sandbox{}, adoptionRefused("", pod.Name, "governed namespace %q is not ready: %s", ns, why)
	}
	if why := d.adoptedNetPolRefusal(ctx, ns, spec.RunID); why != "" { // a Kill during the wait may have removed it
		return runner.Sandbox{}, adoptionRefused("", pod.Name, "%s", why)
	}
	if field := verifyAdoptedPod(pod, terms); field != "" {
		return runner.Sandbox{}, fmt.Errorf("k8s: governed namespace %q: %w", ns, &runner.AdoptionRefusal{Field: field, Pod: pod.Name})
	}
	d.adoptions.Store(spec.RunID, &adoptedEntry{ns: ns, name: pod.Name, uid: string(pod.UID), terms: terms, runtimeHandler: in.runtimeHandler})
	sb := podSandbox(spec, in.enforced, in.runtimeHandler, in.proxySHA, in.proxyIP)
	sb.GateUID = string(pod.UID)
	sb.AdoptedPod = pod.Name
	return sb, nil
}

// awaitAdoptedPod waits on clock for the one pod of the run's labels in ns that carries the run's ticket, and returns
// it. More than one such pod refuses the run (a ticket holds one pod). The clock's end with no match refuses it too.
func (d *Driver) awaitAdoptedPod(ctx context.Context, clock *startClock, ns string, terms adoptionTerms) (*corev1.Pod, error) {
	opts := metav1.ListOptions{LabelSelector: adoptedPodSelector(terms.RunID)}
	runLabel := terms.RunID.String()
	b := d.podWatch.bell(ns, func(p *corev1.Pod) bool { return p.Labels[labelRun] == runLabel })
	defer b.stop()
	var found *corev1.Pod
	var lastGetErr error
	err := clock.poll(ctx, b, func(pollCtx context.Context) (bool, bool, error) {
		list, err := d.clientset.CoreV1().Pods(ns).List(pollCtx, opts)
		if tolerateGetError(err, &lastGetErr) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		match, contested := contestedTicket(list.Items, terms)
		if contested {
			return false, false, adoptionRefused("metadata.annotations["+adoptionTicketAnnotation+"]", "",
				"more than one pod in governed namespace %q carries this run's ticket", ns)
		}
		found = match
		return match != nil, false, nil
	})
	var refusal *runner.AdoptionRefusal
	switch {
	case err == nil:
		return found, nil
	case errors.As(err, &refusal):
		return nil, err
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		if lastGetErr != nil {
			return nil, adoptionRefused("", "", "no pod carrying this run's ticket appeared in %q before the start deadline (last answer from the API server: %v)", ns, lastGetErr)
		}
		return nil, adoptionRefused("", "", "no pod carrying this run's ticket appeared in %q before the start deadline", ns)
	}
	return nil, fmt.Errorf("k8s: waiting for the governed pod in %q: %w", ns, err)
}

// adoptedEntryFor is the entry of the governed pod rel names, or nil when this process holds none for it: no entry
// for the run, or an entry for another pod.
func (d *Driver) adoptedEntryFor(rel runner.GateRelease) (uuid.UUID, *adoptedEntry) {
	runID, err := runIDFromAgentPodName(rel.Ref)
	if err != nil {
		return uuid.Nil, nil
	}
	v, _ := d.adoptions.Load(runID)
	e, _ := v.(*adoptedEntry)
	if e == nil || e.uid != rel.PodUID {
		return runID, nil
	}
	return runID, e
}
