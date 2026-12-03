// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// runnerModeConfig is cfg as a runner-mode driver boots: with the runner's id, arch, evidence store and hard deny.
func runnerModeConfig(cfg Config) Config {
	cfg.RunnerID, cfg.Arch = testRunnerID, "amd64"
	cfg.Evidence = &memEvidence{m: map[uuid.UUID][]byte{}}
	cfg.HardDeny = &HardDeny{Suffixes: []string{"svc", "cluster.local"}}
	return cfg
}

func inputsSpec() runner.SandboxSpec {
	spec := testSandboxSpec()
	spec.InputBytes = 1<<20 + 1
	spec.ProxyConfig.RunInputs = true
	return spec
}

// A run with inputs gets a Memory emptyDir sized to them plus the manifest's share, mounted in the main container;
// any other run gets none.
func TestPodSpec_InputsMemoryVolume(t *testing.T) {
	d, cs := newTestDriver(t, Config{RunInputsProxyOK: func(string) bool { return true }})
	installProxyIPReactor(t, cs, "10.244.0.21")
	installAgentRunningReactor(t, cs)
	sb, err := d.CreateSandbox(context.Background(), inputsSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	v := volumeFor(pod.Spec.Volumes, inputsVolumeName)
	if v == nil || v.EmptyDir == nil || v.EmptyDir.Medium != corev1.StorageMediumMemory {
		t.Fatalf("inputs volume = %+v, want a Memory emptyDir", v)
	}
	if v.EmptyDir.SizeLimit == nil || v.EmptyDir.SizeLimit.Value() != 3<<20 {
		t.Errorf("sizeLimit = %v, want 3Mi (the inputs rounded up, plus one)", v.EmptyDir.SizeLimit)
	}
	if m := mountFor(containerByName(pod.Spec.Containers, mainContainerName).VolumeMounts, inputsVolumeName); m == nil || m.MountPath != runner.InputsMount {
		t.Errorf("main container mount = %+v, want %s", m, runner.InputsMount)
	}
	if vols, mounts := inputsVolume(0); len(vols) != 0 || len(mounts) != 0 {
		t.Errorf("a run without inputs got %v / %v", vols, mounts)
	}
}

// Staging runs through ExecStream into the run's folder before the agent's container exists: the folder is on a
// mount of the main container, so it is accepted, and the agent's container then mounts the same volume.
func TestExecStreamContainer_InputsDirMountedInMain(t *testing.T) {
	vols, mounts := inputsVolume(1 << 20)
	pod := &corev1.Pod{Spec: corev1.PodSpec{Volumes: vols,
		Containers: []corev1.Container{{Name: mainContainerName, VolumeMounts: mounts}}}}
	dir := runner.InputsMount + "/6f1c2c39-6a35-4c58-9d3e-0b8f6a3c1d01"
	got, err := execStreamContainer(pod, dir)
	if err != nil || got != mainContainerName {
		t.Fatalf("execStreamContainer = %q, %v; want the main container", got, err)
	}
	bare := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: mainContainerName}}}}
	if _, err := execStreamContainer(bare, dir); !errors.Is(err, runner.ErrAgentDirNotMounted) {
		t.Fatalf("a pod without the volume = %v, want ErrAgentDirNotMounted", err)
	}
}

// The create reads the one proxy image, refuses a run with inputs when the predicate fails for it before anything
// exists, and starts the sidecar on that image. A run without inputs is never refused by it.
func TestCreateSandbox_RunInputsRechecksImageAndUsesIt(t *testing.T) {
	t.Run("the predicate false refuses before any pod", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{RunInputsProxyOK: func(string) bool { return false }})
		cs.ClearActions()
		_, err := d.CreateSandbox(context.Background(), inputsSpec())
		if err == nil || !strings.Contains(err.Error(), "proxy image cannot serve run inputs") {
			t.Fatalf("create = %v, want the refusal", err)
		}
		for _, a := range cs.Actions() {
			if a.GetVerb() == "create" {
				t.Errorf("the refused create made %s %s", a.GetVerb(), a.GetResource().Resource)
			}
		}
	})
	t.Run("a runner with no predicate refuses", func(t *testing.T) {
		d, _ := newTestDriver(t, runnerModeConfig(Config{}))
		if _, err := d.CreateSandbox(context.Background(), inputsSpec()); err == nil {
			t.Fatal("a runner with no predicate took a run with inputs")
		}
	})
	t.Run("the predicate true starts the sidecar on the checked image", func(t *testing.T) {
		var checked []string
		d, cs := newTestDriver(t, Config{ProxyImage: "ghcr.io/example/wardyn-proxy:1.2.3",
			RunInputsProxyOK: func(img string) bool { checked = append(checked, img); return true }})
		installProxyIPReactor(t, cs, "10.244.0.22")
		installAgentRunningReactor(t, cs)
		spec := inputsSpec()
		if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		proxyPod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), proxyPodName(spec.RunID), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := containerByName(proxyPod.Spec.Containers, proxyContainerName).Image; got != "ghcr.io/example/wardyn-proxy:1.2.3" {
			t.Errorf("the proxy ran %q", got)
		}
		for _, img := range checked {
			if img != "ghcr.io/example/wardyn-proxy:1.2.3" {
				t.Errorf("checked %q", img)
			}
		}
		if len(checked) == 0 {
			t.Error("the image was never checked")
		}
	})
	t.Run("a run without inputs is never refused by it", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{RunInputsProxyOK: func(string) bool { return false }})
		installProxyIPReactor(t, cs, "10.244.0.23")
		installAgentRunningReactor(t, cs)
		if _, err := d.CreateSandbox(context.Background(), testSandboxSpec()); err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
	})
}

func adoCLISpec() runner.SandboxSpec {
	spec := testSandboxSpec()
	spec.ProxyConfig.ADOGrant = &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}, CLITenantID: "11111111-2222-3333-4444-555555555555"}
	return spec
}

// A run whose Azure CLI is signed in for Azure DevOps has the one proxy image checked as a run with inputs does: refused
// before anything exists when the predicate fails for it, and started on that image when it passes.
func TestCreateSandbox_ADOCLISignInChecksImage(t *testing.T) {
	t.Run("the predicate false refuses before any pod", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{ADOCLIProxyOK: func(string) bool { return false }})
		cs.ClearActions()
		if _, err := d.CreateSandbox(context.Background(), adoCLISpec()); !errors.Is(err, errADOCLIProxyImage) {
			t.Fatalf("create = %v, want errADOCLIProxyImage", err)
		}
		for _, a := range cs.Actions() {
			if a.GetVerb() == "create" {
				t.Errorf("the refused create made %s %s", a.GetVerb(), a.GetResource().Resource)
			}
		}
	})
	t.Run("a runner with no predicate refuses", func(t *testing.T) {
		d, _ := newTestDriver(t, runnerModeConfig(Config{}))
		if _, err := d.CreateSandbox(context.Background(), adoCLISpec()); !errors.Is(err, errADOCLIProxyImage) {
			t.Fatalf("create = %v, want errADOCLIProxyImage", err)
		}
	})
	t.Run("the predicate true starts the sidecar on the checked image", func(t *testing.T) {
		var checked []string
		d, cs := newTestDriver(t, Config{ProxyImage: "ghcr.io/example/wardyn-proxy:1.2.3",
			ADOCLIProxyOK: func(img string) bool { checked = append(checked, img); return true }})
		installProxyIPReactor(t, cs, "10.244.0.24")
		installAgentRunningReactor(t, cs)
		spec := adoCLISpec()
		if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		proxyPod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), proxyPodName(spec.RunID), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := containerByName(proxyPod.Spec.Containers, proxyContainerName).Image; got != "ghcr.io/example/wardyn-proxy:1.2.3" {
			t.Errorf("the proxy ran %q", got)
		}
		if len(checked) == 0 || checked[0] != "ghcr.io/example/wardyn-proxy:1.2.3" {
			t.Errorf("the predicate saw %q, want the proxy image", checked)
		}
	})
	t.Run("a run that signs nothing in is never refused by it", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{ADOCLIProxyOK: func(string) bool { return false }})
		installProxyIPReactor(t, cs, "10.244.0.25")
		installAgentRunningReactor(t, cs)
		if _, err := d.CreateSandbox(context.Background(), testSandboxSpec()); err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
	})
}
