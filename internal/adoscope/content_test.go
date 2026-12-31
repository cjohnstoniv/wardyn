// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package adoscope

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func contentReq(method, path, body string) Request {
	return Request{Method: method, Host: "dev.azure.com", Path: path, Org: "acme", BodyPeek: []byte(body)}
}

// TestClassifyContent pins which REST routes write repository content, and
// that the answer uses the classifier's own route reading.
func TestClassifyContent(t *testing.T) {
	const repo = "/acme/proj/_apis/git/repositories/app/"
	cases := []struct {
		name, method, path, body string
		want                     ContentWrite
		override                 string // X-HTTP-Method-Override
	}{
		{"a push", http.MethodPost, repo + "pushes", `{}`, ContentPush, ""},
		{"a push under a mixed-case route", http.MethodPost, "/acme/proj/_apis/Git/Repositories/app/Pushes", `{}`, ContentPush, ""},
		{"listing pushes", http.MethodGet, repo + "pushes", ``, NoContentWrite, ""},
		{"an import", http.MethodPost, repo + "importrequests", `{}`, ContentOpaque, ""},
		{"a server-side cherry-pick", http.MethodPost, repo + "cherrypicks", `{}`, ContentOpaque, ""},
		{"a merge", http.MethodPost, repo + "merges", `{}`, ContentOpaque, ""},
		{"a fork sync", http.MethodPost, repo + "forksyncrequests", `{}`, ContentOpaque, ""},
		{"an annotated tag", http.MethodPost, repo + "annotatedtags", `{}`, ContentOpaque, ""},
		{"a ref pointed at a commit", http.MethodPost, repo + "refs",
			`[{"name":"refs/heads/x","newObjectId":"` + "1111111111111111111111111111111111111111" + `"}]`, ContentOpaque, ""},
		{"a ref deleted", http.MethodPost, repo + "refs",
			`[{"name":"refs/heads/x","newObjectId":"0000000000000000000000000000000000000000"}]`, NoContentWrite, ""},
		{"a pull request completed", http.MethodPatch, repo + "pullrequests/7", `{"status":"completed"}`, ContentOpaque, ""},
		{"a pull request abandoned", http.MethodPatch, repo + "pullrequests/7", `{"status":"abandoned"}`, NoContentWrite, ""},
		{"a pull request status with a numeric spelling", http.MethodPatch, repo + "pullrequests/7", `{"status":"3"}`, ContentOpaque, ""},
		{"a pull request status with padding", http.MethodPatch, repo + "pullrequests/7", `{"status":" completed"}`, ContentOpaque, ""},
		{"a pull request status listing two", http.MethodPatch, repo + "pullrequests/7", `{"status":"completed,active"}`, ContentOpaque, ""},
		{"a pull request set to auto-complete", http.MethodPatch, repo + "pullrequests/7", `{"autoCompleteSetBy":{"id":"x"}}`, ContentOpaque, ""},
		{"a pull request retitled", http.MethodPatch, repo + "pullrequests/7", `{"title":"x"}`, NoContentWrite, ""},
		{"a pull request created", http.MethodPost, repo + "pullrequests", `{"title":"x"}`, NoContentWrite, ""},
		{"a wiki page", http.MethodPut, "/acme/proj/_apis/wiki/wikis/w/pages", `{}`, ContentOpaque, ""},
		{"a TFVC check-in", http.MethodPost, "/acme/proj/_apis/tfvc/changesets", `{}`, ContentOpaque, ""},
		{"a work item", http.MethodPatch, "/acme/proj/_apis/wit/workitems/1", `[]`, NoContentWrite, ""},
		// The EFFECTIVE method decides, and on a content resource any write
		// verb is content: a push body smuggled under an override is opaque,
		// never a non-write.
		{"a push overridden to PUT", http.MethodPost, repo + "pushes", `{}`, ContentOpaque, http.MethodPut},
		{"a push overridden to PATCH", http.MethodPost, repo + "pushes", `{}`, ContentOpaque, http.MethodPatch},
		{"a push overridden to DELETE", http.MethodPost, repo + "pushes", `{}`, ContentOpaque, http.MethodDelete},
		{"a push sent as PUT", http.MethodPut, repo + "pushes", `{}`, ContentOpaque, ""},
		{"an import overridden to PUT", http.MethodPost, repo + "importrequests", `{}`, ContentOpaque, http.MethodPut},
		{"a merge overridden to PATCH", http.MethodPost, repo + "merges", `{}`, ContentOpaque, http.MethodPatch},
		// A pull request created already set to complete itself.
		{"a pull request created with auto-complete", http.MethodPost, repo + "pullrequests",
			`{"title":"x","autoCompleteSetBy":{"id":"x"}}`, ContentOpaque, ""},
		{"a pull request created completed", http.MethodPost, repo + "pullrequests",
			`{"title":"x","status":"completed"}`, ContentOpaque, ""},
		{"a project-scoped pull request completed", http.MethodPatch, "/acme/proj/_apis/git/pullrequests/7",
			`{"status":"completed"}`, ContentOpaque, ""},
		// Content-free actions on a pull request's parts: no body is read.
		{"a reviewer vote", http.MethodPut, repo + "pullrequests/7/reviewers/r", `{"vote":10}`, NoContentWrite, ""},
		{"a pull request status", http.MethodPost, repo + "pullrequests/7/statuses", `{"state":"succeeded"}`, NoContentWrite, ""},
		{"a comment thread", http.MethodPost, repo + "pullrequests/7/threads", `{"status":"active"}`, NoContentWrite, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := contentReq(c.method, c.path, c.body)
			if c.override != "" {
				req.Header = http.Header{"X-Http-Method-Override": {c.override}}
			}
			got, err := ClassifyContent(req)
			if err != nil || got.Write != c.want {
				t.Fatalf("ClassifyContent = %+v, %v; want %v", got, err, c.want)
			}
		})
	}
	if got, _ := ClassifyContent(contentReq(http.MethodPost, repo+"pushes", `{}`)); got.RepoPath != "proj/_git/app" {
		t.Errorf("RepoPath = %q, want proj/_git/app", got.RepoPath)
	}
	lowered := contentReq(http.MethodPost, repo+"pushes", `{}`)
	lowered.Header = http.Header{"X-Http-Method-Override": {http.MethodGet}}
	if _, err := ClassifyContent(lowered); err == nil {
		t.Error("a push overridden down to GET was classified, want an error (the gate refuses it)")
	}
	withheld := contentReq(http.MethodPost, repo+"refs", "")
	withheld.BodyWithheld = true
	if _, err := ClassifyContent(withheld); !errors.Is(err, ErrNeedsBody) {
		t.Errorf("a withheld ref-update body = %v, want ErrNeedsBody", err)
	}
	if _, err := ClassifyContent(contentReq(http.MethodPatch, repo+"pullrequests/7", `{"status":3}`)); err == nil {
		t.Error("a pull-request status the reader cannot type was classified, want an error")
	}
}

// TestParsePush reads a Git Pushes - Create body path by path, and refuses one
// it cannot read whole.
// TestClassifyContentQueryRoutesAreReadsOnlyAsAPost: a POST to a git query route reads and names no
// repository; the same route under any other write method is not waved through as a read, so it still
// names the repository its caller must then be checked against.
func TestClassifyContentQueryRoutesAreReadsOnlyAsAPost(t *testing.T) {
	const query = "/acme/proj/_apis/git/repositories/app/pullrequestquery"
	got, err := ClassifyContent(contentReq(http.MethodPost, query, `{}`))
	if err != nil || got != (ContentTarget{}) {
		t.Fatalf("POST = %+v, %v, want the empty target", got, err)
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		got, err := ClassifyContent(contentReq(method, query, `{}`))
		if err != nil || got.RepoPath != "proj/_git/app" {
			t.Errorf("%s = %+v, %v, want RepoPath proj/_git/app", method, got, err)
		}
	}
}

func TestParsePush(t *testing.T) {
	body := `{"refUpdates":[{"name":"refs/heads/a","oldObjectId":"0"}],"commits":[{"changes":[` +
		`{"changeType":"add","item":{"path":"/.github/workflows/x.yml"},"newContent":{"content":"x"}},` +
		`{"changeType":"rename","sourceServerItem":"/stage","item":{"path":"/infra/"}}]}]}`
	p, err := ParsePush(contentReq(http.MethodPost, "", body))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Refs, []string{"refs/heads/a"}) || !slices.Equal(p.Paths, []string{".github/workflows/x.yml", "infra", "stage"}) || len(p.Digest) != 64 ||
		!slices.Equal(p.Unsized, []string{"infra"}) {
		t.Errorf("ParsePush = %+v", p)
	}
	for name, bad := range map[string]string{
		"no ref":            `{"refUpdates":[],"commits":[]}`,
		"no item":           `{"refUpdates":[{"name":"refs/heads/a"}],"commits":[{"changes":[{"changeType":"add"}]}]}`,
		"a .. segment":      `{"refUpdates":[{"name":"refs/heads/a"}],"commits":[{"changes":[{"item":{"path":"/a/../b"}}]}]}`,
		"a backslash":       `{"refUpdates":[{"name":"refs/heads/a"}],"commits":[{"changes":[{"item":{"path":"/a\\b"}}]}]}`,
		"the root":          `{"refUpdates":[{"name":"refs/heads/a"}],"commits":[{"changes":[{"item":{"path":"/"}}]}]}`,
		"a repeated key":    `{"refUpdates":[{"name":"refs/heads/a"}],"commits":[],"COMMITS":[]}`,
		"not JSON":          `{"refUpdates":`,
		"no commits at all": `{"refUpdates":[{"name":"refs/heads/a"}],"commits":[]}`,
		"a newObjectId the request does not show": `{"refUpdates":[{"name":"refs/heads/a","newObjectId":"` +
			strings.Repeat("a", 40) + `"}],"commits":[{"changes":[{"item":{"path":"/x"}}]}]}`,
	} {
		if _, err := ParsePush(contentReq(http.MethodPost, "", bad)); err == nil {
			t.Errorf("%s: parsed, want an error", name)
		}
	}
}

// The Azure DevOps REST push path (egress/proxy/ado_content.go) takes a file
// whose content the body carries as under push_rules.max_file_size_mib because
// no body larger than MaxBodyPeek is read, and that is below the smallest limit
// a policy can set (1 MiB). A change that carries no content (Push.Unsized) is
// refused under the limit instead. Raising MaxBodyPeek past 1 MiB would let a
// carried file pass the size rule unmeasured; measure it there first.
func TestMaxBodyPeekStaysBelowTheSmallestPushSizeLimit(t *testing.T) {
	if MaxBodyPeek > 1<<20 {
		t.Fatalf("MaxBodyPeek = %d, above the 1 MiB smallest push_rules.max_file_size_mib; the REST push path would skip the size rule", MaxBodyPeek)
	}
}

// Two readers decide whether a pull-request body completes the pull request: the capability classifier (Classify)
// and the content classifier (ClassifyContent). They stay two on purpose, since the content one refuses spellings
// the capability one accepts. Both are fed the same bodies here, and every difference is stated, so a change to
// one is checked against the other.
func TestPullRequestBodyReadersAgreeOnCompletion(t *testing.T) {
	const pr = "/acme/proj/_apis/git/repositories/app/pullrequests/7"
	const opaque, none, refused = ContentOpaque, NoContentWrite, ContentWrite(-1)
	for _, c := range []struct {
		body    string
		need    Capability
		content ContentWrite
	}{
		// Agreed: nothing completes.
		{`{}`, CapPRCreate, none},
		{`{"title":"x"}`, CapPRCreate, none},
		{`{"status":null}`, CapPRCreate, none},
		{`{"status":"notSet"}`, CapPRCreate, none},
		{`{"status":"active"}`, CapPRCreate, none},
		{`{"status":"Abandoned"}`, CapPRCreate, none},
		{`{"autoCompleteSetBy":null}`, CapPRCreate, none},
		// Agreed: the pull request completes.
		{`{"status":"completed"}`, CapPRComplete, opaque},
		{`{"status":"3"}`, CapPRComplete, opaque},
		{`{"status":"active,abandoned"}`, CapPRComplete, opaque},
		{`{"autoCompleteSetBy":{"id":"x"}}`, CapPRComplete, opaque},
		{`{"status":"completed","completionOptions":{"bypassPolicy":true}}`, CapPolicyBypass, opaque},
		// Different: the content reader does not type a numeric status, so it refuses the request.
		{`{"status":0}`, CapPRCreate, refused},
		{`{"status":1}`, CapPRCreate, refused},
		{`{"status":2}`, CapPRCreate, refused},
		{`{"status":3}`, CapPRComplete, refused},
		// Different: the content reader takes only the names, so another spelling of one is opaque to it.
		{`{"status":"1"}`, CapPRCreate, opaque},
		{`{"status":" active "}`, CapPRCreate, opaque},
		// Different: completionOptions is read by the capability classifier alone, which asks for the completion.
		{`{"completionOptions":{}}`, CapPRComplete, none},
		{`{"completionOptions":{"bypassPolicy":true}}`, CapPolicyBypass, none},
		// Different: an empty status is a completion to the capability classifier and no status to the content one.
		{`{"status":""}`, CapPRComplete, none},
	} {
		req := contentReq(http.MethodPatch, pr, c.body)
		if v, err := Classify(req); err != nil || v.Capability != c.need {
			t.Errorf("Classify(%s) = %q, %v; want %q", c.body, v.Capability, err, c.need)
		}
		got, err := ClassifyContent(req)
		if c.content == refused {
			if err == nil {
				t.Errorf("ClassifyContent(%s) = %+v, want an error", c.body, got)
			}
		} else if err != nil || got.Write != c.content {
			t.Errorf("ClassifyContent(%s) = %+v, %v; want %v", c.body, got, err, c.content)
		}
	}
}
