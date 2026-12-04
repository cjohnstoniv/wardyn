// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestImageRepository(t *testing.T) {
	for in, want := range map[string]string{
		"wardyn/conformance-agent:kind-test":          "wardyn/conformance-agent",
		"wardyn/conformance-agent":                    "wardyn/conformance-agent",
		"wardyn/conformance-agent@sha256:abc":         "wardyn/conformance-agent",
		"wardyn/conformance-agent:v1@sha256:abc":      "wardyn/conformance-agent",
		"registry.example:5000/wardyn/img":            "registry.example:5000/wardyn/img",
		"registry.example:5000/wardyn/img:1.2":        "registry.example:5000/wardyn/img",
		"ghcr.io/other/wardyn/conformance-agent:test": "ghcr.io/other/wardyn/conformance-agent",
	} {
		if got := imageRepository(in); got != want {
			t.Errorf("imageRepository(%q) = %q, want %q", in, got, want)
		}
	}
	if _, ok := readOnlyRootFor("ghcr.io/other/wardyn/conformance-agent:test"); ok {
		t.Error("a same-named image from another registry matched")
	}
}

// K-3 read-only root: off by default, and on only for a verified image. A custom image (any other) is unchanged, and
// the verified one gets the flag plus its writable mounts, once each, shared by the ephemeral exec container.
func TestCreateSandbox_ReadOnlyRoot(t *testing.T) {
	for _, tc := range []struct {
		name, image string
		on, ro      bool
	}{
		{"off by default", "wardyn/conformance-agent:kind-test", false, false},
		{"verified image", "wardyn/conformance-agent:kind-test", true, true},
		{"custom image is untouched", "registry.example/custom/dev:1", true, false},
		{"standard agent image is not yet verified", "wardyn/agent-base:local", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{ReadOnlyRoot: tc.on})
			installProxyIPReactor(t, cs, "10.244.0.12")
			installAgentRunningReactor(t, cs)
			spec := testSandboxSpec()
			spec.Image = tc.image
			sb, err := d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run"}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			main, eph := pod.Spec.Containers[0], pod.Spec.EphemeralContainers[0]
			isRO := func(sc *corev1.SecurityContext) bool {
				return sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem
			}
			if isRO(main.SecurityContext) != tc.ro || isRO(eph.SecurityContext) != tc.ro {
				t.Fatalf("read-only: main=%v exec=%v, want %v", isRO(main.SecurityContext), isRO(eph.SecurityContext), tc.ro)
			}
			var paths []string
			for _, m := range main.VolumeMounts {
				paths = append(paths, m.MountPath)
			}
			for _, want := range []string{"/var/tmp", "/home/agent"} {
				if slices.Contains(paths, want) != tc.ro {
					t.Errorf("mount %s present=%v, want %v (mounts %v)", want, !tc.ro, tc.ro, paths)
				}
			}
			seen := map[string]int{}
			for _, p := range paths {
				if seen[p]++; seen[p] > 1 {
					t.Errorf("%s is mounted twice", p)
				}
			}
			if !slices.Equal(volumeMountPaths(eph.VolumeMounts), paths) {
				t.Errorf("the exec container's mounts differ from the main container's")
			}
		})
	}
}

func volumeMountPaths(ms []corev1.VolumeMount) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.MountPath)
	}
	return out
}
