// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package patscope

import (
	"fmt"
	"testing"
)

// Each forge's table, row for row and in order: a changed, added, dropped or reordered row fails here, so the
// door's decisions cannot move without this list moving with them.
var golden = map[string][]string{
	GitLab: {
		"GET merge_requests Read",
		"GET merge_requests/{n} Read",
		"GET merge_requests/{n}/changes Read",
		"GET merge_requests/{n}/diffs Read",
		"GET merge_requests/{n}/commits Read",
		"GET merge_requests/{n}/notes Read",
		"GET merge_requests/{n}/notes/{n} Read",
		"GET issues Read",
		"GET issues/{n} Read",
		"GET issues/{n}/notes Read",
		"GET issues/{n}/notes/{n} Read",
		"GET repository/branches Read",
		"GET repository/branches/* Read",
		"GET repository/tags Read",
		"GET repository/tags/* Read",
		"GET repository/commits Read",
		"GET repository/commits/* Read",
		"GET repository/commits/*/diff Read",
		"GET repository/compare Read",
		"GET repository/tree Read",
		"GET repository/files/{f} Read",
		"GET repository/files/{f}/raw Read",
		"GET repository/blobs/* Read",
		"GET repository/blobs/*/raw Read",
		"GET repository/{archive} Read",
		"GET pipelines Read",
		"GET pipelines/{n} Read",
		"GET pipelines/{n}/jobs Read",
		"GET jobs Read",
		"GET jobs/{n} Read",
		"POST merge_requests Create",
		"POST merge_requests/{n}/notes Comment",
		"POST issues/{n}/notes Comment",
	},
	Gitea: {
		"GET pulls Read",
		"GET pulls/{n} Read",
		"GET pulls/{n}.diff Read",
		"GET pulls/{n}.patch Read",
		"GET pulls/{n}/files Read",
		"GET pulls/{n}/commits Read",
		"GET issues Read",
		"GET issues/{n} Read",
		"GET issues/{n}/comments Read",
		"GET issues/comments Read",
		"GET issues/comments/{n} Read",
		"GET branches Read",
		"GET branches/** Read",
		"GET tags Read",
		"GET tags/* Read",
		"GET commits Read",
		"GET commits/*/status Read",
		"GET commits/*/statuses Read",
		"GET git/commits/* Read",
		"GET git/trees/* Read",
		"GET git/blobs/* Read",
		"GET compare/** Read",
		"GET statuses/* Read",
		"GET actions/runs Read",
		"GET actions/runs/{n} Read",
		"GET actions/runs/{n}/jobs Read",
		"GET actions/jobs Read",
		"GET contents Read",
		"GET contents/** Read",
		"GET raw/** Read",
		"GET media/** Read",
		"GET archive/** Read",
		"POST pulls Create",
		"POST issues/{n}/comments Comment",
	},
	BitbucketServer: {
		"GET pull-requests Read",
		"GET pull-requests/{n} Read",
		"GET pull-requests/{n}/changes Read",
		"GET pull-requests/{n}/diff Read",
		"GET pull-requests/{n}/commits Read",
		"GET pull-requests/{n}/activities Read",
		"GET pull-requests/{n}/comments Read",
		"GET pull-requests/{n}/comments/{n} Read",
		"GET branches Read",
		"GET tags Read",
		"GET commits Read",
		"GET commits/* Read",
		"GET commits/*/changes Read",
		"GET compare/changes Read",
		"GET compare/commits Read",
		"GET browse Read",
		"GET browse/** Read",
		"GET raw/** Read",
		"GET files Read",
		"GET files/** Read",
		"GET archive Read",
		"POST pull-requests Create",
		"POST pull-requests/{n}/comments Comment",
	},
}

func TestRowsMatchTheGoldenTables(t *testing.T) {
	for forge, want := range golden {
		var got []string
		for _, r := range Rows(forge) {
			got = append(got, fmt.Sprintf("%s %s %s", r.Method, r.Tail, kindName(r.Kind)))
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d rows, want %d", forge, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s row %d = %q, want %q", forge, i, got[i], want[i])
			}
		}
	}
}

func kindName(k Kind) string {
	switch k {
	case Read:
		return "Read"
	case Create:
		return "Create"
	case Comment:
		return "Comment"
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

func TestOnlyReadRowsAreGets(t *testing.T) {
	for forge := range golden {
		for _, r := range Rows(forge) {
			if (r.Method == "GET") != (r.Kind == Read) {
				t.Errorf("%s %s %s: kind %s does not fit the method", forge, r.Method, r.Tail, kindName(r.Kind))
			}
		}
	}
}

func TestRowsIsACopyAndAGenericForgeHasNone(t *testing.T) {
	a := Rows(GitLab)
	a[0].Tail = "changed"
	if Rows(GitLab)[0].Tail == "changed" {
		t.Error("Rows shares its backing array with the table")
	}
	if Rows("generic") != nil || Rows("") != nil {
		t.Error("a forge with no table has rows")
	}
}
