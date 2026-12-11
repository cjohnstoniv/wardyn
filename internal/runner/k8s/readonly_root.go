// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// A read-only root filesystem (readOnlyRootFilesystem) is opt-in per deployment (WARDYN_K8S_READONLY_ROOT) and applies
// only to an agent image this release verified, matched by its digest. An agent writes well outside the three scratch
// mounts a disk budget adds (naming.go's ephemeralScratchVolumes): its home, its tools' state and /tmp-like paths differ
// per image, and an image that was not run this way would fail on its first write. So the release runs each image
// read-only with exactly the writable mounts of its recipe (test/conformance/readonly_root_k8s_test.go), stamps the
// digests that passed, and a run on any other image is unchanged. The proxy pod is not touched: its container writes
// nowhere but its own mounts.

// readOnlyRecipe is what an image needs to run read-only: the paths that stay writable, each an emptyDir of the pod's
// own, and seed, the writable path filled from the image's own content at pod start (the home, which the image ships
// with files its tools expect).
type readOnlyRecipe struct {
	writable []string
	seed     string
}

// readOnlyRootRecipes is the recipe of each agent image, by image name. The release stamps only digests, each with the
// name it was built under (ReleaseReadOnlyRootDigests), so a path is code, reviewed with the code. A path an image's own
// mount (a drive, the disk budget's scratch) already covers is not mounted twice. A path an image is found writing
// outside its recipe is added here once it is named, never guessed.
var readOnlyRootRecipes = map[string]readOnlyRecipe{
	"agent-base":        agentReadOnlyRecipe(),
	"agent-codex-cli":   agentReadOnlyRecipe(),
	"agent-aws-sso":     agentReadOnlyRecipe(),
	"agent-claude-code": agentReadOnlyRecipe(),
	"agent-full":        agentReadOnlyRecipe(),
}

func agentReadOnlyRecipe() readOnlyRecipe {
	return readOnlyRecipe{writable: []string{"/tmp", "/var/tmp", "/home/agent"}, seed: "/home/agent"}
}

// ReadOnlyRootRecipe is the writable paths and the seeded path (empty for none) of the image named name, ok false for a
// name with no recipe. The conformance suite runs an image with exactly these.
func ReadOnlyRootRecipe(name string) (writable []string, seed string, ok bool) {
	r, ok := readOnlyRootRecipes[name]
	return slices.Clone(r.writable), r.seed, ok
}

// stampedReadOnlyDigests is the release's verified image digests, each with its image name. A variable so that a test
// can stamp its own: the release's list is set at link time, in package runner.
var stampedReadOnlyDigests = runner.ReleaseReadOnlyRootDigests

const (
	// homeSeedName is the init container that fills the seeded path, and homeSeedDir where it mounts the volume.
	homeSeedName = "wardyn-home-seed"
	homeSeedDir  = "/wardyn-seed"
)

// imageIdentity is what a reference names exactly: its digest ("repo@sha256:..."; a tag beside a digest is dropped, since
// the digest is the image) or, with no digest, the reference as written. A repository with no tag, or another tag, is
// another identity. A registry port ("host:5000/x") is not a tag.
func imageIdentity(ref string) string {
	repo, digest, ok := strings.Cut(ref, "@")
	if !ok {
		return ref
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	return repo + "@" + digest
}

// operatorReadOnlyNames are the recipe names an operator may list a digest under: the images the release builds in CI
// to verify the recipe but never publishes, so an operator builds them.
var operatorReadOnlyNames = []string{"agent-claude-code", "agent-full"}

// readOnlyRootDigestRE is the digest of a listed image, as an engine checks a pull against it.
var readOnlyRootDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// parseReadOnlyRootImages reads the operator's list ("<name>@sha256:<64 hex>" each) into digest -> name. A name that is
// not an operator-listable recipe, or a digest that is malformed, is an error, so a typo stops the start and does not
// leave an image quietly writable. The first entry of a digest wins.
func parseReadOnlyRootImages(list []string) (map[string]string, error) {
	var out map[string]string
	for _, e := range list {
		name, digest, ok := strings.Cut(e, "@")
		if !ok || !readOnlyRootDigestRE.MatchString(digest) {
			return nil, fmt.Errorf("k8s: WARDYN_K8S_READONLY_ROOT_IMAGES entry %q is not <name>@sha256:<64 hex digits>", e)
		}
		if !slices.Contains(operatorReadOnlyNames, name) {
			return nil, fmt.Errorf("k8s: WARDYN_K8S_READONLY_ROOT_IMAGES entry %q names no image you can list (one of %s)", e, strings.Join(operatorReadOnlyNames, ", "))
		}
		if _, dup := out[digest]; dup {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[digest] = name
	}
	return out, nil
}

// readOnlyRootFor is the recipe for image: the image must be pinned to a digest this release stamped, in any
// repository, whatever its tag says. A digest names the content, so a mirror cannot serve other bytes under it, which
// is why runner.ProxyImageRelease accepts the proxy image the same way. A tag alone never matches, nor does a digest
// the release did not stamp. The test seam alone takes a tag.
func (d *Driver) readOnlyRootFor(image string) (readOnlyRecipe, bool) {
	id := imageIdentity(image)
	if _, digest, pinned := strings.Cut(id, "@"); pinned {
		if name, ok := stampedReadOnlyDigests()[digest]; ok {
			if r, ok := readOnlyRootRecipes[name]; ok {
				return r, true
			}
		}
	}
	// The operator's own digests, each under a recipe name, are matched after the release's. The list was parsed once
	// at startup (a bad entry stopped it there).
	if _, digest, pinned := strings.Cut(id, "@"); pinned {
		if name, ok := d.readOnlyRootListed[digest]; ok {
			return readOnlyRootRecipes[name], true
		}
	}
	if w, ok := d.cfg.ReadOnlyRootTestImages[id]; ok {
		return readOnlyRecipe{writable: w, seed: d.cfg.ReadOnlyRootTestSeed[id]}, true
	}
	return readOnlyRecipe{}, false
}

// applyReadOnlyRoot sets readOnlyRootFilesystem on the pod's main container and mounts its image's writable paths,
// when the deployment opted in and the image is verified. Exec copies the main container's mounts and its read-only
// root onto the ephemeral container the agent runs in (execSecurityContext), so one place decides both. A recipe's
// seeded path starts as a copy of the image's own content: an init container of the same image fills the path's
// volume before the agent starts. It is appended last, after the checks and the secret stage that run before it.
func (d *Driver) applyReadOnlyRoot(pod *corev1.Pod, image string) {
	if !d.cfg.ReadOnlyRoot {
		return
	}
	rec, ok := d.readOnlyRootFor(image)
	if !ok {
		return
	}
	main := &pod.Spec.Containers[0]
	main.SecurityContext.ReadOnlyRootFilesystem = boolPtr(true)
	mounted := map[string]bool{}
	for _, m := range main.VolumeMounts {
		mounted[m.MountPath] = true
	}
	var vols []corev1.Volume
	var mounts []corev1.VolumeMount
	seedVolume := ""
	for i, path := range rec.writable {
		if mounted[path] {
			continue
		}
		name := fmt.Sprintf("wardyn-rw-%d", i)
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: path})
		if rec.seed != "" && path == rec.seed {
			seedVolume = name
		}
	}
	addMainContainerVolumes(pod, vols, mounts)
	if seedVolume != "" {
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, homeSeedContainer(main, rec.seed, seedVolume))
	}
}

// homeSeedContainer copies seed's content out of main's image into the volume main mounts there. It runs read-only
// like main, with main's resources, and mounts nothing but that volume, so the image's own files are all it reads.
// It copies each top-level entry of seed, never "seed/." onto the volume: that form also sets the mode and times of the
// volume's own root, which belongs to root, not to the agent's uid, so cp refuses it and the container exits 1. A
// refusal is kept as the container's termination message.
func homeSeedContainer(main *corev1.Container, seed, volume string) corev1.Container {
	return corev1.Container{
		Name:      homeSeedName,
		Image:     main.Image,
		Command:   []string{"/bin/sh", "-c", "find " + seed + " -mindepth 1 -maxdepth 1 -exec cp -a --no-preserve=ownership -t " + homeSeedDir + " {} +"},
		Resources: *main.Resources.DeepCopy(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: volume, MountPath: homeSeedDir},
		},
		SecurityContext:          main.SecurityContext.DeepCopy(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
}

// execSecurityContext is the agent's ephemeral container's context: agentSecurityContext, read-only like the main
// container it copies its mounts from when that one is.
func execSecurityContext(main *corev1.Container) *corev1.SecurityContext {
	sc := agentSecurityContext()
	if main.SecurityContext != nil && main.SecurityContext.ReadOnlyRootFilesystem != nil {
		sc.ReadOnlyRootFilesystem = boolPtr(*main.SecurityContext.ReadOnlyRootFilesystem)
	}
	return sc
}
