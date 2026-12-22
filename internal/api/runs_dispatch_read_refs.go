// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gitReadRefs compiles the run proxy's ref-scoped repositories: for each repository the git broker serves
// (a key of gitGrants), the refs a fetch may start from, or no entry when the repository is not ref-scoped.
//
// A repository's refs are the meet of the read_refs of every github_token grant that covers it, so two grants
// on one repository leave the narrower in force. A grant covers a repository when it lists it in its scope or
// when it is the grant the repository is mapped to: augmentGitBrokerGrants maps the --repo and workspace
// repositories to the first grant even when that grant's scope lists none, and a grant with read_refs must
// still bind them.
//
// A scope that does not decode makes the repository ref-scoped with nothing readable (fail closed). The result
// is nil when no repository is ref-scoped.
func gitReadRefs(rows []types.CredentialGrant, gitGrants map[string]uuid.UUID) map[string][]string {
	var out map[string][]string
	for repo, id := range gitGrants {
		var met *[]string
		for _, row := range rows {
			if row.Spec.Kind != types.GrantGitHubToken {
				continue
			}
			if row.ID != id && !scopeListsRepo(row.Spec.Scope, repo) {
				continue
			}
			var sc struct {
				ReadRefs *[]string `json:"read_refs"`
			}
			if len(row.Spec.Scope) > 0 {
				if err := json.Unmarshal(row.Spec.Scope, &sc); err != nil {
					empty := []string{}
					sc.ReadRefs = &empty
				}
			}
			met = types.MeetGitHubReadRefs(met, sc.ReadRefs)
		}
		if met == nil {
			continue
		}
		if out == nil {
			out = make(map[string][]string, len(gitGrants))
		}
		out[repo] = *met
	}
	return out
}

// gitReadRefsRefusal is the sentence that refuses a run whose read_refs on one repository, the meet of its grants'
// lists, the proxy would not load (types.ValidateGitHubReadRefs), or "" when every repository's list loads. Each
// grant's own list was checked when it was written, but the meet of two can hold more entries than either.
func gitReadRefsRefusal(refs map[string][]string) string {
	for _, repo := range slices.Sorted(maps.Keys(refs)) {
		if err := types.ValidateGitHubReadRefs(refs[repo]); err != nil {
			return fmt.Sprintf("This run was not launched. The read_refs of its github_token grants on %s combine into a list the run's proxy cannot hold (%v). Narrow the read_refs of one grant and start the run again.", repo, err)
		}
	}
	return ""
}

// scopeListsRepo reports whether a github_token scope names repo ("<org>/<repo>", compared lower-case).
func scopeListsRepo(scope json.RawMessage, repo string) bool {
	for _, r := range githubScopeRepos(scope) {
		if strings.EqualFold(r, repo) {
			return true
		}
	}
	return false
}
