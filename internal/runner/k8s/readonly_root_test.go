// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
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

// The recipes: every image writes its home, /tmp and /var/tmp, and the home is the seeded path. A build the release did
// not stamp matches nothing, whatever the image's digest or tag.
func TestReadOnlyRootRecipes(t *testing.T) {
	for name, r := range readOnlyRootRecipes {
		w, seed, ok := ReadOnlyRootRecipe(name)
		if !ok || !slices.Equal(w, r.writable) || seed != r.seed {
			t.Errorf("ReadOnlyRootRecipe(%q) = %v, %q, %v; want the table's %v, %q", name, w, seed, ok, r.writable, r.seed)
		}
		for _, p := range []string{"/tmp", "/var/tmp", "/home/agent"} {
			if !slices.Contains(r.writable, p) {
				t.Errorf("recipe %q does not keep %s writable", name, p)
			}
		}
		if !slices.Contains(r.writable, r.seed) {
			t.Errorf("recipe %q seeds %q, which is not a writable path", name, r.seed)
		}
	}
	if _, _, ok := ReadOnlyRootRecipe("agent-unknown"); ok {
		t.Error("an unknown name has a recipe")
	}
	d, _ := newTestDriver(t, Config{ReadOnlyRoot: true})
	for _, image := range []string{verifiedTag, readOnlyDigestImage, "wardyn/agent-base:local"} {
		if _, ok := d.readOnlyRootFor(image); ok {
			t.Errorf("%q matched on a build with no stamped digest", image)
		}
	}
}

const (
	readOnlyDigest      = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	readOnlyOtherDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	readOnlyDigestImage = "ghcr.io/wardyn/agent-base@" + readOnlyDigest
)

// stampReadOnlyDigests makes digests (digest to image name) the release's stamped list for the test.
func stampReadOnlyDigests(t *testing.T, digests map[string]string) {
	t.Helper()
	old := stampedReadOnlyDigests
	t.Cleanup(func() { stampedReadOnlyDigests = old })
	stampedReadOnlyDigests = func() map[string]string { return digests }
}

func TestReadOnlyRootMatchesStampedDigestInAnyRepository(t *testing.T) {
	stampReadOnlyDigests(t, map[string]string{readOnlyDigest: "agent-base", readOnlyOtherDigest: "agent-unlisted"})
	d, _ := newTestDriver(t, Config{ReadOnlyRoot: true})
	want := readOnlyRootRecipes["agent-base"]
	for _, image := range []string{
		"ghcr.io/wardyn/agent-base@" + readOnlyDigest,              // the release's repository
		"mirror.example:5000/team/base@" + readOnlyDigest,          // an operator's mirror, another name
		"ghcr.io/wardyn/agent-base:0.12.0@" + readOnlyDigest,       // a tag beside the digest
		"mirror.example:5000/team/base:whatever@" + readOnlyDigest, // a mirror, with a tag
	} {
		got, ok := d.readOnlyRootFor(image)
		if !ok || !slices.Equal(got.writable, want.writable) || got.seed != want.seed {
			t.Errorf("readOnlyRootFor(%q) = %+v, %v; want the agent-base recipe %+v", image, got, ok, want)
		}
	}
	// A stamped name with no recipe in this build's table is no match.
	if r, ok := d.readOnlyRootFor("ghcr.io/wardyn/agent-x@" + readOnlyOtherDigest); ok {
		t.Errorf("a stamped digest of a name with no recipe matched: %+v", r)
	}
}

// A digest the operator lists under agent-full gets agent-full's recipe, in any repository, with no release digest
// stamped. A digest they did not list, and a tag beside none, do not.
func TestReadOnlyRootOperatorListedDigest(t *testing.T) {
	stampReadOnlyDigests(t, nil)
	d, _ := newTestDriver(t, Config{ReadOnlyRoot: true, ReadOnlyRootImages: []string{"agent-full@" + readOnlyDigest}})
	want := readOnlyRootRecipes["agent-full"]
	for _, image := range []string{
		"registry.example/team/full@" + readOnlyDigest,
		"registry.example/team/full:v1@" + readOnlyDigest,
	} {
		got, ok := d.readOnlyRootFor(image)
		if !ok || !slices.Equal(got.writable, want.writable) || got.seed != want.seed {
			t.Errorf("readOnlyRootFor(%q) = %+v, %v; want the agent-full recipe %+v", image, got, ok, want)
		}
	}
	for _, image := range []string{"registry.example/team/full@" + readOnlyOtherDigest, "registry.example/team/full:v1"} {
		if r, ok := d.readOnlyRootFor(image); ok {
			t.Errorf("readOnlyRootFor(%q) matched %+v, but it is not a listed digest", image, r)
		}
	}
	pod := readOnlyRootPod(t, Config{ReadOnlyRoot: true, ReadOnlyRootImages: []string{"agent-full@" + readOnlyDigest}}, "registry.example/team/full@"+readOnlyDigest, testSandboxSpec())
	if ro := pod.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem; ro == nil || !*ro {
		t.Errorf("a listed agent-full digest did not get readOnlyRootFilesystem")
	}
	// Off, the list changes nothing.
	assertPodNotReadOnly(t, readOnlyRootPod(t, Config{ReadOnlyRootImages: []string{"agent-full@" + readOnlyDigest}}, "registry.example/team/full@"+readOnlyDigest, testSandboxSpec()), "off")
}

// An entry that names no image an operator can list, or whose digest is malformed, is an error at startup, and so is
// a list that tries to name a path.
func TestReadOnlyRootOperatorListRefusesUnknownName(t *testing.T) {
	for _, entry := range []string{
		"agent-base@" + readOnlyDigest,       // released: its digest is stamped, not listed
		"agent-x@" + readOnlyDigest,          // no recipe
		"agent-full@sha256:abc",              // short digest
		"agent-full@" + readOnlyDigest + "x", // trailing text
		"agent-full",                         // no digest
		"@" + readOnlyDigest,                 // no name
	} {
		if _, err := parseReadOnlyRootImages([]string{entry}); err == nil {
			t.Errorf("parseReadOnlyRootImages(%q) = nil error, want a refusal", entry)
		}
		if _, err := New(Config{ReadOnlyRoot: true, ReadOnlyRootImages: []string{entry}}); err == nil || !strings.Contains(err.Error(), "WARDYN_K8S_READONLY_ROOT_IMAGES") {
			t.Errorf("New with %q = %v, want an error naming WARDYN_K8S_READONLY_ROOT_IMAGES", entry, err)
		}
	}
	got, err := parseReadOnlyRootImages([]string{"agent-claude-code@" + readOnlyDigest, "agent-full@" + readOnlyOtherDigest})
	if err != nil || got[readOnlyDigest] != "agent-claude-code" || got[readOnlyOtherDigest] != "agent-full" {
		t.Errorf("parseReadOnlyRootImages = %v, %v", got, err)
	}
}

// The list carries a name and a digest and nothing else: a path in an entry is refused, and a listed image's writable
// paths are its recipe's, whatever the list says.
func TestReadOnlyRootOperatorListNeverSetsPaths(t *testing.T) {
	if _, err := parseReadOnlyRootImages([]string{"agent-full=/etc@" + readOnlyDigest}); err == nil {
		t.Error("an entry with a path in its name was accepted")
	}
	stampReadOnlyDigests(t, nil)
	d, _ := newTestDriver(t, Config{ReadOnlyRoot: true, ReadOnlyRootImages: []string{"agent-full@" + readOnlyDigest}})
	got, ok := d.readOnlyRootFor("registry.example/full@" + readOnlyDigest)
	if !ok || !slices.Equal(got.writable, readOnlyRootRecipes["agent-full"].writable) {
		t.Errorf("writable = %v, %v; want the recipe's %v", got.writable, ok, readOnlyRootRecipes["agent-full"].writable)
	}
}

// An unstamped digest and a tag alone leave the pod as it was: no flag, no mounts of its own, no init container.
func TestReadOnlyRootIgnoresUnstampedDigestAndTag(t *testing.T) {
	stampReadOnlyDigests(t, map[string]string{readOnlyDigest: "agent-base"})
	for _, image := range []string{
		"ghcr.io/wardyn/agent-base@" + readOnlyOtherDigest, // another digest
		"ghcr.io/wardyn/agent-base:0.12.0",                 // a tag with no digest
		"ghcr.io/wardyn/agent-base",                        // no tag
	} {
		pod := readOnlyRootPod(t, Config{ReadOnlyRoot: true}, image, testSandboxSpec())
		assertPodNotReadOnly(t, pod, image)
	}
}

// Off, a stamped digest still changes nothing.
func TestReadOnlyRootOffLeavesPodUnchanged(t *testing.T) {
	stampReadOnlyDigests(t, map[string]string{readOnlyDigest: "agent-base"})
	pod := readOnlyRootPod(t, Config{ReadOnlyRoot: false}, readOnlyDigestImage, testSandboxSpec())
	assertPodNotReadOnly(t, pod, readOnlyDigestImage)
}

// readOnlyRootPod creates spec on image under cfg and returns the stored agent pod.
func readOnlyRootPod(t *testing.T, cfg Config, image string, spec runner.SandboxSpec) *corev1.Pod {
	t.Helper()
	d, cs := newTestDriver(t, cfg)
	installProxyIPReactor(t, cs, "10.244.0.12")
	installAgentRunningReactor(t, cs)
	spec.Image = image
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

func assertPodNotReadOnly(t *testing.T, pod *corev1.Pod, image string) {
	t.Helper()
	if sc := pod.Spec.Containers[0].SecurityContext; sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem {
		t.Errorf("%s: the main container is read-only", image)
	}
	for _, v := range pod.Spec.Volumes {
		if strings.HasPrefix(v.Name, "wardyn-rw-") {
			t.Errorf("%s: the pod has the writable volume %s", image, v.Name)
		}
	}
	if i := slices.IndexFunc(pod.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == homeSeedName }); i >= 0 {
		t.Errorf("%s: the pod has a %s container", image, homeSeedName)
	}
}

// The seed container copies the image's own home into the volume the main container mounts as its home. It is the
// same image, read-only, mounts only that volume, and starts after every init container that was there before it.
func TestReadOnlyRootSeedsHomeFromTheImage(t *testing.T) {
	stampReadOnlyDigests(t, map[string]string{readOnlyDigest: "agent-base"})
	spec := secretSandboxSpec() // its delivered secret adds the stage init container
	pod := readOnlyRootPod(t, Config{ReadOnlyRoot: true}, readOnlyDigestImage, spec)
	main := pod.Spec.Containers[0]
	if names := containerNames(pod.Spec.InitContainers); !slices.Equal(names, []string{stageAgentSecretsName, homeSeedName}) {
		t.Fatalf("init containers = %v, want [%s %s]", names, stageAgentSecretsName, homeSeedName)
	}
	seed := pod.Spec.InitContainers[1]
	if seed.Image != main.Image || seed.Image != readOnlyDigestImage {
		t.Errorf("seed image = %q, main image = %q, want both %q", seed.Image, main.Image, readOnlyDigestImage)
	}
	if want := []string{"/bin/sh", "-c", "find /home/agent -mindepth 1 -maxdepth 1 -exec cp -a --no-preserve=ownership -t /wardyn-seed {} +"}; !slices.Equal(seed.Command, want) {
		t.Errorf("seed command = %q, want %q", seed.Command, want)
	}
	if strings.Contains(seed.Command[2], "/home/agent/.") {
		t.Errorf("seed command %q copies onto the volume's own root, which the agent's uid does not own", seed.Command[2])
	}
	if seed.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
		t.Errorf("seed termination message policy = %q, want its stderr kept as the message", seed.TerminationMessagePolicy)
	}
	sc := seed.SecurityContext
	if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Errorf("the seed container is not read-only: %+v", sc)
	} else if sc.RunAsUser == nil || *sc.RunAsUser != *main.SecurityContext.RunAsUser ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) {
		t.Errorf("the seed container's security context %+v is not the main container's %+v", sc, main.SecurityContext)
	}
	if !reflect.DeepEqual(seed.Resources, main.Resources) {
		t.Errorf("seed resources = %+v, main resources = %+v", seed.Resources, main.Resources)
	}
	if len(seed.VolumeMounts) != 1 || seed.VolumeMounts[0].MountPath != "/wardyn-seed" || seed.VolumeMounts[0].ReadOnly {
		t.Fatalf("seed mounts = %+v, want the seed volume at /wardyn-seed alone", seed.VolumeMounts)
	}
	i := slices.IndexFunc(main.VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == "/home/agent" })
	if i < 0 || main.VolumeMounts[i].Name != seed.VolumeMounts[0].Name {
		t.Fatalf("main mounts = %+v, want /home/agent on the seed volume %q", main.VolumeMounts, seed.VolumeMounts[0].Name)
	}
	if v := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == seed.VolumeMounts[0].Name && v.EmptyDir != nil }); v < 0 {
		t.Errorf("the seed volume %q is not an emptyDir of the pod", seed.VolumeMounts[0].Name)
	}
}

// A home another mount already covers (a drive) gets no emptyDir of this setting's, so there is nothing to seed, and
// the paths nothing covers are still writable.
func TestReadOnlyRootSeedSkippedWhenHomeAlreadyMounted(t *testing.T) {
	stampReadOnlyDigests(t, map[string]string{readOnlyDigest: "agent-base"})
	d, _ := newTestDriver(t, Config{ReadOnlyRoot: true})
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		Volumes: []corev1.Volume{{Name: "drive"}},
		Containers: []corev1.Container{{
			Name: mainContainerName, Image: readOnlyDigestImage, SecurityContext: agentSecurityContext(),
			VolumeMounts: []corev1.VolumeMount{{Name: "drive", MountPath: "/home/agent"}},
		}},
	}}
	d.applyReadOnlyRoot(pod, readOnlyDigestImage)
	main := pod.Spec.Containers[0]
	if main.SecurityContext.ReadOnlyRootFilesystem == nil || !*main.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("the main container is not read-only")
	}
	if len(pod.Spec.InitContainers) != 0 {
		t.Errorf("init containers = %v, want none: the home was already mounted", containerNames(pod.Spec.InitContainers))
	}
	if got, want := volumeMountPaths(main.VolumeMounts), []string{"/home/agent", "/tmp", "/var/tmp"}; !slices.Equal(got, want) {
		t.Errorf("main mounts = %v, want %v", got, want)
	}
}

// The test seam seeds too, when it names a seed path for the image.
func TestReadOnlyRootTestSeamSeed(t *testing.T) {
	d, _ := newTestDriver(t, Config{ReadOnlyRoot: true,
		ReadOnlyRootTestImages: map[string][]string{verifiedTag: {"/tmp", "/home/agent"}},
		ReadOnlyRootTestSeed:   map[string]string{verifiedTag: "/home/agent"}})
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: mainContainerName, Image: verifiedTag, SecurityContext: agentSecurityContext()}}}}
	d.applyReadOnlyRoot(pod, verifiedTag)
	if names := containerNames(pod.Spec.InitContainers); !slices.Equal(names, []string{homeSeedName}) {
		t.Errorf("init containers = %v, want [%s]", names, homeSeedName)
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
