// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// A read-only root filesystem (readOnlyRootFilesystem) is opt-in per deployment (WARDYN_K8S_READONLY_ROOT) and applies
// only to an image in readOnlyRootImages, matched by its exact identity. An agent writes well outside the three scratch mounts a disk budget adds
// (naming.go's ephemeralScratchVolumes): its home, its tools' state and /tmp-like paths differ per image, and an image
// that was not run this way would fail on its first write. So an image is listed only after a hosted run has used it
// read-only with exactly these writable mounts (test/conformance/readonly_root_k8s_test.go), and a run on any other
// image is unchanged. The proxy pod is not touched: its container writes nowhere but its own mounts.

// readOnlyImage is one verified image: the exact identity of what a hosted run verified, and the paths that stay
// writable, each an emptyDir of the pod's own. The identity is a digest ("repo@sha256:...") where the image has one. A
// tag moves, so it is accepted only for an image only the hosted job itself builds under that tag.
type readOnlyImage struct {
	identity string
	writable []string
}

// readOnlyRootImages are the images verified read-only. A path an image's own mount (a drive, the disk budget's
// scratch) already covers is not mounted twice. Any other version of a listed repository stays writable.
var readOnlyRootImages = []readOnlyImage{
	// The conformance suite's agent image (deploy/kind/Dockerfile.conformance-agent): busybox, wardyn-rec, an idle
	// agent-run and a home folder agent owns. The conformance-k8s job builds and loads it as this tag, and its hosted
	// run is what verifies the mounts. It is loaded into kind with no registry digest to pin.
	{identity: "wardyn/conformance-agent:kind-test", writable: []string{"/tmp", "/var/tmp", "/home/agent"}},
}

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

// readOnlyRootFor is the verified entry for image: its identity must equal the entry's whole identity, registry host
// included, so a same-named image from another registry, or another tag or digest of the repository, is never matched.
func readOnlyRootFor(image string) (readOnlyImage, bool) {
	id := imageIdentity(image)
	for _, e := range readOnlyRootImages {
		if id == e.identity {
			return e, true
		}
	}
	return readOnlyImage{}, false
}

// applyReadOnlyRoot sets readOnlyRootFilesystem on the pod's main container and mounts its image's writable paths,
// when the deployment opted in and the image is verified. Exec copies the main container's mounts and its read-only
// root onto the ephemeral container the agent runs in (execSecurityContext), so one place decides both.
func (d *Driver) applyReadOnlyRoot(pod *corev1.Pod, image string) {
	if !d.cfg.ReadOnlyRoot {
		return
	}
	img, ok := readOnlyRootFor(image)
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
	for i, path := range img.writable {
		if mounted[path] {
			continue
		}
		name := fmt.Sprintf("wardyn-rw-%d", i)
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: path})
	}
	addMainContainerVolumes(pod, vols, mounts)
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
