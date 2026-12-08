// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"log/slog"
	"os"
	"strings"
	"sync"
)

var branchNSWarnOnce sync.Once

// PATBranchNSEnforced reports whether push branch-namespace confinement is ON
// for the git_pat lane. OFF unless the operator opts in with the `pat` scope
// of WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS (folded from the standalone
// WARDYN_GIT_PAT_BROKER_ENFORCE_BRANCH_NS by #203).
//
// A SECOND scope with the OPPOSITE default, not a widening of
// BranchNSEnforced: a GitHub App token is Wardyn's own mint, but a PAT is the
// operator's, carrying whatever scope they issued against forges whose
// push-ref conventions aren't GitHub's — Wardyn cannot narrow it, so it isn't
// confined by default. Once opted IN, the parse is the same loud, fail-closed one.
func PATBranchNSEnforced() bool {
	_, pat := branchNSScopes()
	return pat
}

// branchNSWord parses one recognized enforcement word (the shared word list
// every enum switch in this package uses). ok=false means "not a recognized
// word", not a value.
func branchNSWord(v string) (enforce, ok bool) {
	switch v {
	case "0", "false", "no", "off", "disable", "disabled", "none":
		return false, true
	case "1", "true", "yes", "on", "enable", "enabled", "enforce":
		return true, true
	default:
		return false, false
	}
}

// branchNSScopes parses the single WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS var
// into both brokered lanes' enforcement booleans. #203 folds the former,
// standalone WARDYN_GIT_PAT_BROKER_ENFORCE_BRANCH_NS into this one name with
// an {app,pat} scope rather than keeping two var names.
//
// Unset keeps the pre-merge defaults: App on, PAT off.
//
// A BARE recognized word (the shared word list) sets the APP lane ONLY — the
// exact pre-merge meaning of this var, so an operator who merely restates
// today's App-lane default (or opts it out) cannot silently flip the PAT
// lane's posture as a side effect of a value that never named it. The PAT
// lane keeps its own default unless named explicitly.
//
// A SCOPED value, "app:<word>,pat:<word>" (either order, either alone, same
// word list), sets one or both lanes explicitly; a scope not named keeps its
// own default.
//
// Anything else fails CLOSED — mixing a bare word with a scoped part, an
// unrecognized word, an unrecognized scope name, or the same scope named
// twice with disagreeing words — and BOTH lanes enforce, logged once per
// process: a garbage value can never quietly weaken either lane.
func branchNSScopes() (app, pat bool) {
	app, pat = true, false // pre-merge defaults
	raw := strings.TrimSpace(os.Getenv(envEnforceBranchNS))
	if raw == "" {
		return app, pat
	}
	if !strings.Contains(raw, ":") {
		if v, ok := branchNSWord(strings.ToLower(raw)); ok {
			return v, pat
		}
		return branchNSFailClosed(raw)
	}
	set := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		scope, word, cut := strings.Cut(strings.TrimSpace(part), ":")
		scope = strings.ToLower(strings.TrimSpace(scope))
		v, ok := branchNSWord(strings.ToLower(strings.TrimSpace(word)))
		if !cut || !ok || (scope != "app" && scope != "pat") {
			return branchNSFailClosed(raw)
		}
		if prev, dup := set[scope]; dup && prev != v {
			return branchNSFailClosed(raw)
		}
		set[scope] = v
	}
	if v, ok := set["app"]; ok {
		app = v
	}
	if v, ok := set["pat"]; ok {
		pat = v
	}
	return app, pat
}

// branchNSFailClosed logs the one-shot garbage-value warning and enforces
// both lanes, shared by every branchNSScopes exit that could not make sense
// of the raw value.
func branchNSFailClosed(raw string) (app, pat bool) {
	branchNSWarnOnce.Do(func() {
		slog.Error("wardyn-proxy: unrecognized "+envEnforceBranchNS+
			" value; ENFORCING push branch-namespace confinement on BOTH lanes (fail closed)",
			slog.String("value", raw))
	})
	return true, true
}
