// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// proxyStartWatch/proxyStartWatchInterval bound how long startProxy waits to
// see whether a just-started proxy stays up, versus exiting right back out
// because it refused its own rendered config. Kept short: this sits on the
// create-latency path for every run, and a HEALTHY proxy reaches a STABLE
// Running well inside it — the watch exists to catch the FAST config-load
// failure, not to babysit a slow one.
//
// proxyStartSettle is how long Running must have HELD before the watch trusts
// it (Driver.proxySettle's production value, set by New()). Docker flips
// container.State.Running to true the INSTANT ContainerStart returns — well
// before the sidecar's own process has read and decoded its config. Against a
// real daemon, a real wardyn-proxy given an unknown config key was observed
// dying 47-451ms after that first Running sighting, and a watch that returned
// on the FIRST Running observation (no settle check) caught that failure only
// ~2/10 times. Any exit inside the settle window is reported with the SAME
// fixed cause string below: from the driver's side, a proxy that never
// stayed up long enough to matter IS a config-load failure, whatever
// actually killed it.
//
// The settle window is measured from max(the container's own StartedAt, the
// watch's own start), never from StartedAt alone: a daemon whose clock lags
// the host's can report a StartedAt already several seconds in the past on
// the very FIRST inspect, which would let that inspect look already settled.
// See proxySettleSince.
const (
	proxyStartWatch         = 3 * time.Second
	proxyStartWatchInterval = 200 * time.Millisecond
	proxyStartSettle        = 1 * time.Second
)

// proxyReadyWait bounds how long startProxy waits for a started proxy to print proxy.ReadyMarker, which it does
// once it has loaded its config and bound its listener. The wait ends at once when the proxy exits first
// (it refused its own config: a strict-decode error, an unreadable MITM key, ...), so this bound is only
// ever spent on a proxy that stays up and never says it is listening. proxyExitPoll is how often the exit
// code is read after the stream ended.
const (
	proxyReadyWait = 10 * time.Second
	proxyExitPoll  = 100 * time.Millisecond
	proxyExitLook  = 3 * time.Second
)

// proxyConfigStdinEnv tells the proxy sidecar its config arrives on stdin:
// the rendered config (run token, per-run MITM CA key, upstream-proxy
// credential) is written there once at start and lives only in the proxy's
// memory, so neither the container's config nor its environment holds it.
const proxyConfigStdinEnv = "WARDYN_PROXY_CONFIG_STDIN"

// proxyConfigWriteTimeout bounds the stdin write of the config to a proxy.
const proxyConfigWriteTimeout = 30 * time.Second

var _ runner.ProxyReviver = (*Driver)(nil)
var _ runner.ProxyReviverHashed = (*Driver)(nil)
var _ runner.SandboxStarter = (*Driver)(nil)

// proxyPrep is the part of a proxy's start that can fail before any container is touched: its hosts
// entries (the relay's, on a runner) and its config with the runner's trusted CA and upstream proxy in.
type proxyPrep struct {
	extraHosts []string
	cfgJSON    []byte
	// localModelPorts are the laptop local model ports the relay serves this proxy once it runs.
	localModelPorts []uint16
	// allowedPeers says cfgJSON carries allowed_peers (Config.ProxyServesAnyPeer off).
	allowedPeers bool
	// image, when set, is the one read of the proxy image a create made and checked (needs): the sidecar starts on
	// it. Empty, startProxy reads the current image itself.
	image string
	// needs is what cfgJSON needs of the image the sidecar starts on (proxyImageNeeds); that image is checked.
	needs proxyImageNeeds
}

// prepareProxy computes runID's proxyPrep from the control plane's cfgJSON, marked vm for a desktop VM
// (the driver starts its network relay, startVMNet, as the proxy's only client). ReplaceProxy runs it before
// it removes the running proxy, so a refused relay, a failed subnet read or an unusable CA or upstream
// proxy keeps that proxy rather than costing it. The decision sink's key is not part of it: Succeed
// refuses while the old proxy's producer is unsettled, so startProxy takes it after the remove.
func (d *Driver) prepareProxy(ctx context.Context, runID uuid.UUID, cfgJSON []byte, vm bool) (proxyPrep, error) {
	hosts := []string{"host.docker.internal:host-gateway"}
	if d.cfg.ControlPlaneRelay != nil {
		name, target, err := d.relayHostsEntry(cfgJSON)
		if err != nil {
			return proxyPrep{}, err
		}
		if err := d.checkRelayOutsideRunSubnet(ctx, runID, target); err != nil {
			return proxyPrep{}, err
		}
		hosts = []string{"host.docker.internal:" + target, name + ":" + target}
	}
	hosts = append(hosts, d.cfg.TestProxyExtraHosts...) // empty outside tests (New)
	cfgJSON, err := runner.WithTrustedCA(cfgJSON, d.cfg.TrustedCAPEM)
	if err != nil {
		return proxyPrep{}, err
	}
	if cfgJSON, err = withUpstreamProxy(cfgJSON, d.cfg.UpstreamProxyURL); err != nil {
		return proxyPrep{}, err
	}
	// The port rule on, and the relay's two-stage CONNECT and refusal reports honoured
	// (proxy.Config.VM): set here, where the relay is known, and taken off any other run's
	// config, so a control plane never puts a container's proxy into VM mode.
	if vm {
		cfgJSON, err = runner.WithProxyConfigKeys(cfgJSON, map[string]any{"vm": true})
	} else {
		cfgJSON, err = withoutProxyConfigKey(cfgJSON, "vm")
	}
	if err != nil {
		return proxyPrep{}, err
	}
	cfgJSON, modelPorts, err := d.withRunnerLocalModels(cfgJSON)
	if err != nil {
		return proxyPrep{}, err
	}
	if !d.cfg.ProxyServesAnyPeer {
		subnets, err := d.runSubnets(ctx, runID)
		if err != nil {
			return proxyPrep{}, err
		}
		if len(subnets) == 0 {
			return proxyPrep{}, fmt.Errorf("docker: the run's network %s has no subnet to serve", internalNetName(runID))
		}
		if cfgJSON, err = runner.WithProxyConfigKeys(cfgJSON, map[string]any{"allowed_peers": subnets}); err != nil {
			return proxyPrep{}, err
		}
	}
	return proxyPrep{extraHosts: hosts, cfgJSON: cfgJSON, localModelPorts: modelPorts, allowedPeers: !d.cfg.ProxyServesAnyPeer,
		needs: proxyConfigNeeds(cfgJSON)}, nil
}

// EnvProxySandboxPeersOnly is the inverse of Config.ProxyServesAnyPeer: on unless set off.
const EnvProxySandboxPeersOnly = "WARDYN_DOCKER_PROXY_SANDBOX_PEERS_ONLY"

// ProxyServesAnyPeerFromEnv is Config.ProxyServesAnyPeer from EnvProxySandboxPeersOnly, which defaults
// on; a value that is not a boolean exits 2 naming it. It logs the switch's state, so call it once at boot.
func ProxyServesAnyPeerFromEnv() bool {
	on := cliutil.EnvBool(EnvProxySandboxPeersOnly, true)
	slog.Info("docker: run proxy peers", EnvProxySandboxPeersOnly, on)
	return !on
}

// ProxyPeersOnlyByDefaultFromEnv is Config.ProxyPeersOnlyByDefault: EnvProxySandboxPeersOnly unset, so
// peers-only is on by its default and not because an operator set it.
func ProxyPeersOnlyByDefaultFromEnv() bool {
	return strings.TrimSpace(os.Getenv(EnvProxySandboxPeersOnly)) == ""
}

// runSubnets are the subnets of runID's own network.
func (d *Driver) runSubnets(ctx context.Context, runID uuid.UUID) ([]netip.Prefix, error) {
	name := internalNetName(runID)
	insp, err := d.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("docker: inspect the run's network %s: %w", name, err)
	}
	var out []netip.Prefix
	for _, c := range insp.Network.IPAM.Config {
		if c.Subnet.IsValid() {
			out = append(out, c.Subnet)
		}
	}
	return out, nil
}

// startProxy starts runID's proxy on the current proxy image (startProxyOn). An image that refuses
// allowed_peers at config load is older than this runner. With peers-only on only by default
// (Config.ProxyPeersOnlyByDefault) that proxy is removed and started again without them, so it serves
// any peer as it did before peers-only; otherwise the refusal stands. The refusal comes before the
// proxy serves anything: on create no agent exists yet, and on revive the agent has no proxy until this
// returns.
//
// It also answers proxy.ConfigSHA256 of the bytes written to the proxy that started: the retry's
// when the first attempt was refused.
func (d *Driver) startProxy(ctx context.Context, runID uuid.UUID, labels map[string]string, env []string, prep proxyPrep, ip netip.Addr) (string, string, error) {
	image, launch := d.proxyImagePair(ctx, prep.image)
	if err := d.checkProxyImage(image, prep.needs); err != nil {
		return "", "", err
	}
	id, sum, err := d.startProxyOn(ctx, launch, runID, labels, env, prep, ip)
	var refused *refusedSettingError
	switch {
	case err == nil:
		if prep.allowedPeers {
			d.notePeersOnly(image, false)
		}
		return id, sum, nil
	case !prep.allowedPeers || !d.cfg.ProxyPeersOnlyByDefault || !errors.As(err, &refused) || refused.setting != "allowed_peers":
		return id, "", err
	}
	// The container that refused, by its id, and the key it was started with: a proxy started under the name since
	// is not it.
	if err := d.removeProxyAt(ctx, runID, id, refused.producer); err != nil {
		return "", "", fmt.Errorf("docker: remove the proxy that refused allowed_peers: %w", err)
	}
	if prep.cfgJSON, err = withoutProxyConfigKey(prep.cfgJSON, "allowed_peers"); err != nil {
		return "", "", err
	}
	prep.allowedPeers = false
	if id, sum, err = d.startProxyOn(ctx, launch, runID, labels, env, prep, ip); err != nil {
		return id, "", err
	}
	d.notePeersOnly(image, true)
	return id, sum, nil
}

// notePeersOnly records whether image's proxy just took allowed_peers or, fellBack, refused them and
// serves any peer: a warning the first time an image falls back, and Config.PeersOnlyFallback on each change.
func (d *Driver) notePeersOnly(image string, fellBack bool) {
	d.peersMu.Lock()
	defer d.peersMu.Unlock()
	cur := ""
	if fellBack {
		cur = image
		if !d.peersWarned[image] {
			if d.peersWarned == nil {
				d.peersWarned = map[string]bool{}
			}
			d.peersWarned[image] = true
			slog.Warn("docker: peers-only not in effect: the organisation's proxy image is older than this runner and refused allowed_peers, "+
				"so its run proxies serve any peer until the organisation is upgraded; set "+EnvProxySandboxPeersOnly+"=true to refuse those runs instead",
				"image", image)
		}
	}
	if cur != d.peersFallback {
		d.peersFallback = cur
		if d.cfg.PeersOnlyFallback != nil {
			d.cfg.PeersOnlyFallback(cur)
		}
	}
}

// startProxyWithMAC creates the wardyn-proxy sidecar for runID from image on the per-run
// network, joins it to the control-plane-facing network, starts it and hands
// it prep's config on stdin. ip, when valid, is the address it must take on the
// per-run network (the one the agent's hosts entry pins), and mac, when set, its
// MAC address there (startProxyOn). On any failure it removes what it created; a
// failed create or start is a proxyStepError. It answers the container id and the
// hash of the config written to it (startWithConfig). On a runner the container
// carries its sink key's hash (labelSinkKey).
func (d *Driver) startProxyWithMAC(ctx context.Context, image string, runID uuid.UUID, labels map[string]string, env []string, prep proxyPrep, ip netip.Addr, mac network.HardwareAddr) (string, string, error) {
	cfgJSON := prep.cfgJSON
	cfg := &container.Config{
		Image:    image,
		Hostname: "wardyn-proxy",
		Labels:   labels,
		Env:      env,
		// stdin is the config's only way in: open, and closed for good once
		// the one write below detaches, so a later start of this container
		// reads nothing and the proxy exits non-zero.
		OpenStdin: true,
		StdinOnce: true,
	}
	if d.cfg.ProxyBinaryHostPath != "" {
		cfg.Entrypoint = []string{"/usr/local/bin/wardyn-proxy"}
	}
	if len(d.cfg.ProxyCmd) > 0 {
		cfg.Cmd = d.cfg.ProxyCmd
	}
	host := &container.HostConfig{
		// Proxy attaches to the internal net at create; it is NOT NetworkMode
		// none — it must bridge out via the wardyn-internal network joined
		// below. Hardened the same way as the agent.
		NetworkMode:    container.NetworkMode(internalNetName(runID)),
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		ReadonlyRootfs: false,
		Tmpfs:          map[string]string{"/tmp": "rw,nosuid,nodev,noexec,size=64m"},
		AutoRemove:     false,
		// Never restarted by the daemon: a restart would re-run it with no
		// config (stdin is gone), and only the control plane starts a proxy.
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		// Map host.docker.internal to the docker host gateway so the brokered
		// control-plane forward can reach a wardynd running on the host in
		// host mode. Docker Desktop injects this alias automatically; native
		// docker needs the explicit mapping. Scoped to the proxy and
		// consulted ONLY by the trusted forward path, never by the agent's
		// policy-governed egress (still denies host IPs via the private-IP
		// guard) — general egress is NOT broadened. On a runner both this name
		// and the control-plane name map to the relay's target below, so the
		// proxy's control-plane clamp covers the one address either resolves to.
		ExtraHosts: prep.extraHosts,
		// SECURITY: the proxy only relays HTTP, so a tight resource envelope
		// still leaves ample headroom while bounding a compromised proxy: its
		// own PID cap (fork-bomb guard) and a modest memory cap (MemorySwap
		// pinned so the cap isn't silently doubled via swap).
		Resources: proxyResources(runner.ConfigHasAzureGates(cfgJSON)),
	}
	if d.cfg.ProxyBinaryHostPath != "" {
		host.Binds = []string{d.cfg.ProxyBinaryHostPath + ":/usr/local/bin/wardyn-proxy:ro"}
	}
	cfgJSON, producer, err := d.runnerSinkConfig(runID, cfgJSON)
	if err != nil {
		return "", "", err
	}
	if producer != "" {
		cfg.Labels = maps.Clone(cfg.Labels)
		if cfg.Labels == nil {
			cfg.Labels = map[string]string{}
		}
		cfg.Labels[labelSinkKey] = producer
	}
	ep := &network.EndpointSettings{MacAddress: mac}
	if ip.IsValid() {
		ep.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: ip}
	}
	resp, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           cfg,
		HostConfig:       host,
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{internalNetName(runID): ep}},
		Name:             proxyContainerName(runID),
	})
	if err != nil {
		err = fmt.Errorf("docker: create proxy: %w", &proxyStepError{step: "create", err: err})
		// No proxy runs under the new key: settle it now, once and by that key, for the sink refuses the run's next
		// key, the one a retry starts with, while this one is the run's producer. A settlement that fails is
		// errKeyUnsettled, which nothing retries.
		if producer != "" {
			if gerr := d.proxyGone(ctx, runID, producer); gerr != nil {
				err = errors.Join(err, fmt.Errorf("%w: %w", errKeyUnsettled, gerr))
			}
		}
		return "", "", err
	}
	if producer != "" {
		d.noteStarted(runID, resp.ID, producer)
	}
	// The rollback has a bound of its own: a revive reaches it under the run's lock (ReplaceProxy), and a remove
	// that never answers would hold that lock with it.
	remove := func() {
		rctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		defer cancel()
		_, _ = d.cli.ContainerRemove(rctx, resp.ID, client.ContainerRemoveOptions{Force: true})
	}
	// Connect the proxy to the control-plane-facing network so it can reach
	// the control plane. This network is the ONLY route off the per-run
	// segment, and only the proxy is on it.
	if _, err := d.cli.NetworkConnect(ctx, d.cfg.InternalNetwork, client.NetworkConnectOptions{
		Container:      resp.ID,
		EndpointConfig: &network.EndpointSettings{},
	}); err != nil {
		remove()
		return "", "", fmt.Errorf("docker: connect proxy to %s: %w", d.cfg.InternalNetwork, err)
	}
	// The run's relay link, when its MCP sandboxes made one: so every proxy this starts, a replacement included,
	// can reach them (joinRelayLink).
	if err := d.joinRelayLink(ctx, runID, resp.ID); err != nil {
		remove()
		return "", "", err
	}
	// An image that predates the ready marker never prints it: wait for it only from an image that
	// says it does, and watch such a proxy for an early exit as before.
	marker := d.proxyPrintsReadyMarker(ctx, image)
	att, sum, err := d.startWithConfig(ctx, runID, resp.ID, cfgJSON, marker)
	if err != nil {
		remove()
		var failed *proxyStepError
		if errors.As(err, &failed) {
			failed.producer = producer // startProxyOn settles it before it tries again
		}
		return "", "", err
	}
	defer att.Close()
	// Wait for the proxy's ready marker: it is printed once the listener is bound, so the agent is
	// never started into "connection refused", and a proxy that exits first (it refused its own
	// config) is named here instead of surfacing as the generic "proxy has no IP...". A proxy image
	// without the marker is only watched briefly for exiting right back out, as before.
	//
	// On a failure the container is deliberately NOT removed here: on the CreateSandbox path the
	// caller removes it after also rolling back the per-run network; on the ReplaceProxy path it
	// stays so its logs still name the cause, and the next revive removes it by the id it inspects.
	var waitErr error
	if marker {
		waitErr = d.awaitProxyReady(ctx, resp.ID, att)
	} else {
		waitErr = d.watchProxyExit(ctx, resp.ID)
	}
	if err := waitErr; err != nil {
		var notReady *proxyNotReadyError
		if errors.As(err, &notReady) {
			notReady.waits = proxyWaitsFor(d.runnerMode(), slices.Contains(env, proxy.FirstRenewGateEnv+"=1"))
		}
		var refused *refusedSettingError
		if errors.As(err, &refused) {
			refused.producer = producer // startProxy settles it when it removes this proxy
		}
		return resp.ID, "", err
	}
	// Opened only once the proxy is ready: a replacement that waits for its first token renewal, and a
	// runner's proxy that waits for its decision sink's first grant, serve nothing before that, and a
	// refused one never gets its local models, so a failed wait above has no admission to end.
	if err := d.openLocalModels(ctx, runID, resp.ID, prep.localModelPorts); err != nil {
		remove()
		return "", "", err
	}
	return resp.ID, sum, nil
}

// startWithConfig attaches to the created proxy's stdin (and stdout, when stdout is set), starts it, writes cfgJSON to
// stdin and closes it: the proxy reads its config to EOF. Attaching before the start is what
// `docker run -i` does, so no byte is written before the proxy's stdin exists, and none of its
// stdout is missed. The stream is returned open for awaitProxyReady, which reads the proxy's ready
// marker from it: the attach is the engine's own channel to the process, so it needs no host route
// to the container (none exists on Docker Desktop for Mac) and no log driver that keeps logs. The
// config's listen address is first bound to the proxy's own address on runID's per-run network (see
// listenOnRunNetwork). sum is proxy.ConfigSHA256 of exactly the bytes written, the last change to
// them, so it is what the proxy reports back once it loads them.
func (d *Driver) startWithConfig(ctx context.Context, runID uuid.UUID, id string, cfgJSON []byte, stdout bool) (att client.ContainerAttachResult, sum string, err error) {
	att, err = d.cli.ContainerAttach(ctx, id, client.ContainerAttachOptions{Stream: true, Stdin: true, Stdout: stdout})
	if err != nil {
		return att, "", fmt.Errorf("docker: attach proxy stdin: %w", err)
	}
	defer func() {
		if err != nil {
			att.Close()
		}
	}()
	if _, err = d.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return att, "", fmt.Errorf("docker: start proxy: %w", &proxyStepError{step: "start", err: err})
	}
	if cfgJSON, err = d.listenOnRunNetwork(ctx, runID, id, cfgJSON); err != nil {
		return att, "", err
	}
	sum = proxy.ConfigSHA256(cfgJSON)
	_ = att.Conn.SetWriteDeadline(time.Now().Add(proxyConfigWriteTimeout))
	if _, err = att.Conn.Write(cfgJSON); err != nil {
		return att, "", fmt.Errorf("docker: write proxy config: %w", err)
	}
	if err = att.CloseWrite(); err != nil {
		return att, "", fmt.Errorf("docker: close proxy stdin: %w", err)
	}
	return att, sum, nil
}

// listenOnRunNetwork returns cfgJSON with its listeners bound to the started proxy id's own addresses
// (bindProxyListeners). The addresses exist only once the container has started, which is why this runs
// between the start and the config write.
func (d *Driver) listenOnRunNetwork(ctx context.Context, runID uuid.UUID, id string, cfgJSON []byte) ([]byte, error) {
	return d.bindProxyListeners(ctx, runID, id, cfgJSON)
}

// proxyNotReadyMessage is what a proxy that stays up but never prints its ready marker is reported as. It
// has not exited: a proxy that exits first is a proxyConfigLoadError.
const proxyNotReadyMessage = "docker: the proxy is running but has not said it is listening"

// proxyNotReadyError is a proxy that was still running when the ready bound ran out. waits names what it
// may still be waiting for before it listens (proxyWaitsFor), "" when the runner knows of nothing.
type proxyNotReadyError struct{ tail, waits string }

func (e *proxyNotReadyError) Error() string {
	if e.waits == "" {
		return proxyNotReadyMessage + ": " + e.tail
	}
	return proxyNotReadyMessage + "; it may be waiting for " + e.waits + ": " + e.tail
}

// proxyWaitsFor is what a started proxy waits for before it listens: a runner's proxy (sink) for
// wardyn-runnerd's decision sink to grant it credit, and a replacement (renew, FirstRenewGateEnv) for its
// first run-token renewal.
func proxyWaitsFor(sink, renew bool) string {
	switch {
	case sink && renew:
		return "its first run-token renewal with the organisation, or for wardyn-runnerd's decision sink"
	case sink:
		return "wardyn-runnerd's decision sink"
	case renew:
		return "its first run-token renewal with the organisation"
	}
	return ""
}

// awaitProxyReady reads the proxy's stdout from att until proxy.ReadyMarker, for at most
// d.proxyReadyBound(). A proxy that exits first ends the stream; its exit code and log tail come back
// as the same config-load error the exit-watch gave, and one still running at the bound is a
// *proxyNotReadyError. The stream is read here and not with ContainerLogs because the attach was
// open before the start, so the marker cannot be missed whatever the log driver keeps.
func (d *Driver) awaitProxyReady(ctx context.Context, id string, att client.ContainerAttachResult) error {
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		// The proxy sets no TTY, so the stream is stdcopy-multiplexed. Anything it logs after the
		// marker is read and dropped until the caller closes att.
		_, err := stdcopy.StdCopy(pw, io.Discard, att.Reader)
		pw.CloseWithError(err)
	}()
	ready := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) == proxy.ReadyMarker {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	timer := time.NewTimer(d.proxyReadyBound())
	defer timer.Stop()
	select {
	case ok := <-ready:
		if ok {
			return nil
		}
		return d.proxyExitedBeforeReady(ctx, id)
	case <-timer.C:
		return &proxyNotReadyError{tail: d.proxyExitLogTail(ctx, id)}
	case <-ctx.Done():
		return fmt.Errorf("docker: waiting for the proxy to be ready: %w", ctx.Err())
	}
}

// proxyExitedBeforeReady names why a proxy's output ended without the marker: it exited, so its exit
// code and log tail say why. The code can lag the stream, so it is read for up to proxyExitLook.
func (d *Driver) proxyExitedBeforeReady(ctx context.Context, id string) error {
	deadline := time.Now().Add(proxyExitLook)
	for {
		res, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return fmt.Errorf("docker: the proxy's output ended before it was ready, and it cannot be inspected: %w", err)
		}
		if st := res.Container.State; st != nil && !st.Running {
			return proxyConfigLoadError(st.ExitCode, d.proxyExitLogTail(ctx, id))
		}
		if time.Now().After(deadline) {
			return &proxyNotReadyError{tail: d.proxyExitLogTail(ctx, id)}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("docker: waiting for the proxy to be ready: %w", ctx.Err())
		case <-time.After(proxyExitPoll):
		}
	}
}

// proxyReadyLabel is the label wardyn-proxy images carry from the release that prints proxy.ReadyMarker.
const proxyReadyLabel = "io.wardyn.proxy.ready-marker"

// proxyPrintsReadyMarker reports whether image says it prints the ready marker. An organisation's proxy
// image can be older than this runner (the peers-only fallback is built for that), and such an image
// never prints it, so a label it lacks, or an image that cannot be read, means the older exit-watch
// alone, logged once for each image.
func (d *Driver) proxyPrintsReadyMarker(ctx context.Context, image string) bool {
	res, err := d.cli.ImageInspect(ctx, image)
	if err == nil && res.InspectResponse.Config != nil && res.InspectResponse.Config.Labels[proxyReadyLabel] == "1" {
		return true
	}
	if _, seen := d.legacyProxyWarned.LoadOrStore(image, true); !seen {
		slog.Warn("docker: the proxy image does not announce when it is listening, so a run's agent starts without waiting for it; "+
			"upgrade the organisation's proxy image to this runner's release", "image", image)
	}
	return false
}

func (d *Driver) proxyReadyBound() time.Duration {
	if d.proxyReady > 0 {
		return d.proxyReady
	}
	return proxyReadyWait
}

// watchProxyExit polls id for up to proxyStartWatch, returning a named error
// the moment it observes the container exited with a non-zero code (it
// refused its config at start) and nil once it has observed Running held for
// at least d.proxySettle (the common case) or once the window elapses without
// either — a proxy still mid-start at that point is left to the caller's own
// next step (the IP lookup, or a subsequent ProxyConfig read) rather than
// this watch inventing a second timeout.
func (d *Driver) watchProxyExit(ctx context.Context, id string) error {
	watchStart := time.Now()
	deadline := watchStart.Add(proxyStartWatch)
	for {
		res, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			// Can't observe it — leave the verdict to whatever inspects next.
			return nil
		}
		st := res.Container.State
		if st != nil {
			// Checked BEFORE the Running/settle branch, and regardless of
			// Running: a container that has already exited is never also
			// reported Running, so there is no ordering ambiguity — but
			// checking the terminal state first keeps that true even if a
			// future daemon/fake ever reported both transiently.
			if st.ExitCode != 0 {
				return proxyConfigLoadError(st.ExitCode, d.proxyExitLogTail(ctx, id))
			}
			if st.Running && time.Since(proxySettleSince(st, watchStart)) >= d.proxySettle {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(proxyStartWatchInterval):
		}
	}
}

// proxySettleSince resolves the moment watchProxyExit measures its settle
// window from: the LATER of the container's own StartedAt (Docker's
// RFC3339Nano timestamp) and watchStart, never earlier than watchStart. A
// missing/unparseable StartedAt leaves watchStart standing; the case this
// guards is a PARSEABLE StartedAt further in the past than watchStart, which
// a clock-skewed daemon can report on the very first inspect — using it
// directly would let that inspect already look "settled". max() refuses to
// count any time before the watch itself began, so a skewed StartedAt can
// only make the wait LONGER or be ignored, never shorter.
func proxySettleSince(st *container.State, watchStart time.Time) time.Time {
	since := watchStart
	if t, err := time.Parse(time.RFC3339Nano, st.StartedAt); err == nil && t.After(since) {
		since = t
	}
	return since
}

// proxyExitLogTail reads the last ~20 lines the proxy wrote before dying, so
// the failure the operator sees names the actual decode/config error instead
// of just an exit code. Best-effort: a log-read failure yields a placeholder
// rather than losing the exit-code error it is decorating.
func (d *Driver) proxyExitLogTail(ctx context.Context, id string) string {
	rc, err := d.cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "20"})
	if err != nil {
		return "(no log: " + err.Error() + ")"
	}
	defer rc.Close()
	var buf bytes.Buffer
	// No TTY on the proxy container (driver_proxy_revive.go's container.Config
	// leaves Tty unset), so the stream is stdcopy-multiplexed; StdCopy strips
	// the frame headers so the tail is clean text, not binary garbage.
	_, _ = stdcopy.StdCopy(&buf, &buf, rc)
	return strings.TrimSpace(buf.String())
}

// unknownConfigField finds the setting a proxy's strict config decode refused, as its log prints it
// (`unknown field "x"`, or with the quotes escaped inside a log attribute), on one line and bounded.
var unknownConfigField = regexp.MustCompile(`unknown field \\?"([^"\\\n]{1,80})\\?"`)

// refusedSettingError is a proxy's refusal at config load of setting, one its image does not know. producer is
// the sink key hash the refusing proxy was started with, "" off a runner (startProxyWithMAC).
type refusedSettingError struct {
	setting, msg, producer string
}

func (e *refusedSettingError) Error() string { return e.msg }

// proxyConfigLoadError names the cause of a proxy that exited at config load. A proxy image older
// than this runner refuses the settings it does not know, so that refusal names its fix first; the
// proxy's own output always follows.
// Reading an unknown setting as "older proxy" assumes a release only ever adds proxy config fields,
// never removes one; a removal would make a newer proxy refuse an older runner's setting the same way.
func proxyConfigLoadError(exitCode int, tail string) error {
	if m := unknownConfigField.FindStringSubmatch(tail); m != nil {
		return &refusedSettingError{setting: m[1], msg: fmt.Sprintf("docker: the proxy image is older than this runner (it refused setting %s): upgrade the organisation "+
			"before its runners, or pin a proxy image at least as new as this runner; proxy exited at config load (exit %d): %s",
			m[1], exitCode, tail)}
	}
	return fmt.Errorf("docker: proxy exited at config load (exit %d): %s", exitCode, tail)
}

// EnsureProxyImage — see runner.ProxyReviver. ReplaceProxy also ensures the
// image itself (a cheap local check once cached); calling this first keeps a
// slow FIRST pull out of the window between the revive claim and the new
// proxy actually starting.
func (d *Driver) EnsureProxyImage(ctx context.Context) error {
	return d.ensureImage(ctx, d.proxyImage(), "", func() {})
}

// CanReplaceProxy — see runner.ProxyReviver: Docker always can.
func (d *Driver) CanReplaceProxy(ctx context.Context, ref string) error {
	if v, err := d.vmLookup(ctx, ref); err != nil {
		return err
	} else if v != nil {
		return errVMUnsupported
	}
	return nil
}

// ReplaceProxy swaps the agent ref's proxy sidecar, if it still has one, for
// a new one running cfgJSON on the current proxy image (runner.ProxyReviver).
// The old sidecar is drained and removed first: it holds the name, and its
// address is the one the agent pins. On a runner its decisions are settled
// once it is gone, and the new one gets a sink key of its own (startProxy).
// The new one takes that address, read from the agent's own hosts entry
// (immutable, still there after the old proxy gave its address back), carries
// the agent's labels as a proxy, and re-joins the control-plane-facing network
// as at create. Every check that can fail
// without touching the old sidecar runs before the remove. Nothing is put
// back when the new one doesn't start: the config is the control plane's,
// not the container's, so a later revive rebuilds from it.
//
// If the NEW proxy then exits at config load, startProxy's watch reports that
// (wrapped in ErrProxyReplaceFailed below) and leaves the exited container in
// place, so its logs still name the cause; the next revive removes it (the container it inspects)
// before starting another.
func (d *Driver) ReplaceProxy(ctx context.Context, ref string, cfgJSON []byte) error {
	_, err := d.ReplaceProxyHashed(ctx, ref, cfgJSON)
	return err
}

// ReplaceProxyHashed is ReplaceProxy, answering proxy.ConfigSHA256 of the bytes written to the new
// proxy (runner.ProxyReviverHashed). The address stays the one the agent pins, so none is answered.
func (d *Driver) ReplaceProxyHashed(ctx context.Context, ref string, cfgJSON []byte) (string, error) {
	return d.ReplaceProxyHashedAt(ctx, ref, cfgJSON, 0)
}

// ReplaceProxyHashedAt is ReplaceProxyHashed acting for policy generation gen (runner.ProxyReviverAt). gen 0
// is none: ReplaceProxyHashed. With gen > 0 the replacement proxy is labelled with it, and a proxy, running or not,
// labelled gen or newer refuses the replace with runner.ErrProxyGenerationNewer, nothing touched. The proxy
// removed is the container inspected, never one that took the name since. An agent cut off its run network
// (FenceProxy) is refused with runner.ErrProxyFenced before anything is removed. A second revive of the run
// waits for the first to end (lockRevive).
func (d *Driver) ReplaceProxyHashedAt(ctx context.Context, ref string, cfgJSON []byte, gen int) (string, error) {
	if v, err := d.vmLookup(ctx, ref); err != nil {
		return "", err
	} else if v != nil {
		return "", errVMUnsupported
	}
	id, err := d.proxyRunID(ctx, ref)
	if err != nil {
		return "", err
	}
	unlock, err := d.lockRevive(ctx, id)
	if err != nil {
		return "", err
	}
	defer unlock()
	// A run whose network may have an address on the Docker host (one from before the upgrade) is
	// refused while its proxy still runs; this error is not ErrProxyReplaceFailed either.
	if err := d.checkRunNetwork(ctx, internalNetName(id), remedyNewRun); err != nil {
		return "", err
	}
	var cp struct {
		ControlPlaneURL string `json:"control_plane_url"`
	}
	if err := json.Unmarshal(cfgJSON, &cp); err != nil {
		return "", fmt.Errorf("docker: replace proxy: config: %w", err)
	}
	// A config the new proxy would refuse at load must not cost the running one: load it here, before anything is
	// removed. This error is not ErrProxyReplaceFailed, so the revive keeps the old proxy.
	if _, err := proxy.LoadConfigBytes(cfgJSON); err != nil {
		return "", fmt.Errorf("docker: replace proxy: the new config does not load: %w", err)
	}
	agent, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("docker: inspect agent for its proxy address: %w", err)
	}
	if ns := agent.Container.NetworkSettings; ns == nil || ns.Networks[internalNetName(id)] == nil {
		return "", fmt.Errorf("docker: agent %s has no endpoint on its run network: %w", ref, runner.ErrProxyFenced)
	}
	ip := pinnedProxyIP(agent.Container.HostConfig)
	if !ip.IsValid() {
		return "", fmt.Errorf("docker: agent %s pins no proxy address", ref)
	}
	var agentLabels map[string]string
	if agent.Container.Config != nil {
		agentLabels = agent.Container.Config.Labels
	}
	// A config with needs (proxyImageNeeds) fixes its image here, before anything is removed, and starts on that exact
	// string: an image the runner followed to since cannot cost the running proxy.
	fixed, err := d.fixProxyImage(ctx, proxyConfigNeeds(cfgJSON))
	if err != nil {
		return "", err
	}
	if err := d.ensureImage(ctx, cmpOr(fixed, d.proxyImage), "", func() {}); err != nil {
		return "", err
	}
	// Not ErrProxyReplaceFailed either: nothing is removed yet, so the revive keeps the running proxy.
	prep, err := d.prepareProxy(ctx, id, cfgJSON, agentLabels[labelMachineKind] == string(types.MachineLinuxVM))
	if err != nil {
		return "", fmt.Errorf("docker: replace proxy: %w", err)
	}
	prep.image = fixed
	if err := d.removeProxyForReplace(ctx, id, gen); err != nil {
		return "", err
	}
	// The listener only where this agent's resolver is mounted to point at the proxy, as at create.
	env := proxyEnvFromJSON(id, cp.ControlPlaneURL)
	if agentMountsResolver(agent.Container.HostConfig, id) {
		env = withDNSListen(env)
	}
	// A replacement serves only after a token renewal under its own token has landed, so a proxy
	// started late by a superseded revive never serves. A create does not set it.
	env = withFirstRenewGate(env)
	proxyLabels := agentLabels
	if gen > 0 {
		proxyLabels = maps.Clone(agentLabels)
		if proxyLabels == nil {
			proxyLabels = map[string]string{}
		}
		proxyLabels[labelProxyGeneration] = strconv.Itoa(gen)
	}
	_, sum, err := d.startProxy(ctx, id, d.labels(id, componentProxy, proxyLabels), env, prep, ip)
	if isNameConflict(err) {
		// A proxy took the name between the inspect and the create: look again, once, and apply the same rule.
		if rerr := d.removeProxyForReplace(ctx, id, gen); rerr != nil {
			return "", rerr
		}
		_, sum, err = d.startProxy(ctx, id, d.labels(id, componentProxy, proxyLabels), env, prep, ip)
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", runner.ErrProxyReplaceFailed, err)
	}
	return sum, nil
}

// lockRevive waits for any other revive of runID in this driver to end, then holds the run until unlock is called.
// Two revives of one run never overlap: neither settles the key the other was handed before its proxy exists, or
// ends the relay admission it opens (#4712). A context that ends first is the error, with nothing touched.
func (d *Driver) lockRevive(ctx context.Context, runID uuid.UUID) (unlock func(), err error) {
	for {
		d.reviveMu.Lock()
		held, busy := d.reviving[runID]
		if !busy {
			if d.reviving == nil {
				d.reviving = map[uuid.UUID]chan struct{}{}
			}
			done := make(chan struct{})
			d.reviving[runID] = done
			d.reviveMu.Unlock()
			return func() {
				d.reviveMu.Lock()
				delete(d.reviving, runID)
				d.reviveMu.Unlock()
				close(done)
			}, nil
		}
		d.reviveMu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, fmt.Errorf("docker: replace proxy: wait for the run's other revive: %w", ctx.Err())
		}
	}
}

// withFirstRenewGate puts the flag last and drops any earlier setting of it, so nothing copied into env
// ahead of it, an operator's knob included, can turn it off.
func withFirstRenewGate(env []string) []string {
	key := proxy.FirstRenewGateEnv + "="
	env = slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, key) })
	return append(env, key+"1")
}

// StartSandbox starts the agent ref's kept, stopped container again
// (runner.SandboxStarter): `docker start`, which re-runs its main process
// over the writable layer the run left behind. Refuses unless the run's
// proxy sidecar is running: a stopped or removed proxy has given its address
// back, and an agent started first could take the address its own hosts
// entry pins as wardyn-proxy. Recording dirs are prepared again as at create.
func (d *Driver) StartSandbox(ctx context.Context, ref string) error {
	if v, err := d.vmLookup(ctx, ref); err != nil {
		return err
	} else if v != nil {
		return errVMUnsupported
	}
	id, err := d.proxyRunID(ctx, ref)
	if err != nil {
		return err
	}
	// A kept agent goes back onto the network it was created on, so a network from before the upgrade,
	// which may have an address on the Docker host, refuses the start.
	if err := d.checkRunNetwork(ctx, internalNetName(id), remedyNewRun); err != nil {
		return err
	}
	p, err := d.cli.ContainerInspect(ctx, proxyContainerName(id), client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: inspect proxy before starting the agent: %w", err)
	}
	if p.Container.State == nil || !p.Container.State.Running {
		return fmt.Errorf("docker: the proxy of agent %s is not running; refusing to start the agent", ref)
	}
	// Read before the start, so an agent whose recording choice cannot be read never starts.
	record, err := d.recordsAgent(ctx, ref)
	if err != nil {
		return err
	}
	// A container kept from before the create checked image volumes against the disk limit.
	if err := d.checkKeptVolumesUnderCap(ctx, ref); err != nil {
		return err
	}
	if _, err := d.cli.ContainerStart(ctx, ref, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("docker: start agent: %w", err)
	}
	if record {
		d.prepareRecordingDirs(ctx, ref)
	}
	return nil
}

// pinnedProxyIP is the wardyn-proxy address in the agent's hosts entries
// (CreateSandbox's "wardyn-proxy:<ip>").
func pinnedProxyIP(host *container.HostConfig) netip.Addr {
	if host == nil {
		return netip.Addr{}
	}
	for _, h := range host.ExtraHosts {
		if v, ok := strings.CutPrefix(h, "wardyn-proxy:"); ok {
			if ip, err := netip.ParseAddr(v); err == nil {
				return ip
			}
		}
	}
	return netip.Addr{}
}

// relayHostsEntry names the run's control-plane hostname and the address the runner's relay
// is reachable at (design 0.9 §4.2): the proxy's hosts map the name there, where the relay
// listens and forwards the proxy's TLS, unread, to the org. The proxy keeps its URL and CA
// exactly as dispatched; only the name resolves differently, and only in the proxy, never
// the agent.
func (d *Driver) relayHostsEntry(cfgJSON []byte) (name, target string, err error) {
	var cp struct {
		ControlPlaneURL string `json:"control_plane_url"`
	}
	if err := json.Unmarshal(cfgJSON, &cp); err != nil {
		return "", "", fmt.Errorf("docker: relay: config: %w", err)
	}
	u, err := url.Parse(cp.ControlPlaneURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return "", "", fmt.Errorf("docker: relay: the control-plane URL %q is not an https URL with a hostname", cp.ControlPlaneURL)
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		return "", "", fmt.Errorf("docker: relay: the control-plane URL %q names an IP address, which the runner cannot route to its relay; use a hostname", cp.ControlPlaneURL)
	}
	target, err = d.cfg.ControlPlaneRelay(u)
	if err != nil {
		return "", "", fmt.Errorf("docker: relay: %w", err)
	}
	if err := validRelayTarget(target); err != nil {
		return "", "", fmt.Errorf("docker: relay: %w", err)
	}
	return u.Hostname(), target, nil
}

// checkRelayOutsideRunSubnet refuses a relay target inside the run's own bridge subnet. Docker may give a
// per-run network a pool that contains the target (a VM engine's 192.168.5.2 sits in 192.168.0.0/20); the
// proxy would then route the relay onto its own bridge, where nothing answers, and the run could never
// reach the organisation. host-gateway names no address, so it cannot overlap.
func (d *Driver) checkRelayOutsideRunSubnet(ctx context.Context, runID uuid.UUID, target string) error {
	ip, err := netip.ParseAddr(target)
	if err != nil {
		return nil
	}
	name := internalNetName(runID)
	insp, err := d.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: relay: inspect the run's network %s: %w", name, err)
	}
	for _, c := range insp.Network.IPAM.Config {
		if c.Subnet.Contains(ip.Unmap()) {
			return fmt.Errorf("docker: relay: this run's network %s was given the subnet %s, which contains the relay target %s, so the run's proxy would look for the relay on its own bridge. "+
				"Move the engine's default-address-pools off %s, or point the runner's relay at an address outside %s (--relay-host-target)", name, c.Subnet, target, c.Subnet, c.Subnet)
		}
	}
	return nil
}

// validRelayTarget accepts "host-gateway" or a unicast IP literal. Loopback is the
// container's own, so it can never be the relay.
func validRelayTarget(t string) error {
	if t == "host-gateway" {
		return nil
	}
	ip, err := netip.ParseAddr(t)
	if err != nil {
		return fmt.Errorf("the relay target %q is neither host-gateway nor an IP address", t)
	}
	if ip.Zone() != "" {
		return fmt.Errorf("the relay target %q is a zoned address, which a hosts entry cannot carry", t)
	}
	// Unmap, so ::ffff:127.0.0.1 and ::ffff:0.0.0.0 are judged as the IPv4 they are.
	if u := ip.Unmap(); u.IsUnspecified() || u.IsMulticast() || u.IsLoopback() {
		return fmt.Errorf("the relay target %q is not a routable host address (unspecified, multicast or loopback)", t)
	}
	return nil
}

// withoutProxyConfigKey returns the proxy config b without key k, or b itself when it has none.
func withoutProxyConfigKey(b []byte, k string) ([]byte, error) {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(b, &data); err != nil {
		return nil, err
	}
	if _, ok := data[k]; !ok {
		return b, nil
	}
	delete(data, k)
	return json.Marshal(data)
}
