// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"
	"testing"
)

// The refusal names every form that proves the proxy image: a release tag, a stamped digest, and a mirror's copy
// pinned by a digest whose content is the release's.
func TestPostQuantumProxyUnprovenSentence_NamesTheMirrorProofByContent(t *testing.T) {
	for _, want := range []string{"release tag", "stamped with", "a mirror's copy is proven by such a digest", "whose content is the release's proxy image"} {
		if !strings.Contains(postQuantumProxyUnprovenSentence, want) {
			t.Errorf("sentence %q lacks %q", postQuantumProxyUnprovenSentence, want)
		}
	}
	if strings.Contains(postQuantumProxyUnprovenSentence, "only by such a digest") {
		t.Error("sentence still says a mirror's copy is proven only by a stamped digest")
	}
}
