// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package conformance

import (
	"bytes"
	"io"
	"sync"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// drainBoth reads an ExecSession's stdout and stderr concurrently so neither
// pipe can block the exec, and returns a func that yields the combined text
// once both are done. Used for the loopback-relay listener, whose only output
// is diagnostic.
func drainBoth(sess *runner.ExecSession) func() string {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var buf bytes.Buffer
	wg.Add(2)
	for _, rd := range []io.Reader{sess.Stdout, sess.Stderr} {
		go func(rd io.Reader) {
			defer wg.Done()
			b, _ := io.ReadAll(rd)
			mu.Lock()
			buf.Write(b)
			mu.Unlock()
		}(rd)
	}
	return func() string {
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}
