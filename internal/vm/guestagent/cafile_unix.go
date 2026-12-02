// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"bytes"
	"fmt"
	"os"
)

// caFullBundle is the file at roots followed by ca: the content of the full CA bundle.
func caFullBundle(roots string, ca []byte) ([]byte, error) {
	sys, err := os.ReadFile(roots)
	if err != nil {
		return nil, fmt.Errorf("the system roots: %w", err)
	}
	var b bytes.Buffer
	b.Write(sys)
	if !bytes.HasSuffix(sys, []byte("\n")) {
		b.WriteByte('\n')
	}
	b.Write(ca)
	return b.Bytes(), nil
}

// writeCAFull writes base in dirFD (the directory dir, which only labels errors) as the file at roots followed by
// ca, 0644 and root's: every exec reads it. It is made and renamed through dirFD, as a managed file is (replaceInDir).
func writeCAFull(roots string, ca []byte, dirFD int, dir, base string) error {
	b, err := caFullBundle(roots, ca)
	if err != nil {
		return err
	}
	return replaceInDir(dirFD, dir, base, 0o644, func(f *os.File) error {
		_, err := f.Write(b)
		return err
	})
}
