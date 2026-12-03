// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// SetProxyImage moves every sidecar started after it, which is how a runner follows the organisation's
// image without a restart; without it, Config.ProxyImage is what runs.
func TestSetProxyImageMovesLaterSidecars(t *testing.T) {
	spec := testSpec()
	for _, set := range []string{"", "org/proxy:2"} {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newTestDriver(f)
		want := d.cfg.ProxyImage
		if set != "" {
			d.SetProxyImage(set)
			want = set
		}
		if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		if got := f.containers[proxyContainerName(spec.RunID)].cfg.Image; got != want {
			t.Errorf("SetProxyImage(%q): the proxy ran %q, want %q", set, got, want)
		}
	}
}

// A create that fixed no image (the VM paths pass none) starts the proxy on the very pair it checked: a predicate that
// moves the driver's image after it answers cannot change what is started.
func TestStartProxy_VMPathStartsTheImageItChecked(t *testing.T) {
	const release = "ghcr.io/wardyn/wardyn-proxy:0.11.0"
	pinID := "sha256:" + strings.Repeat("b", 64)
	run := func(t *testing.T, pin *pinnedProxyImage, answer func(img string) bool) (*fakeDocker, string, error) {
		t.Helper()
		f := newFakeDocker()
		f.images[release], f.images[pinID] = true, true
		var d *Driver
		d = newWithClient(f, Config{ProxyImage: release, InternalNetwork: "wardyn-internal", RunnerID: "r",
			DecisionSink: newFakeSink(), Evidence: &memEvidence{m: map[uuid.UUID][]byte{}},
			ADOCLIProxyOK: func(img string) bool {
				d.SetProxyImage("ghcr.io/acme/wardyn-proxy:9.9.9") // an image move between the check and the start
				return answer(img)
			}})
		ctx := context.Background()
		if pin != nil {
			ctx = withPinnedProxyImage(ctx, *pin)
		}
		runID := testSpec().RunID
		prep := proxyPrep{cfgJSON: renderedTestConfig(t, "fresh"), needs: proxyImageNeeds{adoCLI: true}}
		_, _, err := d.startProxy(ctx, runID, d.labels(runID, componentProxy, nil), nil, prep, netip.Addr{})
		image := ""
		if c := f.containers[proxyContainerName(runID)]; c != nil {
			image = c.cfg.Image
		}
		return f, image, err
	}
	t.Run("no pin", func(t *testing.T) {
		var saw string
		_, image, err := run(t, nil, func(img string) bool { saw = img; return img == release })
		if err != nil || saw != release || image != release {
			t.Fatalf("start = %v, the predicate saw %q, the container was created from %q, want %s", err, saw, image, release)
		}
	})
	t.Run("a pinned image id", func(t *testing.T) {
		var saw string
		_, image, err := run(t, &pinnedProxyImage{Ref: release, ID: pinID}, func(img string) bool { saw = img; return img == release })
		if err != nil || saw != release || image != pinID {
			t.Fatalf("start = %v, the predicate saw %q, the container was created from %q, want %s from %s", err, saw, image, release, pinID)
		}
	})
	t.Run("a predicate that refuses", func(t *testing.T) {
		f, image, err := run(t, nil, func(string) bool { return false })
		if !errors.Is(err, errADOCLIProxyImage) || image != "" || len(f.containers) != 0 {
			t.Fatalf("start = %v with container image %q and %d containers, want errADOCLIProxyImage and none", err, image, len(f.containers))
		}
	})
}
