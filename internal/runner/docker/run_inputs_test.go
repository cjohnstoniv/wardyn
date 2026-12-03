// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/system"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// A run with inputs gets a memory volume of its own, sized to them plus the manifest's share; any other run gets none.
func TestHostConfig_InputsTmpfs(t *testing.T) {
	for name, tc := range map[string]struct {
		bytes int64
		want  string
	}{
		"none":        {0, ""},
		"one byte":    {1, "rw,nosuid,nodev,noexec,mode=1777,size=2097152"},
		"a whole MiB": {1 << 20, "rw,nosuid,nodev,noexec,mode=1777,size=2097152"},
		"past a MiB":  {1<<20 + 1, "rw,nosuid,nodev,noexec,mode=1777,size=3145728"},
		"a full run":  {16 << 20, "rw,nosuid,nodev,noexec,mode=1777,size=17825792"},
	} {
		t.Run(name, func(t *testing.T) {
			hc := hardenedHostConfig("none", "", runner.Resources{}, system.Info{})
			withInputsTmpfs(hc, tc.bytes)
			got, ok := hc.Tmpfs[runner.InputsMount]
			if tc.want == "" {
				if ok {
					t.Fatalf("a run without inputs got %q", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("tmpfs = %q, want %q", got, tc.want)
			}
			if _, ok := hc.Tmpfs["/tmp"]; !ok {
				t.Error("the /tmp tmpfs was lost")
			}
		})
	}
}

func runInputsSpec() runner.SandboxSpec {
	spec := testSpec()
	spec.InputBytes = 1 << 20
	spec.ProxyConfig.RunInputs = true
	return spec
}

// The create reads the proxy image once, refuses a run with inputs when the predicate fails for it before anything is
// created, and starts the sidecar on exactly the string it checked. A run without inputs is never refused by it.
func TestCreateSandbox_RunInputsRechecksImageAndUsesIt(t *testing.T) {
	t.Run("the predicate false refuses before any container", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", RunInputsProxyOK: func(string) bool { return false }})
		_, err := d.CreateSandbox(context.Background(), runInputsSpec())
		if err == nil || !strings.Contains(err.Error(), "proxy image cannot serve run inputs") {
			t.Fatalf("create = %v, want the refusal", err)
		}
		if len(f.containers) != 0 || len(f.networks) != 0 {
			t.Errorf("the refused create made %d containers and %d networks", len(f.containers), len(f.networks))
		}
	})
	t.Run("no predicate refuses", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{RunnerID: "r1", ProxyImage: "wardyn-proxy:dev"})
		if _, err := d.CreateSandbox(context.Background(), runInputsSpec()); err == nil {
			t.Fatal("a runner with no predicate took a run with inputs")
		}
		f2 := newFakeDocker()
		f2.images["busybox:latest"] = true
		if _, err := newTestDriver(f2).CreateSandbox(context.Background(), runInputsSpec()); err != nil {
			t.Fatalf("this server's own driver, with no predicate, refused: %v", err)
		}
	})
	t.Run("a host proxy binary refuses", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", ProxyBinaryHostPath: "/opt/wardyn-proxy",
			RunInputsProxyOK: func(string) bool { return true }})
		if _, err := d.CreateSandbox(context.Background(), runInputsSpec()); err == nil {
			t.Fatal("a run with inputs started on a host-mounted proxy binary")
		}
	})
	t.Run("the predicate true starts the sidecar on the checked image", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		var checked []string
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", RunInputsProxyOK: func(img string) bool {
			checked = append(checked, img)
			return img == "wardyn-proxy:dev"
		}})
		spec := runInputsSpec()
		if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		if got := f.containers[proxyContainerName(spec.RunID)].cfg.Image; got != "wardyn-proxy:dev" {
			t.Errorf("the proxy ran %q", got)
		}
		if _, ok := f.containers[agentContainerName(spec.RunID)].host.Tmpfs[runner.InputsMount]; !ok {
			t.Error("the agent has no inputs volume")
		}
		for _, img := range checked {
			if img != "wardyn-proxy:dev" {
				t.Errorf("checked %q", img)
			}
		}
	})
	t.Run("an image change after the caps refuses the new image", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", RunInputsProxyOK: func(img string) bool { return img == "wardyn-proxy:dev" }})
		d.SetProxyImage("mirror.example/wardyn-proxy:dev")
		_, err := d.CreateSandbox(context.Background(), runInputsSpec())
		if err == nil || len(f.containers) != 0 {
			t.Fatalf("create = %v with %d containers, want a refusal before any", err, len(f.containers))
		}
		d.SetProxyImage("wardyn-proxy:dev")
		if _, err := d.CreateSandbox(context.Background(), runInputsSpec()); err != nil {
			t.Fatalf("after following back: %v", err)
		}
	})
	t.Run("a run without inputs is never refused by it", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", RunInputsProxyOK: func(string) bool { return false }})
		if _, err := d.CreateSandbox(context.Background(), testSpec()); err != nil {
			t.Fatal(err)
		}
	})
}

// A replacement of a run that serves inputs checks the effective image before it removes anything: an image the
// runner followed to since is refused with the working proxy still there, and the replacement starts on the exact
// string it checked. A config without inputs is never refused by it.
func TestReplaceProxyHashedAt_RunInputsChecksImageBeforeRemoval(t *testing.T) {
	cfgWith := func(t *testing.T, inputs bool) []byte {
		t.Helper()
		pc := testSpec().ProxyConfig
		pc.RunToken, pc.RunInputs = "fresh", inputs
		cfg, err := runner.BuildProxyConfig(testSpec().RunID, pc, runner.ProxyListenPort)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	setup := func(t *testing.T, ok func(string) bool) (*fakeDocker, *Driver, runner.Sandbox) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", RunInputsProxyOK: ok})
		sb, err := d.CreateSandbox(context.Background(), testSpec())
		if err != nil {
			t.Fatal(err)
		}
		return f, d, sb
	}
	t.Run("an incompatible followed image never removes the proxy", func(t *testing.T) {
		f, d, sb := setup(t, func(img string) bool { return img == "wardyn-proxy:dev" })
		d.SetProxyImage("mirror.example/wardyn-proxy:dev")
		old := f.containers[proxyContainerName(testSpec().RunID)]
		_, err := d.ReplaceProxyHashedAt(context.Background(), sb.Ref, cfgWith(t, true), 3)
		if err == nil || !strings.Contains(err.Error(), "proxy image cannot serve run inputs") || errors.Is(err, runner.ErrProxyReplaceFailed) {
			t.Fatalf("replace = %v, want the refusal, not a replace failure", err)
		}
		if now := f.containers[proxyContainerName(testSpec().RunID)]; now != old || now.removed {
			t.Error("the refused replacement removed the working proxy")
		}
	})
	t.Run("a compatible image starts on the checked string", func(t *testing.T) {
		f, d, sb := setup(t, func(img string) bool { return img == "wardyn-proxy:dev" })
		if _, err := d.ReplaceProxyHashedAt(context.Background(), sb.Ref, cfgWith(t, true), 3); err != nil {
			t.Fatal(err)
		}
		if got := f.containers[proxyContainerName(testSpec().RunID)].cfg.Image; got != "wardyn-proxy:dev" {
			t.Errorf("the replacement ran %q", got)
		}
	})
	t.Run("a config without inputs is not refused by it", func(t *testing.T) {
		_, d, sb := setup(t, func(string) bool { return false })
		if _, err := d.ReplaceProxyHashedAt(context.Background(), sb.Ref, cfgWith(t, false), 3); err != nil {
			t.Fatal(err)
		}
	})
}

func adoCLISpec() runner.SandboxSpec {
	spec := testSpec()
	spec.ProxyConfig.ADOGrant = &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}, CLITenantID: "11111111-2222-3333-4444-555555555555"}
	return spec
}

// A run whose Azure CLI is signed in for Azure DevOps has its proxy image checked the way a run with inputs does: read
// once, refused before anything exists when the predicate fails for it, and started on the string it checked.
func TestCreateSandbox_ADOCLISignInChecksImage(t *testing.T) {
	t.Run("the predicate false refuses before any container", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", ADOCLIProxyOK: func(string) bool { return false }})
		_, err := d.CreateSandbox(context.Background(), adoCLISpec())
		if !errors.Is(err, errADOCLIProxyImage) {
			t.Fatalf("create = %v, want errADOCLIProxyImage", err)
		}
		if len(f.containers) != 0 || len(f.networks) != 0 {
			t.Errorf("the refused create made %d containers and %d networks", len(f.containers), len(f.networks))
		}
	})
	t.Run("the predicate true starts the sidecar on the image it saw", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		var checked []string
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", ADOCLIProxyOK: func(img string) bool {
			checked = append(checked, img)
			return true
		}})
		spec := adoCLISpec()
		if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
			t.Fatalf("create = %v, want it admitted", err)
		}
		if got := f.containers[proxyContainerName(spec.RunID)].cfg.Image; got != "wardyn-proxy:dev" {
			t.Errorf("the proxy ran %q", got)
		}
		if len(checked) == 0 {
			t.Error("the predicate was never asked")
		}
		for _, img := range checked {
			if img != "wardyn-proxy:dev" {
				t.Errorf("checked %q", img)
			}
		}
	})
	t.Run("a runner with no predicate refuses", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{RunnerID: "r", ProxyImage: "wardyn-proxy:dev"})
		if _, err := d.CreateSandbox(context.Background(), adoCLISpec()); !errors.Is(err, errADOCLIProxyImage) {
			t.Fatalf("create = %v, want errADOCLIProxyImage", err)
		}
	})
	t.Run("this server's own driver, with neither, trusts its image", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		if _, err := newTestDriver(f).CreateSandbox(context.Background(), adoCLISpec()); err != nil {
			t.Fatalf("create = %v, want it admitted", err)
		}
	})
}

// A replacement of a run whose config signs the Azure CLI in checks the effective image before it removes anything.
func TestReplaceProxyHashedAt_ADOCLISignInChecksImageBeforeRemoval(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	ok := true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", ADOCLIProxyOK: func(string) bool { return ok }})
	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatal(err)
	}
	pc := adoCLISpec().ProxyConfig
	pc.RunToken = "fresh"
	// The proxy refuses an ado_grant config without the run's CA at load, before the image check this test is about.
	pc.MITMCACertPEM, pc.MITMCAKeyPEM = inspectionRunCA(t)
	cfg, err := runner.BuildProxyConfig(testSpec().RunID, pc, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	ok = false
	old := f.containers[proxyContainerName(testSpec().RunID)]
	_, err = d.ReplaceProxyHashedAt(context.Background(), sb.Ref, cfg, 3)
	if !errors.Is(err, errADOCLIProxyImage) || errors.Is(err, runner.ErrProxyReplaceFailed) {
		t.Fatalf("replace = %v, want the refusal, not a replace failure", err)
	}
	if now := f.containers[proxyContainerName(testSpec().RunID)]; now != old || now.removed {
		t.Error("the refused replacement removed the working proxy")
	}
}
