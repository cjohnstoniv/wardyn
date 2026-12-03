// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/moby/moby/api/types/container"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// errRunInputsProxyImage refuses a run with inputs when the proxy image the sidecar would start on is not one known to
// serve them (Config.RunInputsProxyOK).
var errRunInputsProxyImage = errors.New("docker: this runner's proxy image cannot serve run inputs")

// errADOCLIProxyImage refuses a run whose Azure CLI is signed in for Azure DevOps (ado_grant.cli_tenant_id) when
// the proxy image the sidecar would start on is not one known to load that key (Config.ADOCLIProxyOK).
var errADOCLIProxyImage = errors.New("docker: this runner's proxy image cannot serve the Azure CLI sign-in")

const mib = 1 << 20

// inputsTmpfsOptions are the options of the run's inputs volume: memory-backed and sized to the inputs rounded up to a
// MiB, plus one for the manifest. Mode 1777 (sticky) lets the sandbox's user create the run's own 0700 folder in it,
// and the staging script refuses an entry that already exists.
func inputsTmpfsOptions(inputBytes int64) string {
	size := ((inputBytes+mib-1)/mib + 1) * mib
	return "rw,nosuid,nodev,noexec,mode=1777,size=" + strconv.FormatInt(size, 10)
}

// withInputsTmpfs gives hc the run's inputs volume when the run has inputs (SandboxSpec.InputBytes), and leaves it
// untouched otherwise.
func withInputsTmpfs(hc *container.HostConfig, inputBytes int64) {
	if inputBytes <= 0 {
		return
	}
	if hc.Tmpfs == nil {
		hc.Tmpfs = map[string]string{}
	}
	hc.Tmpfs[runner.InputsMount] = inputsTmpfsOptions(inputBytes)
}

// checkRunInputsImage refuses image for a run that has inputs unless Config.RunInputsProxyOK names it. It is the
// check of the one read of the proxy image that the sidecar is then started with, so an image changed since placement
// cannot start an unchecked proxy.
//
// A runner (Config.RunnerID) that names no predicate takes no run with inputs. This server's own driver, which names
// none, trusts the image it was configured with.
func (d *Driver) checkRunInputsImage(image string) error {
	if d.cfg.RunnerID == "" && d.cfg.RunInputsProxyOK == nil {
		return nil
	}
	if d.cfg.RunInputsProxyOK == nil || d.cfg.ProxyBinaryHostPath != "" || !d.cfg.RunInputsProxyOK(image) {
		return errRunInputsProxyImage
	}
	return nil
}

// proxyImageNeeds is what a proxy config needs of the image its sidecar starts on: run inputs
// (Config.RunInputsProxyOK) and the Azure CLI sign-in's key (Config.ADOCLIProxyOK).
type proxyImageNeeds struct{ runInputs, adoCLI bool }

// proxyConfigNeeds reads proxyImageNeeds from cfgJSON, a proxy config.
func proxyConfigNeeds(cfgJSON []byte) proxyImageNeeds {
	var c struct {
		RunInputs bool `json:"run_inputs"`
		ADOGrant  struct {
			CLITenantID string `json:"cli_tenant_id"`
		} `json:"ado_grant"`
	}
	if json.Unmarshal(cfgJSON, &c) != nil {
		return proxyImageNeeds{}
	}
	return proxyImageNeeds{runInputs: c.RunInputs, adoCLI: c.ADOGrant.CLITenantID != ""}
}

// checkProxyImage refuses image for a config whose needs it is not known to meet.
func (d *Driver) checkProxyImage(image string, n proxyImageNeeds) error {
	if n.runInputs {
		if err := d.checkRunInputsImage(image); err != nil {
			return err
		}
	}
	if n.adoCLI {
		return d.checkADOCLIImage(image)
	}
	return nil
}

// checkADOCLIImage is checkRunInputsImage's rule for the Azure CLI sign-in's key, under Config.ADOCLIProxyOK.
func (d *Driver) checkADOCLIImage(image string) error {
	if d.cfg.RunnerID == "" && d.cfg.ADOCLIProxyOK == nil {
		return nil
	}
	if d.cfg.ADOCLIProxyOK == nil || d.cfg.ProxyBinaryHostPath != "" || !d.cfg.ADOCLIProxyOK(image) {
		return errADOCLIProxyImage
	}
	return nil
}

// fixProxyImage is the sidecar image a run whose config has needs is fixed to: read once and checked, so an image
// changed since placement cannot start a proxy no one checked. Any other run is fixed to none ("") and reads it
// where it always did. A revive calls it before it removes the running proxy, so a refusal costs nothing.
func (d *Driver) fixProxyImage(n proxyImageNeeds) (string, error) {
	if !n.runInputs && !n.adoCLI {
		return "", nil
	}
	image := d.proxyImage()
	return image, d.checkProxyImage(image, n)
}

// ensureProxyImage pulls the sidecar image if absent and returns the one fixProxyImage fixed the run to.
func (d *Driver) ensureProxyImage(ctx context.Context, spec runner.SandboxSpec) (string, error) {
	fixed, err := d.fixProxyImage(proxyImageNeeds{runInputs: spec.ProxyConfig.RunInputs, adoCLI: spec.ProxyConfig.ADOGrant.CLITenant() != ""})
	if err != nil {
		return "", err
	}
	image := cmpOr(fixed, d.proxyImage)
	return fixed, d.ensureImage(ctx, image, "", func() { spec.NotifyWaiting("image: Pulling: " + image) })
}

// cmpOr is fixed when set, else what fallback reads.
func cmpOr(fixed string, fallback func() string) string {
	if fixed != "" {
		return fixed
	}
	return fallback()
}
