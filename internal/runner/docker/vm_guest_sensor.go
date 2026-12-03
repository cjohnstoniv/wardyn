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

// inspectProxyForGuestSensor inspects ref once and reports the image's immutable id and whether it says it reads the
// guest-sensor config keys. An image whose labels cannot be read counts as without the label: the keys are never
// sent on a guess.
func (d *Driver) inspectProxyForGuestSensor(ctx context.Context, ref string) (id string, reads bool) {
	res, err := d.cli.ImageInspect(ctx, ref)
	if err != nil || res.InspectResponse.Config == nil {
		return "", false
	}
	return res.InspectResponse.ID, res.InspectResponse.Config.Labels[proxyGuestSensorLabel] == "1"
}

// pinnedProxyImageKey carries the proxy image a create checked, to the start that launches it.
type pinnedProxyImageKey struct{}

// pinnedProxyImage is the proxy image a create checked: Ref is the configured name, for display and the
// peers-only note, and ID the immutable image id the proxy container is created from. A tag can move between the
// check and the create, an id cannot. ID is empty when nothing was checked (the run sent no sensor key).
type pinnedProxyImage struct{ Ref, ID string }

// withPinnedProxyImage makes the proxy that ctx's create starts run the image it checked: SetProxyImage may name
// another, and a pull may move the tag, between the check and the start.
func withPinnedProxyImage(ctx context.Context, img pinnedProxyImage) context.Context {
	return context.WithValue(ctx, pinnedProxyImageKey{}, img)
}

// proxyImageFor is the proxy image's name under ctx: the one its create pinned, else the driver's current one.
func (d *Driver) proxyImageFor(ctx context.Context) string {
	if img, ok := ctx.Value(pinnedProxyImageKey{}).(pinnedProxyImage); ok && img.Ref != "" {
		return img.Ref
	}
	return d.proxyImage()
}

// proxyLaunchImageFor is what ContainerCreate is given for a proxy started under ctx: the pinned image's id when its
// create checked one, else the name.
func (d *Driver) proxyLaunchImageFor(ctx context.Context) string {
	if img, ok := ctx.Value(pinnedProxyImageKey{}).(pinnedProxyImage); ok && img.ID != "" {
		return img.ID
	}
	return d.proxyImageFor(ctx)
}

// proxyImagePair is the proxy image's name and what ContainerCreate is given, read once: the image a create fixed
// (fixed), else ctx's pin with its checked id kept, else one read of the driver's current image for both. A VM
// create passes no fixed image, so startProxy checks the very pair it starts.
func (d *Driver) proxyImagePair(ctx context.Context, fixed string) (image, launch string) {
	if fixed != "" {
		return fixed, fixed
	}
	pin, _ := ctx.Value(pinnedProxyImageKey{}).(pinnedProxyImage)
	if pin.Ref == "" {
		pin.Ref = d.proxyImage()
	}
	if pin.ID == "" {
		return pin.Ref, pin.Ref
	}
	return pin.Ref, pin.ID
}

// gateGuestSensor clears spec's guest-sensor token and proxy key unless the proxy image that will launch reads
// them. It returns the reason to report when it cleared them, and ctx pinned to the image it inspected, by id. The
// image was ensured present (vmImages) before this inspect, and a later ensure of the name only checks presence.
func (d *Driver) gateGuestSensor(ctx context.Context, spec *runner.SandboxSpec) (context.Context, string) {
	pin := pinnedProxyImage{Ref: d.proxyImageFor(ctx)} // a traced create's proven image (pinTracedProxyImage)
	if spec.ProxyConfig.GuestSensorToken == "" {
		return withPinnedProxyImage(ctx, pin), ""
	}
	id, reads := d.inspectProxyForGuestSensor(ctx, pin.Ref)
	if !reads || id == "" {
		spec.ProxyConfig.GuestSensorToken, spec.ProxyConfig.GuestSensorProxyKey = "", ""
		return withPinnedProxyImage(ctx, pin), guestSensorProxyImageReason
	}
	pin.ID = id
	return withPinnedProxyImage(ctx, pin), ""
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
	case res.GuestSensor == "" && res.GuestSensorReason == "":
		return runner.GuestSensorAbsent, runner.GuestSensorReasonAgentTooOld
	case !runner.GuestOwnedSensorPair(res.GuestSensor, res.GuestSensorReason):
		return runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest
	}
	return res.GuestSensor, res.GuestSensorReason
}
