// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A switch the compose file does not name never reaches wardynd, whatever .env says, and nothing warns.
// These are forwarded, empty by default.
var composeSecuritySwitches = []string{
	"WARDYN_API_TOKEN_MAX_TTL",
	"WARDYN_AUDIT_REQUIRE_HYBRID",
	"WARDYN_AUDIT_SEAL",
	"WARDYN_AUDIT_STRICT",
	"WARDYN_BROWSER_LOCKDOWN",
	"WARDYN_CAPABILITY_SECOND_HUMAN",
	"WARDYN_EGRESS_PORT_RULE",
	"WARDYN_EGRESS_SECOND_HUMAN",
	"WARDYN_GOVERNANCE_MIN_APPROVALS",
	"WARDYN_GOVERNANCE_SECOND_HUMAN",
	"WARDYN_GOVERN_ADMIN_RUNS",
	"WARDYN_KEK_REQUIRED",
	"WARDYN_OIDC_SESSION_IDLE_TIMEOUT",
	"WARDYN_OIDC_SESSION_RENEW_CAP",
	"WARDYN_REQUIRE_OPERATOR_SET_EGRESS",
	"WARDYN_RUN_MAX_AGE",
	"WARDYN_SERVICE_TOKEN_MAX_TTL",
	"WARDYN_SSH_POST_QUANTUM",
	"WARDYN_SSO_ONLY",
	"WARDYN_TRUSTED_PROXIES",
}

func TestComposeForwardsTheSecuritySwitches(t *testing.T) {
	root := repoRoot(t)
	compose := readRepo(t, filepath.Join(root, "deploy", "compose", "docker-compose.yaml"))
	for _, name := range composeSecuritySwitches {
		if !strings.Contains(compose, "\n      "+name+`: "${`+name+`:-}"`+"\n") {
			t.Errorf("deploy/compose/docker-compose.yaml does not forward %s with an empty default", name)
		}
	}

	var code strings.Builder
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err == nil && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				code.WriteString(readRepo(t, path))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	src := code.String()
	for _, m := range regexp.MustCompile(`(?m)^      (WARDYN_[A-Z0-9_]+): ["']\$\{`).FindAllStringSubmatch(compose, -1) {
		if !strings.Contains(src, `"`+m[1]+`"`) {
			t.Errorf("deploy/compose/docker-compose.yaml forwards %s, which no Go code reads", m[1])
		}
	}
}
