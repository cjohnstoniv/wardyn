// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"

	"github.com/distribution/reference"
)

// A service identity's prewrapped_prefix (store.ServiceIdentity.PrewrappedPrefix) is the one registry namespace it
// may register prewrapped images under. The identity grant form is the image capability's own prefix form
// (imagePrefixGrant), with one more rule: the prefix names a repository namespace, never a whole registry.

// servicePrewrappedPrefixMsg is the 422 sentence for a prewrapped_prefix that is not such a prefix.
const servicePrewrappedPrefixMsg = `prewrapped_prefix must be "<registry host>/<path>/*": a lowercase registry host, at least one path segment, ` +
	`and one "*" as the whole last segment, with no tag, digest, whitespace, "." or ".." segment, at most 255 characters; "" removes it`

// servicePrewrappedPrefix reads a service identity's prewrapped_prefix as an image prefix grant (imagePrefixGrant)
// that names a repository namespace, never a whole registry: at least one path segment after the host. Nothing is
// trimmed or normalised; the value is compared as stored.
func servicePrewrappedPrefix(grant string) (string, bool) {
	prefix, ok := imagePrefixGrant(grant)
	return prefix, ok && grant == strings.TrimSpace(grant) && len(grant) <= 255 && strings.Contains(prefix, "/")
}

func servicePrewrappedPrefixOK(grant string) bool { _, ok := servicePrewrappedPrefix(grant); return ok }

// servicePrewrappedCovers: image is a canonical, digest-pinnable reference that reference.ParseNamed reads back byte
// for byte (so no percent-escape, upper-case path, implicit Docker Hub name or second ":" reaches a registry spelt
// otherwise than it was matched), whose repository is under prefix (imagePrefixCovers).
func servicePrewrappedCovers(prefix, image string) bool {
	named, err := reference.ParseNamed(image)
	return err == nil && named.String() == image && imagePrefixCovers(prefix, image)
}
