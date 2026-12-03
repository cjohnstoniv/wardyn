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

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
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

// A traced create names the proxy image its runner proved trace on (SandboxSpec.TraceProxyImage). A SetProxyImage after
// the caps were sent does not move that run's sidecar: it starts on the proven image. A named image that does not prove
// trace is refused before anything starts, never started traced; an untraced run still follows SetProxyImage.
func TestCreateSandbox_TracedRunStartsTheProvenImage(t *testing.T) {
	const proven, moved = "ghcr.io/wardyn/wardyn-proxy:0.11.0", "ghcr.io/acme/wardyn-proxy:9.9.9"
	traced := func() runner.SandboxSpec {
		spec := testSpec()
		spec.ProxyConfig.Trace = &proxy.TraceConfig{TraceID: "0af7651916cd43dd8448eb211c80319c"}
		spec.TraceProxyImage = proven
		return spec
	}
	for _, c := range []struct {
		name      string
		spec      runner.SandboxSpec
		proves    func(string) bool
		wantErr   error
		wantImage string
	}{
		{"proven image", traced(), func(img string) bool { return img == proven }, nil, proven},
		{"unproven image", traced(), func(string) bool { return false }, errTraceProxyImage, ""},
		{"untraced run", testSpec(), func(string) bool { return false }, nil, moved},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			d := newTestDriver(f)
			d.cfg.ADOCLIProxyOK = c.proves
			d.SetProxyImage(moved) // the organisation's image moves after the caps naming the proven one were sent
			_, err := d.CreateSandbox(context.Background(), c.spec)
			image := ""
			if p := f.containers[proxyContainerName(c.spec.RunID)]; p != nil {
				image = p.cfg.Image
			}
			if !errors.Is(err, c.wantErr) || image != c.wantImage {
				t.Fatalf("create = %v with the proxy on %q, want %v and %q", err, image, c.wantErr, c.wantImage)
			}
		})
	}
}

// pinTracedProxyImage pins only a traced create that names an image, and a traced config needs the trace check.
func TestPinTracedProxyImage(t *testing.T) {
	d := newTestDriver(newFakeDocker())
	d.SetProxyImage("ghcr.io/acme/wardyn-proxy:9.9.9")
	spec := testSpec()
	spec.TraceProxyImage = "ghcr.io/wardyn/wardyn-proxy:0.11.0"
	if got := d.proxyImageFor(pinTracedProxyImage(context.Background(), spec)); got != "ghcr.io/acme/wardyn-proxy:9.9.9" {
		t.Errorf("an untraced create naming an image read %q, want the driver's own", got)
	}
	spec.ProxyConfig.Trace = &proxy.TraceConfig{TraceID: "0af7651916cd43dd8448eb211c80319c"}
	if got := d.proxyImageFor(pinTracedProxyImage(context.Background(), spec)); got != spec.TraceProxyImage {
		t.Errorf("a traced create read %q, want %q", got, spec.TraceProxyImage)
	}
	cfg, err := runner.BuildProxyConfig(spec.RunID, spec.ProxyConfig, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	if !proxyConfigNeeds(cfg).trace || proxyConfigNeeds(renderedTestConfig(t, "tok")).trace || proxyConfigNeeds([]byte(`{"trace":null}`)).trace {
		t.Error("proxyConfigNeeds does not read the trace key")
	}
}
