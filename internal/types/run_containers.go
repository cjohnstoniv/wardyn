// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

// ExtraNetworkProxied is RunExtraContainer.Network for an extra that runs in a pod of its own and is reached
// only through the run's proxy, over HTTP. "" is an extra that shares the agent's sandbox.
const ExtraNetworkProxied = "proxied"

// RunExtraContainer is one extra container a run keeps, as create admitted it.
type RunExtraContainer struct {
	Name           string                 `json:"name"`
	Image          string                 `json:"image"` // the admitted pin when admission pinned one
	Command        []string               `json:"command,omitempty"`
	Ports          []int                  `json:"ports,omitempty"`
	Network        string                 `json:"network,omitempty"`
	CPUMillis      int                    `json:"cpu_millis"`
	MemoryMiB      int                    `json:"memory_mib"`
	ImageAdmission *ImageAdmissionVerdict `json:"image_admission,omitempty"`
}

// Proxied reports whether the extra runs in a pod of its own, reached only through the run's proxy.
func (c RunExtraContainer) Proxied() bool { return c.Network == ExtraNetworkProxied }
