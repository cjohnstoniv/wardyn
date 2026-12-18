// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "time"

// RunAdoptedContainer is one container of a pod a run adopts, as create admitted it.
type RunAdoptedContainer struct {
	Name           string                 `json:"name"`
	Image          string                 `json:"image"`
	CPUMillis      int                    `json:"cpu_millis"`
	MemoryMiB      int                    `json:"memory_mib"`
	ImageAdmission *ImageAdmissionVerdict `json:"image_admission,omitempty"`
}

// RunPodAdoption is the terms of a run that adopts a pod Wardyn released: the namespace the pod lives in, the hash
// of the ticket that releases it, the containers admitted, and the pod the run is bound to once it is.
type RunPodAdoption struct {
	Namespace    string                `json:"namespace"`
	TicketSHA256 []byte                `json:"-"`
	Containers   []RunAdoptedContainer `json:"containers"`
	PodName      string                `json:"pod_name,omitempty"`
	PodUID       string                `json:"pod_uid,omitempty"`
	BoundAt      *time.Time            `json:"bound_at,omitempty"`
	Refusal      string                `json:"refusal,omitempty"`
}
