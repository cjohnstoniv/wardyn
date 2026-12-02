// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// proxyGuestSensorLabel is the label wardyn-proxy images carry from the release whose config decoder knows the
// guest-sensor keys. An older proxy refuses a config naming them at boot, so the keys go only to an image that says so.
const proxyGuestSensorLabel = "io.wardyn.proxy.guest-sensor"

// guestSensorProxyImageReason is the start row's reason when the effective proxy image predates the sensor.
const guestSensorProxyImageReason = runner.GuestSensorReasonProxyImageUnsupported

// proxyReadsGuestSensor reports whether image says it reads the guest-sensor config keys. An image whose
// labels cannot be read counts as without the label: the keys are never sent on a guess.
func (d *Driver) proxyReadsGuestSensor(ctx context.Context, image string) bool {
	res, err := d.cli.ImageInspect(ctx, image)
	return err == nil && res.InspectResponse.Config != nil && res.InspectResponse.Config.Labels[proxyGuestSensorLabel] == "1"
}

// pinnedProxyImageKey carries the proxy image a create checked, to the start that launches it.
type pinnedProxyImageKey struct{}

// withPinnedProxyImage makes the proxy that ctx's create starts run image, the one it checked: SetProxyImage
// may name another between the check and the start.
func withPinnedProxyImage(ctx context.Context, image string) context.Context {
	return context.WithValue(ctx, pinnedProxyImageKey{}, image)
}

// proxyImageFor is the image a proxy started under ctx runs: the one its create pinned, else the driver's current one.
func (d *Driver) proxyImageFor(ctx context.Context) string {
	if image, ok := ctx.Value(pinnedProxyImageKey{}).(string); ok && image != "" {
		return image
	}
	return d.proxyImage()
}

// gateGuestSensor clears spec's guest-sensor token and proxy key unless the proxy image that will launch reads
// them. It returns the reason to report when it cleared them, and ctx pinned to that image.
func (d *Driver) gateGuestSensor(ctx context.Context, spec *runner.SandboxSpec) (context.Context, string) {
	image := d.proxyImage()
	ctx = withPinnedProxyImage(ctx, image)
	if spec.ProxyConfig.GuestSensorToken == "" || d.proxyReadsGuestSensor(ctx, image) {
		return ctx, ""
	}
	spec.ProxyConfig.GuestSensorToken, spec.ProxyConfig.GuestSensorProxyKey = "", ""
	return ctx, guestSensorProxyImageReason
}

// guestSensorOutcome is the sandbox's sensor state and reason. Nothing when no token was sent. The image gate's
// answer stands over the guest's: a proxy image that predates the sensor was never sent the key. A token sent and
// no state back is a guest agent that predates the field. The guest's own pair passes only when it is one a guest
// may answer (runner.GuestOwnedSensorPair); any other, a runner-owned reason or a string of its own, is the fixed
// invalid_guest_response, so no guest text and no runner-attributed reason reaches a row.
func guestSensorOutcome(tokenSent bool, gateReason string, res guestagent.InitResult) (state, reason string) {
	switch {
	case gateReason != "":
		return runner.GuestSensorUnsupported, gateReason
	case !tokenSent:
		return "", ""
	case res.GuestSensor == "":
		return runner.GuestSensorAbsent, runner.GuestSensorReasonAgentTooOld
	case !runner.GuestOwnedSensorPair(res.GuestSensor, res.GuestSensorReason):
		return runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest
	}
	return res.GuestSensor, res.GuestSensorReason
}
