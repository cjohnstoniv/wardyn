// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"bytes"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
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

// writeCAFull writes dst as the file at roots followed by ca, 0644 and root's: every exec reads it.
func writeCAFull(roots string, ca []byte, dst string) error {
	b, err := caFullBundle(roots, ca)
	if err != nil {
		return err
	}
	// Created fresh and never followed, as a managed file is (writeFile): a link left at the temp name
	// by the agent user cannot redirect root's write.
	tmp := dst + ".wardyn-tmp"
	_ = os.Remove(tmp)
	fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	_, err = fh.Write(b)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
