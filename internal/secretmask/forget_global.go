// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretmask

import "errors"

// ForgetGlobal drops the current values of the credential (owner, name) from this process at once, without the
// grace EvictGlobal keeps: for values registered ahead of a check that then refused them, which were never stored
// or handed out. A value another credential holds stays masked under that one, and a value still in a retirement's
// grace stays masked until that grace ends, even when it has the same bytes as a value forgotten here. It forgets
// this process's cache only, so a credential whose values a Backend committed (a non-empty owner) is refused and
// stays masked.
func (r *Registry) ForgetGlobal(owner, name string) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backend != nil && owner != "" {
		return errors.New("secretmask: a committed credential's values are retired, never forgotten")
	}
	delete(r.current, globalKey{owner, name})
	r.reflattenLocked()
	return nil
}
