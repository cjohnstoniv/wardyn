// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The full image's login profile sets the toolchain paths dispatch sets in buildBaseSandboxEnv. The Go cache paths are
// defaults there, `export KEY="${KEY:-path}"`, so a value already in the environment (dispatch's, or an organisation
// component's) survives a login shell; every other path the profile names, and every path the image's own ENV names,
// is a literal that must be dispatch's value, or the profile would undo dispatch's cache-volume paths.
func TestFullImageToolchainEnvMatchesDispatch(t *testing.T) {
	b, err := os.ReadFile("../../deploy/images/full/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(b)
	env := buildBaseSandboxEnv(types.AgentRun{CreatedBy: "op"}, "http://wardyn-proxy:3128", nil)
	for _, key := range []string{"GOCACHE", "GOTMPDIR", "GOMODCACHE", "npm_config_cache"} {
		want := env[key]
		if want == "" {
			t.Fatalf("dispatch sets no %s, so the image's value has nothing to match", key)
		}
		// 'KEY=value' in an ENV instruction (the first line after ENV, or a continuation line).
		envs := regexp.MustCompile(`(?m)(?:^ENV |^ +)`+key+`=(\S+?)(?: \\|$)`).FindAllStringSubmatch(dockerfile, -1)
		// 'export KEY=value' in the profile script, as a literal.
		literals := regexp.MustCompile(`export `+key+`=([^"'\s]+)'`).FindAllStringSubmatch(dockerfile, -1)
		// 'export KEY="${KEY:-value}"' in the profile script, as a default.
		defaults := regexp.MustCompile(`export `+key+`="\$\{`+key+`:-([^}]+)\}"'`).FindAllStringSubmatch(dockerfile, -1)
		if len(envs) != 1 || envs[0][1] != want {
			t.Errorf("deploy/images/full/Dockerfile ENV names %s %v, want exactly one, %s", key, envs, want)
		}
		if strings.HasPrefix(key, "GO") {
			if len(literals) != 0 || len(defaults) != 1 || defaults[0][1] != want {
				t.Errorf("the login profile must hold %s as export %s=\"${%s:-%s}\", found literals %v and defaults %v", key, key, key, want, literals, defaults)
			}
			continue
		}
		if len(literals) != 1 || literals[0][1] != want || len(defaults) != 0 {
			t.Errorf("the login profile names %s %v (defaults %v), want exactly one literal, %s", key, literals, defaults, want)
		}
	}
}
