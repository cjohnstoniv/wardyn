// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"os"
	"time"
)

// asciinemaStderrGrace is the longest runAsciinema waits, once asciinema has exited, for what it wrote to stderr to
// reach wardyn-rec's own stderr. A var so a test can shorten it.
var asciinemaStderrGrace = time.Second

// childStderr is the stderr for a child process whose diagnostics are best effort: a pipe wardyn-rec drains for as
// long as the child runs, so a child that writes more than a pipe holds never blocks on a stderr nobody reads, and
// wardyn-rec never waits on it. What is read is forwarded to dst; when dst takes it slower than the child writes, the
// excess is dropped. finish, called once after the child has exited, waits asciinemaStderrGrace at most for the
// forwarding, then stops it. Without a pipe it is dst itself.
func childStderr(dst io.Writer) (io.Writer, func()) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return dst, func() {}
	}
	chunks := make(chan []byte, 64)
	go func() {
		defer close(chunks)
		buf := make([]byte, 32<<10)
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				select {
				case chunks <- append([]byte(nil), buf[:n]...):
				default: // dst is behind: drop it, and never stop reading
				}
			}
			if err != nil {
				return
			}
		}
	}()
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		for b := range chunks {
			_, _ = dst.Write(b)
		}
	}()
	return pw, func() {
		_ = pw.Close()
		select {
		case <-forwarded:
		case <-time.After(asciinemaStderrGrace):
		}
		_ = pr.Close()
	}
}
