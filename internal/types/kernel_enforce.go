// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

// KernelControls is a policy's say over in-kernel controls (docs/POLICIES.md#kernel). Nil, or an empty
// field, asks for nothing. A layer below can only turn enforcement on, never off.
type KernelControls struct {
	// Enforce "on" asks for Tetragon's in-kernel enforcement on the run's agent pod: Kubernetes, CC1 only, with the
	// deployment's switch on (WARDYN_K8S_KERNEL_ENFORCE). A run that cannot have it is refused, never started
	// without it. "" and "off" ask for none.
	Enforce KernelEnforce `json:"enforce,omitempty"`
}

// KernelEnforce is kernel.enforce's value.
type KernelEnforce string

const (
	KernelEnforceOn  KernelEnforce = "on"
	KernelEnforceOff KernelEnforce = "off"
)

// Valid reports whether e is one of kernel.enforce's values ("" included).
func (e KernelEnforce) Valid() bool {
	return e == "" || e == KernelEnforceOn || e == KernelEnforceOff
}

// EnforceOn reports whether k asks for in-kernel enforcement. A nil k asks for none.
func (k *KernelControls) EnforceOn() bool {
	return k != nil && k.Enforce == KernelEnforceOn
}
