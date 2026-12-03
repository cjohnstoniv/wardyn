// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"errors"
	"path"
	"slices"
	"strconv"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// managedFileDataKey names managed file i's content inside the per-run Secret,
// beside the proxy config and the `env.` keys — one object, swept by the same
// run-id label, for the reason stated where SecretEnv joins it.
func managedFileDataKey(i int) string { return "managed." + strconv.Itoa(i) }

// managedFileVolumeName names the Secret volume that carries managed-file
// directory i. DNS-1123 by construction (the index is the only variable part).
func managedFileVolumeName(i int) string { return "wardyn-managed-" + strconv.Itoa(i) }

// managedFileSecretData returns the Secret entries for files, keyed by
// managedFileDataKey and indexed the same way managedFileVolumes indexes them —
// the two are built from the same slice in the same order, which is what keeps
// a volume item pointing at the content it names.
func managedFileSecretData(files []runner.ManagedFile) map[string][]byte {
	if len(files) == 0 {
		return nil
	}
	data := make(map[string][]byte, len(files))
	for i, f := range files {
		data[managedFileDataKey(i)] = f.Content
	}
	return data
}

// managedFileVolumes builds one READ-ONLY Secret volume per distinct parent
// directory, each projecting exactly the keys that belong in it via explicit
// items — never the whole Secret, which also holds the proxy config and every
// credential-bearing env value.
//
// A directory mount, not subPath: the apiserver forbids subPath on an
// EPHEMERAL container, and Exec copies the main container's VolumeMounts
// verbatim onto it, so subPath here would fail UpdateEphemeralContainers for
// every run with a managed file (TestCreateSandbox_NoMountCarriesASubPath
// pins this, same constraint as ephemeralScratchVolumes).
//
// Immutability: the Secret volume is a kubelet-managed tmpfs (root-owned,
// ReadOnly makes writes EROFS regardless of mode), and mounting the
// DIRECTORY (not just the file) stops the agent renaming it away and
// substituting its own. runner.ValidateManagedFiles confines the mount
// points to its four managed-file directories, so one never hides a
// directory the image needs. An agent that could write a directory above
// one could still move it aside, mount and all: for
// runner.ChromiumPolicyDir, whose parents an image may ship,
// chromiumPolicyCheck refuses such an image, and one that ships the
// directory itself, before the pod starts.
//
// An AgentOwned file (a delivered secret) is projected at agentSecretItemMode
// and read through the pod's fsGroup (applyAgentSecretFSGroup).
func managedFileVolumes(runID uuid.UUID, files []runner.ManagedFile) ([]corev1.Volume, []corev1.VolumeMount) {
	return managedFileVolumesFrom(secretName(runID), files)
}

// managedFileVolumesFrom is managedFileVolumes projected from the Secret named secret.
func managedFileVolumesFrom(secret string, files []runner.ManagedFile) ([]corev1.Volume, []corev1.VolumeMount) {
	if len(files) == 0 {
		return nil, nil
	}
	items := map[string][]corev1.KeyToPath{}
	var plain []runner.ManagedFile
	for i, f := range files {
		if f.AgentOwned {
			continue // staged onto tmpfs instead (agentSecretVolumes)
		}
		plain = append(plain, f)
		mode := int32(f.FileMode().Perm())
		dir := path.Dir(f.Path)
		items[dir] = append(items[dir], corev1.KeyToPath{
			Key:  managedFileDataKey(i),
			Path: path.Base(f.Path),
			Mode: &mode,
		})
	}
	dirs := runner.ManagedFileDirs(plain) // sorted: a deterministic pod spec
	vols := make([]corev1.Volume, 0, len(dirs))
	mounts := make([]corev1.VolumeMount, 0, len(dirs))
	for i, dir := range dirs {
		name := managedFileVolumeName(i)
		vols = append(vols, corev1.Volume{
			Name: name,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: secret,
				Items:      items[dir],
			}},
		})
		// No SubPath — see the doc comment. ReadOnly is the belt to the
		// tmpfs's own braces.
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: dir, ReadOnly: true})
	}
	return vols, mounts
}

// agentFSGroup is the agent's gid by the image contract — every Wardyn agent
// image runs as 1000, the value driveFSGroup also carries, so a pod with both
// a managed drive and a delivered secret asks for one fsGroup, not two.
const agentFSGroup int64 = runner.AgentUID

// agentSecretItemMode is what an AgentOwned file is projected at in its
// Secret volume, which only the stage-secrets init container mounts. A Secret
// volume cannot set a file's owner (always root), so 0440 with the pod's
// fsGroup is how that container, running as the agent's uid, reads it; it
// then writes the copy the agent sees, 0400 and owned by that uid
// (agentSecretVolumes).
const agentSecretItemMode = int32(0o440)

// errAgentSecretBesideShare refuses a delivered secret on a pod that mounts a
// SHARE drive: a secret needs the pod's fsGroup, and applyDriveToPod explains
// why a share must never get one — it would re-own other people's files.
var errAgentSecretBesideShare = errors.New("a secret delivered as a file needs the pod's fsGroup, which is never set beside a shared drive (it would re-own other people's files on it); run without the shared drive, or deliver the secret another way")

// agentSecretsAllowDrive is CreateSandbox's preflight half of
// applyAgentSecretFSGroup: nil unless files carry a delivered secret AND the
// run mounts a drive that is not a managed one.
func agentSecretsAllowDrive(files []runner.ManagedFile, drives []types.DriveMount) error {
	if !hasShareDrive(drives) || !hasAgentSecret(files) {
		return nil
	}
	return errAgentSecretBesideShare
}

func hasShareDrive(drives []types.DriveMount) bool {
	return slices.ContainsFunc(drives, func(d types.DriveMount) bool { return d.Backend.Kind() != types.DriveKindManaged })
}

// applyAgentSecretFSGroup sets the agent pod's fsGroup to agentFSGroup when
// files carry a delivered secret, so the kubelet group-owns the projected
// file and the agent can read it. A pod with none keeps its SecurityContext
// exactly as it was. Set, never assigned over: applyDriveToPod writes the same
// value for a managed drive.
func applyAgentSecretFSGroup(pod *corev1.Pod, files []runner.ManagedFile) {
	if !hasAgentSecret(files) {
		return
	}
	if pod.Spec.SecurityContext == nil {
		pod.Spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	pod.Spec.SecurityContext.FSGroup = int64Ptr(agentFSGroup)
}

func hasAgentSecret(files []runner.ManagedFile) bool {
	return slices.ContainsFunc(files, func(f runner.ManagedFile) bool { return f.AgentOwned })
}

// chromiumPolicyCheckName is the init container that refuses an image whose directories above
// runner.ChromiumPolicyDir the agent could re-point (chromiumPolicyCheck). The wardyn- prefix is
// one no run container may take.
const chromiumPolicyCheckName = "wardyn-check-browser-policy"

// chromiumPolicyCheckScript exits 1 with one line on stderr when the image ships
// runner.ChromiumPolicyDir, which the policy's mount would hide, or when a directory above it, from
// / down to /etc/chromium/policies, is a link, is not a directory, cannot be searched by the
// script's uid (the agent's, so its browser could not read the policy), is not owned by uid $2, or
// is writable by group or others. The first directory the image does not ship ends the walk: the
// runtime creates it and the rest, root-owned, as the mount's mount point. $1 is put before every
// path: "" in the pod, a test's own tree in a test.
const chromiumPolicyCheckScript = `set -f
r=$1 u=$2
for d in / /etc /etc/chromium /etc/chromium/policies; do
  p=$r$d
  [ -e "$p" ] || [ -L "$p" ] || exit 0
  if [ -L "$p" ] || [ ! -d "$p" ]; then
    echo "the browser lockdown refuses this image: its $d is a link or not a directory, so the agent could move the browser policy aside" >&2
    exit 1
  fi
  if [ ! -x "$p" ]; then
    echo "the browser lockdown refuses this image: the agent cannot open its $d, so the browser could not read the policy below it" >&2
    exit 1
  fi
  m=$(ls -ldn "$p") || { echo "the browser lockdown refuses this image: its ls could not read $d, and the check needs the image's own sh and ls" >&2; exit 1; }
  set -- $m
  case "$1" in d????-??-? | d????-??-?.) [ "$3" = "$u" ] && continue ;; esac
  echo "the browser lockdown refuses this image: its $d must be a directory owned by root that group and others cannot write, or the agent could move the browser policy aside" >&2
  exit 1
done
p=$r/etc/chromium/policies/managed
if [ -e "$p" ] || [ -L "$p" ]; then
  echo "the browser lockdown refuses this image: it ships /etc/chromium/policies/managed, which the policy's read-only mount would hide" >&2
  exit 1
fi`

// chromiumPolicyCheck is the init container that runs before any other container of a pod whose
// files deliver into runner.ChromiumPolicyDir; nil for any other pod. It holds the image to the
// Docker runner's rule for that one directory (checkManagedFileImage), nearer the Linux VM guest's
// (rootOwnedParents): it also reads /, and accepts an image-shipped /etc/chromium/policies that is
// owned by root. An agent that could write /etc/chromium or a directory above it could rename it
// aside, with the read-only mount inside, and plant a policy of its own. It runs the run's image
// as the agent's uid with no mount and no env, so it reads the image's own directories, not the
// mount, and nothing of the run. It needs the image's sh and ls; an image without them is refused
// too.
func chromiumPolicyCheck(files []runner.ManagedFile, image string, res corev1.ResourceRequirements) *corev1.Container {
	if !slices.ContainsFunc(files, func(f runner.ManagedFile) bool { return path.Dir(f.Path) == runner.ChromiumPolicyDir }) {
		return nil
	}
	return &corev1.Container{
		Name:                     chromiumPolicyCheckName,
		Image:                    image,
		Command:                  []string{"sh", "-c", chromiumPolicyCheckScript, chromiumPolicyCheckName, "", "0"},
		SecurityContext:          agentSecurityContext(),
		Resources:                res,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
}
