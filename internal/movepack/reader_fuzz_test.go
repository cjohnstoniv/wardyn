// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package movepack_test

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/movepack"
)

// FuzzReader: the agent wrote every byte of a move stream, so no input may panic the reader whole, entry by entry.
// Seeds are streams the writer makes. Run as a test it runs the seeds only.
func FuzzReader(f *testing.F) {
	set := movepack.Set{Roots: []string{"/home/agent/work"}}
	var buf bytes.Buffer
	w, err := movepack.NewWriter(&buf, set)
	if err != nil {
		f.Fatal(err)
	}
	if err := w.Add(movepack.Header{Path: "home/agent/work/a.txt", Type: movepack.TypeFile, Mode: 0o644, Size: 2}, strings.NewReader("a\n")); err != nil {
		f.Fatal(err)
	}
	if _, err := w.Close(); err != nil {
		f.Fatal(err)
	}
	f.Add(buf.Bytes())
	f.Add(buf.Bytes()[:buf.Len()/2])
	f.Add([]byte{})
	f.Add(bytes.Repeat([]byte{0}, 1024))
	f.Fuzz(func(t *testing.T, in []byte) {
		r, err := movepack.NewReader(bytes.NewReader(in), movepack.Options{Set: set})
		if err != nil {
			return
		}
		defer r.Close()
		for {
			_, content, err := r.Next()
			if err != nil {
				return
			}
			if content != nil {
				_, _ = io.Copy(io.Discard, content)
			}
		}
	})
}
