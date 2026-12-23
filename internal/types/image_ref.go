// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// safeImageRef is the character set an image reference may use where it reaches a runner's unit file,
// plist or env file, so a value from configuration or a register answer cannot inject a setting.
var safeImageRef = regexp.MustCompile(`^[A-Za-z0-9._:/@%+=-]+$`)

// SafeImageRef reports whether s is a non-empty image reference of at most 512 bytes in that set.
func SafeImageRef(s string) bool { return len(s) <= 512 && safeImageRef.MatchString(s) }

var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// DigestIdentity is a reference pinned by digest, <repository>[:tag]@sha256:<64 hex>, as its repository with
// any tag dropped and its digest. ok is false for any other reference, one named by tag alone included. The
// repository is kept as written: no registry or library default is added, so ubuntu and docker.io/library/ubuntu
// are two repositories here.
func DigestIdentity(ref string) (repository, digest string, ok bool) {
	name, digest, _ := strings.Cut(ref, "@")
	if !sha256Digest.MatchString(digest) || strings.ContainsAny(name, " \t\r\n\v\f") {
		return "", "", false
	}
	// A tag follows the last colon after the last slash; a colon before that slash is a registry's port.
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name = name[:i]
	}
	return name, digest, name != ""
}

// SameDigestImage reports whether a and b are both pinned by digest and name the same repository and digest,
// whatever tag either carries (DigestIdentity).
func SameDigestImage(a, b string) bool {
	ra, da, oka := DigestIdentity(a)
	rb, db, okb := DigestIdentity(b)
	return oka && okb && ra == rb && da == db
}

// PrewrappedRowFor is the row of rows that ref names: the one spelled exactly as ref when there is one; else, of
// those naming ref's repository and digest under another tag or none (SameDigestImage), a ready one before any
// other, then the oldest (CreatedAt, then ID). ok is false when none does. A ref not pinned by digest names only
// a row spelled exactly as it is.
func PrewrappedRowFor(ref string, rows []BaseImageEntry) (BaseImageEntry, bool) {
	if i := slices.IndexFunc(rows, func(b BaseImageEntry) bool { return b.Image == ref }); i >= 0 {
		return rows[i], true
	}
	var same []BaseImageEntry
	for _, b := range rows {
		if SameDigestImage(ref, b.Image) {
			same = append(same, b)
		}
	}
	if len(same) == 0 {
		return BaseImageEntry{}, false
	}
	ready := func(b BaseImageEntry) bool { return b.Check != nil && b.Check.Status == BaseImageCheckReady }
	return slices.MinFunc(same, func(x, y BaseImageEntry) int {
		if rx, ry := ready(x), ready(y); rx != ry {
			if rx {
				return -1
			}
			return 1
		}
		return cmp.Or(x.CreatedAt.Compare(y.CreatedAt), strings.Compare(x.ID.String(), y.ID.String()))
	}), true
}
