// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// tracedStoredConfig is a stored run proxy config of a traced run.
func tracedStoredConfig() proxy.Config {
	return proxy.Config{Trace: &proxy.TraceConfig{TraceID: "0af7651916cd43dd8448eb211c80319c", ExportSpans: true}}
}

// capsNaming is the caps of a runner that names every run proxy setting but those in lacking.
func capsNaming(lacking ...string) runnerwire.Caps {
	return runnerwire.Caps{ProxySettings: slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool {
		return slices.Contains(lacking, s)
	})}
}

// A traced run's revive is refused, before its claim and with the create's reason, on a connected runner whose caps
// do not name trace; one that names it admits the revive.
func TestReviveRefusesTraceOnARunnerWithoutIt(t *testing.T) {
	cfg := tracedStoredConfig()
	pc := runner.ProxySettingsOf(cfg)
	if pc.Trace == nil {
		t.Fatal("the stored config's trace did not reach the proxy config the revive checks")
	}
	rerr := proxySettingRunnerRefusal(capsNaming(runnerwire.ProxySettingTrace), true, pc)
	if rerr == nil || rerr.reason != reasonRunnerProxySetting || !strings.Contains(rerr.msg, "too old for trace") {
		t.Fatalf("refusal = %+v, want %s naming trace", rerr, reasonRunnerProxySetting)
	}
	if rerr := proxySettingRunnerRefusal(capsNaming(), true, pc); rerr != nil {
		t.Errorf("a runner naming trace was refused: %+v", rerr)
	}
	if rerr := proxySettingRunnerRefusal(capsNaming(runnerwire.ProxySettingTrace), true, runner.ProxySettingsOf(proxy.Config{})); rerr != nil {
		t.Errorf("an untraced run was refused: %+v", rerr)
	}
}

// A traced run's move to a runner whose caps do not name trace is refused naming trace.
func TestMoveRefusesTraceToARunnerWithoutIt(t *testing.T) {
	pc := runner.ProxySettingsOf(tracedStoredConfig())
	if got := missingProxySetting(pc, capsNaming(runnerwire.ProxySettingTrace)); got != runnerwire.ProxySettingTrace {
		t.Errorf("missing setting = %q, want %q", got, runnerwire.ProxySettingTrace)
	}
	if got := missingProxySetting(pc, capsNaming()); got != "" {
		t.Errorf("a runner naming trace is missing %q", got)
	}
}
