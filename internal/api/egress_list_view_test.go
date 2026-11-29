// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A source read never shows a stored URL's user name, password, query or fragment, which a URL stored before
// writes refused them may still carry. A URL with none of them, and a github "owner/name", come back as stored.
func TestListSourceViewRedactsStoredURL(t *testing.T) {
	const ado = "https://dev.azure.com/acme/proj/_git/lists"
	cases := []struct {
		name               string
		src                types.EgressListSource
		wantURL, wantRepo string
	}{
		{"azure_devops userinfo, query and fragment",
			types.EgressListSource{Kind: types.EgressListKindAzureDevOps, Repo: "https://user:pat-secret@dev.azure.com/acme/proj/_git/lists?sig=q-secret#f-secret"},
			"", ado},
		{"azure_devops bare query and fragment marks",
			types.EgressListSource{Kind: types.EgressListKindAzureDevOps, Repo: ado + "?#"}, "", ado},
		{"azure_devops that does not parse",
			types.EgressListSource{Kind: types.EgressListKindAzureDevOps, Repo: "https://user:pat-secret%zz@dev.azure.com/acme"}, "", ""},
		{"azure_devops clean", types.EgressListSource{Kind: types.EgressListKindAzureDevOps, Repo: ado}, "", ado},
		{"https userinfo and query",
			types.EgressListSource{Kind: types.EgressListKindHTTPS, URL: "https://u:p-secret@lists.example/l.txt?sig=q-secret"},
			"https://lists.example/l.txt", ""},
		{"https clean", types.EgressListSource{Kind: types.EgressListKindHTTPS, URL: "https://lists.example:8443/l.txt"},
			"https://lists.example:8443/l.txt", ""},
		{"github", types.EgressListSource{Kind: types.EgressListKindGitHub, Repo: "acme/widgets"}, "", "acme/widgets"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := listSourceViewOf(listState{}, c.src, nil)
			if v.URL != c.wantURL || v.Repo != c.wantRepo {
				t.Fatalf("url %q, repo %q; want %q and %q", v.URL, v.Repo, c.wantURL, c.wantRepo)
			}
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "secret") {
				t.Fatalf("the view carries a stored secret: %s", raw)
			}
		})
	}
}
