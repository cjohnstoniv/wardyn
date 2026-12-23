// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"

	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runnerLocalModelsKey is proxy.Config.RunnerLocalModels' key.
const runnerLocalModelsKey = "runner_local_models"

// LocalModelRelay is wardyn-runnerd's relay for laptop local models (#2957). OpenLocalModel serves
// each port at the relay target to runID's proxy alone, whose addresses are peers: a connection from
// any other address is closed before a byte is relayed. A port's listener opens with the first run
// that names it and closes when CloseLocalModel ends the last; Open again for runID replaces what it
// had.
type LocalModelRelay interface {
	OpenLocalModel(runID uuid.UUID, ports []uint16, peers []netip.Addr) error
	CloseLocalModel(runID uuid.UUID)
}

// withRunnerLocalModels returns the ports a runner's relay serves for each laptop local model in
// cfgJSON (LocalModelSettings.AllowOnLaptopRunners) and names those servers in the proxy's
// runner_local_models, which it takes off every other config: only this driver, on a runner, sets
// it. Off a runner (no ControlPlaneRelay) the flag changes nothing: the organisation's proxy reaches
// the server as any local model. The relay opens once the proxy runs (openLocalModels).
func (d *Driver) withRunnerLocalModels(cfgJSON []byte) ([]byte, []uint16, error) {
	var c struct {
		LocalModels map[string]types.LocalModelSettings `json:"local_models"`
	}
	if err := json.Unmarshal(cfgJSON, &c); err != nil {
		return nil, nil, fmt.Errorf("docker: local models: config: %w", err)
	}
	var relayed []string
	var ports []uint16
	for raw, s := range c.LocalModels {
		if !s.AllowOnLaptopRunners || d.cfg.ControlPlaneRelay == nil {
			continue
		}
		port, err := types.LaptopModelPort(raw)
		if err == nil && d.cfg.LocalModelRelay == nil {
			err = fmt.Errorf("this runner does not relay a local model server")
		}
		if err != nil {
			return nil, nil, fmt.Errorf("docker: local model %q: %w", raw, err)
		}
		relayed, ports = append(relayed, raw), append(ports, port)
	}
	if len(relayed) == 0 {
		out, err := withoutProxyConfigKey(cfgJSON, runnerLocalModelsKey)
		return out, nil, err
	}
	slices.Sort(relayed)
	slices.Sort(ports)
	out, err := runner.WithProxyConfigKeys(cfgJSON, map[string]any{runnerLocalModelsKey: relayed})
	return out, slices.Compact(ports), err
}

// openLocalModels has the relay serve ports to the started proxy id alone: every address it holds on
// any network, the only sources the relay admits for runID. It records id as the proxy the run's admission
// is for, so a removal of another proxy of the run leaves it (closeLocalModels).
func (d *Driver) openLocalModels(ctx context.Context, runID uuid.UUID, id string, ports []uint16) error {
	if len(ports) == 0 {
		return nil
	}
	res, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: inspect proxy for the local model relay: %w", err)
	}
	var peers []netip.Addr
	if ns := res.Container.NetworkSettings; ns != nil {
		for _, ep := range ns.Networks {
			if ep == nil {
				continue
			}
			for _, a := range []netip.Addr{ep.IPAddress, ep.GlobalIPv6Address} {
				if a.IsValid() && !a.IsUnspecified() {
					peers = append(peers, a.Unmap())
				}
			}
		}
	}
	if len(peers) == 0 {
		return fmt.Errorf("docker: the proxy has no address for the local model relay to admit")
	}
	if err := d.admitLocalModels(runID, id, ports, peers); err != nil {
		return err
	}
	// A stop by name may have removed the proxy after the inspect above, and before the admission opened: an
	// admission for a removed container's addresses, which another container can get, ends here (#4712).
	if _, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{}); isNotFound(err) {
		d.closeLocalModels(runID, id)
		return fmt.Errorf("docker: the proxy was removed before the local model relay admitted it")
	}
	return nil
}

// admitLocalModels opens runID's admission at the relay for peers and records id as the proxy it is for.
func (d *Driver) admitLocalModels(runID uuid.UUID, id string, ports []uint16, peers []netip.Addr) error {
	d.relayMu.Lock()
	defer d.relayMu.Unlock()
	if err := d.cfg.LocalModelRelay.OpenLocalModel(runID, ports, peers); err != nil {
		return fmt.Errorf("docker: local model relay: %w", err)
	}
	if d.relayed == nil {
		d.relayed = map[uuid.UUID]string{}
	}
	d.relayed[runID] = id
	return nil
}

// closeLocalModels ends runID's admission at the relay; its last run closes a port's listener. cid "" is a
// removal by name, which ends whatever admission the run has. Otherwise only an admission opened for the proxy
// container cid ends: a stop that finishes after a revive leaves the one the revive opened for its proxy (#4656).
func (d *Driver) closeLocalModels(runID uuid.UUID, cid string) {
	if d.cfg.LocalModelRelay == nil {
		return
	}
	d.relayMu.Lock()
	defer d.relayMu.Unlock()
	if cid != "" && d.relayed[runID] != cid {
		return
	}
	d.cfg.LocalModelRelay.CloseLocalModel(runID)
	delete(d.relayed, runID)
}

// closeGoneLocalModels ends runID's admission when the proxy container it was opened for is gone, whose addresses
// another container can get. It leaves an admission whose container is still there, or cannot be read: a stop that
// found no proxy may finish after a revive opened one for its own (#4656).
func (d *Driver) closeGoneLocalModels(ctx context.Context, runID uuid.UUID) {
	if d.cfg.LocalModelRelay == nil {
		return
	}
	d.relayMu.Lock()
	cid := d.relayed[runID]
	d.relayMu.Unlock()
	if cid == "" {
		return
	}
	if _, err := d.cli.ContainerInspect(ctx, cid, client.ContainerInspectOptions{}); isNotFound(err) {
		d.closeLocalModels(runID, cid) // a revive that opened one since holds the run's admission under its own id
	}
}
