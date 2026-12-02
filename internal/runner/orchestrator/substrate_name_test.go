// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The substrate of a created sandbox is the one it was created on, whatever the class would route to now; a ref no
// substrate holds is an error with two local substrates, never a guess.
func TestSubstrateNameOfRef(t *testing.T) {
	ctx := context.Background()
	docker := &fakeSubstrate{name: "docker", classes: []types.ConfinementClass{types.CC1}, refPrefix: "d-"}
	k8s := &fakeSubstrate{name: "k8s", classes: []types.ConfinementClass{types.CC1, types.CC2}, refPrefix: "k-"}
	o := New(docker, k8s)
	sb, err := o.CreateSandbox(ctx, runner.SandboxSpec{RunID: uuid.New(), ConfinementClass: types.CC1})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := o.SubstrateNameOfRef(ctx, sb.Ref); err != nil || got != "docker" {
		t.Errorf("SubstrateNameOfRef(created on docker) = %q, %v, want docker", got, err)
	}
	sb2, err := o.CreateSandbox(ctx, runner.SandboxSpec{RunID: uuid.New(), ConfinementClass: types.CC2})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := o.SubstrateNameOfRef(ctx, sb2.Ref); err != nil || got != "k8s" {
		t.Errorf("SubstrateNameOfRef(created on k8s) = %q, %v, want k8s", got, err)
	}
	if got, err := o.SubstrateNameOfRef(ctx, "never-created"); err == nil {
		t.Errorf("SubstrateNameOfRef(unknown ref) = %q, want an error", got)
	}
}
