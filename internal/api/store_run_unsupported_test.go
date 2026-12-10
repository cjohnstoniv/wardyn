// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// unsupportedRunMethods answers the six run methods every store.Store carries as errors.ErrUnsupported, which is
// the answer of a store that cannot do them. A double that implements store.Store without embedding it embeds this
// for the six it does not model; the handlers read ErrUnsupported as they once read the method being absent.
type unsupportedRunMethods struct{}

func (unsupportedRunMethods) SetRunFailureHint(context.Context, uuid.UUID, string) error {
	return errors.ErrUnsupported
}

func (unsupportedRunMethods) SetRunStatusDetail(context.Context, uuid.UUID, string) error {
	return errors.ErrUnsupported
}

func (unsupportedRunMethods) SetRunSizing(context.Context, uuid.UUID, store.RunSizing) error {
	return errors.ErrUnsupported
}

func (unsupportedRunMethods) KillRunAtLifetimeIf(context.Context, uuid.UUID, types.RunEndReason, string, time.Time) (bool, error) {
	return false, errors.ErrUnsupported
}

func (unsupportedRunMethods) RunAgentStopped(context.Context, uuid.UUID) (bool, error) {
	return false, errors.ErrUnsupported
}

func (unsupportedRunMethods) RunCapacity(context.Context, store.RunCapacityOpts) (store.RunCapacity, error) {
	return store.RunCapacity{}, errors.ErrUnsupported
}

// unsupportedRunStore is the embedded store.Store of a double that models only some of the store, with the six run
// methods answering ErrUnsupported instead of reaching the nil interface a bare store.Store would hold. A double
// that models one of the six declares it and wins.
type unsupportedRunStore struct{ store.Store }

func (unsupportedRunStore) SetRunFailureHint(ctx context.Context, id uuid.UUID, hint string) error {
	return unsupportedRunMethods{}.SetRunFailureHint(ctx, id, hint)
}

func (unsupportedRunStore) SetRunStatusDetail(ctx context.Context, id uuid.UUID, detail string) error {
	return unsupportedRunMethods{}.SetRunStatusDetail(ctx, id, detail)
}

func (unsupportedRunStore) SetRunSizing(ctx context.Context, id uuid.UUID, z store.RunSizing) error {
	return unsupportedRunMethods{}.SetRunSizing(ctx, id, z)
}

func (unsupportedRunStore) KillRunAtLifetimeIf(ctx context.Context, id uuid.UUID, reason types.RunEndReason, detail string, now time.Time) (bool, error) {
	return unsupportedRunMethods{}.KillRunAtLifetimeIf(ctx, id, reason, detail, now)
}

func (unsupportedRunStore) RunAgentStopped(ctx context.Context, id uuid.UUID) (bool, error) {
	return unsupportedRunMethods{}.RunAgentStopped(ctx, id)
}

func (unsupportedRunStore) RunCapacity(ctx context.Context, o store.RunCapacityOpts) (store.RunCapacity, error) {
	return unsupportedRunMethods{}.RunCapacity(ctx, o)
}
