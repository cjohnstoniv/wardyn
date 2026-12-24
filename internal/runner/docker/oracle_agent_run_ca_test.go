// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The oracle writes the run's CA bundle through the shared library, and says so when it could not. Its image has the
// bash the library needs.
func TestOracleAgentRun_InstallsTheCABundleOrWarns(t *testing.T) {
	if !strings.Contains(ccRead(t, ccAbs(t, "../../../deploy/images/oracle/Dockerfile")), "apk add --no-cache bash ") {
		t.Error("the oracle image installs no bash, which agent-run-lib.sh needs")
	}
	body := ccRead(t, ccAbs(t, "../../../deploy/images/oracle/agent-run"))
	for _, lib := range []string{ccAbs(t, ccAgentRunLibPath), "/nonexistent/lib.sh"} {
		dir := t.TempDir()
		script := filepath.Join(dir, "agent-run")
		if err := os.WriteFile(script, []byte(strings.ReplaceAll(body, "/usr/local/bin/agent-run-lib.sh", lib)), 0o600); err != nil {
			t.Fatal(err)
		}
		bundle := filepath.Join(dir, "ca", "ca-bundle.pem")
		cmd := exec.Command("sh", script, "--selftest")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "WARDYN_MITM_CA_PEM=run-ca", "WARDYN_MITM_CA_DIR=" + filepath.Dir(bundle), "CURL_CA_BUNDLE=" + bundle}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("agent-run --selftest: %v\n%s", err, out)
		}
		b, _ := os.ReadFile(bundle)
		installed := lib != "/nonexistent/lib.sh"
		if strings.Contains(string(b), "run-ca") != installed || strings.Contains(string(out), "WARNING the run's CA bundle was not installed") == installed {
			t.Errorf("lib %s: bundle holds the CA %v, want %v; output\n%s", lib, strings.Contains(string(b), "run-ca"), installed, out)
		}
	}
}
