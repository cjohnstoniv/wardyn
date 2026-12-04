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
// only to an image in readOnlyRootImages, matched by its exact digest. An agent writes well outside the three scratch mounts a disk budget adds
// (naming.go's ephemeralScratchVolumes): its home, its tools' state and /tmp-like paths differ per image, and an image
// that was not run this way would fail on its first write. So an image is listed only after a hosted run has used it
// read-only with exactly these writable mounts (test/conformance/readonly_root_k8s_test.go), and a run on any other
// image is unchanged. The proxy pod is not touched: its container writes nowhere but its own mounts.

// readOnlyImage is one verified image: the exact identity of what a hosted run verified, and the paths that stay
// writable, each an emptyDir of the pod's own. The shipped list takes only an immutable identity, a digest
// ("repo@sha256:..."): a tag moves, and a run against one image does not verify the next.
type readOnlyImage struct {
	identity string
	writable []string
}

// readOnlyRootImages are the images verified read-only, by digest. It is empty in this release: no shipped image has
// been run this way, so the setting changes no pod until an entry is added with its hosted verification. A path an
// image's own mount (a drive, the disk budget's scratch) already covers is not mounted twice.
var readOnlyRootImages = []readOnlyImage{}

// immutableIdentity reports an identity a digest names ("repo@sha256:...").
func immutableIdentity(id string) bool { return strings.Contains(id, "@sha256:") }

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

// readOnlyRootFor is the verified entry for image: its identity must equal an entry's whole identity, registry host
// included, so a same-named image from another registry, or another tag or digest of the repository, is never matched.
// Only a digest is accepted from the shipped list, however an entry is written; the test seam alone takes a tag.
func (d *Driver) readOnlyRootFor(image string) (readOnlyImage, bool) {
	id := imageIdentity(image)
	for _, e := range readOnlyRootImages {
		if immutableIdentity(e.identity) && id == e.identity {
			return e, true
		}
	}
	if w, ok := d.cfg.ReadOnlyRootTestImages[id]; ok {
		return readOnlyImage{identity: id, writable: w}, true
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
	img, ok := d.readOnlyRootFor(image)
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
