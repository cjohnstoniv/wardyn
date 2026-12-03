// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// tracedSpec is a traced create carrying the run span's TRACEPARENT.
func tracedSpec() runner.SandboxSpec {
	return runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1,
		Env:         map[string]string{"TRACEPARENT": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"},
		ProxyConfig: runner.ProxyConfig{Trace: &proxy.TraceConfig{TraceID: "0af7651916cd43dd8448eb211c80319c"}}}
}

// dropRecorder is a create's runner.TraceDrop that takes the trace out, or answers err, and keeps each refusal.
type dropRecorder struct {
	whys []error
	err  error
}

func (d *dropRecorder) ctx(t *testing.T) context.Context {
	return runner.WithTraceDrop(ctxT(t), func(spec *runner.SandboxSpec, why error) error {
		d.whys = append(d.whys, why)
		if d.err != nil {
			return d.err
		}
		spec.ProxyConfig.Trace = nil
		delete(spec.Env, "TRACEPARENT")
		return nil
	})
}

// A traced create on a session that carries trace is sent the proxy image that session proved trace on, never the
// caller's, and keeps its trace; the create's TraceDrop is not called.
func TestCreateSandbox_TracedCreateNamesTheSessionsProvenImage(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	capsWithoutSetting(t, rig, "", "0.11.0-rc.12")
	spec := tracedSpec()
	spec.TraceProxyImage = "evil.example/wardyn-proxy:0.11.0-rc.12"
	drops := &dropRecorder{}
	if _, err := rig.Sub.CreateSandbox(drops.ctx(t), spec); err != nil {
		t.Fatal(err)
	}
	if len(rig.Fake.Created) != 1 {
		t.Fatalf("%d creates reached the runner, want 1", len(rig.Fake.Created))
	}
	got := rig.Fake.Created[0]
	if got.TraceProxyImage != testTraceImage || got.ProxyConfig.Trace == nil || got.Env["TRACEPARENT"] == "" || len(drops.whys) != 0 {
		t.Fatalf("sent image %q, trace %+v, env %v after %d drops; want %s, the trace and no drop", got.TraceProxyImage, got.ProxyConfig.Trace, got.Env, len(drops.whys), testTraceImage)
	}
	// An untraced create names no image, whatever the caller put there.
	spec = runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1, TraceProxyImage: testTraceImage}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatal(err)
	}
	if got := rig.Fake.Created[1].TraceProxyImage; got != "" {
		t.Errorf("an untraced create was sent image %q", got)
	}
}

// The caps the trace was decided on (the session's caps before the create) may name trace while the session the create
// is pinned to no longer carries it: the create's TraceDrop takes the trace out before anything is sent, with that
// session's own refusal, and the runner gets an untraced create; it is never sent a traced start it cannot carry.
func TestCreateSandbox_CapsChangeBeforeTheCreateDropsTheTrace(t *testing.T) {
	for _, c := range []struct {
		name, caps string
		proxyImage bool
	}{
		// A current runner whose image stopped proving trace (SetProxyImage, then its caps update).
		{"proxy image", `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.11.0","proxy_settings":["no_network"]}`, true},
		// A reconnect to an rc.11 runner, which names trace with no proven image.
		{"older runner", `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.11.0-rc.11","proxy_settings":["trace"]}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			capsWithoutSetting(t, rig, "", "0.11.0-rc.12")
			if decided, ok := rig.Sub.Caps(); !ok || !decided.Carries(runnerwire.ProxySettingTrace) {
				t.Fatalf("the caps the trace is decided on (%+v) do not carry it", decided)
			}
			publishCaps(t, rig, c.caps)
			drops := &dropRecorder{}
			if _, err := rig.Sub.CreateSandbox(drops.ctx(t), tracedSpec()); err != nil {
				t.Fatalf("create = %v, want the run started without call tracing", err)
			}
			var pe *remote.ProxySettingError
			if len(drops.whys) != 1 || !errors.As(drops.whys[0], &pe) || pe.Setting != runnerwire.ProxySettingTrace || pe.ProxyImage != c.proxyImage {
				t.Fatalf("drops %v, want one refusal naming trace with ProxyImage %v", drops.whys, c.proxyImage)
			}
			if len(rig.Fake.Created) != 1 {
				t.Fatalf("%d creates reached the runner, want 1", len(rig.Fake.Created))
			}
			if got := rig.Fake.Created[0]; got.ProxyConfig.Trace != nil || got.TraceProxyImage != "" || got.Env["TRACEPARENT"] != "" {
				t.Fatalf("the runner was sent trace %+v, image %q, env %v; want none", got.ProxyConfig.Trace, got.TraceProxyImage, got.Env)
			}
		})
	}
}

// A drop that fails ends the create, and one that leaves the trace in is refused; neither reaches the runner. A create
// with no TraceDrop (a revive or move) is refused as before.
func TestCreateSandbox_TraceDropFailureOrNoneRefusesTheCreate(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	capsWithoutSetting(t, rig, runnerwire.ProxySettingTrace, "0.11.0")
	failing := &dropRecorder{err: errors.New("the run's proxy config could not be stored")}
	if _, err := rig.Sub.CreateSandbox(failing.ctx(t), tracedSpec()); !errors.Is(err, failing.err) {
		t.Fatalf("create = %v, want the drop's error", err)
	}
	keeping := runner.WithTraceDrop(ctxT(t), func(*runner.SandboxSpec, error) error { return nil })
	var pe *remote.ProxySettingError
	if _, err := rig.Sub.CreateSandbox(keeping, tracedSpec()); !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingTrace {
		t.Fatalf("create = %v, want a ProxySettingError naming trace", err)
	}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), tracedSpec()); !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingTrace {
		t.Fatalf("create = %v, want a ProxySettingError naming trace", err)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatalf("%d refused creates reached the runner", len(rig.Fake.Created))
	}
}
