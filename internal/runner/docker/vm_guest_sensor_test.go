// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

const (
	guestSensorTestToken = "guest-token-0123456789abcdefghijklmnopqrstu"
	guestSensorTestKey   = "proxy-key-0123456789abcdefghijklmnopqrstuv"
)

func guestSensorSpec() runner.SandboxSpec {
	s := vmSpec()
	s.ProxyConfig.GuestSensorToken = guestSensorTestToken
	s.ProxyConfig.GuestSensorProxyKey = guestSensorTestKey
	return s
}

func TestBootVM_GuestSensorTokenAndState(t *testing.T) {
	r := newVMRig(t)
	spec := guestSensorSpec()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	in := r.init
	r.mu.Unlock()
	if in == nil || in.GuestSensor == nil || in.GuestSensor.Token != guestSensorTestToken {
		t.Fatalf("the guest's Init %+v does not carry the token", in)
	}
	// The test host has no sensor directory, so the real guest agent answers absent.
	if sb.GuestSensor != runner.GuestSensorAbsent || sb.GuestSensorReason == "" {
		t.Fatalf("sandbox sensor %q/%q, want the guest agent's own answer", sb.GuestSensor, sb.GuestSensorReason)
	}
	cfg := r.f.stdinOf(proxyContainerName(spec.RunID))
	if !bytes.Contains(cfg, []byte(guestSensorTestToken)) || !bytes.Contains(cfg, []byte(guestSensorTestKey)) {
		t.Fatalf("a labelled proxy image was not sent both keys")
	}
}

// The proxy-only key never reaches the guest: not in the Init the guest agent decoded, in any field, and not in
// its env or secret env.
func TestBootVM_ProxyOnlyKeyNeverReachesTheGuest(t *testing.T) {
	r := newVMRig(t)
	if _, err := r.d.CreateSandbox(context.Background(), guestSensorSpec()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	in := r.init
	r.mu.Unlock()
	if in == nil {
		t.Fatal("the guest got no Init")
	}
	wire, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), guestSensorTestKey) || strings.Contains(in.String(), guestSensorTestKey) {
		t.Fatalf("the proxy-only key reached the guest's Init: %s", wire)
	}
	if strings.Contains(in.String(), guestSensorTestToken) {
		t.Fatalf("the guest token printed with the Init: %s", in.String())
	}
}

func TestCreateVM_DropsGuestSensorForUnlabelledProxyImage(t *testing.T) {
	r := newVMRig(t)
	r.f.noGuestSensorImages = map[string]bool{"wardyn-proxy:dev": true}
	spec := guestSensorSpec()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if sb.GuestSensor != runner.GuestSensorUnsupported || sb.GuestSensorReason != "proxy_image_unsupported" {
		t.Fatalf("sandbox sensor %q/%q, want unsupported/proxy_image_unsupported", sb.GuestSensor, sb.GuestSensorReason)
	}
	cfg := string(r.f.stdinOf(proxyContainerName(spec.RunID)))
	if strings.Contains(cfg, "guest_sensor") || strings.Contains(cfg, guestSensorTestToken) || strings.Contains(cfg, guestSensorTestKey) {
		t.Fatalf("an unlabelled proxy image was sent a guest-sensor key: %s", cfg)
	}
	r.mu.Lock()
	in := r.init
	r.mu.Unlock()
	if in == nil || in.GuestSensor != nil {
		t.Fatalf("the guest's Init %+v carries a sensor the proxy cannot serve", in)
	}
	if spec.ProxyConfig.GuestSensorToken == "" {
		t.Fatal("the caller's spec was cleared: the gate works on its own copy")
	}
}

func TestCreateVM_NoSensorKeysNoSensorState(t *testing.T) {
	r := newVMRig(t)
	sb, err := r.d.CreateSandbox(context.Background(), vmSpec())
	if err != nil {
		t.Fatal(err)
	}
	if sb.GuestSensor != "" || sb.GuestSensorReason != "" {
		t.Fatalf("a run with no sensor token got sensor state %q/%q", sb.GuestSensor, sb.GuestSensorReason)
	}
}

func TestGuestSensorOutcome(t *testing.T) {
	ready := guestagent.InitResult{GuestSensor: guestagent.GuestSensorReady}
	for name, tc := range map[string]struct {
		sent          bool
		gate          string
		res           guestagent.InitResult
		state, reason string
	}{
		"no token":           {false, "", guestagent.InitResult{}, "", ""},
		"ready":              {true, "", ready, runner.GuestSensorReady, ""},
		"failed with reason": {true, "", guestagent.InitResult{GuestSensor: guestagent.GuestSensorFailed, GuestSensorReason: "probe_not_seen"}, runner.GuestSensorFailed, "probe_not_seen"},
		"older guest agent":  {true, "", guestagent.InitResult{}, runner.GuestSensorAbsent, "guest_agent_too_old"},
		"image gate wins":    {false, "proxy_image_unsupported", ready, runner.GuestSensorUnsupported, "proxy_image_unsupported"},
		// Reasons only the runner may state, unknown text and oversized text from the guest are never passed on.
		"guest says too old":    {true, "", guestagent.InitResult{GuestSensor: runner.GuestSensorAbsent, GuestSensorReason: "guest_agent_too_old"}, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest},
		"guest says unsupp":     {true, "", guestagent.InitResult{GuestSensor: runner.GuestSensorUnsupported, GuestSensorReason: "runner_unsupported"}, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest},
		"empty state, a reason": {true, "", guestagent.InitResult{GuestSensorReason: "start_failed"}, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest},
		"guest unknown text":    {true, "", guestagent.InitResult{GuestSensor: guestagent.GuestSensorFailed, GuestSensorReason: "<script>forged</script>"}, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest},
		"guest unknown state":   {true, "", guestagent.InitResult{GuestSensor: "great", GuestSensorReason: "start_failed"}, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest},
		"guest oversized":       {true, "", guestagent.InitResult{GuestSensor: guestagent.GuestSensorFailed, GuestSensorReason: strings.Repeat("A", 1<<20)}, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest},
		"ready with reason":     {true, "", guestagent.InitResult{GuestSensor: guestagent.GuestSensorReady, GuestSensorReason: "ok"}, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidGuest},
	} {
		state, reason := guestSensorOutcome(tc.sent, tc.gate, tc.res)
		if state != tc.state || reason != tc.reason {
			t.Errorf("%s: got %q/%q, want %q/%q", name, state, reason, tc.state, tc.reason)
		}
	}
}

// A Linux VM's proxy is never replaced, so no revive can write the sensor key into a new config.
func TestReplaceProxy_VMRefusedBeforeGuestSensorKey(t *testing.T) {
	r := newVMRig(t)
	spec := guestSensorSpec()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	before := string(r.f.stdinOf(proxyContainerName(spec.RunID)))
	cfg := []byte(`{"guest_sensor_token":"` + guestSensorTestToken + `","guest_sensor_proxy_key":"` + guestSensorTestKey + `"}`)
	if _, err := r.d.ReplaceProxyHashedAt(context.Background(), sb.Ref, cfg, 2); err == nil {
		t.Fatal("a Linux VM's proxy was replaced")
	}
	if after := string(r.f.stdinOf(proxyContainerName(spec.RunID))); after != before {
		t.Fatal("the refused replacement still wrote a config")
	}
}

// The proxy is created from the image id the gate inspected, even when its tag moves to another image after the
// check: the labelled image is the one that launches.
func TestGateGuestSensor_LaunchesTheInspectedImageAfterARetag(t *testing.T) {
	r := newVMRig(t)
	idA, idB := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	const ref = "wardyn-proxy:dev"
	r.f.mu.Lock()
	r.f.imageIDs = map[string]string{ref: idA}
	r.f.images[ref], r.f.images[idA], r.f.images[idB] = true, true, true // the gate runs after a create has ensured ref
	r.f.mu.Unlock()
	spec := guestSensorSpec()
	ctx, reason := r.d.gateGuestSensor(context.Background(), &spec)
	if reason != "" || spec.ProxyConfig.GuestSensorToken == "" {
		t.Fatalf("a labelled image was gated: %q", reason)
	}
	r.f.mu.Lock()
	r.f.imageIDs[ref] = idB // a pull or a retag after the check
	r.f.mu.Unlock()
	if got := r.d.proxyLaunchImageFor(ctx); got != idA {
		t.Fatalf("the proxy would launch from %q, want the checked %s", got, idA)
	}
	if got := r.d.proxyImageFor(ctx); got != ref {
		t.Fatalf("the display name is %q, want the configured %s", got, ref)
	}
}

func TestCreateVM_ProxyContainerUsesTheCheckedImageID(t *testing.T) {
	r := newVMRig(t)
	id := "sha256:" + strings.Repeat("c", 64)
	r.f.mu.Lock()
	r.f.imageIDs = map[string]string{"wardyn-proxy:dev": id}
	r.f.mu.Unlock()
	spec := guestSensorSpec()
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if got := r.container(t, proxyContainerName(spec.RunID)).cfg.Image; got != id {
		t.Fatalf("the proxy container was created from %q, want the inspected id %s", got, id)
	}
}

func TestCreateVM_NoSensorKeyKeepsTheNamedProxyImage(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if got := r.container(t, proxyContainerName(spec.RunID)).cfg.Image; got != "wardyn-proxy:dev" {
		t.Fatalf("a run with no sensor key launched its proxy from %q", got)
	}
}
