// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// SubstrateNameFor names the local substrate a sandbox of class is created on: the named executor's, or, with none
// named, the first that advertises the class, as CreateSandbox routes it. Nothing is created or recorded.
func (o *Orchestrator) SubstrateNameFor(ctx context.Context, executor string, class types.ConfinementClass) (string, error) {
	if executor != "" {
		sub, ok := o.local(executor)
		if !ok {
			return "", fmt.Errorf("%w: %q is not an executor of this deployment", runner.ErrExecutorUnavailable, executor)
		}
		return sub.Name(), nil
	}
	sub, err := o.substrateFor(ctx, class)
	if err != nil {
		return "", err
	}
	return sub.Name(), nil
}
