// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"os"
	"regexp"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The full image's login profile re-exports the toolchain paths dispatch sets in buildBaseSandboxEnv. Where the two
// differ, the profile wins in a login shell and undoes dispatch's cache-volume paths, so every path the profile and the
// image's own ENV name for a key dispatch sets must be dispatch's value.
func TestFullImageToolchainEnvMatchesDispatch(t *testing.T) {
	b, err := os.ReadFile("../../deploy/images/full/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(b)
	env := buildBaseSandboxEnv(types.AgentRun{CreatedBy: "op", Agent: "claude-code"}, "http://wardyn-proxy:3128", nil)
	for _, key := range []string{"GOCACHE", "GOTMPDIR", "GOMODCACHE", "npm_config_cache"} {
		want := env[key]
		if want == "" {
			t.Fatalf("dispatch sets no %s, so the image's value has nothing to match", key)
		}
		var seen int
		// 'export KEY=value' in the profile script and 'KEY=value' in an ENV instruction.
		for _, m := range regexp.MustCompile(`(?m)(?:export |^ENV |^\s+)` + key + `=(\S+?)(?:'| \\|$)`).FindAllStringSubmatch(dockerfile, -1) {
			seen++
			if m[1] != want {
				t.Errorf("deploy/images/full/Dockerfile sets %s=%s, dispatch sets %s", key, m[1], want)
			}
		}
		if seen < 2 {
			t.Errorf("deploy/images/full/Dockerfile names %s %d times, want the login profile and the ENV block (2)", key, seen)
		}
	}
}
