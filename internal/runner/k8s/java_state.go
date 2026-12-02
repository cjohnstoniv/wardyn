// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

// javaStateVolumeName is the agent pod's volume for the Java trust state.
const javaStateVolumeName = "wardyn-java"

// javaStateSizeLimit is a var because a quantity is addressed, not copied. The state is one store, one state line and
// a lock, so 16 MiB is generous; the kubelet evicts the pod if a process fills it past the bound.
var javaStateSizeLimit = resource.MustParse("16Mi")

// javaStateVolume is the pod-scoped emptyDir the Java trust state lives in (javatrust.LinuxDir), and its mount.
// It is added to every agent pod, whatever the disk limit and whether or not the run has a CA, because without a disk
// limit /tmp is the image's own writable layer and an image path there could lead anywhere. The pod never restarts a
// container (RestartPolicy Never) and a revive admits a new pod, so the directory is empty at every start. The
// Sandbox template is the pod's own spec, and Exec copies the main container's mounts onto its ephemeral container
// (exec.go), so the idle builder and a task share it. The mount carries no SubPath and covers whatever the image has
// at that path.
func javaStateVolume() ([]corev1.Volume, []corev1.VolumeMount) {
	return []corev1.Volume{{
			Name:         javaStateVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &javaStateSizeLimit}},
		}}, []corev1.VolumeMount{{
			Name:      javaStateVolumeName,
			MountPath: javatrust.LinuxDir,
		}}
}
