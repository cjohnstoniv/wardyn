// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func readRefsOf(t *testing.T, scope json.RawMessage) *[]string {
	t.Helper()
	var sc struct {
		ReadRefs *[]string `json:"read_refs"`
	}
	if err := json.Unmarshal(scope, &sc); err != nil {
		t.Fatal(err)
	}
	return sc.ReadRefs
}

func TestClampGitHubScopeMeetsReadRefs(t *testing.T) {
	const base = `"repos":["acme/app"],"permissions":{"contents":"read"}`
	ceiling := func(refs string) json.RawMessage {
		if refs == "" {
			return json.RawMessage(`{` + base + `}`)
		}
		return json.RawMessage(`{` + base + `,"read_refs":` + refs + `}`)
	}
	for _, c := range []struct {
		name, proposed, ceiling string
		want                    *[]string
		warn                    bool
	}{
		{"none under a scoped ceiling takes the ceiling's", ``, `["refs/heads/main"]`, &[]string{"refs/heads/main"}, true},
		{"wider proposal is cut to the ceiling's", `["refs/heads/*"]`, `["refs/heads/main"]`, &[]string{"refs/heads/main"}, true},
		{"narrower proposal stands", `["refs/heads/main"]`, `["refs/heads/*"]`, &[]string{"refs/heads/main"}, false},
		{"unsorted proposal within the ceiling is sorted without a warning", `["refs/heads/b","refs/heads/a"]`, `["refs/heads/*"]`, &[]string{"refs/heads/a", "refs/heads/b"}, false},
		{"both none stay none", ``, ``, nil, false},
		{"proposal under no ceiling stands", `["refs/heads/main"]`, ``, &[]string{"refs/heads/main"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var warns []string
			got := clampGitHubScope(ceiling(c.proposed), ceiling(c.ceiling), &warns)
			r := readRefsOf(t, got)
			switch {
			case c.want == nil && r != nil:
				t.Fatalf("read_refs = %v, want none (%s)", *r, got)
			case c.want != nil && (r == nil || !slices.Equal(*r, *c.want)):
				t.Fatalf("read_refs = %v, want %v (%s)", r, *c.want, got)
			}
			narrowed := slices.ContainsFunc(warns, func(w string) bool { return strings.Contains(w, "read_refs narrowed") })
			if narrowed != c.warn {
				t.Errorf("warnings %v: read_refs narrowed warning = %v, want %v", warns, narrowed, c.warn)
			}
		})
	}
}

func TestGitHubScopeWithinReadRefs(t *testing.T) {
	scoped := json.RawMessage(`{"repos":["acme/app"],"permissions":{"contents":"read"},"read_refs":["refs/heads/*"]}`)
	for _, c := range []struct {
		name, proposed string
		ok             bool
	}{
		{"absent under a scoped ceiling", `{"repos":["acme/app"],"permissions":{"contents":"read"}}`, false},
		{"narrower", `{"repos":["acme/app"],"permissions":{"contents":"read"},"read_refs":["refs/heads/main"]}`, true},
		{"wider", `{"repos":["acme/app"],"permissions":{"contents":"read"},"read_refs":["refs/tags/*"]}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := GitHubScopeWithin(json.RawMessage(c.proposed), scoped)
			if (err == nil) != c.ok {
				t.Fatalf("GitHubScopeWithin = %v, want ok=%v", err, c.ok)
			}
		})
	}
	unscoped := json.RawMessage(`{"repos":["acme/app"],"permissions":{"contents":"read"}}`)
	if err := GitHubScopeWithin(unscoped, unscoped); err != nil {
		t.Errorf("no read_refs on either side: %v", err)
	}
}
