// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"context"

	"github.com/cjohnstoniv/wardyn/internal/testutil"
)

// filePathForge is a stand-in api.github.com for the file-path read: a confining branch ruleset (id 1)
// so VerifyRefRuleset reaches it, plus the repository, the rulesets list and one push ruleset.
type filePathForge struct {
	repo, list, push string
	listStatus       int
	link             string // the rulesets list's Link header

	mu      sync.Mutex
	methods []string
}

func (f *filePathForge) serve(t *testing.T) *githubMinter {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.methods = append(f.methods, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		switch p := r.URL.Path; {
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(p, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(p, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_probe","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case strings.HasSuffix(p, "/rulesets/1"):
			_, _ = w.Write([]byte(rulesetNeverBypass))
		case strings.Contains(p, "/rulesets/") && !strings.HasSuffix(p, "/rulesets/1"): // any push ruleset id
			if r.URL.Query().Get("includes_parents") != "true" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(f.push))
		case strings.HasSuffix(p, "/rulesets"):
			if f.listStatus != 0 {
				w.WriteHeader(f.listStatus)
				return
			}
			if f.link != "" {
				w.Header().Set("Link", f.link)
			}
			_, _ = w.Write([]byte(f.list))
		case strings.Contains(p, "/rules/branches/"):
			if strings.Contains(p, "wardyn/0000") {
				_, _ = w.Write([]byte(rulesNone))
				return
			}
			_, _ = w.Write([]byte(rulesConfining))
		case strings.HasSuffix(p, "/repos/acme/widgets"):
			_, _ = w.Write([]byte(f.repo))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return newMinterAgainst(t, srv.URL+"/")
}

const (
	listPush = `[{"id":1,"name":"refs","target":"branch","enforcement":"active"},{"id":77,"name":"paths","target":"push","enforcement":"active","source_type":"Organization"}]`
	pushOK   = `{"id":77,"name":"paths","target":"push","enforcement":"active","bypass_actors":[],"current_user_can_bypass":"never","rules":[{"type":"file_path_restriction","parameters":{"restricted_file_paths":[".github/workflows/**","infra/**"]}}]}`
)

// The file-path sentence is read only: three GETs beyond the confinement reads, no write to GitHub
// but the probe token's own mint and revoke, and the verdict is unchanged.
func TestVerifyRefRuleset_ReportsFilePathRulesetsReadOnly(t *testing.T) {
	f := &filePathForge{repo: `{"private":true,"visibility":"private"}`, list: listPush, push: pushOK}
	confined, detail, err := f.serve(t).VerifyRefRuleset(context.Background(), "acme/widgets")
	if err != nil || !confined {
		t.Fatalf("verdict = %v, %v; the file-path read must not change it", confined, err)
	}
	for _, want := range []string{"File paths (read only", "77 (.github/workflows/**, infra/**)", "no bypass actor", "only reads"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail lacks %q:\n%s", want, detail)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.methods {
		verb, path, _ := strings.Cut(m, " ")
		if verb != http.MethodGet && !strings.HasSuffix(path, "/access_tokens") && !strings.HasSuffix(path, "/installation/token") {
			t.Errorf("verify-only read made a %s", m)
		}
	}
}

// A bypass actor, a public repository and an unreadable listing each leave the sentence saying
// nothing is backed (or absent) and the verdict as before.
func TestVerifyRefRuleset_FilePathReadFailsSoft(t *testing.T) {
	cases := []struct {
		name string
		f    *filePathForge
		want string // "" means the sentence is absent
	}{
		{"bypass actor", &filePathForge{repo: `{"private":true,"visibility":"private"}`, list: listPush,
			push: strings.Replace(pushOK, `"bypass_actors":[]`, `"bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"}]`, 1)}, "bypass actor"},
		{"bypass_actors absent", &filePathForge{repo: `{"private":true,"visibility":"private"}`, list: listPush,
			push: strings.Replace(pushOK, `"bypass_actors":[],`, ``, 1)}, "bypass_actors"},
		{"public repository", &filePathForge{repo: `{"private":false,"visibility":"public"}`, list: listPush, push: pushOK}, "private and internal repositories only"},
		{"listing unreadable", &filePathForge{repo: `{"private":true,"visibility":"private"}`, list: listPush, push: pushOK, listStatus: 500}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			confined, detail, err := c.f.serve(t).VerifyRefRuleset(context.Background(), "acme/widgets")
			if err != nil || !confined {
				t.Fatalf("verdict = %v, %v; want confined with no error", confined, err)
			}
			if c.want == "" {
				if strings.Contains(detail, "File paths") {
					t.Errorf("an unreadable listing must add nothing: %s", detail)
				}
				return
			}
			if !strings.Contains(detail, "File paths") || !strings.Contains(detail, c.want) || strings.Contains(detail, "restrict file paths for every pusher: active") {
				t.Errorf("detail must say why the ruleset does not count (%q):\n%s", c.want, detail)
			}
		})
	}
}

// A first page that is not the whole list, or more push rulesets than are read in full, is an
// incomplete read: the sentence says no ruleset was observed among the inspected ones and that the
// rest is unknown, never that none exists. The verdict is unchanged.
func TestVerifyRefRuleset_FilePathReadIncompleteIsUnknown(t *testing.T) {
	many := make([]string, maxPushRulesets+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"id":%d,"name":"p","target":"push","enforcement":"active"}`, 70+i)
	}
	page := func(n int, withPush bool) string {
		items := []string{`{"id":1,"name":"refs","target":"branch","enforcement":"active"}`}
		for i := 1; i < n; i++ {
			items = append(items, fmt.Sprintf(`{"id":%d,"name":"b","target":"branch","enforcement":"active"}`, 200+i))
		}
		if withPush {
			items[n-1] = `{"id":77,"name":"paths","target":"push","enforcement":"active"}`
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	cases := map[string]*filePathForge{
		"a full page of 100 with no Link header": {repo: `{"private":true,"visibility":"private"}`, list: page(rulesetsPerPage, false), push: pushOK},
		"next page": {repo: `{"private":true,"visibility":"private"}`, list: `[{"id":1,"name":"refs","target":"branch","enforcement":"active"}]`,
			push: pushOK, link: `<https://api.github.com/repositories/1/rulesets?page=2>; rel="next"`},
		"more push rulesets than the cap": {repo: `{"private":true,"visibility":"private"}`,
			list: `[{"id":1,"name":"refs","target":"branch","enforcement":"active"},` + strings.Join(many, ",") + `]`,
			push: strings.Replace(pushOK, `"bypass_actors":[]`, `"bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"}]`, 1)},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			confined, detail, err := f.serve(t).VerifyRefRuleset(context.Background(), "acme/widgets")
			if err != nil || !confined {
				t.Fatalf("verdict = %v, %v; an incomplete file-path read must not change it", confined, err)
			}
			if !strings.Contains(detail, "was observed among the") || !strings.Contains(detail, "incomplete") || !strings.Contains(detail, "unknown") {
				t.Errorf("detail must say the read was incomplete and the rest unknown:\n%s", detail)
			}
			if strings.Contains(detail, "No GitHub push ruleset restricts file paths for every pusher") {
				t.Errorf("an incomplete read was reported as a known absence:\n%s", detail)
			}
		})
	}
}

// A page one short of full is the whole list: with the push ruleset on it the sentence is the plain
// positive one and says nothing was left unread.
func TestVerifyRefRuleset_FilePathReadShortPageIsComplete(t *testing.T) {
	items := []string{`{"id":1,"name":"refs","target":"branch","enforcement":"active"}`}
	for i := 1; i < rulesetsPerPage-2; i++ {
		items = append(items, fmt.Sprintf(`{"id":%d,"name":"b","target":"branch","enforcement":"active"}`, 200+i))
	}
	items = append(items, `{"id":77,"name":"paths","target":"push","enforcement":"active"}`)
	if len(items) != rulesetsPerPage-1 {
		t.Fatalf("fixture has %d rulesets, want %d", len(items), rulesetsPerPage-1)
	}
	f := filePathForge{repo: `{"private":true,"visibility":"private"}`, list: "[" + strings.Join(items, ",") + "]", push: pushOK}
	confined, detail, err := f.serve(t).VerifyRefRuleset(context.Background(), "acme/widgets")
	if err != nil || !confined {
		t.Fatalf("verdict = %v, %v", confined, err)
	}
	if !strings.Contains(detail, "77 (.github/workflows/**, infra/**)") || strings.Contains(detail, "incomplete") {
		t.Errorf("a 99-item page is a complete read:\n%s", detail)
	}
}
