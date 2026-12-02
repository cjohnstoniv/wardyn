// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"errors"
	"io"
	"sync"
)

// StageError is a staging that did not reach an exit code. Class is the only text a caller may log or send:
// "timeout", "sandbox_gone", "exec_unsupported" or "exec_failed". The cause is kept for errors.Is and is never
// formatted, since a runtime's error text can carry what the image wrote.
type StageError struct {
	Class string
	cause error
}

func (e *StageError) Error() string { return "run inputs could not be staged: " + e.Class }
func (e *StageError) Unwrap() error { return e.cause }

func stageError(ctx context.Context, err error) *StageError {
	class := "exec_failed"
	switch {
	case ctx.Err() != nil:
		class = "timeout"
	case errors.Is(err, ErrSandboxGone):
		class = "sandbox_gone"
	case errors.Is(err, ErrExecStreamUnsupported):
		class = "exec_unsupported"
	}
	return &StageError{Class: class, cause: err}
}

// StageViaExecStream runs argv in ref as its own exec session, apart from the agent's: no recorder wraps it and no
// output sink reads it, so nothing the image prints reaches a run's output, replay or recording. Stdout and stderr
// are both drained concurrently into io.Discard, so a full pipe cannot stall the exec, and neither is kept, logged or
// returned. It answers the exec's own waited exit code, or a *StageError.
func StageViaExecStream(ctx context.Context, r interface {
	ExecStream(context.Context, string, ExecSpec) (*ExecSession, error)
}, ref string, argv []string) (int, error) {
	sess, err := r.ExecStream(ctx, ref, ExecSpec{Argv: argv})
	if err != nil {
		return -1, stageError(ctx, err)
	}
	defer func() { _ = sess.Close() }() //nolint:errcheck // tears down this exec only
	if sess.Stdin != nil {
		_ = sess.Stdin.Close() //nolint:errcheck // the script reads nothing
	}
	var wg sync.WaitGroup
	for _, rd := range []io.Reader{sess.Stdout, sess.Stderr} {
		if rd == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, rd) //nolint:errcheck // discarded on purpose
		}()
	}
	code, werr := sess.Wait()
	drained := make(chan struct{})
	go func() { wg.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-ctx.Done():
		_ = sess.Close() //nolint:errcheck // a cut stream ends its drains
		<-drained
	}
	if werr != nil {
		return -1, stageError(ctx, werr)
	}
	return code, nil
}
