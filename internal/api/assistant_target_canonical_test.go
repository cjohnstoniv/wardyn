// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A session stores the target's key and the draft-mark lookup compares the canonical form, so every uuid form the
// parser accepts resolves to the canonical key.
func TestAssistantResolveTargetStoresTheCanonicalID(t *testing.T) {
	site, _ := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-canonical"
	id := f.seedRun(t, person)
	canon := id.String()
	for _, c := range []struct{ name, in string }{
		{"canonical stays unchanged", canon},
		{"upper case", strings.ToUpper(canon)},
		{"braced", "{" + canon + "}"},
		{"urn", "urn:uuid:" + canon},
		{"undashed", strings.ReplaceAll(canon, "-", "")},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/", nil)
			out, ref := srv.assistantResolveTarget(r, types.AssistantTarget{Kind: types.AssistantTargetRun, ID: c.in}, assistantSnapshot{Principal: person})
			if ref != nil {
				t.Fatalf("resolve %q refused: %+v", c.in, ref)
			}
			if got := out.key(); got != canon {
				t.Errorf("key() = %q, want %q", got, canon)
			}
		})
	}
}
