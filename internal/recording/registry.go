// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/component"
)

// Deps are the platform primitives a recording.Store constructor may use. New
// seams keep their own typed Deps so heterogeneous construction stays type-safe.
type Deps struct {
	// Dir is the base directory for filesystem-backed stores. Empty => disabled
	// (fs-specific; pg ignores it).
	Dir string
	// Pool is the shared pgxpool the pg-backed store persists through, so
	// recordings are visible to every replica instead of one pod's local disk.
	Pool *pgxpool.Pool
}

// Constructor builds a Store from Deps. It may return (nil, nil) to mean
// "recording disabled" (the fs store with an empty Dir), which callers treat as
// no-recording.
type Constructor func(Deps) (Store, error)

var reg = component.NewRegistry[Constructor]("pg")

// Register adds a recording-store implementation; call it from an init().
func Register(name string, c Constructor) { reg.Register(name, c) }

// Names returns the registered store names (for /healthz and error messages).
func Names() []string { return reg.Names() }

// New constructs the recording store selected by name (empty => default).
func New(name string, d Deps) (Store, error) {
	ctor, _, err := reg.Resolve(name)
	if err != nil {
		return nil, err
	}
	s, err := ctor(d)
	if err != nil || s == nil {
		return nil, err
	}
	// Qualified here, before any run records: erasure needs it (RunDeleter).
	if err := RequireRunDeleter(s); err != nil {
		return nil, err
	}
	return s, nil
}

func init() {
	// "off" is spelled out because FlagEnv keeps a compiled default when an
	// env value is EMPTY, so an empty WARDYN_RECORDING_DIR alone can't disable
	// recording without hitting NewFSStore's MkdirAll on a read-only root FS.
	Register("off", func(Deps) (Store, error) { return nil, nil })
	Register("fs", func(d Deps) (Store, error) {
		if d.Dir == "" {
			return nil, nil // recording disabled (no replay/upload)
		}
		s, err := NewFSStore(d.Dir)
		if err != nil {
			return nil, err
		}
		return s, nil // avoid the typed-nil interface trap
	})
}
