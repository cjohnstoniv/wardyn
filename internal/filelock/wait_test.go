// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package filelock

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWait(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	other := errors.New("not a held lock")
	for name, c := range map[string]struct {
		ctx     context.Context
		limit   time.Duration
		refused int   // how many tries find the lock held; -1 for all
		then    error // what the try after them answers
		want    error
		tries   int // 0 for more than one
	}{
		"free":                       {t.Context(), time.Minute, 0, nil, nil, 1},
		"free with an ended context": {ended, time.Minute, 0, nil, nil, 1},
		"held with an ended context": {ended, time.Minute, -1, nil, context.Canceled, 1},
		"let go of":                  {t.Context(), time.Minute, 3, nil, nil, 4},
		"held past the limit":        {t.Context(), 20 * time.Millisecond, -1, nil, ErrLocked, 0},
		"another error":              {t.Context(), time.Minute, 1, other, other, 2},
	} {
		t.Run(name, func(t *testing.T) {
			tries := 0
			err := Wait(c.ctx, c.limit, func() error {
				tries++
				if c.refused < 0 || tries <= c.refused {
					return ErrLocked
				}
				return c.then
			})
			if !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
				t.Errorf("Wait = %v, want %v", err, c.want)
			}
			if c.refused < 0 && !errors.Is(err, ErrLocked) {
				t.Errorf("Wait = %v for a lock that stayed held, want ErrLocked", err)
			}
			if c.tries > 0 && tries != c.tries || c.tries == 0 && tries < 2 {
				t.Errorf("tried %d times, want %d (0: more than once)", tries, c.tries)
			}
		})
	}
}
