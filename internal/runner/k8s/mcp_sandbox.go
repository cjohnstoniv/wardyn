// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An MCP server that starts from a command runs here in two pods of its own (runner.MCPSandboxer): the MCP pod,
// the run's image running wardyn-mcp-host, and its MCP proxy pod, the run's proxy image holding the server's sealed
// egress policy. NetworkPolicy is the one wall around them, so they run only on a server deployment whose runs
// namespace the canary proves enforced. Two Services with no selector give them stable addresses: the proxy
// Service is the relay address the agent's proxy dials and the MCP pod's one resolver and proxy; the host Service
// is the MCP proxy's upstream. Wardyn alone writes their EndpointSlices, each only once its pod reads Ready.
// Create makes every object but the pods, which it holds in memory; Start creates them. Every object carries the
// run's label, so teardown and the orphan sweep reach them as they reach the agent's.

var (
	_ runner.MCPSandboxer    = (*Driver)(nil)
	_ runner.MCPProxyStopper = (*Driver)(nil)
)

var (
	errMCPServerModeOnly        = errors.New("k8s: an MCP server's sandbox runs only on a Kubernetes server deployment, never on a registered runner")
	errMCPNotCreated            = runner.ErrMCPSandboxNotCreatedHere
	errMCPPreviousStillStopping = errors.New("k8s: the MCP server's previous sandbox is still stopping; try again shortly")
	errMCPServiceNotOurs        = errors.New("k8s: a Service under the MCP server's Service name is not the one Wardyn made for it")
	errMCPServiceAddress        = errors.New("k8s: this cluster gives Services an address an MCP relay cannot use")
	errMCPNoShell               = errors.New("k8s: an MCP server's sandbox takes no shell, exec or attach")
)

// mcpKillBound is how long a kill waits for an MCP sandbox's pods to go: the bound a stop of the agent waits.
const mcpKillBound = defaultPodGracePeriod + teardownPollSlack

// mcpNotCreated is Start's answer for a sandbox this process holds no Create for, or whose Create was ended.
func mcpNotCreated(id runner.MCPSandboxID) error {
	return fmt.Errorf("k8s: MCP sandbox %d of run %s was not created by this process; create it again: %w", id.Ordinal, id.RunID, errMCPNotCreated)
}

// mcpSandboxKinds are the machine kinds whose runs may have MCP sandboxes here: containers, on a server
// deployment whose every runs namespace the canary proves NetworkPolicy enforced, and none otherwise.
// mcpRankOK reports whether id's rank is one this substrate names objects by: 0 to runner.MCPSandboxMax-1.
func mcpRankOK(id runner.MCPSandboxID) bool { return id.Rank >= 0 && id.Rank < runner.MCPSandboxMax }

// mcpRankRefusal is why a Create or a Kill refuses an id whose rank mcpRankOK refuses.
func mcpRankRefusal(id runner.MCPSandboxID) error {
	return fmt.Errorf("k8s: an MCP sandbox needs a rank of 0 to %d, not %d (run %s, ordinal %d)", runner.MCPSandboxMax-1, id.Rank, id.RunID, id.Ordinal)
}

func (d *Driver) mcpSandboxKinds(netPol *netPolVerdict) []types.MachineKind {
	if d.runnerMode() || !netPol.enforced() {
		return nil
	}
	return []types.MachineKind{types.MachineContainer}
}

// mcpNetPolRefusal says why an MCP server's pod may not be created or started in ns, or nil.
// NetworkPolicy is the only wall around an MCP server here, so only a namespace the canary proves
// enforced passes: an acknowledged one, an unenforced one and one never checked refuse, whatever
// WARDYN_K8S_ALLOW_UNENFORCED_NETPOL says. netPolRefusal, which lets a plain sandbox run on the
// first two, is not the check for an MCP server.
func (d *Driver) mcpNetPolRefusal(ns string) error {
	state := netPolNotProven
	if v := d.netPol.Load(); v != nil {
		if n, ok := v.byNS[ns]; ok {
			state = n.state
		}
	}
	if state == netPolProven {
		return nil
	}
	return fmt.Errorf("k8s: refusing an MCP server's sandbox in namespace %q: %w (%s); an MCP server runs only where NetworkPolicy is proven enforced", ns, errNetPolNotProven, state)
}

// mcpClassRefusal is the class check at a Start, which never waits for a check: a pod of a pinned class is created
// only while that class's check in ns has proven it, as the warm pools' test reads it (classReady).
func (d *Driver) mcpClassRefusal(ns string, class types.ConfinementClass) error {
	if d.classReady(ns, class) {
		return nil
	}
	return fmt.Errorf("k8s: refusing an MCP server's sandbox in namespace %q: %w on the %s class's own nodes (RuntimeClass %q): that class is withdrawn or its check has not proven it",
		ns, errNetPolNotProven, class, d.cfg.ConfinementRuntimes[class])
}

// mcpKey is one MCP sandbox in mcpPending.
type mcpKey struct {
	RunID   uuid.UUID
	Ordinal int
}

// mcpPending is an MCP sandbox that Create made and Start has not finished. mu orders Start's pod
// creates and slice writes against an end. Once ended is set, Start creates, writes and deletes nothing
// more: the end that set it owns the cleanup.
type mcpPending struct {
	mu                sync.Mutex
	ended             bool
	id                runner.MCPSandboxID
	ns                string
	proxyPod, mcpPod  *corev1.Pod
	proxySvc, hostSvc *corev1.Service
	deny              *networkingv1.NetworkPolicy // the run's mcp-deny, made again before each pod create
	proxyUID, mcpUID  k8stypes.UID                // set under mu by Start, as each pod is created
	notifyWaiting     func(string)
}

// endMCPPending ends every pending entry of the run, of one ordinal when ordinal >= 0: it takes each out of
// mcpPending and marks it ended under its lock, so it waits for an in-flight pod create or slice write of Start
// to finish first. It returns the entries it ended.
func (d *Driver) endMCPPending(runID uuid.UUID, ordinal int) []*mcpPending {
	var ended []*mcpPending
	d.mcpPending.Range(func(k, _ any) bool {
		key := k.(mcpKey)
		if key.RunID != runID || (ordinal >= 0 && key.Ordinal != ordinal) {
			return true
		}
		if v, ok := d.mcpPending.LoadAndDelete(key); ok {
			e := v.(*mcpPending)
			e.mu.Lock()
			e.ended = true
			e.mu.Unlock()
			ended = append(ended, e)
		}
		return true
	})
	return ended
}

// mcpCleanupCtx bounds a failed Create's or Start's cleanup on its own clock: the caller's context may be
// the one that just ran out (a revive gives its MCP phase 30 s).
func mcpCleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), mcpCleanupBound)
}

// cleanupCtx starts a cleanup's bound at the moment of the failure it cleans up after.
func (d *Driver) cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if d.mcpCleanupClock != nil {
		return d.mcpCleanupClock(ctx)
	}
	return mcpCleanupCtx(ctx)
}

// mcpMade is one per-server object a Create call made, with the UID the API server gave it.
type mcpMade struct {
	kind, name string // kind is "Secret" or "NetworkPolicy"
	uid        k8stypes.UID
}

// rollbackMCPCreate deletes, newest first, the per-server objects this Create call made, each only while it is still
// the one of its recorded UID: an object made by an earlier attempt, or a replacement made since by another
// replica, is never touched. Its bound starts now, at the failure. A delete that fails is joined to cause, so the
// caller sees that something was left; the row's kill removes it by name.
func (d *Driver) rollbackMCPCreate(ctx context.Context, ns string, made []mcpMade, cause error) error {
	if len(made) == 0 {
		return cause
	}
	cctx, cancel := d.cleanupCtx(ctx)
	defer cancel()
	errs := []error{cause}
	for i := len(made) - 1; i >= 0; i-- {
		o := made[i]
		uid := o.uid
		opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
		var err error
		if o.kind == "Secret" {
			err = d.clientset.CoreV1().Secrets(ns).Delete(cctx, o.name, opts)
		} else {
			err = d.clientset.NetworkingV1().NetworkPolicies(ns).Delete(cctx, o.name, opts)
		}
		if err != nil && !isNotFound(err) && !apierrors.IsConflict(err) {
			errs = append(errs, fmt.Errorf("k8s: roll back the MCP %s %s: %w", o.kind, o.name, err))
		}
	}
	return errors.Join(errs...)
}

// deleteMCPPodByUID deletes the pod name only while it is the one of uid, with the pod's own grace. A pod that is
// gone, or another of its name, is not an error.
func (d *Driver) deleteMCPPodByUID(ctx context.Context, ns, name string, uid k8stypes.UID) error {
	if uid == "" {
		return nil
	}
	err := d.clientset.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !isNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("k8s: delete the MCP pod %s: %w", name, err)
	}
	return nil
}

// mcpProxyConfig is the control plane's MCP proxy config, decoded for the keys this substrate sets.
type mcpProxyConfig struct {
	data            map[string]json.RawMessage
	inbound         map[string]json.RawMessage
	controlPlaneURL string
	relayPort       int32
}

// decodeMCPProxyConfig reads the config's control_plane_url and its relay listener's port, and checks its
// token_sha256 is the spec's. A config missing either is refused.
func decodeMCPProxyConfig(cfgJSON []byte, tokenSHA256 string) (*mcpProxyConfig, error) {
	c := &mcpProxyConfig{}
	if err := json.Unmarshal(cfgJSON, &c.data); err != nil {
		return nil, fmt.Errorf("k8s: MCP proxy config: %w", err)
	}
	if err := json.Unmarshal(c.data["control_plane_url"], &c.controlPlaneURL); err != nil || c.controlPlaneURL == "" {
		return nil, errors.New("k8s: an MCP proxy's config needs control_plane_url")
	}
	if err := json.Unmarshal(c.data["mcp_relay_inbound"], &c.inbound); err != nil || c.inbound == nil {
		return nil, errors.New("k8s: an MCP proxy's config needs mcp_relay_inbound")
	}
	var listen, digest string
	_ = json.Unmarshal(c.inbound["listen"], &listen)
	_ = json.Unmarshal(c.inbound["token_sha256"], &digest)
	if tokenSHA256 == "" || digest != tokenSHA256 {
		return nil, errors.New("k8s: the MCP proxy config's mcp_relay_inbound.token_sha256 is not the spec's RelayTokenSHA256")
	}
	_, port, err := net.SplitHostPort(listen)
	n, perr := strconv.Atoi(port)
	if err != nil || perr != nil || n <= 0 || n > 65535 {
		return nil, fmt.Errorf("k8s: MCP proxy config mcp_relay_inbound.listen %q has no port", listen)
	}
	c.relayPort = int32(n)
	return c, nil
}

// encode is the config with the proxy listening on every interface of its pod (its forward port and its relay
// port) and its upstream the host Service; every other key as the control plane wrote it. The proxy's own loader
// checks the result.
func (c *mcpProxyConfig) encode(hostClusterIP string) ([]byte, error) {
	data, inbound := maps.Clone(c.data), maps.Clone(c.inbound) // encode never changes the decoded config
	var err error
	set := func(m map[string]json.RawMessage, k, v string) {
		if err == nil {
			m[k], err = json.Marshal(v)
		}
	}
	set(data, "listen", ":"+strconv.Itoa(runner.ProxyListenPort))
	set(inbound, "listen", ":"+strconv.Itoa(int(c.relayPort)))
	set(inbound, "upstream", net.JoinHostPort(hostClusterIP, strconv.Itoa(mcpHostPort)))
	if err != nil {
		return nil, err
	}
	if data["mcp_relay_inbound"], err = json.Marshal(inbound); err != nil {
		return nil, err
	}
	out, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if _, err := proxy.LoadConfigBytes(out); err != nil {
		return nil, fmt.Errorf("k8s: the MCP proxy's config: %w", err)
	}
	return out, nil
}

// CreateMCPSandbox creates, in this order, the run's deny-all policy over its MCP pods and its relay policy, the
// server's two Services, its two NetworkPolicies and its Secret, and builds its two pods, which Start creates. It
// starts nothing. Every refusal before the Services leaves nothing; a failure after them removes the Secret and
// server policies this call made, by UID, and leaves the run's two policies and the Services, which teardown removes.
func (d *Driver) CreateMCPSandbox(ctx context.Context, spec runner.MCPSandboxSpec) (runner.MCPSandbox, error) {
	if err := spec.Validate(); err != nil {
		return runner.MCPSandbox{}, err
	}
	id := spec.ID
	switch {
	case d.runnerMode():
		return runner.MCPSandbox{}, errMCPServerModeOnly
	case id.RunID == uuid.Nil || id.Ordinal < 0:
		return runner.MCPSandbox{}, fmt.Errorf("k8s: an MCP sandbox needs a run and an ordinal, not %s/%d", id.RunID, id.Ordinal)
	case !mcpRankOK(id):
		return runner.MCPSandbox{}, mcpRankRefusal(id)
	case d.cfg.ProxyImage == "":
		return runner.MCPSandbox{}, errProxyImageUnset
	}
	ns := d.defaultNamespace()
	if err := d.mcpNetPolRefusal(ns); err != nil {
		return runner.MCPSandbox{}, err
	}
	if err := d.classNetPolRefusal(ctx, ns, id.Class); err != nil {
		return runner.MCPSandbox{}, err
	}
	d.noteNamespace(id.RunID, ns)
	// An earlier Create of the ordinal that was never started, or whose Start is still waiting, ends here: the
	// pods its Start made go, and the check below refuses while any is still stopping.
	if olds := d.endMCPPending(id.RunID, id.Ordinal); len(olds) > 0 {
		cctx, cancel := d.cleanupCtx(ctx)
		for _, old := range olds {
			// Its slices are emptied first, as a kill's are; one that cannot be emptied keeps its pods, so the
			// check below refuses.
			if err := d.emptyMCPSlices(cctx, old.ns, old.proxySvc.Name, old.hostSvc.Name); err != nil {
				slog.Warn("wardynd: k8s substrate: could not empty the slices of an MCP sandbox created again", slog.String("run_id", id.RunID.String()), slog.Any("err", err))
				continue
			}
			for _, p := range []struct {
				pod *corev1.Pod
				uid k8stypes.UID
			}{{old.proxyPod, old.proxyUID}, {old.mcpPod, old.mcpUID}} {
				if err := d.deleteMCPPodByUID(cctx, old.ns, p.pod.Name, p.uid); err != nil {
					slog.Warn("wardynd: k8s substrate: could not delete a pod of an MCP sandbox created again", slog.String("run_id", id.RunID.String()), slog.Any("err", err))
				}
			}
		}
		cancel()
	}
	pods, err := d.clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: mcpPodsSelector(id.RunID, id.Ordinal)})
	if err != nil {
		return runner.MCPSandbox{}, fmt.Errorf("k8s: list the MCP server's pods: %w", err)
	}
	if len(pods.Items) > 0 {
		return runner.MCPSandbox{}, errMCPPreviousStillStopping
	}
	cfg, err := decodeMCPProxyConfig(spec.ProxyConfig, spec.RelayTokenSHA256)
	if err != nil {
		return runner.MCPSandbox{}, err
	}
	proxyEgress, cpPin, err := d.proxyEgressPlanFor(ctx, spec.NoNetwork, cfg.controlPlaneURL)
	if err != nil {
		return runner.MCPSandbox{}, err
	}

	// The run's two policies first, before any Service: a surviving MCP Service always has one the sweep finds.
	nps := d.clientset.NetworkingV1().NetworkPolicies(ns)
	deny := mcpDenyPolicy(ns, id.RunID, spec.Labels)
	for _, np := range []*networkingv1.NetworkPolicy{deny, mcpRelayPolicy(ns, id.RunID, cfg.relayPort, spec.Labels)} {
		if _, err := nps.Create(ctx, np, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return runner.MCPSandbox{}, fmt.Errorf("k8s: create the NetworkPolicy %s: %w", np.Name, err)
		}
	}
	var made []mcpMade
	sb, pending, err := d.createMCPObjects(ctx, ns, spec, cfg, proxyEgress, cpPin, &made)
	if err != nil {
		// Only what this call made for the ordinal goes; the Services and the run's two policies stay for teardown.
		return runner.MCPSandbox{}, d.rollbackMCPCreate(ctx, ns, made, err)
	}
	pending.deny = deny
	d.mcpPending.Store(mcpKey{id.RunID, id.Ordinal}, pending)
	return sb, nil
}

// createMCPObjects is Create's steps after the run's two policies: the Services, their address check, the
// server's two policies, its Secret and its two pods, built and held. Each ordinal object it creates is appended
// to made, with its UID, as soon as it exists.
func (d *Driver) createMCPObjects(ctx context.Context, ns string, spec runner.MCPSandboxSpec, cfg *mcpProxyConfig,
	proxyEgress []networkingv1.NetworkPolicyEgressRule, cpPin *corev1.HostAlias, made *[]mcpMade,
) (runner.MCPSandbox, *mcpPending, error) {
	id := spec.ID
	proxySvc, err := d.ensureMCPService(ctx, ns, mcpService(ns, mcpProxySvcName(id.RunID, id.Rank), id, componentMCPProxy, mcpProxyServicePorts(cfg.relayPort), spec.Labels), id, componentMCPProxy)
	if err != nil {
		return runner.MCPSandbox{}, nil, err
	}
	hostSvc, err := d.ensureMCPService(ctx, ns, mcpService(ns, mcpHostSvcName(id.RunID, id.Rank), id, componentMCP, mcpHostServicePorts(), spec.Labels), id, componentMCP)
	if err != nil {
		return runner.MCPSandbox{}, nil, err
	}
	for _, a := range []struct {
		svc  *corev1.Service
		port int32
	}{{proxySvc, cfg.relayPort}, {hostSvc, mcpHostPort}} {
		addr, perr := netip.ParseAddr(a.svc.Spec.ClusterIP)
		if perr != nil || !proxy.RelayAddrOK(netip.AddrPortFrom(addr, uint16(a.port))) {
			return runner.MCPSandbox{}, nil, fmt.Errorf("%w: %s; an MCP server's sandbox needs a Service address that is not loopback, unspecified, multicast or link-local", errMCPServiceAddress, a.svc.Spec.ClusterIP)
		}
	}
	// The server's own policies, made fresh: no pod of the ordinal exists (Create checked), so none goes unheld.
	nps := d.clientset.NetworkingV1().NetworkPolicies(ns)
	for _, np := range []*networkingv1.NetworkPolicy{mcpPodPolicy(ns, id, spec.Labels), mcpProxyPolicy(ns, id, cfg.relayPort, proxyEgress, spec.Labels)} {
		if err := nps.Delete(ctx, np.Name, metav1.DeleteOptions{}); err != nil && !isNotFound(err) {
			return runner.MCPSandbox{}, nil, fmt.Errorf("k8s: delete the old NetworkPolicy %s: %w", np.Name, err)
		}
		created, err := nps.Create(ctx, np, metav1.CreateOptions{})
		if err != nil {
			return runner.MCPSandbox{}, nil, fmt.Errorf("k8s: create the NetworkPolicy %s: %w", np.Name, err)
		}
		*made = append(*made, mcpMade{kind: "NetworkPolicy", name: np.Name, uid: created.UID})
	}
	cfgJSON, err := cfg.encode(hostSvc.Spec.ClusterIP)
	if err != nil {
		return runner.MCPSandbox{}, nil, err
	}
	data := map[string][]byte{proxyConfigSecretKey: cfgJSON, mcpSecretPresentKey: []byte("1")}
	for k, v := range spec.SecretEnv {
		data[secretEnvDataKey(k)] = []byte(v)
	}
	for k, v := range managedFileSecretData(spec.ManagedFiles) {
		data[k] = v
	}
	secrets := d.clientset.CoreV1().Secrets(ns)
	if err := secrets.Delete(ctx, mcpSecretName(id), metav1.DeleteOptions{}); err != nil && !isNotFound(err) {
		return runner.MCPSandbox{}, nil, fmt.Errorf("k8s: delete the MCP server's old Secret: %w", err)
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: mcpSecretName(id), Namespace: ns, Labels: mcpLabels(id.RunID, id.Ordinal, componentMCPProxy, spec.Labels)},
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
	createdSec, err := secrets.Create(ctx, sec, metav1.CreateOptions{})
	if err != nil {
		return runner.MCPSandbox{}, nil, fmt.Errorf("k8s: create the MCP server's Secret: %w", err)
	}
	*made = append(*made, mcpMade{kind: "Secret", name: sec.Name, uid: createdSec.UID})
	proxyPod, err := d.buildMCPProxyPod(ns, spec, cfg.controlPlaneURL, cpPin)
	if err != nil {
		return runner.MCPSandbox{}, nil, err
	}
	mcpPod, err := d.buildMCPPod(ctx, ns, spec, proxySvc.Spec.ClusterIP)
	if err != nil {
		return runner.MCPSandbox{}, nil, err
	}
	pending := &mcpPending{id: id, ns: ns, proxyPod: proxyPod, mcpPod: mcpPod, proxySvc: proxySvc, hostSvc: hostSvc, notifyWaiting: spec.NotifyWaiting}
	relay := net.JoinHostPort(proxySvc.Spec.ClusterIP, strconv.Itoa(int(cfg.relayPort)))
	return runner.MCPSandbox{ID: id, RelayAddr: relay}, pending, nil
}

// ensureMCPService creates svc, or reuses the Service of its name when that one is ours (a restart keeps the relay
// address), with its slice emptied: it may still name an old pod.
func (d *Driver) ensureMCPService(ctx context.Context, ns string, svc *corev1.Service, id runner.MCPSandboxID, component string) (*corev1.Service, error) {
	services := d.clientset.CoreV1().Services(ns)
	created, err := services.Create(ctx, svc, metav1.CreateOptions{})
	if err == nil {
		if created.Spec.ClusterIP == "" || created.Spec.ClusterIP == corev1.ClusterIPNone {
			return nil, fmt.Errorf("k8s: the MCP Service %s has no ClusterIP", svc.Name)
		}
		return created, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("k8s: create the MCP Service %s: %w", svc.Name, err)
	}
	got, err := services.Get(ctx, svc.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: read the MCP Service %s: %w", svc.Name, err)
	}
	if !mcpServiceOurs(got, id, component) {
		return nil, fmt.Errorf("%w: %s", errMCPServiceNotOurs, svc.Name)
	}
	if err := d.emptyMCPSlices(ctx, ns, got.Name); err != nil {
		return nil, err
	}
	return got, nil
}

// StartMCPSandbox creates the MCP proxy pod, waits for it to be Ready and points the proxy Service at it, then
// does the same for the MCP pod and the host Service, both waits under one start deadline. Only the process that
// created the sandbox holds its pods, once; any other start is errMCPNotCreated. The control plane starts each
// created sandbox once: two Starts of one Create at the same time are not ordered against each other. The
// NetworkPolicy check is made again at entry and before each pod create, and the run's deny-all policy is made
// again before each, so a pod created after a kill on another replica still has no traffic. A failure removes
// the pods this call made; the policies and the Secret stay for the kill.
func (d *Driver) StartMCPSandbox(ctx context.Context, id runner.MCPSandboxID) error {
	key := mcpKey{id.RunID, id.Ordinal}
	v, ok := d.mcpPending.Load(key)
	if !ok {
		return mcpNotCreated(id)
	}
	e := v.(*mcpPending)
	defer d.mcpPending.CompareAndDelete(key, e)
	if err := cmp.Or(d.mcpNetPolRefusal(e.ns), d.mcpClassRefusal(e.ns, e.id.Class)); err != nil {
		return err
	}
	clock := d.newStartClock()
	if err := d.createMCPPodOf(ctx, e, e.proxyPod, componentMCPProxy, &e.proxyUID); err != nil {
		return err
	}
	if _, err := d.waitPodIP(ctx, clock, e.ns, e.proxyPod.Name, e.notifyWaiting); err != nil {
		return d.cleanup(ctx, e, fmt.Errorf("k8s: the MCP proxy pod never became ready: %w", err))
	}
	proxyPod, err := d.readPod(ctx, e.ns, e.proxyPod.Name)
	if err == nil && (proxyPod.DeletionTimestamp != nil || !containerReady(proxyPod, proxyContainerName)) {
		err = fmt.Errorf("k8s: the MCP proxy pod %s is no longer ready", e.proxyPod.Name)
	}
	if err != nil {
		return d.cleanup(ctx, e, err)
	}
	if err := d.writeMCPSlice(ctx, e, e.proxySvc, proxyPod); err != nil {
		return err
	}
	if err := d.createMCPPodOf(ctx, e, e.mcpPod, componentMCP, &e.mcpUID); err != nil {
		return err
	}
	mcpPod, err := d.waitMCPPod(ctx, clock, e.ns, e.mcpPod.Name, e.notifyWaiting)
	if err != nil {
		return d.cleanup(ctx, e, fmt.Errorf("k8s: the MCP server never became ready: %w", err))
	}
	return d.writeMCPSlice(ctx, e, e.hostSvc, mcpPod)
}

// containerReady reports whether pod's container name reads Ready.
func containerReady(pod *corev1.Pod, name string) bool {
	i := slices.IndexFunc(pod.Status.ContainerStatuses, func(cs corev1.ContainerStatus) bool { return cs.Name == name })
	return i >= 0 && pod.Status.ContainerStatuses[i].Ready
}

// createMCPPodOf creates one of e's pods under e.mu: refused once e is ended, or when the namespace's NetworkPolicy
// is no longer proven; the run's deny-all policy is made again first. It records the pod's UID in uid.
func (d *Driver) createMCPPodOf(ctx context.Context, e *mcpPending, pod *corev1.Pod, component string, uid *k8stypes.UID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ended {
		return mcpNotCreated(e.id)
	}
	if err := cmp.Or(d.mcpNetPolRefusal(e.ns), d.mcpClassRefusal(e.ns, e.id.Class)); err != nil {
		return d.cleanupLocked(ctx, e, err)
	}
	if _, err := d.clientset.NetworkingV1().NetworkPolicies(e.ns).Create(ctx, e.deny, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return d.cleanupLocked(ctx, e, fmt.Errorf("k8s: create the NetworkPolicy %s: %w", e.deny.Name, err))
	}
	created, err := d.createPod(ctx, e.id.RunID, component, pod)
	if err != nil {
		return d.cleanupLocked(ctx, e, fmt.Errorf("k8s: create the MCP pod %s: %w", pod.Name, err))
	}
	*uid = created.UID
	return nil
}

// writeMCPSlice points svc's slice at pod's address of svc's family, under e.mu: refused once e is ended.
func (d *Driver) writeMCPSlice(ctx context.Context, e *mcpPending, svc *corev1.Service, pod *corev1.Pod) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ended {
		return mcpNotCreated(e.id)
	}
	if err := d.writeMCPEndpoints(ctx, e.ns, svc, podIPOfFamily(pod, addressFamily(svc.Spec.ClusterIP))); err != nil {
		return d.cleanupLocked(ctx, e, err)
	}
	return nil
}

// cleanup is cleanupLocked for a failure found outside e.mu.
func (d *Driver) cleanup(ctx context.Context, e *mcpPending, err error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return d.cleanupLocked(ctx, e, err)
}

// cleanupLocked is a failed Start's cleanup; it runs with e.mu held and never takes it. Once e is ended it does
// nothing: the end owns the cleanup. Otherwise, on its own bounded clock, it empties both slices and then deletes
// each pod this Start created, by its UID. A slice it cannot empty keeps the pods, as a kill keeps them: the kill
// that ends the row removes them. It returns err.
func (d *Driver) cleanupLocked(ctx context.Context, e *mcpPending, err error) error {
	if e.ended {
		return mcpNotCreated(e.id)
	}
	cctx, cancel := d.cleanupCtx(ctx)
	defer cancel()
	if serr := d.emptyMCPSlices(cctx, e.ns, e.proxySvc.Name, e.hostSvc.Name); serr != nil {
		return errors.Join(err, serr)
	}
	var errs []error
	for _, p := range []struct {
		name string
		uid  k8stypes.UID
	}{{e.mcpPod.Name, e.mcpUID}, {e.proxyPod.Name, e.proxyUID}} {
		if derr := d.deleteMCPPodByUID(cctx, e.ns, p.name, p.uid); derr != nil {
			errs = append(errs, derr)
		}
	}
	return errors.Join(append([]error{err}, errs...)...)
}

// mcpPodStartState reads one poll of the MCP pod: ready once the mcp container is Ready and the pod has an
// address; an error once waiting cannot help. Init containers may end, with exit code 0 only.
func mcpPodStartState(pod *corev1.Pod) (ready bool, err error) {
	if pod.DeletionTimestamp != nil {
		return false, fmt.Errorf("k8s: the MCP pod %s was deleted before the server was ready", pod.Name)
	}
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return false, fmt.Errorf("k8s: the MCP pod %s ended before the server was ready: %s", pod.Name, failureDetail(pod))
	}
	for _, cs := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if w := cs.State.Waiting; w != nil && terminalWaitingReasons[w.Reason] {
			return false, fmt.Errorf("k8s: MCP pod container stuck waiting (%s): %s: %s", w.Reason, cs.Name, w.Message)
		}
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return false, fmt.Errorf("k8s: MCP pod init container %s failed (exit code %d, %s): %s", cs.Name, t.ExitCode, t.Reason, t.Message)
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != mcpContainerName {
			continue
		}
		if t := cs.State.Terminated; t != nil {
			return false, fmt.Errorf("k8s: the MCP server container exited before it was ready (exit code %d, %s): %s", t.ExitCode, t.Reason, t.Message)
		}
		return cs.Ready && pod.Status.PodIP != "", nil
	}
	return false, nil
}

// waitMCPPod polls the MCP pod until mcpPodStartState reports it ready, under clock: the one start deadline
// the proxy pod's wait has already been spending. It reports a pull of the server's image as
// waitContainerRunning does, and returns the pod as last read.
func (d *Driver) waitMCPPod(ctx context.Context, clock *startClock, ns, name string, onWaiting func(string)) (*corev1.Pod, error) {
	var lastPod *corev1.Pod
	var lastGetErr error
	var lastReason string
	var pulls pullWatch
	b := d.podBell(ns, name)
	defer b.stop()
	err := clock.poll(ctx, b, func(pollCtx context.Context) (bool, bool, error) {
		pod, gerr := d.readPod(pollCtx, ns, name)
		if tolerateGetError(gerr, &lastGetErr) {
			return false, false, nil
		}
		if gerr != nil {
			return false, false, gerr
		}
		lastPod = pod
		room := clock.observe(pod)
		reason := waitingReason(pod)
		if pulling := d.pullingDetail(pollCtx, pod, mcpContainerName, &pulls); pulling != "" {
			reason = pulling
		}
		if reason != lastReason {
			lastReason = reason
			if onWaiting != nil {
				onWaiting(reason)
			}
		}
		ready, err := mcpPodStartState(pod)
		return ready, room, err
	})
	if errors.Is(err, context.DeadlineExceeded) && lastPod != nil {
		if why := cmp.Or(waitingDetail(lastPod), podStuckReason(lastPod)); why != "" {
			return nil, fmt.Errorf("%w (%s)", err, why)
		}
	}
	if err != nil {
		return nil, withLastGetError(err, lastGetErr)
	}
	return lastPod, nil
}

// KillMCPSandbox ends the server's sandbox: no Start of this process goes on, its slices name no pod, its two pods
// go and are waited out, then its Secret and its two policies. An error at any step returns before the next, so
// a pod is never left without its policies (H3). The Services, the relay policy and the deny-all policy stay. An
// id whose rank is out of range is refused before any step.
func (d *Driver) KillMCPSandbox(ctx context.Context, id runner.MCPSandboxID) error {
	if d.runnerMode() {
		return nil // a runner makes no MCP sandbox
	}
	if !mcpRankOK(id) {
		return mcpRankRefusal(id) // its slices cannot be named, so none of it goes
	}
	ns := d.defaultNamespace()
	d.endMCPPending(id.RunID, id.Ordinal)
	if err := d.emptyMCPSlices(ctx, ns, mcpProxySvcName(id.RunID, id.Rank), mcpHostSvcName(id.RunID, id.Rank)); err != nil {
		return err
	}
	if err := d.killMCPPods(ctx, ns, mcpPodsSelector(id.RunID, id.Ordinal)); err != nil {
		return err
	}
	if err := d.clientset.CoreV1().Secrets(ns).Delete(ctx, mcpSecretName(id), metav1.DeleteOptions{}); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: delete the MCP server's Secret: %w", err)
	}
	nps := d.clientset.NetworkingV1().NetworkPolicies(ns)
	for _, name := range []string{mcpNetPolName(id), mcpProxyNetPolName(id)} {
		if err := nps.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !isNotFound(err) {
			return fmt.Errorf("k8s: delete the NetworkPolicy %s: %w", name, err)
		}
	}
	return nil
}

// KillRunMCPSandboxes is KillMCPSandbox for every MCP sandbox of the run, found by label: never the relay policy,
// the deny-all policy, a Service, or an agent or proxy object.
func (d *Driver) KillRunMCPSandboxes(ctx context.Context, runID uuid.UUID) error {
	if d.runnerMode() {
		return nil
	}
	ns := d.defaultNamespace()
	d.endMCPPending(runID, -1)
	if err := d.emptyMCPSlices(ctx, ns, mcpSliceNames(runID, false)...); err != nil {
		return err
	}
	if err := d.killMCPPods(ctx, ns, mcpPodsSelector(runID, -1)); err != nil {
		return err
	}
	run := labelRun + "=" + runID.String() + ","
	if err := d.clientset.CoreV1().Secrets(ns).DeleteCollection(ctx, metav1.DeleteOptions{},
		metav1.ListOptions{LabelSelector: run + labelComponent + "=" + componentMCPProxy}); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: delete the run's MCP Secrets: %w", err)
	}
	if err := d.clientset.NetworkingV1().NetworkPolicies(ns).DeleteCollection(ctx, metav1.DeleteOptions{},
		metav1.ListOptions{LabelSelector: run + labelComponent + " in (" + componentMCP + "," + componentMCPProxy + ")"}); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: delete the run's MCP NetworkPolicies: %w", err)
	}
	return nil
}

// killMCPPods deletes the pods sel selects with their own grace (an MCP proxy flushes its buffered decisions on
// SIGTERM) and waits until they are gone, up to mcpKillBound.
func (d *Driver) killMCPPods(ctx context.Context, ns, sel string) error {
	listOpts := metav1.ListOptions{LabelSelector: sel}
	if err := d.clientset.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, listOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: delete the MCP pods: %w", err)
	}
	if err := d.waitPodsGone(ctx, ns, listOpts, mcpKillBound); err != nil {
		if cerr := d.stopConfirming(ctx, err, func() ([]corev1.Pod, error) {
			pods, lerr := d.clientset.CoreV1().Pods(ns).List(ctx, listOpts)
			if lerr != nil {
				return nil, lerr
			}
			return pods.Items, nil
		}); cerr != nil {
			return cerr
		}
		return fmt.Errorf("k8s: waiting for the MCP pods to terminate: %w", err)
	}
	return nil
}

// StopMCPProxies stops every MCP proxy of agentRef's run, each with its own grace so it flushes its last
// decisions, and waits for them to go. A slice it cannot empty is logged: a cut never waits on an EndpointSlice
// write. The MCP pods stay; with no proxy, their policies let them reach nothing.
func (d *Driver) StopMCPProxies(ctx context.Context, agentRef string) error {
	if d.runnerMode() {
		return nil
	}
	runID, err := runIDFromAgentPodName(agentRef)
	if err != nil {
		return err
	}
	ns := d.defaultNamespace()
	listOpts := metav1.ListOptions{LabelSelector: labelRun + "=" + runID.String() + "," + labelComponent + "=" + componentMCPProxy}
	pods, err := d.clientset.CoreV1().Pods(ns).List(ctx, listOpts)
	if err != nil {
		return fmt.Errorf("k8s: list the run's MCP proxies: %w", err)
	}
	if len(pods.Items) == 0 {
		return nil
	}
	if serr := d.emptyMCPSlices(ctx, ns, mcpSliceNames(runID, true)...); serr != nil {
		slog.Warn("wardynd: k8s substrate: could not empty an MCP proxy's EndpointSlice before its stop", slog.String("run_id", runID.String()), slog.Any("err", serr))
	}
	var errs []error
	for i := range pods.Items {
		p := &pods.Items[i]
		if derr := d.clientset.CoreV1().Pods(ns).Delete(ctx, p.Name, metav1.DeleteOptions{}); derr != nil && !isNotFound(derr) {
			errs = append(errs, fmt.Errorf("k8s: stop the MCP proxy %s: %w", p.Name, derr))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return d.waitPodsGone(ctx, ns, listOpts, mcpKillBound)
}

// MCPSandboxStatus reads the server's two pods and writes nothing. The sandbox is live only while both are
// there, not being deleted and Running, and its proxy reads Ready: a cut removes the proxy, so a cut sandbox
// reads as dead.
func (d *Driver) MCPSandboxStatus(ctx context.Context, id runner.MCPSandboxID) (runner.MCPSandbox, error) {
	sb := runner.MCPSandbox{ID: id}
	if d.runnerMode() {
		return sb, nil
	}
	ns := d.defaultNamespace()
	for _, p := range []struct {
		name, ready string
	}{{mcpProxyPodName(id), proxyContainerName}, {mcpPodName(id), ""}} {
		pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, p.name, metav1.GetOptions{})
		if isNotFound(err) {
			return sb, nil
		}
		if err != nil {
			return sb, fmt.Errorf("k8s: read the MCP pod %s: %w", p.name, err)
		}
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || (p.ready != "" && !containerReady(pod, p.ready)) {
			return sb, nil
		}
	}
	sb.Live = true
	return sb, nil
}

// teardownMCPFirst is teardown's MCP step before the pods go: no Start of this process goes on, and when the run
// has MCP objects their EndpointSlices go, so no slice names a pod being deleted. It reports whether the run has
// MCP objects. A failed slice delete is logged and teardown goes on: the run's own slice delete is the backstop.
func (d *Driver) teardownMCPFirst(ctx context.Context, ns string, runID uuid.UUID) bool {
	d.endMCPPending(runID, -1)
	if !d.runHasMCP(ctx, ns, runID) {
		return false
	}
	err := d.clientset.DiscoveryV1().EndpointSlices(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{
		LabelSelector: labelRun + "=" + runID.String() + "," + labelComponent + " in (" + componentMCP + "," + componentMCPProxy + ")",
	})
	if err != nil && !isNotFound(err) {
		slog.Warn("wardynd: k8s substrate: teardown could not delete the run's MCP EndpointSlices before its pods", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	return true
}

// runHasMCP reports whether the run has MCP objects: its relay policy or its deny-all policy, which Create makes
// before any other MCP object and teardown deletes last. A failed list reads as true: every MCP step of teardown
// tolerates objects that are not there.
func (d *Driver) runHasMCP(ctx context.Context, ns string, runID uuid.UUID) bool {
	list, err := d.clientset.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labelRun + "=" + runID.String() + "," + labelComponent + " in (" + componentMCPRelay + "," + componentMCPDeny + ")",
	})
	if err != nil {
		slog.Warn("wardynd: k8s substrate: could not tell whether the run has MCP sandboxes; teardown removes them as if it had", slog.String("run_id", runID.String()), slog.Any("err", err))
		return true
	}
	return len(list.Items) > 0
}

// deleteMCPServices deletes the run's MCP Services by name, for every rank. Their slices go with the run's.
// A refusal is handled as the run's own Service delete is: with keep off, a 403 is logged and teardown goes on
// only when the Service then reads as gone. A Service the Role will not let this server read may remain.
func (d *Driver) deleteMCPServices(ctx context.Context, ns string, runID uuid.UUID) error {
	services := d.clientset.CoreV1().Services(ns)
	for n := range runner.MCPSandboxMax {
		for _, name := range []string{mcpProxySvcName(runID, n), mcpHostSvcName(runID, n)} {
			err := services.Delete(ctx, name, metav1.DeleteOptions{})
			if err == nil || isNotFound(err) {
				continue
			}
			if !d.keepOn() && apierrors.IsForbidden(err) {
				if _, gerr := services.Get(ctx, name, metav1.GetOptions{}); isNotFound(gerr) {
					slog.Warn("wardynd: k8s substrate: teardown could not delete an MCP Service: the runs Role lacks the per-run Service verbs",
						slog.String("namespace", ns), slog.String("service", name), slog.String("error", err.Error()))
					continue
				}
			}
			return fmt.Errorf("delete the MCP Service %s: %w", name, err)
		}
	}
	return nil
}
