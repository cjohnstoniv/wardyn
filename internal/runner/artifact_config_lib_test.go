// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package runner_test

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// install_artifact_config writes a mirror's config over what is there, and WARDYN_ARTIFACT_DEFAULTS_B64's
// proxies-only ~/.m2/settings.xml only where the image has none: never over the image's own user settings,
// and never in $MAVEN_HOME/conf, whose global settings Maven merges with the user file.
func TestInstallArtifactConfig_DefaultsNeverReplaceSettings(t *testing.T) {
	const imageUser, imageGlobal, mirror, defaults = "<settings>image user</settings>", "<settings>image global</settings>",
		"<settings>mirror and proxy</settings>", "<settings>proxies only</settings>"
	record := func(content string) string {
		return ".m2/settings.xml\t" + base64.StdEncoding.EncodeToString([]byte(content))
	}
	for _, tc := range []struct {
		name, config, existing, want string
	}{
		{"no image file gets the defaults", "", "", defaults},
		{"the image's own file stays", "", imageUser, imageUser},
		{"a mirror's file replaces the image's and outranks the defaults", record(mirror), imageUser, mirror},
		{"a mirror's file with no image file", record(mirror), "", mirror},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, mavenHome := t.TempDir(), t.TempDir()
			global := filepath.Join(mavenHome, "conf", "settings.xml")
			user := filepath.Join(home, ".m2", "settings.xml")
			for p, c := range map[string]string{global: imageGlobal, user: tc.existing} {
				if c == "" {
					continue
				}
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", "set -euo pipefail\nsource "+repoFile(t, "deploy/images/common/agent-run-lib.sh")+"\ninstall_artifact_config\n")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "MAVEN_HOME=" + mavenHome,
				"WARDYN_ARTIFACT_CONFIG_B64=" + tc.config, "WARDYN_ARTIFACT_DEFAULTS_B64=" + record(defaults)}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install_artifact_config: %v\n%s", err, out)
			}
			if b, _ := os.ReadFile(user); string(b) != tc.want {
				t.Errorf("~/.m2/settings.xml = %q, want %q", b, tc.want)
			}
			if b, _ := os.ReadFile(global); string(b) != imageGlobal {
				t.Errorf("$MAVEN_HOME/conf/settings.xml = %q, want the image's own", b)
			}
		})
	}
}
