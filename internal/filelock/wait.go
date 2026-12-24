// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package filelock

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// retryEvery is how often Wait tries a held lock again.
const retryEvery = 5 * time.Millisecond

// Wait calls try, which takes a lock with TryLock, until it answers anything but ErrLocked. It gives up with an
// error that is ErrLocked once ctx ends or limit has passed since the first refusal. try runs at least once, so a
// free lock is taken even when ctx has already ended.
func Wait(ctx context.Context, limit time.Duration, try func() error) error {
	err := try()
	if !errors.Is(err, ErrLocked) {
		return err
	}
	stop := time.NewTimer(limit)
	defer stop.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
		case <-stop.C:
			return fmt.Errorf("%w: gave up after %s", ErrLocked, limit)
		case <-time.After(retryEvery):
		}
		if err := try(); !errors.Is(err, ErrLocked) {
			return err
		}
	}
}
