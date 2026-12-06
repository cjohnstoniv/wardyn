// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// installPin downloads and checks one CLI, pushes it and runs its version check.
func installPin(ctx context.Context, g ToolsGuest, o ToolsOptions, p ToolPin) error {
	f, err := fetchPinned(ctx, o.HTTP, p, o.Cache)
	if err != nil {
		return err
	}
	r, size, err := pinnedBytes(f, p) // closes f on error
	if err == nil {
		err = g.Push(ctx, p.Dest, 0o755, r, size)
		_ = r.Close()
	}
	if err != nil {
		return fmt.Errorf("pushing %s: %w", p.ID, err)
	}
	out, exit, err := g.Run(ctx, p.VersionArgv)
	switch {
	case err != nil:
		return err
	case exit != 0:
		return fmt.Errorf("%s version check exited %d", p.ID, exit)
	case !strings.Contains(out, p.Version):
		return fmt.Errorf("%s version check printed %q, not %s", p.ID, strings.TrimSpace(out), p.Version)
	}
	return nil
}

// httpsOnly is a client that refuses a redirect to anything but https.
func httpsOnly(c *http.Client) *http.Client {
	cc := *c
	prev := c.CheckRedirect
	cc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing a redirect to %s", req.URL.Redacted())
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &cc
}

// fetchPinned returns p's download in dir as an open file at offset 0, checked
// against its SHA-256 through that same handle, so what is pushed is what was
// checked. A file already in the cache is reused only if it still matches. A
// download that does not match is deleted and refused. The caller closes it.
//
// Updates of different bases and kept machines share dir, so the download runs
// under the pin's own lock: a second writer of the staging file would truncate
// the inode the first checked and pushes, and the first's clean-up would delete
// the second's staging file. Once renamed, the file is never written again.
func fetchPinned(ctx context.Context, c *http.Client, p ToolPin, dir string) (*os.File, error) {
	if err := mkdirPrivate(dir); err != nil {
		return nil, err
	}
	final := filepath.Join(dir, p.ID+"-"+p.Version+".download")
	unlock, err := lockFile(ctx, final+".lock", true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if f, err := os.Open(final); err == nil {
		if ok, herr := hasSHA256(f, p.SHA256); herr == nil && ok {
			return f, nil
		}
		_ = f.Close()
		_ = os.Remove(final)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpsOnly(c).Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", p.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: %s", p.ID, resp.Status)
	}
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	defer os.Remove(part)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, p.Size+1))
	if err == nil && (n > p.Size || hex.EncodeToString(h.Sum(nil)) != p.SHA256) {
		err = fmt.Errorf("%w: %s %s", ErrPinMismatch, p.ID, p.Version)
	} else if err != nil {
		err = fmt.Errorf("downloading %s: %w", p.ID, err)
	}
	if err == nil {
		err = os.Rename(part, final) // f still names the checked inode
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// hasSHA256 hashes f from the start and leaves it at offset 0.
func hasSHA256(f *os.File, want string) (bool, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	_, err := f.Seek(0, io.SeekStart)
	return hex.EncodeToString(h.Sum(nil)) == want, err
}

type pinnedReader struct {
	io.Reader
	closers []io.Closer
}

func (r pinnedReader) Close() error {
	var first error
	for _, c := range r.closers {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// pinnedBytes is the bytes to push from the checked file f: the file itself,
// or the one tar.gz member p names. Closing the result closes f.
func pinnedBytes(f *os.File, p ToolPin) (io.ReadCloser, int64, error) {
	if p.Extract == "" {
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return f, fi.Size(), nil
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%s archive: %w", p.ID, err)
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err != nil {
			_ = f.Close()
			if errors.Is(err, io.EOF) {
				return nil, 0, fmt.Errorf("%s archive has no %s", p.ID, p.Extract)
			}
			return nil, 0, fmt.Errorf("%s archive: %w", p.ID, err)
		}
		if h.Typeflag == tar.TypeReg && h.Name == p.Extract {
			if h.Size <= 0 || h.Size > maxToolBytes {
				_ = f.Close()
				return nil, 0, fmt.Errorf("%s member %s has size %d", p.ID, p.Extract, h.Size)
			}
			return pinnedReader{tr, []io.Closer{zr, f}}, h.Size, nil
		}
	}
}
