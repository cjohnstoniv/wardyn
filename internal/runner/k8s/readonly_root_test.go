// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// verifiedTag is the conformance job's kind-loaded agent image, qualified only through the test seam.
const verifiedTag = "wardyn/conformance-agent:kind-test"

func TestImageIdentity(t *testing.T) {
	for in, want := range map[string]string{
		"wardyn/conformance-agent:kind-test":     "wardyn/conformance-agent:kind-test",
		"wardyn/conformance-agent":               "wardyn/conformance-agent",
		"wardyn/conformance-agent@sha256:abc":    "wardyn/conformance-agent@sha256:abc",
		"wardyn/conformance-agent:v1@sha256:abc": "wardyn/conformance-agent@sha256:abc",
		"registry.example:5000/wardyn/img":       "registry.example:5000/wardyn/img",
		"registry.example:5000/img:1@sha256:abc": "registry.example:5000/img@sha256:abc",
	} {
		if got := imageIdentity(in); got != want {
			t.Errorf("imageIdentity(%q) = %q, want %q", in, got, want)
		}
	}
	d, _ := newTestDriver(t, Config{ReadOnlyRootTestImages: map[string][]string{verifiedTag: {"/tmp"}}})
	if _, ok := d.readOnlyRootFor(verifiedTag); !ok {
		t.Error("the exact seam reference did not match")
	}
	for _, other := range []string{
		"ghcr.io/other/wardyn/conformance-agent:kind-test", // another registry
		"wardyn/conformance-agent:v2",                      // another version of the repository
		"wardyn/conformance-agent",                         // no tag
		"wardyn/conformance-agent@sha256:" + "d",           // a digest of it
		"wardyn/conformance-agent:kind-test@sha256:d",      // the tag is dropped beside a digest, which is not listed
	} {
		if _, ok := d.readOnlyRootFor(other); ok {
			t.Errorf("%q matched a verified image", other)
		}
	}
}

// The shipped list takes digests only, and ships empty in this release: no image has been run read-only, so a tag
// the conformance job loads never matches on a deployment, whatever its repository.
func TestShippedReadOnlyRootImages(t *testing.T) {
	if len(readOnlyRootImages) != 0 {
		t.Errorf("readOnlyRootImages has %d entries; an entry needs its hosted verification and a digest identity", len(readOnlyRootImages))
	}
	for _, e := range readOnlyRootImages {
		if !immutableIdentity(e.identity) {
			t.Errorf("shipped entry %q is not a digest", e.identity)
		}
	}
	d, _ := newTestDriver(t, Config{ReadOnlyRoot: true})
	for _, image := range []string{verifiedTag, "wardyn/conformance-agent@sha256:" + strings.Repeat("a", 64), "wardyn/agent-base:local"} {
		if _, ok := d.readOnlyRootFor(image); ok {
			t.Errorf("%q matched on a deployment", image)
		}
	}
}

// K-3 read-only root: off by default, and on only for a verified image. A custom image (any other) is unchanged, and
// the verified one gets the flag plus its writable mounts, once each, shared by the ephemeral exec container.
func TestCreateSandbox_ReadOnlyRoot(t *testing.T) {
	for _, tc := range []struct {
		name, image string
		on, ro      bool
	}{
		{"off by default", verifiedTag, false, false},
		{"verified image", verifiedTag, true, true},
		{"another version of the verified repository", "wardyn/conformance-agent:v2", true, false},
		{"custom image is untouched", "registry.example/custom/dev:1", true, false},
		{"standard agent image is not yet verified", "wardyn/agent-base:local", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{ReadOnlyRoot: tc.on, ReadOnlyRootTestImages: map[string][]string{verifiedTag: {"/tmp", "/var/tmp", "/home/agent"}}})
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
