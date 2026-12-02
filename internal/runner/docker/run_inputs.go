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

// proxyConfigRunInputs reports whether cfgJSON, a proxy config, serves the run's inputs.
func proxyConfigRunInputs(cfgJSON []byte) bool {
	var c struct {
		RunInputs bool `json:"run_inputs"`
	}
	return json.Unmarshal(cfgJSON, &c) == nil && c.RunInputs
}

// fixProxyImage is the sidecar image a run that serves inputs is fixed to: read once and checked, so an image changed
// since placement cannot start a proxy no one checked. Any other run is fixed to none ("") and reads it where it always
// did. A revive calls it before it removes the running proxy, so a refusal costs nothing.
func (d *Driver) fixProxyImage(runInputs bool) (string, error) {
	if !runInputs {
		return "", nil
	}
	image := d.proxyImage()
	return image, d.checkRunInputsImage(image)
}

// ensureProxyImage pulls the sidecar image if absent and returns the one fixProxyImage fixed the run to.
func (d *Driver) ensureProxyImage(ctx context.Context, spec runner.SandboxSpec) (string, error) {
	fixed, err := d.fixProxyImage(spec.ProxyConfig.RunInputs)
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
