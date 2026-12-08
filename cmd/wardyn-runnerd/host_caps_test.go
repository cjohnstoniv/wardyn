// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/docker"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
)

// ProxyFence is advertised for a substrate that can cut an agent off its networks, never for the process: a
// substrate with the Kubernetes driver's method set, which has no FenceProxy, does not send it.
func TestHostCaps_ProxyFenceFollowsTheSubstrate(t *testing.T) {
	ctx := context.Background()
	fencing := runnertest.NewFake()
	caps, err := hostCaps(ctx, fencing, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if !caps.ProxyFence {
		t.Error("a substrate that implements runner.ProxyFencer: ProxyFence = false; want true")
	}
	// Embedding the interface leaves only its methods, as the Kubernetes driver's method set does.
	caps, err = hostCaps(ctx, struct{ substrate.Substrate }{fencing}, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if caps.ProxyFence {
		t.Error("a substrate without FenceProxy advertised ProxyFence; want it off")
	}
}

// ProxyNarrow is advertised for a substrate that narrows a proxy in place, and not for one that does not.
func TestHostCaps_ProxyNarrowFollowsTheSubstrate(t *testing.T) {
	ctx := context.Background()
	plain := runnertest.NewFake()
	caps, err := hostCaps(ctx, plain, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if caps.ProxyNarrow {
		t.Error("a substrate that is not a runner.ProxyNarrower advertised ProxyNarrow; want it off")
	}
	caps, err = hostCaps(ctx, narrowingHost{plain}, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if !caps.ProxyNarrow {
		t.Error("a substrate that implements runner.ProxyNarrower: ProxyNarrow = false; want true")
	}
}

// narrowingHost is a substrate with the Kubernetes driver's narrowing methods.
type narrowingHost struct{ substrate.Substrate }

func (narrowingHost) ProxyNarrowState(context.Context, string) (runner.ProxyNarrowState, error) {
	return runner.ProxyNarrowState{}, nil
}

func (narrowingHost) NarrowProxy(context.Context, string, runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
	return runner.ProxyNarrowState{}, nil
}

// MoveImportPresent is advertised only for a substrate with the Docker driver's marker
// (runner.MoveImportPresenter): runnertest's plain fake and a substrate with the Kubernetes driver's method set
// (the embedded interface) do not send it, and the Docker driver has it. MoveState is sent by every substrate.
func TestHostCaps_MoveImportPresentFollowsTheSubstrate(t *testing.T) {
	ctx := context.Background()
	plain := runnertest.NewFake()
	for name, sub := range map[string]substrate.Substrate{
		"runnertest's plain fake":            plain,
		"the Kubernetes driver's method set": struct{ substrate.Substrate }{plain},
	} {
		caps, err := hostCaps(ctx, sub, "amd64")
		if err != nil {
			t.Fatal(err)
		}
		if caps.MoveImportPresent {
			t.Errorf("%s advertised MoveImportPresent; want it off", name)
		}
		if !caps.MoveState {
			t.Errorf("%s: MoveState = false; want true", name)
		}
	}
	caps, err := hostCaps(ctx, presentHost{plain}, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if !caps.MoveImportPresent {
		t.Error("a substrate that implements runner.MoveImportPresenter: MoveImportPresent = false; want true")
	}
	// The Docker driver has the marker, so a Docker runner sends the cap; the Kubernetes driver's lack of it is
	// that package's TestDriverIsNoMoveImportPresenter.
	if _, ok := any(&docker.Driver{}).(runner.MoveImportPresenter); !ok {
		t.Error("the Docker driver is not a runner.MoveImportPresenter; a Docker runner would not send MoveImportPresent")
	}
}

// presentHost is a substrate with the Docker driver's move marker.
type presentHost struct{ substrate.Substrate }

func (presentHost) MoveImportReadsPresent() {}

// gatedHost is a substrate that says whether it can hold an agent pod, and why not.
type gatedHost struct {
	substrate.Substrate
	holds  bool
	reason string
}

func (g gatedHost) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	support, err := g.Substrate.Classes(ctx)
	support.GatedStart, support.GatedStartRefusal = g.holds, g.reason
	return support, err
}

// The reason a substrate cannot hold an agent pod names namespaces and API errors, so it stays on the runner: the
// caps as ack sends them carry GatedStart and never the reason, and the flag follows the substrate when it changes.
func TestHostCaps_GatedStartRefusalStaysLocal(t *testing.T) {
	ctx := context.Background()
	const reason = "opaque-ns-9c1e: forbidden"
	for _, tc := range []struct {
		name   string
		holds  bool
		reason string
		want   string
	}{
		{"refusing", false, reason, `"GatedStart":false`},
		{"allowing", true, "", `"GatedStart":true`},
	} {
		caps, err := hostCaps(ctx, gatedHost{runnertest.NewFake(), tc.holds, tc.reason}, "amd64")
		if err != nil {
			t.Fatal(err)
		}
		data, err := runnerwire.Marshal(caps)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), tc.want) {
			t.Errorf("%s: caps on the wire hold no %s: %s", tc.name, tc.want, data)
		}
		if strings.Contains(string(data), "opaque-ns-9c1e") || strings.Contains(string(data), "GatedStartRefusal") {
			t.Errorf("%s: the reason crossed the runner link: %s", tc.name, data)
		}
	}
}
