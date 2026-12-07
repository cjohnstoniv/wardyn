// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// keepOnly is a store that records and replays but cannot erase: its method set is recording.Store's alone.
type keepOnly struct{ recording.Store }

// A store that cannot erase a run is refused when it is selected, before any run records into it. The built-in
// stores, and a store that is off, are not.
func TestNew_RefusesAStoreThatCannotEraseARun(t *testing.T) {
	recording.Register("keep-only-test", func(recording.Deps) (recording.Store, error) { return keepOnly{}, nil })
	s, err := recording.New("keep-only-test", recording.Deps{})
	if !errors.Is(err, recording.ErrNoRunDeleter) || s != nil {
		t.Fatalf("New(keep-only) = %v, %v, want no store and ErrNoRunDeleter", s, err)
	}
	if fs, err := recording.New("fs", recording.Deps{Dir: t.TempDir()}); err != nil || fs == nil {
		t.Fatalf("New(fs) = %v, %v, want the store", fs, err)
	}
	if off, err := recording.New("off", recording.Deps{}); err != nil || off != nil {
		t.Fatalf("New(off) = %v, %v, want no store and no error", off, err)
	}
	if err := recording.RequireRunDeleter(keepOnly{}); !errors.Is(err, recording.ErrNoRunDeleter) {
		t.Fatalf("RequireRunDeleter(keep-only) = %v", err)
	}
}
