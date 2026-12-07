// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package patscope is the closed operation table of each git_pat forge's API door: GitLab, Gitea and
// Bitbucket Server. A request is admitted only when its method and path equal a row of its forge's table,
// under a repository path the grant names. Nothing is matched by prefix, so a path a table does not list
// is refused, never guessed at. It sits beside ghscope and adoscope, the tables the GitHub and Azure DevOps
// doors read, and imports only the standard library.
//
// What a table never lists, by design: merge and auto-merge, writes to repository files and commits (they
// bypass the receive-pack content and branch checks), GraphQL and search, project metadata (GitLab returns
// runner tokens to a maintainer), variables, hooks, keys, tokens, members and exports, and any endpoint
// that does not sit under one repository's own path.
package patscope

// The forges that have a table, spelled as a git_pat grant names its forge.
const (
	GitLab          = "gitlab"
	Gitea           = "gitea"
	BitbucketServer = "bitbucket_server"
)

// Kind is what a row does, which is what an access: read grant judges.
type Kind int

const (
	Read    Kind = iota // GET of the repository's own data
	Create              // open a merge or pull request
	Comment             // comment on a merge or pull request, or on an issue
)

// Row is one admitted operation. Tail is the "/"-joined pattern under the repository path: "{n}" a run of
// digits, "{f}" and "{archive}" a file path and an archive name, "*" one segment and "**" the rest.
type Row struct {
	Method string
	Tail   string
	Kind   Kind
}

// Rows is forge's table in order, a new slice each call, and nil for a forge with none (generic has no
// table: a forge Wardyn knows no API shape for is refused whole).
func Rows(forge string) []Row {
	switch forge {
	case GitLab:
		return append([]Row(nil), gitlabRows...)
	case Gitea:
		return append([]Row(nil), giteaRows...)
	case BitbucketServer:
		return append([]Row(nil), bitbucketRows...)
	}
	return nil
}

var gitlabRows = []Row{
	{"GET", "merge_requests", Read},
	{"GET", "merge_requests/{n}", Read},
	{"GET", "merge_requests/{n}/changes", Read},
	{"GET", "merge_requests/{n}/diffs", Read},
	{"GET", "merge_requests/{n}/commits", Read},
	{"GET", "merge_requests/{n}/notes", Read},
	{"GET", "merge_requests/{n}/notes/{n}", Read},
	{"GET", "issues", Read},
	{"GET", "issues/{n}", Read},
	{"GET", "issues/{n}/notes", Read},
	{"GET", "issues/{n}/notes/{n}", Read},
	{"GET", "repository/branches", Read},
	{"GET", "repository/branches/*", Read},
	{"GET", "repository/tags", Read},
	{"GET", "repository/tags/*", Read},
	{"GET", "repository/commits", Read},
	{"GET", "repository/commits/*", Read},
	{"GET", "repository/commits/*/diff", Read},
	{"GET", "repository/compare", Read},
	{"GET", "repository/tree", Read},
	{"GET", "repository/files/{f}", Read},
	{"GET", "repository/files/{f}/raw", Read},
	{"GET", "repository/blobs/*", Read},
	{"GET", "repository/blobs/*/raw", Read},
	{"GET", "repository/{archive}", Read},
	{"GET", "pipelines", Read},
	{"GET", "pipelines/{n}", Read},
	{"GET", "pipelines/{n}/jobs", Read},
	{"GET", "jobs", Read},
	{"GET", "jobs/{n}", Read},
	{"POST", "merge_requests", Create},
	{"POST", "merge_requests/{n}/notes", Comment},
	{"POST", "issues/{n}/notes", Comment},
}

var giteaRows = []Row{
	{"GET", "pulls", Read},
	{"GET", "pulls/{n}", Read},
	{"GET", "pulls/{n}.diff", Read},
	{"GET", "pulls/{n}.patch", Read},
	{"GET", "pulls/{n}/files", Read},
	{"GET", "pulls/{n}/commits", Read},
	{"GET", "issues", Read},
	{"GET", "issues/{n}", Read},
	{"GET", "issues/{n}/comments", Read},
	{"GET", "issues/comments", Read},
	{"GET", "issues/comments/{n}", Read},
	{"GET", "branches", Read},
	{"GET", "branches/**", Read},
	{"GET", "tags", Read},
	{"GET", "tags/*", Read},
	{"GET", "commits", Read},
	{"GET", "commits/*/status", Read},
	{"GET", "commits/*/statuses", Read},
	{"GET", "git/commits/*", Read},
	{"GET", "git/trees/*", Read},
	{"GET", "git/blobs/*", Read},
	{"GET", "compare/**", Read},
	{"GET", "statuses/*", Read},
	{"GET", "actions/runs", Read},
	{"GET", "actions/runs/{n}", Read},
	{"GET", "actions/runs/{n}/jobs", Read},
	{"GET", "actions/jobs", Read},
	{"GET", "contents", Read},
	{"GET", "contents/**", Read},
	{"GET", "raw/**", Read},
	{"GET", "media/**", Read},
	{"GET", "archive/**", Read},
	{"POST", "pulls", Create},
	{"POST", "issues/{n}/comments", Comment},
}

var bitbucketRows = []Row{
	{"GET", "pull-requests", Read},
	{"GET", "pull-requests/{n}", Read},
	{"GET", "pull-requests/{n}/changes", Read},
	{"GET", "pull-requests/{n}/diff", Read},
	{"GET", "pull-requests/{n}/commits", Read},
	{"GET", "pull-requests/{n}/activities", Read},
	{"GET", "pull-requests/{n}/comments", Read},
	{"GET", "pull-requests/{n}/comments/{n}", Read},
	{"GET", "branches", Read},
	{"GET", "tags", Read},
	{"GET", "commits", Read},
	{"GET", "commits/*", Read},
	{"GET", "commits/*/changes", Read},
	{"GET", "compare/changes", Read},
	{"GET", "compare/commits", Read},
	{"GET", "browse", Read},
	{"GET", "browse/**", Read},
	{"GET", "raw/**", Read},
	{"GET", "files", Read},
	{"GET", "files/**", Read},
	{"GET", "archive", Read},
	{"POST", "pull-requests", Create},
	{"POST", "pull-requests/{n}/comments", Comment},
}
