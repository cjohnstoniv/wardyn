// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// launchRig is one launch with its process boundary recorded: what it would exec, every helper it ran,
// and the folder it moved to.
type launchRig struct {
	a        *AgentRun
	home     string
	execPath string
	execArgv []string
	execEnv  []string
	ran      [][]string
	dir      string
	stderr   bytes.Buffer
	stdout   bytes.Buffer
	// fail makes a helper whose argv starts with this fail.
	fail []string
	// onRun runs for each helper, as the helper's side effect.
	onRun func(dir string, argv []string)
}

func newLaunchRig(t *testing.T, env map[string]string) *launchRig {
	t.Helper()
	r := &launchRig{home: t.TempDir()}
	full := map[string]string{"HOME": r.home, "PATH": "/usr/bin:/bin"}
	for k, v := range env {
		full[k] = v
	}
	r.a = &AgentRun{Env: full, Stdout: &r.stdout, Stderr: &r.stderr,
		Exec: func(path string, argv, env []string) error {
			r.execPath, r.execArgv, r.execEnv = path, argv, env
			return nil
		},
		Run: func(dir string, argv, env []string, stdin string) (string, error) {
			r.ran = append(r.ran, argv)
			if r.onRun != nil {
				r.onRun(dir, argv)
			}
			if r.fail != nil && len(argv) >= len(r.fail) && slices.Equal(argv[:len(r.fail)], r.fail) {
				return "boom", errors.New("exit status 1")
			}
			return "", nil
		},
		Chdir: func(dir string) error { r.dir = dir; return nil },
	}
	return r
}

func (r *launchRig) env(k string) (string, bool) {
	for _, kv := range r.execEnv {
		if key, v, _ := strings.Cut(kv, "="); key == k {
			return v, true
		}
	}
	return "", false
}

func (r *launchRig) ranArgv(argv ...string) bool {
	return slices.ContainsFunc(r.ran, func(a []string) bool { return slices.Equal(a, argv) })
}

// A command workload (WARDYN_TASK_MODE=exec) runs as `/bin/sh -c` in the work folder, with no harness.
func TestAgentRunExecMode(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec"})
	if code := r.a.Main([]string{"make test"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	if r.execPath != "/bin/sh" || !slices.Equal(r.execArgv, []string{"/bin/sh", "-c", "make test"}) {
		t.Fatalf("exec %s %q", r.execPath, r.execArgv)
	}
	if r.dir != filepath.Join(r.home, "work") {
		t.Errorf("started in %s", r.dir)
	}
}

// An agent_task run starts Claude Code as claude-code/agent-run's autonomous lane does, wired for its auth
// mode.
func TestAgentRunClaudeAuthModes(t *testing.T) {
	for _, tc := range []struct {
		name, mode   string
		env          map[string]string
		creds        bool
		wantBase     string // "" = unset
		wantPlaceKey bool
	}{
		{name: "apikey", mode: "apikey", env: map[string]string{"ANTHROPIC_BASE_URL": "http://wardyn-proxy:3128/wardyn/llm/anthropic"},
			wantBase: "http://wardyn-proxy:3128/wardyn/llm/anthropic", wantPlaceKey: true},
		{name: "bedrock", mode: "bedrock", env: map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "ANTHROPIC_BASE_URL": "http://x"}},
		{name: "subscription default", mode: "subscription", creds: true, env: map[string]string{"ANTHROPIC_BASE_URL": "https://api.anthropic.com"}},
		{name: "subscription gateway", mode: "subscription", creds: true, env: map[string]string{"ANTHROPIC_BASE_URL": "https://gw.internal"},
			wantBase: "https://gw.internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"WARDYN_HARNESSES": "claude-code", "WARDYN_START_HARNESS": "claude-code"}
			for k, v := range tc.env {
				env[k] = v
			}
			r := newLaunchRig(t, env)
			if tc.creds {
				cfg := filepath.Join(r.home, ".claude-run")
				r.a.Env["CLAUDE_CONFIG_DIR"] = cfg
				if err := os.MkdirAll(cfg, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cfg, ".credentials.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if code := r.a.Main([]string{"fix the bug"}); code != 0 {
				t.Fatalf("exit %d: %s", code, r.stderr.String())
			}
			want := []string{"claude", "-p", "fix the bug", "--output-format", "text", "--dangerously-skip-permissions"}
			if r.execPath != "/usr/local/bin/claude" || !slices.Equal(r.execArgv, want) {
				t.Fatalf("exec %s %q", r.execPath, r.execArgv)
			}
			if !strings.Contains(r.stderr.String(), "anthropic auth mode = "+tc.mode) {
				t.Errorf("mode: %s", r.stderr.String())
			}
			if base, _ := r.env("ANTHROPIC_BASE_URL"); base != tc.wantBase {
				t.Errorf("ANTHROPIC_BASE_URL = %q, want %q", base, tc.wantBase)
			}
			if key, _ := r.env("ANTHROPIC_API_KEY"); (key == "wardyn-proxy-injected") != tc.wantPlaceKey {
				t.Errorf("ANTHROPIC_API_KEY = %q", key)
			}
			if _, err := os.Stat(filepath.Join(r.home, ".claude.json")); err != nil {
				t.Errorf("onboarding not seeded: %v", err)
			}
		})
	}
}

// The run's MCP servers reach an autonomous Claude Code run under --strict-mcp-config, from the file Init
// wrote at its macOS path.
func TestAgentRunClaudeMCPConfig(t *testing.T) {
	f := filepath.Join(t.TempDir(), "wardyn-mcp.json")
	if err := os.WriteFile(f, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := macClaudeMCPConfig
	macClaudeMCPConfig = f
	t.Cleanup(func() { macClaudeMCPConfig = old })
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code"})
	if code := r.a.Main([]string{"t"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if want := []string{"--mcp-config", f, "--strict-mcp-config"}; !slices.Equal(r.execArgv[len(r.execArgv)-3:], want) {
		t.Fatalf("argv %q", r.execArgv)
	}
}

// Codex runs as codex-cli/agent-run starts it: bypass by default; bound to the run's sandbox mode, after
// its own sandbox is shown to start, when the policy names one.
func TestAgentRunCodex(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli", "WARDYN_CODEX_MODEL": "gpt-x"})
	if code := r.a.Main([]string{"t"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	if want := []string{"codex", "exec", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "-m", "gpt-x", "t"}; r.execPath != "/usr/local/bin/codex" || !slices.Equal(r.execArgv, want) {
		t.Fatalf("exec %s %q", r.execPath, r.execArgv)
	}

	r = newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli", "WARDYN_HARNESS_SANDBOX": "workspace-write"})
	if code := r.a.Main([]string{"t"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	if !r.ranArgv("/usr/local/bin/codex", "sandbox", "-c", `sandbox_mode="workspace-write"`, "-c", "sandbox_workspace_write.network_access=true", "--", "true") {
		t.Errorf("no sandbox probe: %q", r.ran)
	}
	if want := []string{"codex", "exec", "--skip-git-repo-check", "-s", "workspace-write", "-c", `approval_policy="never"`, "-c", "sandbox_workspace_write.network_access=true", "t"}; !slices.Equal(r.execArgv, want) {
		t.Fatalf("argv %q", r.execArgv)
	}

	r = newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli", "WARDYN_HARNESS_SANDBOX": "read-only"})
	r.fail = []string{"/usr/local/bin/codex", "sandbox"}
	if code := r.a.Main([]string{"t"}); code != 1 || r.execArgv != nil {
		t.Fatalf("a failed sandbox probe ran the task: exit %d, exec %q", code, r.execArgv)
	}
}

// Codex's config gets its route, model and MCP servers; the sentinel key logs it in on stdin.
func TestAgentRunCodexConfig(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli", "WARDYN_CODEX_BASE_URL": "http://wardyn-proxy:3128/wardyn/llm/openai/v1",
		"WARDYN_MCP_SERVERS_JSON": `{"linear":"http://wardyn-proxy:3128/wardyn/mcp/tok/linear"}`, "CODEX_API_KEY": "sentinel"})
	dir := filepath.Join(r.home, ".codex")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("openai_base_url = \"old\"\n[mcp_servers.linear]\nurl = \"old\"\n[other]\nx = 1\n"+
		"[mcp_servers.gone]\nurl = \"http://wardyn-proxy:3128/wardyn/mcp/old/gone\"\n[mcp_servers.gone.tools.search]\napproval_mode = \"approve\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := r.a.Main([]string{"t"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	want := "openai_base_url = \"http://wardyn-proxy:3128/wardyn/llm/openai/v1\"\n[other]\nx = 1\n[mcp_servers.linear]\nurl = \"http://wardyn-proxy:3128/wardyn/mcp/tok/linear\"\n"
	if string(b) != want {
		t.Errorf("config.toml\n%s\nwant\n%s", b, want)
	}
	if !r.ranArgv("/usr/local/bin/codex", "login", "--with-api-key") {
		t.Errorf("no login: %q", r.ran)
	}
}

// With no server listed, only the tables an earlier start wrote go; a config without one keeps its bytes.
func TestSetMCPServersWithNoneListed(t *testing.T) {
	const mine = "model = \"x\"\n[mcp_servers.mine]\nurl = \"https://mcp.example/mcp\" # not http://p/wardyn/mcp/t/mine\n[mcp_servers.other]\nurl = \"https://mcp.example/?next=/wardyn/mcp/t/other\"\n"
	for _, end := range []string{"\n", " # ours\n", "#\r\n", " # ours"} {
		if got := setMCPServers(mine+"[mcp_servers.gone]\nurl = \"http://wardyn-proxy:3128/wardyn/mcp/old/gone\""+end, "", ""); got != mine {
			t.Errorf("line end %q: got\n%s\nwant\n%s", end, got, mine)
		}
	}
	if got := setMCPServers("x = 1", "", ""); got != "x = 1" {
		t.Errorf("an untouched config became %q", got)
	}
}

// Every spelling of a listed server's table header is replaced, a second start changes nothing, an IPv6 broker
// address is kept, and other settings stay as they are.
func TestSetMCPServersHeaderSpellingsAndIPv6(t *testing.T) {
	const url = "http://[fd00::1]:3128/wardyn/mcp/new/linear"
	const other = "model = \"x\" # mine\n[projects.\"/w]#\"] # kept\ntrust_level = \"trusted\"\n[mcp_servers.\"Mine\"] # own\nurl = \"https://mcp.example/mcp\"\n"
	const want = other + "[mcp_servers.linear]\nurl = \"" + url + "\"\n"
	for _, header := range []string{"[mcp_servers.linear] # old", `[mcp_servers."linear"]`, "[ mcp_servers . 'linear' ]#c", "\t[\"mcp_servers\".linear]"} {
		got := other + header + "\nurl = \"old\"\n"
		for range 2 {
			if got = setMCPServers(got, `{"linear":"`+url+`"}`, ""); got != want {
				t.Fatalf("%s:\n%s\nwant:\n%s", header, got, want)
			}
		}
	}
}

// What the guest does not serve is refused with exit 64 and a sentence, before anything is prepared.
func TestAgentRunRefusals(t *testing.T) {
	for _, tc := range []struct {
		args []string
		env  map[string]string
		want string
	}{
		// The copy canon's lines, byte for byte (MAC-A01 to MAC-A04).
		{[]string{"--tasks", "claude-code", "a", "codex-cli", "b"}, nil, "a macOS VM runs one agent in this release; --tasks (several agents) is refused."},
		{[]string{"--idle"}, nil, "--idle isn't supported in a macOS VM in this release."},
		{[]string{"t"}, map[string]string{"WARDYN_TASK_MODE": "exec", "WARDYN_SERVICE": "1"}, "a macOS VM can't run a service in this release."},
		{[]string{"t"}, map[string]string{"WARDYN_TOOL_APPROVALS": "hold"}, "a macOS VM can't hold tool calls for approval in this release (WARDYN_TOOL_APPROVALS=hold)."},
		{[]string{"t"}, map[string]string{"WARDYN_SCAN_ONLY": "1"}, "a macOS VM can't scan a workspace in this release (WARDYN_SCAN_ONLY=1)."},
		{[]string{"--revive"}, nil, "--revive isn't supported in a macOS VM in this release."},
	} {
		env := map[string]string{"WARDYN_HARNESSES": "claude-code", "WARDYN_REPO_URL": "https://github.com/o/r"}
		for k, v := range tc.env {
			env[k] = v
		}
		r := newLaunchRig(t, env)
		if code := r.a.Main(tc.args); code != AgentRunRefused {
			t.Errorf("%q: exit %d", tc.args, code)
		}
		if r.stderr.String() != "agent-run: "+tc.want+"\n" {
			t.Errorf("%q: said %q", tc.args, r.stderr.String())
		}
		if ents, _ := os.ReadDir(r.home); r.execArgv != nil || r.ran != nil || len(ents) > 0 {
			t.Errorf("%q: refused but exec %q, ran %q, home %v", tc.args, r.execArgv, r.ran, ents)
		}
	}
}

func homeRecord(rel, content string) string {
	return rel + "\t" + base64.StdEncoding.EncodeToString([]byte(content))
}

// The files the control plane sends for HOME land under the guest's HOME at their modes; a Linux home in
// their content is the guest's; an unsafe path is skipped.
func TestAgentRunHomeRecords(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec",
		"WARDYN_ARTIFACT_CONFIG_B64":  homeRecord(".npmrc", "registry=x") + "\n" + homeRecord("../evil", "x"),
		"WARDYN_AWS_SSO_CONFIG_B64":   homeRecord(".aws/config", "credential_process = cat /home/agent/.aws/wardyn-sigv4.json\n"),
		"WARDYN_KUBECTL_CONFIG_B64":   homeRecord(".kube/config", "k"),
		"WARDYN_AZURE_CLI_CONFIG_B64": homeRecord(".azure/azureProfile.json", "{}"),
	})
	if code := r.a.Main([]string{"true"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for rel, mode := range map[string]os.FileMode{".npmrc": 0o644, ".aws/config": 0o600, ".kube/config": 0o600, ".azure/azureProfile.json": 0o600} {
		st, err := os.Stat(filepath.Join(r.home, rel))
		if err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", rel, st, err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(r.home, ".aws/config"))
	if want := "credential_process = cat " + r.home + "/.aws/wardyn-sigv4.json\n"; string(b) != want {
		t.Errorf(".aws/config = %q, want %q", b, want)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.home), "evil")); err == nil {
		t.Error("an unsafe record path was written")
	}
}

// A file a mirror's config replaces is kept beside it, and a later start leaves the kept file as it is.
func TestAgentRunHomeRecordsKeepTheFileTheyReplace(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec", "WARDYN_ARTIFACT_CONFIG_B64": homeRecord(".npmrc", "registry=one")})
	writeHome(t, r.home, ".npmrc", "fund=false")
	for _, mirror := range []string{"registry=one", "registry=two"} {
		r.a.Env["WARDYN_ARTIFACT_CONFIG_B64"] = homeRecord(".npmrc", mirror)
		if code := r.a.Main([]string{"true"}); code != 0 {
			t.Fatalf("exit %d", code)
		}
		for rel, want := range map[string]string{".npmrc": mirror, ".npmrc.wardyn-saved": "fund=false"} {
			if b, _ := os.ReadFile(filepath.Join(r.home, rel)); string(b) != want {
				t.Errorf("%s = %q, want %q", rel, b, want)
			}
		}
	}
}

// A file that cannot be kept first is not replaced: writable itself, in a folder that is not. The run goes on.
func TestAgentRunMirrorKeepsAFileItCannotSave(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any folder")
	}
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec", "WARDYN_ARTIFACT_CONFIG_B64": homeRecord(".m2/settings.xml", "mirror")})
	writeHome(t, r.home, ".m2/settings.xml", "mine")
	dir := filepath.Join(r.home, ".m2")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	if code := r.a.Main([]string{"true"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "settings.xml")); string(b) != "mine" {
		t.Errorf("settings.xml = %q, want it unchanged", b)
	}
	if !strings.Contains(r.stderr.String(), "failed to write artifact config .m2/settings.xml") {
		t.Errorf("said %q, want the file's path", r.stderr.String())
	}
}

// On a machine that is started again, a file still as Wardyn wrote it follows the mirror, a default included; a
// person's edit stays, or is kept beside it before a config replaces it.
func TestAgentRunMirrorRefreshesOnlyItsOwnFile(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec"})
	for i, step := range []struct {
		config, other, edit, want string
		saved                     []string // .wardyn-saved, .wardyn-saved.2
	}{
		{config: "registry=a", edit: "mine=1", want: "registry=a", saved: []string{"mine=1"}},
		{other: "registry=b", want: "registry=b", saved: []string{"mine=1"}},
		{other: "registry=c", edit: "mine=2", want: "mine=2", saved: []string{"mine=1"}},
		{config: "registry=c", want: "registry=c", saved: []string{"mine=1", "mine=2"}},
		{config: "registry=d", want: "registry=d", saved: []string{"mine=1", "mine=2"}},
	} {
		if step.edit != "" {
			writeHome(t, r.home, ".npmrc", step.edit)
		}
		r.a.Env["WARDYN_ARTIFACT_CONFIG_B64"], r.a.Env["WARDYN_ARTIFACT_DEFAULTS_B64"] = "", ""
		if step.config != "" {
			r.a.Env["WARDYN_ARTIFACT_CONFIG_B64"] = homeRecord(".npmrc", step.config)
		} else {
			r.a.Env["WARDYN_ARTIFACT_DEFAULTS_B64"] = homeRecord(".npmrc", step.other)
		}
		if code := r.a.Main([]string{"true"}); code != 0 {
			t.Fatalf("step %d: exit %d", i, code)
		}
		if b, _ := os.ReadFile(filepath.Join(r.home, ".npmrc")); string(b) != step.want {
			t.Errorf("step %d: .npmrc = %q, want %q", i, b, step.want)
		}
		var saved []string
		for _, n := range []string{"", ".2", ".3"} {
			if b, err := os.ReadFile(filepath.Join(r.home, ".npmrc.wardyn-saved"+n)); err == nil {
				saved = append(saved, string(b))
			}
		}
		if !slices.Equal(saved, step.saved) {
			t.Errorf("step %d: saved %q, want %q", i, saved, step.saved)
		}
	}
}

// When the record of what Wardyn wrote cannot be saved, the start says so. The file then counts as unknown: a changed
// mirror leaves it, with one warning for all later starts, until the person moves it away.
func TestAgentRunMirrorSaysWhenAFileIsNotFollowed(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec"})
	writeHome(t, r.home, ".wardyn/mirror-files", "in the way")
	start := func(mirror string) string {
		t.Helper()
		r.stderr.Reset()
		r.a.Env["WARDYN_ARTIFACT_DEFAULTS_B64"] = homeRecord(".npmrc", mirror)
		if code := r.a.Main([]string{"true"}); code != 0 {
			t.Fatalf("exit %d", code)
		}
		b, _ := os.ReadFile(filepath.Join(r.home, ".npmrc"))
		return string(b)
	}
	if got := start("registry=a"); got != "registry=a" || !strings.Contains(r.stderr.String(), "could not record that Wardyn wrote .npmrc") {
		t.Errorf(".npmrc = %q, said %q", got, r.stderr.String())
	}
	if err := os.Remove(filepath.Join(r.home, ".wardyn/mirror-files")); err != nil {
		t.Fatal(err)
	}
	for i, warned := range []bool{true, false} {
		if got := start("registry=b"); got != "registry=a" || strings.Contains(r.stderr.String(), "no record of writing .npmrc") != warned {
			t.Errorf("start %d with a new mirror: .npmrc = %q, said %q", i, got, r.stderr.String())
		}
	}
	if err := os.Remove(filepath.Join(r.home, ".npmrc")); err != nil {
		t.Fatal(err)
	}
	for _, mirror := range []string{"registry=b", "registry=c"} {
		if got := start(mirror); got != mirror {
			t.Errorf("after the file was moved away: .npmrc = %q, want %q", got, mirror)
		}
	}
}

// The defaults land only where HOME has nothing at the path: the image's or user's own settings stay, customised
// or not, a symlink stays, a directory or a symlink to one gets nothing inside, and a mirror's config sent for the
// same path stays.
func TestAgentRunHomeDefaultsNeverReplace(t *testing.T) {
	custom := "<settings><profiles><profile><id>mine</id></profile></profiles></settings>"
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec",
		"WARDYN_ARTIFACT_CONFIG_B64": homeRecord(".npmrc", "mirror"),
		"WARDYN_ARTIFACT_DEFAULTS_B64": homeRecord(".m2/settings.xml", "proxies") + "\n" + homeRecord(".npmrc", "default") +
			"\n" + homeRecord(".m2/new.xml", "proxies") + "\n" + homeRecord(".m2/custom.xml", "proxies") +
			"\n" + homeRecord(".m2/link.xml", "proxies") + "\n" + homeRecord(".m2/dir", "proxies") +
			"\n" + homeRecord(".m2/dirlink", "proxies"),
	})
	for rel, c := range map[string]string{".m2/settings.xml": "image", ".m2/custom.xml": custom, ".m2/target.xml": custom} {
		writeHome(t, r.home, rel, c)
	}
	for _, err := range []error{os.Symlink("target.xml", filepath.Join(r.home, ".m2/link.xml")),
		os.Mkdir(filepath.Join(r.home, ".m2/dir"), 0o755), os.Mkdir(filepath.Join(r.home, ".m2/real"), 0o755),
		os.Symlink("real", filepath.Join(r.home, ".m2/dirlink"))} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if code := r.a.Main([]string{"true"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for rel, want := range map[string]string{".m2/settings.xml": "image", ".npmrc": "mirror", ".m2/new.xml": "proxies",
		".m2/custom.xml": custom, ".m2/target.xml": custom} {
		if b, _ := os.ReadFile(filepath.Join(r.home, rel)); string(b) != want {
			t.Errorf("%s = %q, want %q", rel, b, want)
		}
	}
	if st, err := os.Lstat(filepath.Join(r.home, ".m2/link.xml")); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced: %v %v", st, err)
	}
	for _, d := range []string{".m2/dir", ".m2/real"} {
		if ents, err := os.ReadDir(filepath.Join(r.home, d)); err != nil || len(ents) != 0 {
			t.Errorf("a directory target %s got %v (%v)", d, ents, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(r.home, ".m2/.wardyn-default.*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func writeHome(t *testing.T, home, rel, content string) {
	t.Helper()
	p := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// installDefault is create-only at the filesystem: a file that appears after prepareDefault stays, and of
// several writers racing for one path exactly one lands, whole.
func TestInstallDefault_CreateOnly(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "settings.xml")
	tmp, err := prepareDefault(dst, []byte("default"))
	if err != nil {
		t.Fatal(err)
	}
	writeHome(t, dir, "settings.xml", "appeared")
	if installed, err := installDefault(tmp, dst); err != nil || installed {
		t.Fatalf("installed %v, err %v; want neither", installed, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "appeared" {
		t.Errorf("a file that appeared before install became %q", b)
	}

	race := filepath.Join(dir, "race.xml")
	var wg sync.WaitGroup
	var won atomic.Int32
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tmp, err := prepareDefault(race, []byte(fmt.Sprintf("writer %02d", i)))
			if err == nil {
				var installed bool
				if installed, err = installDefault(tmp, race); installed {
					won.Add(1)
				}
			}
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d writers say they installed the file, want 1", won.Load())
	}
	if b, _ := os.ReadFile(race); !regexp.MustCompile(`^writer \d\d$`).Match(b) {
		t.Errorf("racing writers left %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".wardyn-default.*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

// git reaches the run's repos only through the proxy's brokers.
func TestAgentRunGitBrokerRoutes(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec", "WARDYN_PROXY_URL": "http://wardyn-proxy:3128/",
		"WARDYN_GITHUB_GRANT_ID": "g", "WARDYN_REPOS": "https://github.com/o/r\t\to/r\t",
		"WARDYN_GIT_PAT_BROKER_HOSTS": "dev.azure.com org@dev.azure.com bad/host"})
	r.fail = []string{"git", "clone"}
	if code := r.a.Main([]string{"true"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range [][]string{
		{"git", "config", "--global", "url.http://wardyn-proxy:3128/wardyn/gh/o/r.insteadOf", "https://github.com/o/r"},
		{"git", "config", "--global", "--add", "url.http://wardyn-proxy:3128/wardyn/gh/o/r.insteadOf", "git@github.com:o/r"},
		{"git", "config", "--global", "--add", "url.http://wardyn-proxy:3128/wardyn/git/dev.azure.com/.insteadOf", "https://dev.azure.com/"},
		{"git", "config", "--global", "--add", "url.http://wardyn-proxy:3128/wardyn/git/dev.azure.com/.insteadOf", "https://org@dev.azure.com/"},
	} {
		if !r.ranArgv(want...) {
			t.Errorf("missing %q in %q", want, r.ran)
		}
	}
	if slices.ContainsFunc(r.ran, func(a []string) bool { return strings.Contains(strings.Join(a, " "), "bad/host") }) {
		t.Error("a malformed broker host became a route")
	}
}

// The run's author moves from the env into marked sections of git's XDG file, made 0644; the committer env stays
// the run's. A file that cannot be written, or an XDG_CONFIG_HOME that moves git's XDG file, leaves the env as it was.
func TestAgentRunGitIdentity(t *testing.T) {
	ident := map[string]string{"WARDYN_TASK_MODE": "exec", "GIT_AUTHOR_NAME": "alice", "GIT_AUTHOR_EMAIL": "alice@wardyn.local",
		"GIT_COMMITTER_NAME": "wardyn-agent:claude-code", "GIT_COMMITTER_EMAIL": "run-1@agent.wardyn.local"}
	r := newLaunchRig(t, ident)
	if code := r.a.Main([]string{"true"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	want := gitAuthorSection("name", "alice") + gitAuthorSection("email", "alice@wardyn.local")
	if b, _ := os.ReadFile(filepath.Join(r.home, MacGitXDGConfig)); string(b) != want {
		t.Errorf("%s = %q, want %q", MacGitXDGConfig, b, want)
	}
	if fi, err := os.Stat(filepath.Join(r.home, MacGitXDGConfig)); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("%s mode: %v %v, want 0644", MacGitXDGConfig, fi, err)
	}
	for k, want := range map[string]string{"GIT_AUTHOR_NAME": "", "GIT_AUTHOR_EMAIL": "", "GIT_COMMITTER_NAME": "wardyn-agent:claude-code", "GIT_COMMITTER_EMAIL": "run-1@agent.wardyn.local"} {
		if v, ok := r.env(k); ok != (want != "") || v != want {
			t.Errorf("task env %s = %q (set %v), want %q", k, v, ok, want)
		}
	}

	for name, setup := range map[string]func(r *launchRig){
		"the file cannot be written": func(r *launchRig) {
			if err := os.MkdirAll(filepath.Join(r.home, MacGitXDGConfig), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"XDG_CONFIG_HOME is set": func(r *launchRig) { r.a.Env["XDG_CONFIG_HOME"] = filepath.Join(r.home, "xdg") },
	} {
		r := newLaunchRig(t, ident)
		setup(r)
		if code := r.a.Main([]string{"true"}); code != 0 {
			t.Fatalf("%s: exit %d: %s", name, code, r.stderr.String())
		}
		for k, want := range map[string]string{"GIT_AUTHOR_NAME": "alice", "GIT_AUTHOR_EMAIL": "alice@wardyn.local"} {
			if v, _ := r.env(k); v != want {
				t.Errorf("%s: task env %s = %q, want %q", name, k, v, want)
			}
		}
	}
}

// Prepare, the task and the kept-machine scrub with the system git, the broker route written by prepare. During
// the run a repository's own user.* names the author, each user.name and user.email the home sets (in
// ~/.gitconfig, only in git's XDG file, or in a work identity an includeIf reads) wins over the run's, the
// run's author fills the others, and the committer is always the run. After the scrub the run's author and the broker route are gone from whichever
// file held them, and the home keeps its own settings, an identity the person set during the run included.
func TestAgentRunGitIdentityPrepareTaskScrub(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this host")
	}
	run := "|wardyn-agent:claude-code <run-1@agent.wardyn.local>"
	for _, tc := range []struct {
		name, gitconfig, xdg, duringRun string
		work                            string            // a work identity file an includeIf reads for every test repository
		want                            map[string]string // a repository's local user.* -> the commit's author
		afterName, afterEmail           string            // the home's identity after the scrub; "" = none
		afterXDG                        string            // a setting the XDG file keeps; "" = the file is gone
	}{
		{name: "a home with its own identity", gitconfig: "[user]\n\tname = Pat\n\temail = pat@example.com\n",
			want: map[string]string{"": "Pat <pat@example.com>", "user.email=dev@example.com": "Pat <dev@example.com>",
				"user.name=Dev user.email=dev@example.com": "Dev <dev@example.com>"}, afterName: "Pat", afterEmail: "pat@example.com"},
		{name: "a home with no identity", gitconfig: "[core]\n\teditor = vim\n",
			want: map[string]string{"": "alice <alice@wardyn.local>", "user.email=dev@example.com": "alice <dev@example.com>",
				"user.name=Dev user.email=dev@example.com": "Dev <dev@example.com>"}},
		{name: "the person sets an identity during the run", gitconfig: "[core]\n\teditor = vim\n", duringRun: "user.email me@example.com",
			want: map[string]string{"": "alice <me@example.com>"}, afterEmail: "me@example.com"},
		{name: "an XDG-only home with only an email", xdg: "[user]\n\temail = kept@example.com\n[core]\n\teditor = vim\n",
			want:       map[string]string{"": "alice <kept@example.com>", "user.name=Dev": "Dev <kept@example.com>"},
			afterEmail: "kept@example.com", afterXDG: "core.editor"},
		{name: "an includeIf work identity", gitconfig: "[core]\n\teditor = vim\n[includeIf \"gitdir:REPOS/\"]\n\tpath = HOME/work.gitconfig\n",
			work: "[user]\n\tname = Work\n\temail = work@example.com\n",
			want: map[string]string{"": "Work <work@example.com>", "user.email=dev@example.com": "Work <dev@example.com>",
				"user.name=Dev user.email=dev@example.com": "Dev <dev@example.com>"}},
		{name: "an XDG includeIf work identity beside an unrelated ~/.gitconfig", gitconfig: "[core]\n\teditor = vim\n",
			xdg:      "[includeIf \"gitdir:REPOS/\"]\n\tpath = HOME/work.gitconfig\n",
			work:     "[user]\n\tname = Work\n\temail = work@example.com\n",
			want:     map[string]string{"": "Work <work@example.com>", "user.email=dev@example.com": "Work <dev@example.com>"},
			afterXDG: "path"},
		{name: "a ~/.gitconfig identity beside an XDG file", gitconfig: "[user]\n\tname = Pat\n\temail = pat@example.com\n",
			xdg: "[core]\n\teditor = vim\n", want: map[string]string{"": "Pat <pat@example.com>"},
			afterName: "Pat", afterEmail: "pat@example.com", afterXDG: "core.editor"},
		{name: "an XDG file that opens with comments", gitconfig: "[core]\n\tpager = less\n",
			xdg: "# my settings\n\n[core]\n\teditor = vim\n", want: map[string]string{"": "alice <alice@wardyn.local>"},
			afterXDG: "core.editor"},
		{name: "an XDG file that opens with a blank line", gitconfig: "[core]\n\tpager = less\n",
			xdg: "\n[core]\n\teditor = vim\n", want: map[string]string{"": "alice <alice@wardyn.local>"}, afterXDG: "core.editor"},
		{name: "an XDG-only home with only a name", xdg: "[user]\n\tname = Kim\n",
			want: map[string]string{"": "Kim <alice@wardyn.local>"}, afterName: "Kim", afterXDG: "user.name"},
	} {
		m, root := scrubOn(t, &fakeRunner{})
		home := filepath.Join(root, MacAgentHome)
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if tc.gitconfig != "" {
			writeHome(t, home, ".gitconfig", strings.NewReplacer("REPOS", filepath.Dir(t.TempDir()), "HOME", home).Replace(tc.gitconfig))
		}
		if tc.work != "" {
			writeHome(t, home, "work.gitconfig", tc.work)
		}
		if tc.xdg != "" {
			writeHome(t, home, MacGitXDGConfig, strings.NewReplacer("REPOS", filepath.Dir(t.TempDir()), "HOME", home).Replace(tc.xdg))
		}
		base := []string{"HOME=" + home, "PATH=" + filepath.Dir(gitBin), "GIT_CONFIG_NOSYSTEM=1"}
		git := func(dir string, environ []string, args ...string) (string, error) {
			out, err := runCommand(dir, append([]string{"git"}, args...), environ, "")
			return strings.TrimSpace(out), err
		}
		prepare := func(person string) []string {
			a := &AgentRun{Run: runCommand, Stderr: io.Discard, Env: map[string]string{"HOME": home, "PATH": filepath.Dir(gitBin),
				"GIT_CONFIG_NOSYSTEM": "1", "WARDYN_GIT_PAT_BROKER_HOSTS": "dev.azure.com",
				"GIT_AUTHOR_NAME": person, "GIT_AUTHOR_EMAIL": person + "@wardyn.local",
				"GIT_COMMITTER_NAME": "wardyn-agent:claude-code", "GIT_COMMITTER_EMAIL": "run-1@agent.wardyn.local"}}
			if _, err := a.prepare(""); err != nil {
				t.Fatalf("%s: prepare %s: %v", tc.name, person, err)
			}
			return a.environ()
		}
		task := prepare("alice")
		if got, _ := git(home, task, "config", "--get-regexp", `^url\.`); !strings.Contains(got, "/wardyn/git/dev.azure.com/") {
			t.Fatalf("%s: prepare wrote no broker route: %q", tc.name, got)
		}
		if tc.duringRun != "" {
			if out, err := git(home, task, append([]string{"config", "--global"}, strings.Fields(tc.duringRun)...)...); err != nil {
				t.Fatalf("%s: git config --global %s: %v %s", tc.name, tc.duringRun, err, out)
			}
		}
		for local, want := range tc.want {
			repo := t.TempDir()
			cmds := [][]string{{"init", "-q"}}
			for _, kv := range strings.Fields(local) {
				k, v, _ := strings.Cut(kv, "=")
				cmds = append(cmds, []string{"config", k, v})
			}
			cmds = append(cmds, []string{"commit", "-q", "--allow-empty", "-m", "t"})
			for _, c := range cmds {
				if out, err := git(repo, task, c...); err != nil {
					t.Fatalf("%s: git %q: %v %s", tc.name, c, err, out)
				}
			}
			if got, _ := git(repo, task, "log", "-1", "--format=%an <%ae>|%cn <%ce>"); got != want+run {
				t.Errorf("%s, local %q: commit %q, want %q", tc.name, local, got, want+run)
			}
		}

		if rep := m.Scrub(context.Background(), ScrubAtStop); rep.Outcome != ScrubDone {
			t.Fatalf("%s: scrub %+v", tc.name, rep)
		}
		for key, want := range map[string]string{"user.name": tc.afterName, "user.email": tc.afterEmail} {
			if got, _ := git(home, base, "config", "--get", key); got != want {
				t.Errorf("%s: %s after the scrub = %q, want %q", tc.name, key, got, want)
			}
		}
		b1, _ := os.ReadFile(filepath.Join(home, ".gitconfig"))
		b2, _ := os.ReadFile(filepath.Join(home, MacGitXDGConfig))
		if tc.work != "" && !strings.Contains(string(b1)+string(b2), "[includeIf") {
			t.Errorf("%s: the scrub dropped the includeIf: %q %q", tc.name, b1, b2)
		}
		if got, _ := git(home, base, "config", "--get-regexp", `^url\.`); got != "" {
			t.Errorf("%s: a broker route is left: %q", tc.name, got)
		}
		xdg, err := git(home, base, "config", "--file", filepath.Join(home, MacGitXDGConfig), "--list")
		if tc.afterXDG == "" && err == nil && xdg != "" {
			t.Errorf("%s: the XDG file is left: %q", tc.name, xdg)
		}
		if tc.afterXDG != "" && !strings.Contains(xdg, tc.afterXDG+"=") {
			t.Errorf("%s: the XDG file lost %s: %q", tc.name, tc.afterXDG, xdg)
		}
		if strings.Contains(string(b1)+string(b2), gitAuthorMarker) {
			t.Errorf("%s: a run's author section is left: %q %q", tc.name, b1, b2)
		}

		// The next person's run: alice's author is nowhere, so where alice was the default, bob is.
		next := prepare("bob")
		repo := t.TempDir()
		for _, c := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "t"}} {
			if out, err := git(repo, next, c...); err != nil {
				t.Fatalf("%s: next run: git %q: %v %s", tc.name, c, err, out)
			}
		}
		want := strings.ReplaceAll(tc.want[""], "alice", "bob") + run
		if got, _ := git(repo, next, "log", "-1", "--format=%an <%ae>|%cn <%ce>"); got != want {
			t.Errorf("%s: the next run's commit %q, want %q", tc.name, got, want)
		}
	}
}

// A git XDG file the stop's scrub cannot clean (a link, dangling or not, or one the author would push over the
// scrub's size limit) is never written: the run's author stays in the env, the person's link and file stay as
// they were, and after the scrub the next person's prepare names that person. A file the author just fits is
// written, and the scrub takes it out again.
func TestAgentRunGitIdentityOnlyWhereTheScrubCleans(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this host")
	}
	xdgRel := MacGitXDGConfig
	pad := func(n int) string { // a valid git config of exactly n bytes
		line := "# " + strings.Repeat("x", 997) + "\n"
		b := strings.Repeat(line, n/len(line))
		if r := n - len(b); r == 1 {
			b += "\n"
		} else if r > 1 {
			b += "#" + strings.Repeat("y", r-2) + "\n"
		}
		return b
	}
	alice := gitAuthorSection("name", "alice") + gitAuthorSection("email", "alice@wardyn.local")
	// routes is how many bytes prepare's own global writes (safe.directory, a broker route, the start folder's
	// safe.directory, all before the author) add to an XDG-only home's file, measured with no author to write.
	start, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	routes := func() int {
		_, root := scrubOn(t, &fakeRunner{})
		home := filepath.Join(root, MacAgentHome)
		writeHome(t, home, xdgRel, "[core]\n")
		a := &AgentRun{Run: runCommand, Stderr: io.Discard, Env: map[string]string{"HOME": home, "PATH": filepath.Dir(gitBin),
			"GIT_CONFIG_NOSYSTEM": "1", "WARDYN_GIT_PAT_BROKER_HOSTS": "dev.azure.com", "WARDYN_START_FOLDER": start}}
		if _, err := a.prepare(""); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(filepath.Join(home, xdgRel))
		if err != nil || fi.Size() <= int64(len("[core]\n")) {
			t.Fatalf("prepare wrote nothing to an XDG-only home: %v", err)
		}
		return int(fi.Size()) - len("[core]\n")
	}()
	for _, tc := range []struct {
		name    string
		setup   func(home string) // makes the XDG path
		written bool              // the first person's author goes into the file
		xdgOnly bool              // no ~/.gitconfig: prepare's own global writes land in the XDG file first
	}{
		{"a link to a file in the home", func(home string) {
			writeHome(t, home, "dotfiles/gitconfig", "[core]\n\teditor = vim\n")
			if err := os.Symlink(filepath.Join(home, "dotfiles/gitconfig"), filepath.Join(home, xdgRel)); err != nil {
				t.Fatal(err)
			}
		}, false, false},
		{"a dangling link", func(home string) {
			if err := os.Symlink(filepath.Join(home, "dotfiles/missing"), filepath.Join(home, xdgRel)); err != nil {
				t.Fatal(err)
			}
		}, false, false},
		{"a file the author just fits", func(home string) { writeHome(t, home, xdgRel, pad(scrubReadMax-len(alice))) }, true, false},
		{"a file one byte too large for the author", func(home string) { writeHome(t, home, xdgRel, pad(scrubReadMax-len(alice)+1)) }, false, false},
		{"an XDG-only file the launcher's own writes take one byte past the limit with the author", func(home string) {
			writeHome(t, home, xdgRel, pad(scrubReadMax-len(alice)-routes+1))
		}, false, true},
	} {
		m, root := scrubOn(t, &fakeRunner{})
		home := filepath.Join(root, MacAgentHome)
		if err := os.MkdirAll(filepath.Join(home, filepath.Dir(xdgRel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if !tc.xdgOnly {
			// The launcher's own global writes (safe.directory, broker routes) go to ~/.gitconfig.
			writeHome(t, home, ".gitconfig", "[core]\n\tpager = less\n")
		}
		tc.setup(home)
		snapshot := func() string { // the XDG path's link target, or its bytes, and the link target's bytes
			l, _ := os.Readlink(filepath.Join(home, xdgRel))
			b, _ := os.ReadFile(filepath.Join(home, xdgRel))
			return l + "|" + string(b)
		}
		before := snapshot()
		prepare := func(person string) *AgentRun {
			a := &AgentRun{Run: runCommand, Stderr: io.Discard, Env: map[string]string{"HOME": home, "PATH": filepath.Dir(gitBin),
				"GIT_CONFIG_NOSYSTEM": "1", "WARDYN_GIT_PAT_BROKER_HOSTS": "dev.azure.com", "WARDYN_START_FOLDER": start,
				"GIT_AUTHOR_NAME": person, "GIT_AUTHOR_EMAIL": person + "@wardyn.local",
				"GIT_COMMITTER_NAME": "wardyn-agent:claude-code", "GIT_COMMITTER_EMAIL": "run-1@agent.wardyn.local"}}
			if _, err := a.prepare(""); err != nil {
				t.Fatalf("%s: prepare %s: %v", tc.name, person, err)
			}
			return a
		}
		author := func(a *AgentRun) string {
			repo := t.TempDir()
			for _, c := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "t"}, {"log", "-1", "--format=%an <%ae>"}} {
				out, err := runCommand(repo, append([]string{"git"}, c...), a.environ(), "")
				if err != nil {
					t.Fatalf("%s: git %q: %v %s", tc.name, c, err, out)
				}
				if c[0] == "log" {
					return strings.TrimSpace(out)
				}
			}
			return ""
		}

		a := prepare("alice")
		if _, kept := a.Env["GIT_AUTHOR_NAME"]; kept == tc.written {
			t.Errorf("%s: written %v, but the author env kept is %v", tc.name, tc.written, kept)
		}
		if !tc.written && !tc.xdgOnly && snapshot() != before {
			t.Errorf("%s: the person's XDG path changed", tc.name)
		}
		if got := author(a); got != "alice <alice@wardyn.local>" {
			t.Errorf("%s: first run's author %q", tc.name, got)
		}
		if rep := m.Scrub(context.Background(), ScrubAtStop); rep.Outcome != ScrubDone {
			t.Fatalf("%s: scrub %+v", tc.name, rep)
		}
		if tc.xdgOnly {
			// safe.directory stays, as on every home; the broker route and any author section go.
			if b, _ := os.ReadFile(filepath.Join(home, xdgRel)); strings.Contains(string(b), gitAuthorMarker) || strings.Contains(string(b), "[url ") {
				t.Errorf("%s: the scrub left an author section or a broker route", tc.name)
			}
		} else if snapshot() != before {
			t.Errorf("%s: after the scrub the XDG path is not as the person left it", tc.name)
		}
		if got := author(prepare("bob")); got != "bob <bob@wardyn.local>" {
			t.Errorf("%s: the next run's author is %q, want bob", tc.name, got)
		}
	}
}

// The run's repo is cloned shallow onto the run branch, and the task starts in its checkout.
func TestAgentRunClonesAndStartsInTheCheckout(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec", "WARDYN_RUN_ID": "run1", "WARDYN_REPO_URL": "https://github.com/o/r.git"})
	r.onRun = func(_ string, argv []string) {
		if len(argv) > 2 && argv[1] == "clone" {
			_ = os.MkdirAll(filepath.Join(argv[len(argv)-1], ".git"), 0o755)
		}
	}
	if code := r.a.Main([]string{"true"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	dest := filepath.Join(r.home, "work", "r")
	if !r.ranArgv("git", "clone", "--depth", "1", "--", "https://github.com/o/r.git", dest) {
		t.Errorf("no clone: %q", r.ran)
	}
	if !r.ranArgv("git", "checkout", "-b", "wardyn/run1/work") {
		t.Errorf("no run branch: %q", r.ran)
	}
	if r.dir != dest {
		t.Errorf("started in %s, want %s", r.dir, dest)
	}

	r = newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec", "WARDYN_START_FOLDER": "/no/such/folder"})
	if code := r.a.Main([]string{"true"}); code != 1 || r.execArgv != nil {
		t.Fatalf("a missing starting folder started elsewhere: exit %d", code)
	}
}

// A run names a harness this base serves, or nothing starts.
func TestAgentRunNeedsAServedHarness(t *testing.T) {
	for _, env := range []map[string]string{
		{},
		{"WARDYN_HARNESSES": "gemini-cli"},
		{"WARDYN_HARNESSES": "claude-code", "WARDYN_START_HARNESS": "codex-cli"},
	} {
		r := newLaunchRig(t, env)
		if code := r.a.Main([]string{"t"}); code != 1 || r.execArgv != nil {
			t.Errorf("%v: exit %d, exec %q", env, code, r.execArgv)
		}
	}
}

// --selftest checks the guest can start the harness (or a command) and writes nothing in HOME.
func TestAgentRunSelftest(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code", "WARDYN_START_HARNESS": "claude-code"})
	if code := r.a.Main([]string{"--selftest"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stdout.String())
	}
	if !r.ranArgv(CLTGitArgv...) || !r.ranArgv("/usr/local/bin/claude", "--version") {
		t.Errorf("checks run %q", r.ran)
	}
	if ents, _ := os.ReadDir(r.home); len(ents) > 0 || r.execArgv != nil {
		t.Errorf("the selftest left %v in HOME / exec'd %q", ents, r.execArgv)
	}

	r = newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli"})
	r.fail = []string{"/usr/local/bin/codex", "--version"}
	if code := r.a.Main([]string{"--selftest"}); code != 1 || !strings.Contains(r.stdout.String(), "FAIL    /usr/local/bin/codex --version") {
		t.Errorf("a failing harness passed: exit %d\n%s", code, r.stdout.String())
	}

	// exec mode: no harness, and git only with repo wiring.
	r = newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec"})
	r.fail = []string{CLTGitArgv[0]}
	if code := r.a.Main([]string{"--selftest"}); code != 0 || len(r.ran) != 0 {
		t.Errorf("exec-mode selftest: exit %d, ran %q\n%s", code, r.ran, r.stdout.String())
	}

	r = newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec", "SSL_CERT_FILE": "/no/such/ca.pem"})
	if code := r.a.Main([]string{"--selftest"}); code != 1 {
		t.Errorf("a missing CA file passed: %s", r.stdout.String())
	}
}

// managedRig runs the managed-file checks as the test's own user in a temp folder, and writes a managed
// settings file there as Init would.
func managedRig(t *testing.T) (dir, settings string) {
	t.Helper()
	top := t.TempDir()
	oldUID, oldTop, oldDirs := managedRootUID, managedChainTop, macManagedDirs
	managedRootUID, managedChainTop = os.Getuid(), top
	dir = filepath.Join(top, "Library", "Application Support", "ClaudeCode")
	macManagedDirs = map[string]string{"claude-code": dir, "codex-cli": filepath.Join(top, "etc", "codex")}
	t.Cleanup(func() { managedRootUID, managedChainTop, macManagedDirs = oldUID, oldTop, oldDirs })
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	settings = filepath.Join(dir, "managed-settings.json")
	if err := writeFileMode(settings, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, settings
}

func managedEnv(path string, mode os.FileMode) string {
	return `[{"path":"` + path + `","mode":` + strconv.Itoa(int(mode)) + `}]`
}

// The pre-start check: a run whose managed settings are not at their translated path, root's at their
// mode, in a folder only root can change, does not start, and nothing is prepared.
func TestAgentRunChecksManagedFilesBeforeStarting(t *testing.T) {
	dir, settings := managedRig(t)
	for name, mut := range map[string]func(){
		"in place": func() {},
		"missing":  func() { _ = os.Remove(settings) },
		"mode":     func() { _ = os.Chmod(settings, 0o666) },
		"folder":   func() { _ = os.Chmod(dir, 0o777) },
		"link": func() {
			_ = os.Remove(settings)
			_ = os.Symlink(filepath.Join(dir, "elsewhere"), settings)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Chmod(dir, 0o755)
			_ = os.Remove(settings)
			_ = writeFileMode(settings, []byte("{}"), 0o644)
			mut()
			r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code", EnvManagedFiles: managedEnv(settings, 0o644)})
			code := r.a.Main([]string{"t"})
			if name == "in place" {
				if code != 0 || r.execArgv == nil {
					t.Fatalf("exit %d: %s", code, r.stderr.String())
				}
				return
			}
			want := "agent-run: the managed file " + settings + " isn't in place as root's file at mode 0644, so the run was not started.\n"
			if code != 1 || r.execArgv != nil || r.ran != nil || r.stderr.String() != want {
				t.Fatalf("exit %d, exec %q, ran %q, said %q", code, r.execArgv, r.ran, r.stderr.String())
			}
		})
	}
}

// --selftest checks a harness's managed folder can hold only root's files, and, when the run's Init
// named them, that its managed files are in place.
func TestAgentRunSelftestChecksTheManagedFolder(t *testing.T) {
	dir, settings := managedRig(t)
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code", EnvManagedFiles: managedEnv(settings, 0o644)})
	if code := r.a.Main([]string{"--selftest"}); code != 0 {
		t.Fatalf("exit %d\n%s", code, r.stdout.String())
	}
	if err := os.Chmod(filepath.Dir(dir), 0o777); err != nil {
		t.Fatal(err)
	}
	r = newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code"})
	if code := r.a.Main([]string{"--selftest"}); code != 1 || !strings.Contains(r.stdout.String(), "FAIL    managed folder "+dir) {
		t.Fatalf("an agent-writable managed folder passed: exit %d\n%s", code, r.stdout.String())
	}
	// A folder not there yet is root's to create at Init.
	r = newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli"})
	if code := r.a.Main([]string{"--selftest"}); code != 0 {
		t.Fatalf("exit %d\n%s", code, r.stdout.String())
	}
}

// --prepare is a task's prep without a task: the repo cloned onto the run's branch, the start harness
// set up and git's broker routes in place, then exit 0. It starts nothing and moves nowhere.
func TestAgentRunPrepareSucceeds(t *testing.T) {
	r := newLaunchRig(t, map[string]string{
		"WARDYN_HARNESSES": "claude-code", "WARDYN_START_HARNESS": "claude-code", "WARDYN_RUN_ID": "run1",
		"WARDYN_REPO_URL": "https://github.com/o/r.git", "WARDYN_REPO_SLUG": "o/r", "WARDYN_GITHUB_GRANT_ID": "g1",
	})
	r.onRun = func(_ string, argv []string) {
		if len(argv) > 2 && argv[1] == "clone" {
			_ = os.MkdirAll(filepath.Join(argv[len(argv)-1], ".git"), 0o755)
		}
	}
	if code := r.a.Main([]string{"--prepare"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	dest := filepath.Join(r.home, "work", "r")
	if !r.ranArgv("git", "clone", "--depth", "1", "--", "https://github.com/o/r.git", dest) {
		t.Errorf("no clone: %q", r.ran)
	}
	if !r.ranArgv("git", "checkout", "-b", "wardyn/run1/work") {
		t.Errorf("no run branch: %q", r.ran)
	}
	if !r.ranArgv("git", "config", "--global", "url.http://wardyn-proxy:3128/wardyn/gh/o/r.insteadOf", "https://github.com/o/r") {
		t.Errorf("no broker route: %q", r.ran)
	}
	if _, err := os.Stat(filepath.Join(r.home, ".claude.json")); err != nil {
		t.Errorf("the harness was not set up: %v", err)
	}
	if r.execArgv != nil || r.dir != "" || r.stdout.Len() != 0 {
		t.Errorf("--prepare started or moved: exec %q, dir %q, stdout %q", r.execArgv, r.dir, r.stdout.String())
	}
}

// A run that starts as a shell names no start harness, yet its harnesses are set up: the credentials file
// is in place so `claude` in the shell is signed in. A harness a macOS VM does not serve is skipped, and a
// run that lists none is still cloned.
func TestAgentRunPrepareWithoutAStartHarness(t *testing.T) {
	r := newLaunchRig(t, map[string]string{
		"WARDYN_HARNESSES": "claude-code gemini-cli", "WARDYN_START_HARNESS": "",
		"WARDYN_CLAUDE_MANAGED_B64": base64.StdEncoding.EncodeToString([]byte(`{"k":"v"}`)),
		"WARDYN_REPO_URL":           "https://github.com/o/r.git",
	})
	if code := r.a.Main([]string{"--prepare"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	cred := filepath.Join(r.home, ".claude", ".credentials.json")
	if b, err := os.ReadFile(cred); err != nil || string(b) != `{"k":"v"}` {
		t.Errorf("credentials %q, %v", b, err)
	}
	if st, err := os.Stat(cred); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("credentials mode %v, %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(r.home, ".claude.json")); err != nil {
		t.Errorf("claude-code was not set up: %v", err)
	}
	if !slices.ContainsFunc(r.ran, func(a []string) bool { return len(a) > 1 && a[1] == "clone" }) {
		t.Errorf("no clone: %q", r.ran)
	}

	r = newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli", "WARDYN_REPO_URL": "https://github.com/o/r.git"})
	if code := r.a.Main([]string{"--prepare"}); code != 0 {
		t.Fatalf("codex-cli: exit %d: %s", code, r.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(r.home, ".codex")); err != nil {
		t.Errorf("codex-cli was not set up: %v", err)
	}

	r = newLaunchRig(t, map[string]string{"WARDYN_REPO_URL": "https://github.com/o/r.git"})
	if code := r.a.Main([]string{"--prepare"}); code != 0 || !slices.ContainsFunc(r.ran, func(a []string) bool { return len(a) > 1 && a[1] == "clone" }) {
		t.Errorf("a run listing no harness: exit %d, ran %q", code, r.ran)
	}
	if _, err := os.Stat(filepath.Join(r.home, ".claude.json")); err == nil {
		t.Error("claude-code was set up for a run that lists none")
	}
}

// A prep that fails prints the launcher's sentence and exits 1, as a task's prep does, and starts nothing.
func TestAgentRunPrepareFailureSentence(t *testing.T) {
	_, settings := managedRig(t)
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"home", map[string]string{"HOME": "relative"}, "HOME is not an absolute path"},
		{"start folder", map[string]string{"WARDYN_START_FOLDER": "/no/such/folder"}, "the starting folder /no/such/folder is missing or isn't a plain folder, so the run was not started."},
		{"no such harness", map[string]string{"WARDYN_HARNESSES": "claude-code", "WARDYN_START_HARNESS": "codex-cli"}, "the start harness codex-cli isn't one of this run's harnesses, so the run was not started."},
		{"unserved harness", map[string]string{"WARDYN_HARNESSES": "gemini-cli", "WARDYN_START_HARNESS": "gemini-cli"}, "a macOS VM can't start gemini-cli in this release."},
		{"managed file", map[string]string{EnvManagedFiles: managedEnv(settings+".gone", 0o644)}, "the managed file " + settings + ".gone isn't in place as root's file at mode 0644, so the run was not started."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLaunchRig(t, tc.env)
			if code := r.a.Main([]string{"--prepare"}); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			if got, want := r.stderr.String(), "agent-run: "+tc.want+"\n"; got != want {
				t.Errorf("said %q, want %q", got, want)
			}
			if r.execArgv != nil || r.dir != "" {
				t.Errorf("a failed prep started or moved: exec %q, dir %q", r.execArgv, r.dir)
			}
		})
	}
}

// --prepare is the one new mode: --idle, --revive, --boot-seed and --continue stay refused.
func TestAgentRunPrepareLeavesTheOtherModesRefused(t *testing.T) {
	for _, mode := range []string{"--idle", "--revive", "--boot-seed", "--continue"} {
		r := newLaunchRig(t, map[string]string{"WARDYN_REPO_URL": "https://github.com/o/r"})
		if code := r.a.Main([]string{mode}); code != AgentRunRefused {
			t.Errorf("%s: exit %d", mode, code)
		}
		if want := "agent-run: " + mode + " isn't supported in a macOS VM in this release.\n"; r.stderr.String() != want {
			t.Errorf("%s: said %q", mode, r.stderr.String())
		}
		if r.ran != nil {
			t.Errorf("%s: refused but ran %q", mode, r.ran)
		}
	}
}

// A resume id in WARDYN_HARNESS_RESUME_ID starts Claude Code on that conversation (--resume before -p) and Codex on
// `codex exec resume <id>`; a value that is not an id is ignored. Not yet tried on a real Mac.
func TestMacAgentRun_ResumeIdClaude(t *testing.T) {
	const id = "0b5c8e1a-3f2d-4c6b-9a7e-1d2f3a4b5c6d"
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code", "WARDYN_HARNESS_RESUME_ID": id})
	if code := r.a.Main([]string{"t"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	if want := []string{"claude", "--resume", id, "-p", "t", "--output-format", "text", "--dangerously-skip-permissions"}; !slices.Equal(r.execArgv[:len(want)], want) {
		t.Fatalf("argv %q", r.execArgv)
	}
}

func TestMacAgentRun_ResumeIdCodex(t *testing.T) {
	const id = "0b5c8e1a-3f2d-4c6b-9a7e-1d2f3a4b5c6d"
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli", "WARDYN_HARNESS_RESUME_ID": id, "WARDYN_CODEX_MODEL": "gpt-x"})
	if code := r.a.Main([]string{"t"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	if want := []string{"codex", "exec", "resume", id, "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "-m", "gpt-x", "t"}; !slices.Equal(r.execArgv, want) {
		t.Fatalf("argv %q", r.execArgv)
	}
}

func TestMacAgentRun_ResumeIdRefusesANonId(t *testing.T) {
	for _, bad := range []string{"", "--dangerously-skip-permissions", "0B5C8E1A-3F2D-4C6B-9A7E-1D2F3A4B5C6D", "0b5c8e1a-3f2d-4c6b-9a7e-1d2f3a4b5c6d\n", "../../etc/passwd-aaaaaaaaaaaaaaaaaaaaaa", "0b5c8e1a",
		// 36 characters of hex and hyphens, but not the 8-4-4-4-12 shape.
		"0b5c8e1a3-f2d-4c6b-9a7e-1d2f3a4b5c6d", "------------------------------------", "0b5c8e1a-3f2d-4c6b-9a7e1d2f3a4b5c6d-", "0b5c8e1a-3f2d-4c6b-9a7e-1d2f3a4b5c6D"} {
		r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code", "WARDYN_HARNESS_RESUME_ID": bad})
		if code := r.a.Main([]string{"t"}); code != 0 || slices.Contains(r.execArgv, "--resume") {
			t.Fatalf("id %q: exit %d, argv %q", bad, code, r.execArgv)
		}
		r = newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "codex-cli", "WARDYN_HARNESS_RESUME_ID": bad})
		if code := r.a.Main([]string{"t"}); code != 0 || slices.Contains(r.execArgv, "resume") {
			t.Fatalf("id %q: exit %d, argv %q", bad, code, r.execArgv)
		}
	}
}
