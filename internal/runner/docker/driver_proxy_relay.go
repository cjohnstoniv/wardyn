// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// relayHostsEntry names the run's control-plane hostname and the address the runner's relay
// is reachable at: the proxy's hosts map the name there, where the relay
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

// RelayedURLs is the control-plane URL of each proxy of this runner's runs that is running now, read from the
// environment the proxy was started with. A runner that restarted asks for them, since each of those proxies still
// dials the relay at its URL's port. The ones it could read come back beside an error too, so one proxy docker does
// not answer for costs the others nothing. An error names each run whose proxy maps that host to an address other
// than target, the one a proxy reaches the relay at now ("" compares nothing).
func (d *Driver) RelayedURLs(ctx context.Context, target string) ([]*url.URL, error) {
	lister, ok := d.cli.(containerListerAPI)
	if !ok {
		return nil, nil
	}
	res, err := lister.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("label", labelManaged+"=true")})
	if err != nil {
		return nil, fmt.Errorf("docker: relay: list the running proxies: %w", err)
	}
	var urls []*url.URL
	var errs []error
	var moved []string
	for _, c := range res.Items {
		if comp := c.Labels[labelComponent]; comp != componentProxy && comp != componentMCPProxy {
			continue
		}
		if c.Labels[runner.LabelRunnerID] != d.cfg.RunnerID || d.otherDeployment(c.Labels) {
			continue
		}
		insp, err := d.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if isNotFound(err) {
			continue // it ended since the list
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("docker: relay: inspect the running proxy %s: %w", c.ID, err))
			continue
		}
		if insp.Container.Config == nil {
			continue
		}
		for _, kv := range insp.Container.Config.Env {
			if v, ok := strings.CutPrefix(kv, controlPlaneURLEnv+"="); ok {
				u, err := url.Parse(v)
				if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
					continue
				}
				if _, err := netip.ParseAddr(u.Hostname()); err != nil { // as relayHostsEntry: an address is not relayed
					urls = append(urls, u)
					if target != "" && mapsElsewhere(insp.Container.HostConfig, u.Hostname(), target) {
						id := c.Labels[labelRun]
						moved = append(moved, id[:min(8, len(id))])
					}
				}
			}
		}
	}
	if len(moved) > 0 {
		slices.Sort(moved) // the same runs give the same text on every check
		errs = slices.Insert(errs, 0, fmt.Errorf("docker: relay: %d run(s) use an old relay address and may not reach the organisation; revive them: %s",
			len(moved), strings.Join(moved, ", ")))
	}
	return urls, errors.Join(errs...)
}

// mapsElsewhere reports whether host's entries map name to an address other than target.
func mapsElsewhere(host *container.HostConfig, name, target string) bool {
	return host != nil && slices.ContainsFunc(host.ExtraHosts, func(h string) bool {
		addr, ok := strings.CutPrefix(h, name+":")
		return ok && addr != target
	})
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
