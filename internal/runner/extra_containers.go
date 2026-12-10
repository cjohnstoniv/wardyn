// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ExtraContainer is one container a sandbox runs beside the agent (SandboxSpec.Containers): in the agent's
// network, with its work folder and drives. The substrate sets everything else: the security context, an
// environment of the proxy's variables only, and no secret. CPUMillis and MemoryMiB are carved out of
// SandboxSpec.Resources. A substrate that does not advertise Capabilities.ExtraContainers refuses a spec
// carrying any (ErrExtraContainersUnsupported); the control plane never sends it one. A proxied extra
// (Network is types.ExtraNetworkProxied) runs in a pod of its own, with no work folder and no drives.
type ExtraContainer struct {
	Name      string   `json:"name"`
	Image     string   `json:"image"`             // pinned by digest
	Command   []string `json:"command,omitempty"` // replaces the image's entrypoint; empty keeps it
	Ports     []int    `json:"ports,omitempty"`   // declared, never exposed
	CPUMillis int64    `json:"cpu_millis"`
	MemoryMiB int64    `json:"memory_mib"`
	Network   string   `json:"network,omitempty"` // "" shares the agent's pod; "proxied" runs in a pod of its own
	// ImageArches, when set, are the only architectures Image runs on, as SandboxSpec.ImageArches is for the
	// agent's image. A Kubernetes substrate places the run's pods on a node every checked image runs on.
	ImageArches []string `json:"image_arches,omitempty"`
}

// Proxied reports whether the extra runs in a pod of its own, reached only through the run's proxy.
func (c ExtraContainer) Proxied() bool { return c.Network == types.ExtraNetworkProxied }

// ErrExtraContainersUnsupported is a substrate's refusal of a spec whose Containers it cannot run. The
// control plane sends such a spec only where Capabilities.ExtraContainers is true; this is the
// substrate's own fail-closed backstop.
var ErrExtraContainersUnsupported = errors.New("runner: this sandbox cannot run extra containers")

// ErrGatedStartUnsupported is a substrate's refusal of a spec with GateAgent set that it cannot hold.
var ErrGatedStartUnsupported = errors.New("this sandbox cannot hold its agent until the run's proxy confirms its policy")

// ErrGateNotReleased: the release provably did not apply (GateReleaser). Any other release error is an unknown outcome.
var ErrGateNotReleased = errors.New("the held sandbox was not released")

// ErrAdoptionRefused is what an AdoptionRefusal unwraps to: a pod a platform's controller created in a governed
// namespace did not meet the run's terms, or none that did appeared.
var ErrAdoptionRefused = errors.New("the platform's pod was refused")

// AdoptionRefusal is a substrate's refusal of a governed pod. Field names what did not match, as a path into the
// pod ("spec.containers[0].image"); Pod is the pod's name. Either may be empty: a refusal for a namespace that is
// not ready names no pod field, and one for a ticket held by several pods or by none names no single pod.
type AdoptionRefusal struct {
	Field, Pod string
}

func (e *AdoptionRefusal) Error() string {
	switch {
	case e.Pod != "" && e.Field != "":
		return fmt.Sprintf("pod %q was refused: %s does not match the run", e.Pod, e.Field)
	case e.Field != "":
		return fmt.Sprintf("the pod was refused: %s does not match the run", e.Field)
	}
	return ErrAdoptionRefused.Error()
}

// Unwrap answers ErrAdoptionRefused.
func (e *AdoptionRefusal) Unwrap() error { return ErrAdoptionRefused }

// ErrGateGone is AwaitGatedStart's answer when no released pod is held under the reference and pod UID.
var ErrGateGone = errors.New("no released sandbox is held under this reference and pod")
