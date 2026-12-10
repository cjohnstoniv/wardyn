// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import "io"

// readExecStdout reads at most limit bytes from an exec session's Stdout and reports whether the stream had MORE to give.
//
// The `capped` return is the point, and why this is a shared helper rather than two io.LimitReader calls. Both readers of a
// sandbox exec stream (the Files and Resources widgets) bound what they read, because the sandbox's stdout is not
// wardynd's to control. But an ExecSession's Stdout is an UNBUFFERED io.Pipe fed by ONE demux goroutine (runner.ExecSession's
// doc), so leaving bytes in it does not merely discard them: the in-sandbox process blocks on write, the demux goroutine
// blocks with it, and Wait, which both endpoints call next, never returns (the docker driver's Wait selects on the 5 s
// handler ctx: a stall, a 500, and a run.files.fail row per poll tick). Draining to EOF would contradict the cap's
// rationale (a chatty sandbox must not park this handler), so the caller SKIPS Wait when capped is true and lets the
// deferred Close tear the exec down, releasing the demux goroutine and the blocked writer. capped is also the honest answer
// to "is this list complete?": byte-cap truncation alone must never leave truncated=false on the wire. err is only ever a
// real read failure: hitting the limit is reported through capped, never as an error, because ReadAll stops at the limit.
func readExecStdout(r io.Reader, limit int64) (out []byte, capped bool, err error) {
	if r == nil {
		return nil, false, nil
	}
	// limit+1: the one extra byte is how "exactly limit bytes and EOF" is told
	// apart from "limit bytes and more waiting".
	out, err = io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(out)) > limit {
		return out[:limit], true, nil
	}
	return out, false, err
}
