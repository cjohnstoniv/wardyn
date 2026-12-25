// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"strings"
	"testing"
)

// writeFunc is an io.Writer of a function.
type writeFunc func([]byte)

func (w writeFunc) Write(p []byte) (int, error) { w(p); return len(p), nil }

// A secret typed or pasted at a terminal, several lines of it too, is read whole and never shown, and the
// terminal shows typing again afterwards.
func TestReadTypedSecretIsHidden(t *testing.T) {
	keyboard, tty := openPTYPair(t)
	typed := false
	// The prompt is written once echo is off: type then.
	prompt := writeFunc(func([]byte) {
		if typed {
			return
		}
		typed = true
		if _, err := keyboard.WriteString("-----BEGIN KEY-----\n\nabc123\n\x04"); err != nil {
			t.Error(err)
		}
	})
	got, err := readTypedSecret(tty, prompt, "k")
	if want := "-----BEGIN KEY-----\n\nabc123"; err != nil || got != want {
		t.Fatalf("readTypedSecret = %q, %v, want %q", got, err, want)
	}
	if _, err := keyboard.WriteString("shown\n"); err != nil {
		t.Fatal(err)
	}
	var screen []byte
	buf := make([]byte, 256)
	for !strings.Contains(string(screen), "shown") {
		n, err := keyboard.Read(buf)
		if err != nil && err != io.EOF {
			t.Fatalf("read the screen: %v (so far %q)", err, screen)
		}
		screen = append(screen, buf[:n]...)
	}
	if strings.Contains(string(screen), "abc123") || strings.Contains(string(screen), "BEGIN") {
		t.Errorf("the secret reached the screen: %q", screen)
	}
}
