// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// podDeadlineGrace is added to a run's own lifetime cap to make its pods'
// activeDeadlineSeconds. The control plane's lease sweep KILLS the run at its cap
// and tears it down; the deadline is the backstop for a run whose control plane
// is gone, so the grace only has to outlast the sweep interval.
const podDeadlineGrace = 10 * time.Minute

// activeDeadline returns the pod deadline for a run with lifetimeCap left to
// live (runner.Resources.LifetimeCap), or nil for a run with no cap: only a run
// whose lifetime is bounded has a deadline, and a run with none is
// NotTerminating-scoped for the quota. activeDeadlineSeconds fails a pod and
// deletes nothing: the reconciler finalizes the run from the failed pod and
// tears the rest down.
func activeDeadline(lifetimeCap time.Duration) *int64 {
	if lifetimeCap <= 0 {
		return nil
	}
	secs := int64((lifetimeCap + podDeadlineGrace) / time.Second)
	return &secs
}

// podDeadline is activeDeadline capped by Config.MaxPodLifetime (N6): min(run cap + grace, max) on
// both pods, and max for a run with no cap. With max = 0 the server spec is byte-identical.
func (d *Driver) podDeadline(lifetimeCap time.Duration) *int64 {
	base := activeDeadline(lifetimeCap)
	if d.cfg.MaxPodLifetime <= 0 {
		return base
	}
	limit := int64(d.cfg.MaxPodLifetime / time.Second)
	if base == nil || *base > limit {
		return &limit
	}
	return base
}

// proxyConfigSecretKey is the Secret data key CreateSandbox writes the proxy
// config JSON under.
const proxyConfigSecretKey = "config.json"

// SECURITY: the proxy config reaches the main wardyn-proxy container as a
// FILE, never a secret-backed env var — an env var is readable via `kubectl
// exec ... env`, /proc/<pid>/environ, or a core dump. Two volumes + a nonroot
// init container close the gap: the Secret volume projects only
// proxyConfigSecretKey into the init container, which stages it into an
// in-memory emptyDir at owner-only 0400; the main container mounts only that
// staged emptyDir, read-only, via `-config <path>`, with no Env entry for it.
const (
	proxyConfigSecretVolumeName = "wardyn-proxy-config-secret"
	proxyConfigSecretMountDir   = "/var/run/wardyn-proxy-secret"
	proxyConfigStagedVolumeName = "wardyn-proxy-config-staged"
	proxyConfigStagedMountDir   = "/var/run/wardyn-proxy"
	proxyConfigFileName         = "config.json"
	stageProxyConfigInitName    = "stage-proxy-config"
)

// proxyConfigSecretFileMode: 0440 on the Secret volume projection. A
// Secret-projected file is always root:root-owned regardless of Mode, so the
// group-read bit is what lets the init container's nonroot uid (65532) read
// it (requires proxyNonrootGID below); confirmed on a real cluster that
// without it the init container fails closed with "permission denied".
var proxyConfigSecretFileMode = int32(0o440)

// proxyNonrootGID is the proxy pod's FSGroup, chowned onto the Secret-projected
// file's group so proxyConfigSecretFileMode's group-read bit works for the
// init container. Does NOT widen access to the STAGED file, which the init
// container creates itself at owner-only 0400.
var proxyNonrootGID = int64(65532)

// proxyConfigSecretPath and proxyConfigStagedPath are the config file's full
// path on each side of the staging copy.
func proxyConfigSecretPath() string { return proxyConfigSecretMountDir + "/" + proxyConfigFileName }
func proxyConfigStagedPath() string { return proxyConfigStagedMountDir + "/" + proxyConfigFileName }

// createPreflight is CreateSandbox's checks before it creates anything: the runtime class to run
// under, and the class enforced.
func (d *Driver) createPreflight(ctx context.Context, spec runner.SandboxSpec) (runtimeClassName, runtimeHandler string, enforced types.ConfinementClass, err error) {
	enforced = spec.ConfinementClass
	if spec.GateAgent && (d.cfg.AgentSandbox || d.gatedStartReason() != "") {
		return "", "", "", fmt.Errorf("k8s: %w", runner.ErrGatedStartUnsupported)
	}
	if spec.MachineKind.Normalize() != "" {
		if len(spec.Containers) > 0 {
			return "", "", "", fmt.Errorf("k8s: a VM sandbox: %w", runner.ErrExtraContainersUnsupported)
		}
		if err := d.refuseVMSpec(spec); err != nil {
			return "", "", "", err
		}
		// A VM is the CC3 pod: its RuntimeClass boots a guest kernel, whatever class the run named.
		enforced = types.CC3
	}
	if len(spec.Mounts) > 0 {
		return "", "", "", fmt.Errorf("k8s: sandbox mounts are not supported (requested %d): %w", len(spec.Mounts), errMountsUnsupported)
	}
	if err := runner.ValidateManagedFiles(spec.ManagedFiles); err != nil {
		return "", "", "", fmt.Errorf("k8s: %w", err)
	}
	if err := agentSecretsAllowDrive(spec.ManagedFiles, spec.Drives); err != nil {
		return "", "", "", fmt.Errorf("k8s: %w", err)
	}
	if err := validateDriveSet(spec.Drives); err != nil {
		return "", "", "", err
	}
	if err := extraContainerNames(spec.Containers); err != nil {
		return "", "", "", err
	}
	if _, err := agentResources(spec); err != nil {
		return "", "", "", err
	}
	if n := len(mitmCAPEMEnv) + 1 + len(d.withRunnerTrustedCA(spec.Env)[mitmCAPEMEnv]); n >= maxEnvString {
		return "", "", "", fmt.Errorf("k8s: %w: %d bytes with the organisation's staged CA and this runner's own bundle; trim one of them", errTrustedCATooBig, n)
	}
	runtimeClassName, runtimeHandler, err = d.resolveRuntimeClassName(ctx, enforced)
	if err != nil {
		return "", "", "", err
	}
	if enforced == "" {
		// Class-less floor for direct driver callers only (mirrors docker).
		enforced = types.CC1
	}
	if d.cfg.ProxyImage == "" {
		return "", "", "", errProxyImageUnset
	}
	if d.runnerMode() && d.cfg.Sink == nil {
		return "", "", "", errDecisionSinkUnwired
	}
	return runtimeClassName, runtimeHandler, enforced, nil
}

// placeAgentPod sets the agent pod's pull secret and its placement: the deployment's, narrowed to the
// architectures a prewrapped image was checked on (spec.ImageArches).
func (d *Driver) placeAgentPod(pod *corev1.Pod, spec runner.SandboxSpec) error {
	if d.cfg.ImagePullSecret != "" {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: d.cfg.ImagePullSecret}}
	}
	placement, err := d.placement.withArches(spec.ImageArches)
	if err != nil {
		return err
	}
	placement.apply(pod, spec.RunID, componentAgent, withClassLabel(spec.Labels, spec.ConfinementClass))
	return nil
}

// CreateSandbox provisions, in this order: both NetworkPolicies, the run's
// Secret, in server mode the run's Service and its empty EndpointSlice, the
// proxy pod and, in server mode with no wait between them, the agent pod;
// the slice is pointed at the proxy pod once it has its IP, and it returns
// once the proxy is Ready and the agent is Running. A runner, and a server-mode
// run with extra containers, creates the agent pod only once its proxy is Ready. Fail-closed with full rollback on
// any error (mirrors the docker driver's LIFO teardown-closure shape). Kept as one
// linear ordered sequence in one scope so the rollback compensations stay
// verifiably complete — hence the funlen nolint below.
//
//nolint:funlen,gocyclo // one linear ordered sequence, kept in one scope on purpose
func (d *Driver) CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	ns, err := d.createNamespace(spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	if err := d.refuseRunnerDrives(spec, ns); err != nil { // a drive kept on a runner mounts there alone
		return runner.Sandbox{}, err
	}
	if err := d.netPolRefusal(ns); err != nil { // the canary's live verdict; running sandboxes are untouched
		return runner.Sandbox{}, err
	}
	if err := cmp.Or(d.checkRunInputsImage(spec), d.checkADOCLIImage(spec.ProxyConfig.ADOGrant.CLITenant() != "")); err != nil { // before anything exists
		return runner.Sandbox{}, err
	}

	// (1) Preflight: fail closed BEFORE creating anything.
	runtimeClassName, runtimeHandler, enforced, err := d.createPreflight(ctx, spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	if spec.MachineKind.Normalize() != "" {
		spec.ConfinementClass = enforced // a VM's pods are the CC3 pods, so they carry the class they run under
	}
	// A No network run's proxy pod reaches only Wardyn: the plan that says how is made before anything
	// exists (a PVC included), so a refusal is returned bare, with nothing to tear down.
	proxyEgress, cpPin, err := d.proxyEgressPlan(ctx, spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	// User namespaces, when the deployment opted in and this run is CC1: decided now, so a storage class that does not
	// qualify refuses the run before anything exists.
	userNS, err := d.userNSFor(ctx, ns, enforced, spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	proxyOnly := d.noNetworkProxyOnly(spec, ns)
	d.noteNamespace(spec.RunID, ns)
	defer d.brackets.Delete(proxyPodName(spec.RunID))
	// A held agent pod binds only after its release, so a held sandbox returned keeps the agent's bracket:
	// AwaitGatedStart or the held pod's teardown (heldPod.completed) ends it.
	keepAgentBracket := false
	defer func() {
		if !keepAgentBracket {
			d.brackets.Delete(agentPodName(spec.RunID))
		}
	}()
	// The drives come LAST in preflight since it's the only step that
	// writes; their PVCs outlive the run on purpose and carry no
	// wardyn.run-id label, so rollback can never delete the person's storage.
	claims := make([]k8stypes.UID, len(spec.Drives))
	for i := range spec.Drives {
		if claims[i], err = ensureDrivePVC(ctx, d.clientset, ns, &spec.Drives[i]); err != nil {
			return runner.Sandbox{}, err
		}
	}
	warmNode := d.claimWarm(ctx, spec, enforced)

	// SECURITY: fail tears down via teardownByRunID, the same
	// wait-before-netpol-drop guard Stop/KillSandbox use — a bare LIFO delete
	// list would drop NetworkPolicies as soon as Delete is issued, and a pod
	// mid-Terminating is unselected by any policy (default-allow), reopening
	// unconfined egress on a pod still holding this run's MITM CA key and
	// RunToken. Shortest grace: nothing has been handed to a caller yet.
	fail := func(err error) (runner.Sandbox, error) {
		zero := int64(0)
		if terr := d.teardownByRunID(context.Background(), spec.RunID, &zero); terr != nil {
			slog.Error("wardynd: k8s substrate: CreateSandbox rollback failed to fully tear down a partially-created sandbox",
				slog.String("run_id", spec.RunID.String()), slog.String("create_err", err.Error()), slog.String("teardown_err", terr.Error()))
		}
		return runner.Sandbox{}, err
	}
	if spec.GateAgent { // a held start rolls back only its own objects, keeping whatever holds the agent's name
		fail = d.gatedFail(ctx, spec.RunID, gatedHoldName(ns, spec.RunID))
	}

	// (2) BOTH NetworkPolicies, before any pod AND before the Secret.
	//
	// SECURITY/RBAC: these two carry no credential, so the orphan sweep may
	// list them (the Role withholds every Secret-body read verb, which RBAC
	// can't scope by label). Created first and deleted last at teardown, so
	// any surviving Secret always has both NetworkPolicies to be found by.
	agentLabels := wardynLabels(spec.RunID, componentAgent, nil)
	proxyLabels := wardynLabels(spec.RunID, componentProxy, nil)
	objLabels := func(component string) map[string]string {
		return d.stampRunner(wardynLabels(spec.RunID, component, spec.Labels))
	}

	agentNetPol := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: agentNetPolName(spec.RunID), Namespace: ns, Labels: objLabels(componentAgent)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: agentLabels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{}, // empty => deny all ingress
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				Ports: agentToProxyPorts(),
				To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: proxyLabels}}},
			}},
		},
	}
	if _, err := d.clientset.NetworkingV1().NetworkPolicies(ns).Create(ctx, agentNetPol, metav1.CreateOptions{}); err != nil {
		return fail(fmt.Errorf("k8s: create agent NetworkPolicy: %w", err))
	}

	proxyNetPol := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: proxyNetPolName(spec.RunID), Namespace: ns, Labels: objLabels(componentProxy)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: proxyLabels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: agentLabels}}},
			}},
			Egress: proxyEgress, // see proxyEgressPlan
		},
	}
	if _, err := d.clientset.NetworkingV1().NetworkPolicies(ns).Create(ctx, proxyNetPol, metav1.CreateOptions{}); err != nil {
		return fail(fmt.Errorf("k8s: create proxy NetworkPolicy: %w", err))
	}

	// (3) Per-run Secret holding the proxy config JSON: pod specs are
	// API-readable, secretKeyRef values aren't.
	proxyJSON, err := runner.BuildProxyConfig(spec.RunID, spec.ProxyConfig, runner.ProxyListenPort)
	if err != nil {
		return fail(fmt.Errorf("k8s: build proxy config: %w", err))
	}
	if proxyJSON, err = d.runnerProxyConfig(ctx, spec.RunID, proxyJSON); err != nil {
		return fail(err)
	}
	if d.runnerMode() {
		if err := d.recordProxyBase(spec.RunID, proxyJSON); err != nil {
			return fail(err)
		}
	}
	d.warnOlderProxy()
	secretData := map[string][]byte{proxyConfigSecretKey: proxyJSON}
	// The agent's credential-bearing env rides this SAME Secret (see
	// runner.SandboxSpec.SecretEnv), via a secretKeyRef per variable rather
	// than an inline EnvVar.Value. One Secret, not two, is one less object
	// for rollback to get right.
	for k, v := range spec.SecretEnv {
		secretData[secretEnvDataKey(k)] = []byte(v)
	}
	// MANAGED FILES ride it too: not because the content is secret, but
	// because a Secret volume is the only projection here that lands a file
	// root-owned and read-only in a directory the agent can't replace.
	for k, v := range managedFileSecretData(spec.ManagedFiles) {
		secretData[k] = v
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName(spec.RunID),
			Namespace: ns,
			Labels:    objLabels(componentProxy),
		},
		Type: corev1.SecretTypeOpaque,
		Data: secretData,
	}
	if _, err := d.clientset.CoreV1().Secrets(ns).Create(ctx, sec, metav1.CreateOptions{}); err != nil {
		return fail(fmt.Errorf("k8s: create proxy config secret: %w", err))
	}
	// The run's Service, with no selector, and its EndpointSlice, empty (server mode with WARDYN_K8S_RUN_SERVICE on;
	// runner mode and the switch off make neither).
	runSvc, err := d.runService(ctx, ns, spec.RunID, objLabels(componentProxy))
	if err != nil {
		return fail(err)
	}

	// (4) Proxy pod. With no run Service (a runner, or the switch off) it then polls until the pod is ready and has its
	// CNI-assigned IP, which the agent pins, before the agent pod exists (startProxyPod: a runner redraws a fenced IP).
	// With the run's Service and no extra container the agent pod is created next and the wait is at (5b). A run with
	// extra containers waits here, with its EndpointSlice naming the proxy, before its agent pod exists: an extra
	// container's command starts with the pod, and its first dial must reach a Ready proxy.
	proxyPod, err := d.buildProxyPod(proxyPodInputs{
		RunID: spec.RunID, Namespace: ns, SecretName: secretName(spec.RunID),
		Deadline: d.podDeadline(spec.Resources.LifetimeCap), ControlPlaneURL: spec.ProxyConfig.ControlPlaneURL,
		Azure: len(spec.ProxyConfig.AzureGates) > 0, Labels: withClassLabel(spec.Labels, spec.ConfinementClass), CPPin: cpPin,
		UserNS: userNS,
	})
	if err != nil {
		return fail(err)
	}
	preferNode(proxyPod, warmNode)
	clock := d.newStartClock()
	var held *heldPod
	createdProxy, proxyIP, proxyAddr, err := d.createRunProxy(ctx, clock, ns, spec, proxyPod, runSvc)
	if err != nil {
		return fail(err)
	}

	// (5) Agent pod: idle main container, hostAliases pinning "wardyn-proxy" (and the sandbox proxy URL's own
	// name, runner.ProxyHostnames) to proxyAddr: the run's Service when it has one, else the proxy pod's IP. That is
	// its only route there, since the agent NetworkPolicy allows no DNS at all.
	idleCmd := []string{"sh", "-c", runner.AgentIdleScript}
	if spec.Interactive {
		idleCmd = d.interactiveIdleCmd(spec)
	}
	if spec.Resources.PidsLimit > 0 {
		slog.Warn("wardynd: k8s substrate: PidsLimit requested but not enforced (Kubernetes has no per-container pids ResourceName; the fork-bomb guard is a node-level kubelet setting, not a per-pod one); running WITHOUT a pids cap",
			slog.Int64("pids_limit", spec.Resources.PidsLimit), slog.String("run_id", spec.RunID.String()))
	}
	agentRes, err := agentResources(spec) // createPreflight refused a split that fails
	if err != nil {
		return fail(err)
	}
	agentPod := &corev1.Pod{
		// The agent is owned by the proxy pod, so deleting the proxy by any route (Destroy, the
		// sweep, kubectl, a node drain) garbage-collects the agent with it. The reference needs the
		// proxy's UID, which exists now; the reverse (proxy owned by agent) cannot be set at create.
		// No BlockOwnerDeletion: that would need an extra permission on pods/finalizers.
		ObjectMeta: metav1.ObjectMeta{Name: agentPodName(spec.RunID), Namespace: ns, OwnerReferences: ownedByPod(createdProxy)},
		Spec: corev1.PodSpec{
			ActiveDeadlineSeconds:        d.podDeadline(spec.Resources.LifetimeCap),
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: boolPtr(false),
			EnableServiceLinks:           boolPtr(false), // SECURITY: same service-topology-leak reason as the proxy pod's (buildProxyPod).
			HostAliases:                  []corev1.HostAlias{{IP: proxyAddr, Hostnames: runner.ProxyHostnames(spec.Env)}},
			// Default ClusterFirst would point the agent at kube-dns, which its
			// NetworkPolicy denies. Its one nameserver is its proxy at proxyAddr, whose
			// listener answers every query REFUSED and records it, except AAAA
			// for its own name: a proxy-unaware lookup fails at once and leaves a run.dns.query row.
			DNSPolicy: corev1.DNSNone,
			DNSConfig: &corev1.PodDNSConfig{Nameservers: []string{proxyAddr}},
			Containers: []corev1.Container{{
				Name:    mainContainerName,
				Image:   spec.Image,
				Command: idleCmd,
				// SECURITY: credential-bearing env is a secretKeyRef into the run
				// Secret, never inlined; Exec copies this whole slice onto the
				// ephemeral container it adds.
				Env:             append(envVars(runner.WithJavaIdle(d.withRunnerTrustedCA(d.proxyWaitEnv(spec)), spec.Interactive, true)), secretEnvVars(spec.RunID, spec.SecretEnv)...),
				SecurityContext: agentSecurityContext(),
				Resources:       resourceRequirements(agentRes),
			}},
		},
	}
	// Scratch volumes, only when the run carries a disk budget: puts the
	// agent's own writes inside disk_mib.
	keptWork := slices.ContainsFunc(spec.Drives, func(d types.DriveMount) bool { return d.Target == scratchWorkPath })
	scratchVols, scratchMounts := ephemeralScratchVolumes(spec.Resources.DiskMiB, keptWork)
	addMainContainerVolumes(agentPod, scratchVols, scratchMounts)
	addInputsVolume(agentPod, spec.InputBytes)
	// Managed files, read-only off the Secret, in the pod's filesystem before
	// any container starts, so there's no window where the agent runs without them.
	managedVols, managedMounts := managedFileVolumes(spec.RunID, spec.ManagedFiles)
	addMainContainerVolumes(agentPod, managedVols, managedMounts)
	javaVols, javaMounts := javaStateVolume()
	addMainContainerVolumes(agentPod, javaVols, javaMounts)
	// The browser lockdown's image check, first, so no other container starts on an image it refuses.
	if check := chromiumPolicyCheck(spec.ManagedFiles, spec.Image, resourceRequirements(spec.Resources)); check != nil {
		agentPod.Spec.InitContainers = append(agentPod.Spec.InitContainers, *check)
	}
	secretVols, stage, secretMount, wipe := agentSecretVolumes(spec.RunID, spec.ManagedFiles, spec.Image, resourceRequirements(spec.Resources))
	if stage != nil {
		agentPod.Spec.Volumes = append(agentPod.Spec.Volumes, secretVols...)
		agentPod.Spec.InitContainers = append(agentPod.Spec.InitContainers, *stage)
		main := &agentPod.Spec.Containers[0]
		main.VolumeMounts = append(main.VolumeMounts, secretMount)
		main.Command = wipeAfterReadCommand(main.Command, wipe)
	}
	applyAgentSecretFSGroup(agentPod, spec.ManagedFiles)
	// The drives, only when the pod has one, so a drive-less pod keeps its nil
	// pod-level SecurityContext unchanged.
	for i := range spec.Drives {
		applyDriveToPod(agentPod, &spec.Drives[i], i, runtimeHandler)
	}
	shareWorkFolder(agentPod, spec, keptWork)
	if userNS {
		withHostUsersOff(agentPod)
	}
	d.applyReadOnlyRoot(agentPod, spec.Image)
	addExtraContainers(agentPod, spec, d.withRunnerTrustedCA(spec.Env))
	if runtimeClassName != "" {
		agentPod.Spec.RuntimeClassName = &runtimeClassName
	}
	if err := d.placeAgentPod(agentPod, spec); err != nil {
		return fail(err)
	}
	preferNode(agentPod, warmNode)
	agentPod.Labels[labelRecord] = strconv.FormatBool(spec.RecordWithin(d.cfg.Record))
	if err := d.runnerPodSpec(agentPod, componentAgent, ""); err != nil {
		return fail(err)
	}
	if err := recheckDriveClaims(ctx, d.clientset, ns, spec.Drives, claims); err != nil {
		return fail(err)
	}
	if d.keepRun(spec) {
		keepAgent(agentPod, runSvc)
	}
	if d.cfg.AgentSandbox {
		if err := d.createAgentSandbox(ctx, clock, agentPod); err != nil {
			return fail(err)
		}
	} else if spec.GateAgent {
		hc := heldCreate{clock: clock, ns: ns, spec: spec, pod: agentPod, claims: claims, runtimeClassName: runtimeClassName, runtimeHandler: runtimeHandler}
		if held, err = d.createHeldAgent(ctx, hc, fail); err != nil {
			return runner.Sandbox{}, err // createHeldAgent cleaned up
		}
		fail = d.gatedFail(ctx, spec.RunID, held)
	} else if _, err := d.createPod(ctx, spec.RunID, componentAgent, agentPod); err != nil {
		return fail(fmt.Errorf("k8s: create agent pod: %w", err))
	}

	// (5b) With the run's Service and no extra container: its EndpointSlice names the proxy pod once it has its IP; then
	// the proxy must be Ready. Until then the agent's one address leads nowhere. A run with extras did this at (4).
	if runSvc != nil && len(spec.Containers) == 0 {
		if proxyIP, err = d.pointRunService(ctx, clock, ns, spec, runSvc); err != nil {
			return fail(err)
		}
	}
	if spec.GateAgent {
		keepAgentBracket = true
		return d.heldSandbox(spec, held, enforced, runtimeHandler, proxy.ConfigSHA256(proxyJSON), proxyIP, proxyOnly)
	}

	// (6) Wait for the main container to actually be Running before handing
	// the sandbox out: a k8s Pod Create is purely declarative, unlike
	// docker's ContainerStart, so a caller racing straight into
	// Attach/ExecStream would hit "container not found" against a pod still Pending.
	if err := d.waitAgentContainers(ctx, clock, ns, spec.RunID, extraNames(spec.Containers), spec.NotifyWaiting); err != nil {
		return fail(err)
	}
	if err := recheckDriveClaims(ctx, d.clientset, ns, spec.Drives, claims); err != nil {
		return fail(err)
	}

	if spec.ExecOutput != nil {
		d.execOutputs.Store(agentPodName(spec.RunID), spec.ExecOutput)
	}
	sb := podSandbox(spec, enforced, runtimeHandler, proxy.ConfigSHA256(proxyJSON), proxyIP)
	if spec.ProxyConfig.NoNetwork {
		sb.NoNetworkProxyOnly = cmp.Or(proxyOnly, noNetworkPodEnforced)
	}
	sb.Where = d.agentPodWhere(ctx, ns, spec.RunID, runtimeClassName, runtimeHandler)
	return sb, nil
}

// createRunProxy creates the run's proxy pod at CreateSandbox's step (4) and returns it, the proxy pod's IP when it was
// waited for here, and the address the agent pins. With no run Service the pod is waited for until Ready and the agent
// pins its IP. With the run's Service the agent pins the Service's address, and only a run with extra containers waits
// here (pointRunService), since their commands start with the agent pod; any other run waits at step (5b).
func (d *Driver) createRunProxy(ctx context.Context, clock *startClock, ns string, spec runner.SandboxSpec, proxyPod *corev1.Pod, runSvc *corev1.Service) (*corev1.Pod, string, string, error) {
	if runSvc == nil {
		created, ip, err := d.startProxyPod(ctx, clock, spec, proxyPod)
		return created, ip, ip, err
	}
	created, err := d.createPod(ctx, spec.RunID, componentProxy, proxyPod)
	if err != nil {
		return nil, "", "", fmt.Errorf("k8s: create proxy pod: %w", err)
	}
	if len(spec.Containers) == 0 {
		return created, "", runSvc.Spec.ClusterIP, nil
	}
	ip, err := d.pointRunService(ctx, clock, ns, spec, runSvc)
	return created, ip, runSvc.Spec.ClusterIP, err
}

// ownedByPod is the ownerReference list that makes a pod owned by owner, or nil when the API
// returned no UID (a real API server always does; a UID-less reference would be refused).
func ownedByPod(owner *corev1.Pod) []metav1.OwnerReference {
	if owner == nil || owner.UID == "" {
		return nil
	}
	return []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: owner.Name, UID: owner.UID}}
}

// waitContainerRunning polls podName until its named container reports
// Running, bounded by clock: the sandbox's one absolute start deadline, which the
// proxy's wait has already been spending (see startClock).
//
// On timeout it reports WHY via the captured lastPod, since a re-fetch on a
// dead context returns nothing and a pod stuck Pending has no container
// status otherwise (e.g. the scheduler's "unbound immediate PersistentVolumeClaims").
//
// onWaiting (nil-safe) gets that reason while waiting, once per change — see
// runner.SandboxSpec.OnWaiting.
func (d *Driver) waitContainerRunning(ctx context.Context, clock *startClock, ns, podName, containerName string, onWaiting func(string)) error {
	var lastPod *corev1.Pod
	var lastGetErr error
	// Last reason REPORTED, so the report fires on change, not on a tick.
	var lastReason string
	var pulls pullWatch
	b := d.podBell(ns, podName)
	defer b.stop()
	err := clock.poll(ctx, b, func(pollCtx context.Context) (bool, bool, error) {
		pod, gerr := d.readPod(pollCtx, ns, podName)
		if tolerateGetError(gerr, &lastGetErr) {
			return false, false, nil
		}
		if gerr != nil {
			return false, false, gerr
		}
		lastPod = pod
		room := clock.observe(pod)
		reason := waitingReason(pod)
		if pulling := d.pullingDetail(pollCtx, pod, containerName, &pulls); pulling != "" {
			reason = pulling
		}
		if reason != lastReason {
			lastReason = reason
			if onWaiting != nil {
				onWaiting(reason)
			}
		}
		// RestartPolicyNever: a failed init container ends the pod before its containers start, the
		// browser lockdown's image check (chromiumPolicyCheck) refusing the image among them. The
		// first init container is also the first to pull the image, so a pull that cannot succeed
		// shows on it, with the main container still PodInitializing.
		for _, cs := range pod.Status.InitContainerStatuses {
			if w := cs.State.Waiting; w != nil && terminalWaitingReasons[w.Reason] {
				return false, room, fmt.Errorf("%s container stuck waiting (%s): %s: %s", containerName, w.Reason, cs.Name, w.Message)
			}
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
				return false, room, fmt.Errorf("%s init container failed (exit code %d): %s", cs.Name, t.ExitCode, strings.TrimSpace(t.Message))
			}
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != containerName {
				continue
			}
			if cs.State.Running != nil {
				return true, room, nil
			}
			// A container that crashes before ever reaching Running must fail
			// fast here, or it burns the full timeout polling.
			if t := cs.State.Terminated; t != nil {
				return false, room, fmt.Errorf("%s container terminated before ever reaching Running (exit code %d): %s", containerName, t.ExitCode, t.Message)
			}
			if w := cs.State.Waiting; w != nil && terminalWaitingReasons[w.Reason] {
				return false, room, fmt.Errorf("%s container stuck waiting (%s): %s", containerName, w.Reason, w.Message)
			}
			break
		}
		return false, room, nil
	})
	// Only a TIMEOUT is enriched: the poll's own errors already name their
	// cause, and a Get failure is about the apiserver, not the pod.
	if errors.Is(err, context.DeadlineExceeded) && lastPod != nil { // a container's own Waiting reason first, as the proxy's wait reads it
		if why := cmp.Or(waitingDetail(lastPod), podStuckReason(lastPod)); why != "" {
			return fmt.Errorf("%w (%s)", err, why)
		}
	}
	return withLastGetError(err, lastGetErr)
}

// podStuckReason renders why a pod never started, from the last status the
// poll saw; "" when it looks fine or was never observed, so the caller falls
// back to the bare timeout rather than a fabricated cause. PodScheduled=False
// is checked first: it's where the scheduler writes storage facts like
// "unbound immediate PersistentVolumeClaims". The cross-node ReadWriteOnce
// case is NOT covered here: that pod is scheduled and stalls in
// ContainerCreating on a FailedAttachVolume event this function never reads —
// see docs/OPERATIONS.md ("User drives on Kubernetes").
func podStuckReason(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return strings.TrimSpace(fmt.Sprintf("pod is unscheduled — %s: %s", c.Reason, c.Message))
		}
	}
	if pod.Status.Phase == corev1.PodPending {
		return "pod is still Pending with no container status"
	}
	return ""
}

// resolveRuntimeClassName is CreateSandbox's fail-closed enforcement
// counterpart to Classes' advertisement: CC1 needs no RuntimeClass override;
// CC2/CC3 REQUIRE an explicit WARDYN_CONFINEMENT_MAP pin resolving to a class
// that exists and clears its floor guard. SECURITY: never silently downgrade.
//
// Returns .Handler alongside the object NAME: applyDriveToPod needs the
// runtime FAMILY (handlerRunscPrefix) to decide gVisor's directfs annotation,
// so resolving it here avoids a second RuntimeClasses Get. CC1 gets an empty
// handler.
func (d *Driver) resolveRuntimeClassName(ctx context.Context, class types.ConfinementClass) (name, handler string, err error) {
	switch class {
	case "", types.CC1:
		return "", "", nil
	case types.CC2:
		name := d.cfg.ConfinementRuntimes[types.CC2]
		if name == "" {
			return "", "", fmt.Errorf("the Wall tier (CC2) requires a RuntimeClass pinned via WARDYN_CONFINEMENT_MAP (CC2=<RuntimeClass name>); none is configured: %w", errRuntimeClassUnavailable)
		}
		rc, err := d.pinnedRuntimeClass(ctx, types.CC2, name)
		if err != nil {
			return "", "", err
		}
		handler := rc.Handler
		if handler == "" {
			return "", "", fmt.Errorf("the Wall tier (CC2) pins RuntimeClass %q, which does not exist on this cluster: %w", name, errRuntimeClassUnavailable)
		}
		if !strings.HasPrefix(handler, handlerRunscPrefix) {
			return "", "", fmt.Errorf("the Wall tier (CC2) pins RuntimeClass %q (handler %q), which does not deliver gVisor (%s) isolation; refusing to downgrade: %w", name, handler, handlerRunscPrefix, errRuntimeClassUnavailable)
		}
		return name, handler, nil
	case types.CC3:
		name := d.cfg.ConfinementRuntimes[types.CC3]
		if name == "" {
			return "", "", fmt.Errorf("the Vault tier (CC3) requires a RuntimeClass pinned via WARDYN_CONFINEMENT_MAP (CC3=<RuntimeClass name>); none is configured: %w", errRuntimeClassUnavailable)
		}
		rc, err := d.pinnedRuntimeClass(ctx, types.CC3, name)
		if err != nil {
			return "", "", err
		}
		handler := rc.Handler
		if handler == "" {
			return "", "", fmt.Errorf("the Vault tier (CC3) pins RuntimeClass %q, which does not exist on this cluster: %w", name, errRuntimeClassUnavailable)
		}
		if runner.IsKnownNonVaultRuntime(handler) {
			return "", "", fmt.Errorf("the Vault tier (CC3) pins RuntimeClass %q (handler %q), a known shared-kernel/userspace-kernel runtime that does not deliver KVM microVM isolation; refusing to downgrade: %w", name, handler, errRuntimeClassUnavailable)
		}
		return name, handler, nil
	default:
		return "", "", fmt.Errorf("k8s: unknown confinement class %q: %w", class, errRuntimeClassUnavailable)
	}
}

// pinnedRuntimeClass reads class's pinned RuntimeClass name at create and holds it to the placement rule boot
// applies (classPlacementRule), so a class made or changed after boot is checked too. A class that does not exist
// is an empty one (no handler), which the caller refuses. A read that fails, or a class that breaks the rule, is
// errRuntimeClassUnavailable: no run of it is created.
func (d *Driver) pinnedRuntimeClass(ctx context.Context, class types.ConfinementClass, name string) (*nodev1.RuntimeClass, error) {
	rc, err := d.clientset.NodeV1().RuntimeClasses().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return &nodev1.RuntimeClass{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("k8s: %s RuntimeClass %q: %w", class, name, err)
	}
	if _, err := d.classPlacementRule(class, name, rc); err != nil {
		return nil, fmt.Errorf("k8s: %w: %w", errRuntimeClassUnavailable, err)
	}
	return rc, nil
}

// waitPodIP is waitPodIPThen with no onIP.
func (d *Driver) waitPodIP(ctx context.Context, clock *startClock, ns, podName string, onWaiting func(string)) (string, error) {
	return d.waitPodIPThen(ctx, clock, ns, podName, onWaiting, nil)
}

// waitPodIPThen polls the proxy pod until it is READY — its init container done
// and its main container Ready — and returns its CNI-assigned PodIP. An IP
// alone proves nothing: the CNI assigns it before any image pull, so a proxy
// stuck in ImagePullBackOff or still staging its config already has one.
// Reports why via onWaiting (nil-safe, once per change). It's the FIRST wait
// CreateSandbox blocks on, so on a cluster with nowhere to schedule it's the
// one a person sits through.
//
// One bound, clock's: absolute across the proxy and the agent, so an
// unplaceable proxy waits for room under the same deadlines the agent does
// rather than failing on a deadline of its own.
//
// onIP, when non-nil, is called with the pod on every read that shows an IP, from the first, before Ready; an error
// from it ends the wait with that error.
func (d *Driver) waitPodIPThen(ctx context.Context, clock *startClock, ns, podName string, onWaiting func(string), onIP func(*corev1.Pod) error) (string, error) {
	var ip string
	var lastPod *corev1.Pod
	var lastGetErr error
	var lastReason string
	b := d.podBell(ns, podName)
	defer b.stop()
	err := clock.poll(ctx, b, func(pollCtx context.Context) (bool, bool, error) {
		pod, gerr := d.readPod(pollCtx, ns, podName)
		if tolerateGetError(gerr, &lastGetErr) {
			return false, false, nil
		}
		if gerr != nil {
			return false, false, gerr
		}
		lastPod = pod
		room := clock.observe(pod)
		if reason := waitingReason(pod); reason != lastReason {
			lastReason = reason
			if onWaiting != nil {
				onWaiting(reason)
			}
		}
		if clock.fenced != nil && pod.Status.PodIP != "" && clock.fenced(pod.Status.PodIP) {
			// On every read, not after Ready: a runner's proxy on a fenced IP never listens (the relay
			// refuses its first renew), so it would lapse a minute later as a renew failure.
			ip = pod.Status.PodIP
			return false, room, errFencedDraw
		}
		if err := proxyStartFailure(pod); err != nil {
			return false, room, err
		}
		if pod.Status.PodIP == "" {
			return false, room, nil
		}
		if onIP != nil {
			if err := onIP(pod); err != nil {
				return false, room, err
			}
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == proxyContainerName && cs.Ready {
				ip = pod.Status.PodIP
				return true, room, nil
			}
		}
		return false, room, nil
	})
	if errors.Is(err, context.DeadlineExceeded) && lastPod != nil {
		// A container's own Waiting reason first: podStuckReason reads only the
		// pod, and would call an init-blocked pod one "with no container status".
		why := cmp.Or(waitingDetail(lastPod), podStuckReason(lastPod))
		if line := proxyNotReadyDetail(lastPod, d.cfg.ProxyImage, d.runnerMode()); line != "" {
			why = strings.Join(slices.DeleteFunc([]string{why, line}, func(s string) bool { return s == "" }), "; ")
		}
		if why != "" {
			return "", fmt.Errorf("%w (%s)", err, why)
		}
	}
	return ip, withLastGetError(err, lastGetErr)
}

// proxyStartFailure is non-nil once the proxy pod is in a state waiting cannot
// fix: a terminal Waiting reason on its init or main container, a failed init,
// a main container that exited, or a pod deleted under its containers. The
// "proxy container stuck waiting (" shape is what the control plane's
// stuckStartupFromFailureHint reads back.
func proxyStartFailure(pod *corev1.Pod) error {
	for _, cs := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if w := cs.State.Waiting; w != nil && terminalWaitingReasons[w.Reason] {
			return fmt.Errorf("proxy container stuck waiting (%s): %s: %s", w.Reason, cs.Name, w.Message)
		}
		t := cs.State.Terminated
		if t == nil || (cs.Name == stageProxyConfigInitName && t.ExitCode == 0) {
			continue
		}
		if cs.Name == proxyContainerName && t.ExitCode == proxyExitLapsed {
			return proxyRenewFailure(t.Message)
		}
		if pod.DeletionTimestamp != nil {
			// A pod deleted before it started carries the kubelet's placeholder status
			// (ContainerStatusUnknown, 137), not an exit of the proxy's own.
			return fmt.Errorf("proxy pod %s was deleted before the proxy was ready (container %s: %s, exit code %d)", pod.Name, cs.Name, t.Reason, t.ExitCode)
		}
		if cs.Name == proxyContainerName {
			if m := unknownProxyConfigField.FindStringSubmatch(t.Message); m != nil {
				return fmt.Errorf("the proxy image is older than this runner (it refused setting %s): have the organisation "+
					"name this release's proxy image, or run setup with --proxy-image set to it; proxy container %s exited at config load (exit code %d, %s): %s",
					m[1], cs.Name, t.ExitCode, t.Reason, t.Message)
			}
		}
		return fmt.Errorf("proxy container %s exited before the proxy was ready (exit code %d, %s): %s", cs.Name, t.ExitCode, t.Reason, t.Message)
	}
	return nil
}

// unknownProxyConfigField reads the setting a proxy refused at config load from its termination
// message (its log tail): the strict decode's `unknown field "x"`, with the quotes escaped inside a
// log attribute. Reading it as "older proxy" assumes a release only ever adds proxy config fields.
// It is the Docker runner's pattern (driver_proxy_revive.go), kept in step by hand.
var unknownProxyConfigField = regexp.MustCompile(`unknown field \\?"([^"\\\n]{1,80})\\?"`)

func protoPtr(p corev1.Protocol) *corev1.Protocol          { return &p }
func intOrStrPtr(v intstr.IntOrString) *intstr.IntOrString { return &v }

// cloudMetadataAddr is the link-local instance-metadata address on every
// major cloud. SECURITY: the proxy netpol's egress carves it out so a
// compromised proxy can't reach node/instance credentials.
const cloudMetadataAddr = "169.254.169.254/32"

// azureWireServerAddr is Azure's WireServer and host agent plugin address, carved out with
// cloudMetadataAddr. It also serves Azure DNS, which the proxy reaches only through CoreDNS.
const azureWireServerAddr = "168.63.129.16/32"

// notMetadataIPBlock is 0.0.0.0/0 except the cloud-metadata addresses, shared
// by the proxy netpol's DNS and general egress rules so they can't drift
// apart. IPv4-only.
func notMetadataIPBlock() *networkingv1.IPBlock {
	return &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: []string{cloudMetadataAddr, azureWireServerAddr}}
}

// clusterDNSPeer selects the cluster DNS pods: CoreDNS in kube-system, which
// carries k8s-app=kube-dns on kind, EKS, GKE and AKS. The two labels are fixed
// here because the driver config has no DNS namespace or label setting; a
// cluster that runs DNS elsewhere is not covered by this peer. The
// kubernetes.io/metadata.name label is set automatically from Kubernetes 1.21;
// on an older cluster the peer matches nothing and the address-range peer
// still applies.
func clusterDNSPeer() networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
	}
}

// isNotFound reports whether err is a k8s "not found" API error, so
// Stop/Kill stay idempotent on an already-gone sandbox.
func isNotFound(err error) bool { return err != nil && apierrors.IsNotFound(err) }

// stampRunner sets the runner-id label (runner mode) over any value a caller supplied.
func (d *Driver) stampRunner(labels map[string]string) map[string]string {
	if d.runnerMode() {
		labels[runner.LabelRunnerID] = d.cfg.RunnerID
	}
	return labels
}

// runnerdPeerRules is the proxy NetworkPolicy's explicit egress peer to runnerd on the relay and
// sink ports (runner mode): ipBlock semantics for pod IPs depend on the CNI (R9), a pod peer does not.
func (d *Driver) runnerdPeerRules() []networkingv1.NetworkPolicyEgressRule {
	p := d.cfg.RunnerdPeer
	if !d.runnerMode() || p == nil {
		return nil
	}
	return []networkingv1.NetworkPolicyEgressRule{{
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: protoPtr(corev1.ProtocolTCP), Port: intOrStrPtr(intstr.FromInt32(p.RelayPort))},
			{Protocol: protoPtr(corev1.ProtocolTCP), Port: intOrStrPtr(intstr.FromInt32(p.SinkPort))},
		},
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": p.Namespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: maps.Clone(p.PodLabels)},
		}},
	}}
}

// runnerProxyConfig adds the runner-only proxy config keys (runner mode): runnerd's own CA bundle
// (§5.2), self_lapse (§6.2), the run's decision_sink (§3.2) and hard_deny (§5.3). The proxy
// decodes strictly, so a proxy that does not know a key refuses to start.
func (d *Driver) runnerProxyConfig(ctx context.Context, runID uuid.UUID, b []byte) ([]byte, error) {
	if !d.runnerMode() {
		return b, nil
	}
	b, err := runner.WithTrustedCA(b, d.cfg.TrustedCAPEM)
	if err != nil {
		return nil, fmt.Errorf("k8s: proxy trusted CA: %w", err)
	}
	sink, err := d.openSink(runID)
	if err != nil {
		return nil, err
	}
	return runner.WithProxyConfigKeys(b, d.runnerProxyKeys(sink))
}

// openSink makes the run's sink key, persists its hash in the run's record, then registers it with
// the sink, all before the proxy pod exists. A failed save stops the create. The key itself is
// never stored: it goes only into the proxy's config Secret.
func (d *Driver) openSink(runID uuid.UUID) (any, error) {
	if d.cfg.Sink == nil {
		return nil, errDecisionSinkUnwired
	}
	key, hash, err := d.cfg.Sink.NewKey()
	if err != nil {
		return nil, fmt.Errorf("k8s: decision sink key: %w", err)
	}
	if _, err := d.mutate(runID, func(ev *runEvidence) (bool, error) {
		ev.SinkKeyHash = hex.EncodeToString(hash[:])
		ev.Namespace = d.notedNamespace(runID)
		return true, nil
	}); err != nil {
		return nil, err
	}
	if err := d.cfg.Sink.Register(runID, hash); err != nil {
		return nil, fmt.Errorf("k8s: decision sink register: %w", err)
	}
	return d.cfg.Sink.ProxyConfig(key), nil
}

// mitmCAPEMEnv is the one environment string that carries a sandbox's CA trust (runner.InstallSandboxTrustedCA).
const mitmCAPEMEnv = "WARDYN_MITM_CA_PEM"

// maxEnvString is the largest "NAME=value" string, its NUL included, Linux starts a process with
// (MAX_ARG_STRLEN). Kubernetes has no mount to carry a runner's bundle past it, as Docker's
// runner.TrustedCAMountPath does, so a create over it is refused instead of every exec failing E2BIG.
// ponytail: refuse; project the bundle from the run Secret as a file if a pair this large is needed.
const maxEnvString = 128 << 10

var errTrustedCATooBig = errors.New("the sandbox CA trust is too big for one environment variable")

// withRunnerTrustedCA appends runnerd's own CA bundle to a sandbox's CA trust (runner mode); it
// returns a copy, never the caller's map.
func (d *Driver) withRunnerTrustedCA(env map[string]string) map[string]string {
	if !d.runnerMode() || d.cfg.TrustedCAPEM == "" {
		return env
	}
	env = maps.Clone(env)
	if env == nil {
		env = map[string]string{}
	}
	runner.InstallSandboxTrustedCA(d.cfg.TrustedCAPEM, env)
	return env
}

// runnerPodSpec applies runner mode to a pod before its create: the runner-id label, the stop-proof
// finalizer (set in the create request, so it needs no extra verb), and for the proxy
// RestartPolicy Never (a proxy exit is terminal, §6.2) and a hostAlias mapping the control plane's
// internal hostname to the relay Service. Server mode is untouched.
func (d *Driver) runnerPodSpec(pod *corev1.Pod, component, controlPlaneURL string) error {
	if !d.runnerMode() {
		return nil
	}
	pod.Labels = d.stampRunner(pod.Labels)
	pod.Finalizers = append(pod.Finalizers, stopProofFinalizer)
	if component != componentProxy {
		return nil
	}
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	if d.cfg.ControlPlaneRelay == nil {
		return errors.New("k8s: runner mode has no control-plane relay")
	}
	u, err := url.Parse(controlPlaneURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("k8s: control-plane URL %q: %v", controlPlaneURL, err)
	}
	ip, err := d.cfg.ControlPlaneRelay(u)
	if err != nil {
		return err
	}
	pod.Spec.HostAliases = append(pod.Spec.HostAliases, corev1.HostAlias{IP: ip, Hostnames: []string{u.Hostname()}})
	return nil
}
