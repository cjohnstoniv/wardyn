// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// cliutil.ScrubChildEnv calls itself "the one env denylist shared by every
// host-exec'd third-party CLI child" (internal/cliutil/cliutil.go's package
// doc). It was not: NO exec site in cmd/wardyn assigned it, so `wardyn run ssh`
// handed ssh(1) — a third-party binary that runs the operator's own
// ProxyCommand/LocalCommand children and can SendEnv to a remote host — the
// live WARDYN_ADMIN_TOKEN, the WARDYN_AGE_KEY secret-store master key and
// ANTHROPIC_API_KEY, and the setup installer handed the same to a sudo'd
// `bash -c`.
//
// This is a SOURCE guard rather than a behavioural one because the leak is a
// missing line, not a wrong value: the only way to prove it stays fixed is to
// require the line at every exec site, including ones written later.

// execSiteRe matches `x := exec.Command(...)` / `exec.CommandContext(...)`,
// capturing the variable an Env assignment would have to name.
var execSiteRe = regexp.MustCompile(`(\w+)\s*:?=\s*exec\.Command(?:Context)?\(`)

// funcDeclRe matches a top-level func declaration, capturing its name.
var funcDeclRe = regexp.MustCompile(`^func (?:\([^)]*\) )?(\w+)`)

// scrubbedEnvExceptions names the exec sites that deliberately inherit the
// full environment, keyed "file:function" so one exempt function does not
// exempt the rest of its file, with the reason. gatherComposeConfig exists to resolve
// ${WARDYN_*} against the REAL environment — that IS its output — and what it
// returns is passed through redactSecrets before it reaches a bundle.
var scrubbedEnvExceptions = map[string]string{
	"supportbundle.go:gatherComposeConfig": "gatherComposeConfig resolves ${WARDYN_*} on purpose; its output is redacted by redactSecrets",
	"runner_setup.go:runRunnerdSetup":      "wardyn-runnerd is this project's own runner and reads its WARDYN_* settings (WARDYN_ORG_CA_FILE among them); withoutCredentials drops the runnerdWithheld credentials (TestRunnerdEnvWithholdsEveryCredentialVariable, TestRunnerSetupTokenGoesOnlyOverThePipe)",
}

func TestEveryHostExecChildGetsTheScrubbedEnv(t *testing.T) {
	entries, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	checked := 0
	for _, path := range entries {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Fatalf("read %s: %v", path, rerr)
		}
		lines := strings.Split(string(src), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "exec.Command") {
				continue
			}
			fn := ""
			for j := i; j >= 0 && fn == ""; j-- {
				if m := funcDeclRe.FindStringSubmatch(lines[j]); m != nil {
					fn = m[1]
				}
			}
			if why, ok := scrubbedEnvExceptions[path+":"+fn]; ok {
				t.Logf("%s:%d exempt — %s", path, i+1, why)
				continue
			}
			checked++
			// The inline form (`out, err := exec.Command(...).Output()`) has no
			// *exec.Cmd to assign Env to at all — it must be split first.
			inline := strings.Contains(line, ").Output()") ||
				strings.Contains(line, ").Run()") ||
				strings.Contains(line, ").CombinedOutput()")
			m := execSiteRe.FindStringSubmatch(line)
			if inline || m == nil {
				t.Errorf("%s:%d execs a child inline (no variable), so it cannot assign Env:\n\t%s",
					path, i+1, strings.TrimSpace(line))
				continue
			}
			want := m[1] + ".Env = cliutil.ScrubChildEnv(os.Environ())"
			found := false
			for j := i + 1; j < len(lines) && j <= i+6; j++ {
				if strings.Contains(lines[j], want) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s:%d execs a third-party CLI without the shared env denylist; add\n\t%s\n\timmediately after:\n\t%s",
					path, i+1, want, strings.TrimSpace(line))
			}
		}
	}
	if checked == 0 {
		t.Fatal("no exec sites found in cmd/wardyn — the guard is scanning nothing")
	}
}

// credentialVarRe matches a quoted WARDYN_ variable name whose ending says its value is a credential.
var credentialVarRe = regexp.MustCompile(`"(WARDYN_[A-Z0-9_]*(?:_TOKEN|_TOKEN_NEXT|_SECRET|_PASSWORD|_DSN|_KEY|_KEYS|_KEY_PLATFORM|_KEY_PREVIOUS))["=]`)

// notCredentials names the variables that end like a credential and hold none.
var notCredentials = map[string]string{
	"WARDYN_ALLOW_MEMBER_ENV_SECRET":        "a switch",
	"WARDYN_ALLOW_USER_ENV_SECRET":          "a switch",
	"WARDYN_AWS_KMS_KEY":                    "a KMS key's ARN",
	"WARDYN_AZURE_KEK_KEY":                  "a Key Vault key's id",
	"WARDYN_AZURE_KEK_KEY_PLATFORM":         "a Key Vault key's id",
	"WARDYN_AZURE_KEK_KEY_PREVIOUS":         "a Key Vault key's id",
	"WARDYN_AZURE_KEK_SIGNING_KEY":          "a Key Vault key's id",
	"WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM": "a Key Vault key's id",
	"WARDYN_AZURE_KEK_SIGNING_KEY_PREVIOUS": "a Key Vault key's id",
	"WARDYN_DAEMON_PROXY_SECRET":            "a file path",
	"WARDYN_GEN_AGE_KEY":                    "a switch",
	"WARDYN_GROUNDTRUTH_TOKEN_SECRET":       "a Kubernetes Secret's name",
	"WARDYN_K8S_IMAGE_PULL_SECRET":          "a Kubernetes Secret's name, which runnerd reads",
	"WARDYN_PRINCIPAL_KEYS":                 "a switch",
	"WARDYN_PRINT_GROUNDTRUTH_TOKEN":        "a switch",
	"WARDYN_TLS_KEY":                        "a file path",
	"WARDYN_VAULT_TRANSIT_KEY":              "a Vault key's name",
	"WARDYN_VAULT_TRANSIT_KEY_PLATFORM":     "a Vault key's name",
}

// Every WARDYN_ variable the Go sources name as a credential is kept from wardyn-runnerd, or listed above with
// why it holds none.
func TestRunnerdEnvWithholdsEveryCredentialVariable(t *testing.T) {
	found := map[string]bool{}
	for _, root := range []string{"../../cmd", "../../internal", "../../pkg"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			for _, m := range credentialVarRe.FindAllStringSubmatch(string(src), -1) {
				found[m[1]] = true
			}
			return err
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	if !found["WARDYN_AGE_KEY"] {
		t.Fatal("WARDYN_AGE_KEY was not found: the guard is scanning nothing")
	}
	for name := range found {
		if notCredentials[name] == "" && len(withoutCredentials([]string{name + "=x"})) != 0 {
			t.Errorf("%s reaches wardyn-runnerd: add it to runnerdWithheld, or to notCredentials with why it holds no credential", name)
		}
	}
}
