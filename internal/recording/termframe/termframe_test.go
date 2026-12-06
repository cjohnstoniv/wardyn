// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package termframe

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// feed writes stream to a new Writer in chunks of size n (the whole stream when n is 0) and ends it with copyErr.
func feed(t *testing.T, stream string, n int, copyErr error) (string, error) {
	t.Helper()
	var out bytes.Buffer
	f := New(&out)
	b := []byte(stream)
	if n == 0 {
		n = len(b) + 1
	}
	for len(b) > 0 {
		k := min(n, len(b))
		if w, err := f.Write(b[:k]); err != nil || w != k {
			t.Fatalf("Write = %d, %v; want %d, nil", w, err, k)
		}
		b = b[k:]
	}
	err := f.End(copyErr)
	return out.String(), err
}

// Every verdict holds however the stream is split: whole, byte by byte, and in chunks that cut the lines apart.
var splits = []int{0, 1, 2, 7, 33}

func TestWriter_AStreamWithoutTheOpeningLineIsPassedAsItIs(t *testing.T) {
	for _, stream := range []string{
		"",
		"hello\r\n",
		"wardyn",                                 // stops inside what could have been the opening line
		types.RecorderStdoutLine,                 // the line without its end
		"wardyn-rec: terminal output falls\r\nx", // diverges inside it
		"x" + types.RecorderStdoutLine + "\r\nok", // not at the start
		"ok\r\n" + types.RecorderStdoutEndLine + "\r\n",
	} {
		for _, n := range splits {
			got, err := feed(t, stream, n, nil)
			if got != stream || err != nil {
				t.Errorf("%q in chunks of %d: passed %q, end %v; want it as it is and a clean end", stream, n, got, err)
			}
		}
	}
}

func TestWriter_AFramedStreamThatEndsWithTheClosingLineIsWhole(t *testing.T) {
	for _, nl := range []string{"\r\n", "\n"} {
		for _, body := range []string{"", "done", "line one\r\nline two\r\n", "wardyn-rec: terminal\r\n"} {
			stream := types.RecorderStdoutLine + nl + body + types.RecorderStdoutEndLine + nl
			for _, n := range splits {
				got, err := feed(t, stream, n, nil)
				if got != body || err != nil {
					t.Errorf("%q in chunks of %d: passed %q, end %v; want %q and a clean end", stream, n, got, err, body)
				}
			}
		}
	}
}

// A framed stream without the closing line at its very end was not confirmed whole: the output says so where it is read,
// and the copy ends in ErrUnconfirmed, so the run's output is stored incomplete. A closing line that output follows (the
// task's own, or bytes written after the recorder's) confirms nothing.
func TestWriter_AFramedStreamWithoutTheClosingLineIsUnconfirmed(t *testing.T) {
	for _, body := range []string{
		"",
		"partial output",
		"partial output\r\nwardyn-rec: terminal output en",
		"early\r\n" + types.RecorderStdoutEndLine + "\r\nlate\r\n",
		types.RecorderStdoutEndLine + "\r\n\r\n",
	} {
		stream := types.RecorderStdoutLine + "\r\n" + body
		for _, n := range splits {
			got, err := feed(t, stream, n, nil)
			if got != body+Note || !errors.Is(err, ErrUnconfirmed) {
				t.Errorf("%q in chunks of %d: passed %q, end %v; want the body, the note and ErrUnconfirmed", stream, n, got, err)
			}
		}
	}
}

// A copy that failed keeps its own error, which already marks the output incomplete; a framed one still gets the note.
func TestWriter_ACopyErrorIsKept(t *testing.T) {
	cut := errors.New("stream cut")
	framed := types.RecorderStdoutLine + "\r\nsome" + types.RecorderStdoutEndLine + "\r\n"
	if got, err := feed(t, framed, 0, cut); !errors.Is(err, cut) || got != "some"+types.RecorderStdoutEndLine+"\r\n"+Note {
		t.Errorf("framed: passed %q, end %v; want everything, the note and the copy's error", got, err)
	}
	if got, err := feed(t, "plain", 0, cut); !errors.Is(err, cut) || got != "plain" {
		t.Errorf("unframed: passed %q, end %v; want it as it is and the copy's error", got, err)
	}
}

// Only bytes that may be the closing line are held back, so a live reader sees a prompt the agent waits at.
func TestWriter_OnlyAPossibleClosingLineIsHeldBack(t *testing.T) {
	var out bytes.Buffer
	f := New(&out)
	_, _ = f.Write([]byte(types.RecorderStdoutLine + "\r\n"))
	_, _ = f.Write([]byte("Continue? [y/N] "))
	if out.String() != "Continue? [y/N] " {
		t.Fatalf("passed %q before the stream ended, want the prompt", out.String())
	}
	_, _ = f.Write([]byte("y\r\nwardyn-rec"))
	if out.String() != "Continue? [y/N] y\r\n" {
		t.Fatalf("passed %q, want all but the possible start of the closing line", out.String())
	}
	_, _ = f.Write([]byte(" said hi\r\n"))
	if out.String() != "Continue? [y/N] y\r\nwardyn-rec said hi\r\n" {
		t.Fatalf("passed %q, want the held bytes once they are not the closing line", out.String())
	}
}
