// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package termframe reads the lines wardyn-rec frames its terminal copy of an agent's output with, when a runner asks
// for them (types.RecorderTerminalEnv): the runner's stream of that terminal is the run's output, so it drops the lines,
// and it takes a framed stream that does not end with the closing line as incomplete.
//
// The lines say only what the recorder saw. The task writes to the same terminal and can forge or bury the closing
// line, so the frame is a completeness signal for the task's own output, never evidence about the task.
package termframe

import (
	"bytes"
	"errors"
	"io"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrUnconfirmed ends the copy of a framed stream that did not end with the recorder's closing line: the recorder did
// not confirm that its terminal copy holds all of the agent's output (it dropped some, or it stopped first), so the
// run's output is incomplete.
var ErrUnconfirmed = errors.New("termframe: the recorder did not confirm that its terminal copy holds all of the agent's output")

// Note is the line Writer adds at the end of such a stream, where a reader of the output sees it. It is not in the
// recording, so the recording never continues an output that ends with it.
const Note = "\r\n[Wardyn: this terminal output may be incomplete. The recorder did not confirm that its copy holds all " +
	"of the agent's output. The run's recording, if it was delivered, is kept separately.]\r\n"

// A line may end in "\r\n" (a terminal's, which turns the recorder's "\n" into it) or "\n".
var (
	opening = [][]byte{[]byte(types.RecorderStdoutLine + "\r\n"), []byte(types.RecorderStdoutLine + "\n")}
	closing = [][]byte{[]byte(types.RecorderStdoutEndLine + "\r\n"), []byte(types.RecorderStdoutEndLine + "\n")}
)

// Writer passes a recorded agent's terminal stream to the writer it wraps. A stream that opens with
// types.RecorderStdoutLine is framed: that line is dropped, and so is a types.RecorderStdoutEndLine that ends the stream,
// which confirms the copy whole. Any other stream is passed as it is, a stream whose opening line never arrived whole
// included: it cannot be told from an older recorder's. A missing closing line is no proof of lost output either: a
// diagnostic the recorder wrote late can follow it. Only bytes that may yet be one of those lines
// are held back: the start of a stream while it may still be the opening line, and, in a framed stream, a tail that
// may be the start of the closing line. A prompt the agent waits at is passed at once, unless it ends with the start of the closing line.
type Writer struct {
	w       io.Writer
	decided bool   // the stream's start has been judged
	framed  bool   // the stream opened with the recorder's line
	held    []byte // bytes not yet passed
}

// New returns a Writer passing to w.
func New(w io.Writer) *Writer { return &Writer{w: w} }

func (f *Writer) Write(p []byte) (int, error) {
	if f.decided && !f.framed {
		return f.w.Write(p)
	}
	f.held = append(f.held, p...)
	if !f.decided {
		n, open := openingLen(f.held)
		if open {
			return len(p), nil
		}
		f.decided, f.framed, f.held = true, n > 0, f.held[n:]
	}
	keep := 0
	if f.framed {
		keep = closingHeld(f.held)
	}
	if err := f.pass(len(f.held) - keep); err != nil {
		return 0, err
	}
	return len(p), nil
}

// End is called once, when the copy into the Writer has ended with copyErr (nil at the stream's EOF). It passes what is
// still held and returns the copy's verdict: copyErr; else ErrUnconfirmed for a framed stream that did not end with the
// closing line, after Note is passed; else an error passing the held bytes.
func (f *Writer) End(copyErr error) error {
	f.decided = true // a stream that ended inside what could have been the opening line was not framed
	if f.framed && copyErr == nil {
		for _, c := range closing {
			if bytes.HasSuffix(f.held, c) {
				return f.pass(len(f.held) - len(c))
			}
		}
	}
	err := f.pass(len(f.held))
	if f.framed {
		_, _ = io.WriteString(f.w, Note)
		err = ErrUnconfirmed
	}
	if copyErr != nil {
		return copyErr
	}
	return err
}

// pass writes the first n bytes held and keeps the rest.
func (f *Writer) pass(n int) error {
	if n <= 0 {
		return nil
	}
	_, err := f.w.Write(f.held[:n])
	f.held = append(f.held[:0], f.held[n:]...)
	return err
}

// openingLen is the length of the opening line that starts b, with open true while b is still too short to tell.
func openingLen(b []byte) (n int, open bool) {
	for _, o := range opening {
		if bytes.HasPrefix(b, o) {
			return len(o), false
		}
	}
	for _, o := range opening {
		if len(b) < len(o) && bytes.HasPrefix(o, b) {
			return 0, true
		}
	}
	return 0, false
}

// closingHeld is the length of the longest tail of b that is the closing line or the start of it.
func closingHeld(b []byte) int {
	for k := min(len(b), len(closing[0])); k > 0; k-- {
		for _, c := range closing {
			if bytes.HasPrefix(c, b[len(b)-k:]) {
				return k
			}
		}
	}
	return 0
}
