// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package runner_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// install_artifact_config writes a mirror's config over what is there, and WARDYN_ARTIFACT_DEFAULTS_B64's
// proxies-only ~/.m2/settings.xml only where there is none: never over the image's or the user's own user settings,
// customised or not, and never in $MAVEN_HOME/conf, whose global settings Maven merges with the user file.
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
		{"a user's customised file stays", "", "<settings><profiles><profile><id>mine</id></profile></profiles></settings>",
			"<settings><profiles><profile><id>mine</id></profile></profiles></settings>"},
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

// libRun runs script after sourcing the real agent-run-lib.sh, as agent-run does.
func libRun(t *testing.T, env []string, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("bash", "-c", "set -euo pipefail\nsource "+repoFile(t, "deploy/images/common/agent-run-lib.sh")+"\n"+script)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	return cmd
}

// A file a mirror's config replaces is kept beside it. A second start, with the same or another mirror, leaves the
// kept file as it is, and a file with the mirror's content already is not kept.
func TestInstallArtifactConfig_KeepsTheFileItReplaces(t *testing.T) {
	record := func(c string) string { return ".npmrc\t" + base64.StdEncoding.EncodeToString([]byte(c)) }
	home := t.TempDir()
	npmrc := filepath.Join(home, ".npmrc")
	if err := os.WriteFile(npmrc, []byte("fund=false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mirror := range []string{"registry=one\n", "registry=one\n", "registry=two\n"} {
		if out, err := libRun(t, []string{"HOME=" + home, "WARDYN_ARTIFACT_CONFIG_B64=" + record(mirror)}, "install_artifact_config\n").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if b, _ := os.ReadFile(npmrc); string(b) != mirror {
			t.Errorf(".npmrc = %q, want %q", b, mirror)
		}
		if b, _ := os.ReadFile(npmrc + ".wardyn-saved"); string(b) != "fund=false\n" {
			t.Errorf(".npmrc.wardyn-saved = %q, want the image's own", b)
		}
	}
	fresh := t.TempDir()
	for range 2 {
		if out, err := libRun(t, []string{"HOME=" + fresh, "WARDYN_ARTIFACT_CONFIG_B64=" + record("registry=one\n")}, "install_artifact_config\n").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	if _, err := os.Lstat(filepath.Join(fresh, ".npmrc.wardyn-saved")); err == nil {
		t.Error("Wardyn's own file was kept as if it were the image's")
	}
}

// A file that cannot be kept first is not replaced: writable itself, in a folder that is not. The run goes on.
func TestInstallArtifactConfig_KeepsAFileItCannotSave(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any folder")
	}
	home := t.TempDir()
	dir := filepath.Join(home, ".m2")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.xml"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	record := ".m2/settings.xml\t" + base64.StdEncoding.EncodeToString([]byte("mirror"))
	out, err := libRun(t, []string{"HOME=" + home, "WARDYN_ARTIFACT_CONFIG_B64=" + record}, "install_artifact_config\necho SURVIVED\n").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "SURVIVED") || !strings.Contains(string(out), "failed to write artifact config .m2/settings.xml") {
		t.Errorf("err %v, output %q; want a warning with the path and the run going on", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "settings.xml")); string(b) != "mine" {
		t.Errorf("settings.xml = %q, want it unchanged", b)
	}
}

// On a home that is started again, a file still as Wardyn wrote it follows the mirror, a default included; a
// person's edit stays, or is kept beside it before a config replaces it.
func TestInstallArtifactConfig_RefreshesOnlyItsOwnFile(t *testing.T) {
	home := t.TempDir()
	npmrc := filepath.Join(home, ".npmrc")
	record := func(c string) string {
		if c == "" {
			return ""
		}
		return ".npmrc\t" + base64.StdEncoding.EncodeToString([]byte(c))
	}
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
			if err := os.WriteFile(npmrc, []byte(step.edit), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := libRun(t, []string{"HOME=" + home, "WARDYN_ARTIFACT_CONFIG_B64=" + record(step.config),
			"WARDYN_ARTIFACT_DEFAULTS_B64=" + record(step.other)}, "install_artifact_config\n").CombinedOutput(); err != nil {
			t.Fatalf("step %d: %v\n%s", i, err, out)
		}
		if b, _ := os.ReadFile(npmrc); string(b) != step.want {
			t.Errorf("step %d: .npmrc = %q, want %q", i, b, step.want)
		}
		var saved []string
		for _, n := range []string{"", ".2", ".3"} {
			if b, err := os.ReadFile(npmrc + ".wardyn-saved" + n); err == nil {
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
func TestInstallArtifactConfig_SaysWhenAFileIsNotFollowed(t *testing.T) {
	home := t.TempDir()
	npmrc, records := filepath.Join(home, ".npmrc"), filepath.Join(home, ".wardyn", "mirror-files")
	if err := os.MkdirAll(filepath.Dir(records), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(records, []byte("in the way"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := func(mirror string) (string, string) {
		t.Helper()
		out, err := libRun(t, []string{"HOME=" + home, "WARDYN_ARTIFACT_DEFAULTS_B64=.npmrc\t" + base64.StdEncoding.EncodeToString([]byte(mirror))},
			"install_artifact_config\n").CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		b, _ := os.ReadFile(npmrc)
		return string(b), string(out)
	}
	if got, out := start("registry=a"); got != "registry=a" || !strings.Contains(out, "could not record that Wardyn wrote .npmrc") {
		t.Errorf(".npmrc = %q, said %q", got, out)
	}
	if err := os.Remove(records); err != nil {
		t.Fatal(err)
	}
	for i, warned := range []bool{true, false} {
		if got, out := start("registry=b"); got != "registry=a" || strings.Contains(out, "no record of writing .npmrc") != warned {
			t.Errorf("start %d with a new mirror: .npmrc = %q, said %q", i, got, out)
		}
	}
	if err := os.Remove(npmrc); err != nil {
		t.Fatal(err)
	}
	for _, mirror := range []string{"registry=b", "registry=c"} {
		if got, _ := start(mirror); got != mirror {
			t.Errorf("after the file was moved away: .npmrc = %q, want %q", got, mirror)
		}
	}
}

// A file that takes the name while the mirror's is being written stays, and is not recorded as Wardyn's; a config
// that could not be installed is reported.
func TestInstallArtifactConfig_FileThatAppearsIsNotWardyns(t *testing.T) {
	record := ".npmrc\t" + base64.StdEncoding.EncodeToString([]byte("registry=a"))
	for name, reported := range map[string]bool{"WARDYN_ARTIFACT_CONFIG_B64": true, "WARDYN_ARTIFACT_DEFAULTS_B64": false} {
		home := t.TempDir()
		out, err := libRun(t, []string{"HOME=" + home, name + "=" + record}, `eval "real_$(declare -f prepare_home_default)"
prepare_home_default() { real_prepare_home_default "$@" && printf mine > "$HOME/.npmrc"; }
install_artifact_config
`).CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if b, _ := os.ReadFile(filepath.Join(home, ".npmrc")); string(b) != "mine" {
			t.Errorf("%s: .npmrc = %q, want the file that appeared", name, b)
		}
		if _, err := os.Lstat(filepath.Join(home, ".wardyn", "mirror-files", ".npmrc")); err == nil {
			t.Errorf("%s: a file Wardyn did not install is recorded as its own", name)
		}
		if strings.Contains(string(out), "failed to write artifact config .npmrc") != reported {
			t.Errorf("%s: said %q", name, out)
		}
	}
}

// The base image's launcher gives a plain command the run's mirror config, with no repository or starting folder too.
func TestAgentRunStub_PlainCommandGetsMirrorConfig(t *testing.T) {
	b, err := os.ReadFile(repoFile(t, "deploy/images/common/agent-run-stub"))
	if err != nil {
		t.Fatal(err)
	}
	const inImage = "source /usr/local/bin/agent-run-lib.sh"
	if !strings.Contains(string(b), inImage) {
		t.Fatalf("agent-run-stub no longer sources %q; update this test", inImage)
	}
	dir, home := t.TempDir(), t.TempDir()
	stub := filepath.Join(dir, "agent-run")
	if err := os.WriteFile(stub, []byte(strings.Replace(string(b), inImage, "source "+repoFile(t, "deploy/images/common/agent-run-lib.sh"), 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", stub, `cat "$HOME/.npmrc"; ls -A "$HOME"`)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "WARDYN_TASK_MODE=exec",
		"WARDYN_ARTIFACT_CONFIG_B64=.npmrc\t" + base64.StdEncoding.EncodeToString([]byte("registry=a\n"))}
	if out, err := cmd.Output(); err != nil || !strings.HasPrefix(string(out), "registry=a\n") || strings.Contains(string(out), "work") {
		t.Errorf("err %v, the command saw %q; want the mirror's .npmrc and no workspace prep", err, out)
	}
}

// The default install is create-only at the filesystem: a file or symlink that appears after the temp file is
// written stays, and of several writers racing for one path exactly one lands, whole.
func TestInstallHomeDefault_CreateOnly(t *testing.T) {
	dir := t.TempDir()
	b64 := base64.StdEncoding.EncodeToString([]byte("default"))
	script := `tmp=$(prepare_home_default "$D/settings.xml" ` + b64 + `)
printf appeared > "$D/settings.xml"
ln -s settings.xml "$D/link.xml"
mkdir "$D/dir" "$D/real"
ln -s real "$D/dirlink"
skipped() { local rc=0; install_home_default "$@" || rc=$?; [[ $rc == 2 ]]; }
skipped "$tmp" "$D/settings.xml"
for name in link.xml dir dirlink; do
    tmp=$(prepare_home_default "$D/$name" ` + b64 + `)
    skipped "$tmp" "$D/$name"
done
`
	if out, err := libRun(t, []string{"D=" + dir}, script).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "settings.xml")); string(b) != "appeared" {
		t.Errorf("a file that appeared before install became %q", b)
	}
	if st, err := os.Lstat(filepath.Join(dir, "link.xml")); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced: %v %v", st, err)
	}
	for _, d := range []string{"dir", "real"} {
		if ents, err := os.ReadDir(filepath.Join(dir, d)); err != nil || len(ents) != 0 {
			t.Errorf("a directory target %s got %v (%v)", d, ents, err)
		}
	}

	race := filepath.Join(dir, "race.xml")
	var cmds []*exec.Cmd
	for i := range 8 {
		content := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("writer %02d", i)))
		cmd := libRun(t, []string{"D=" + dir}, `install_home_default "$(prepare_home_default "$D/race.xml" `+content+`)" "$D/race.xml"`)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	won := 0
	for _, cmd := range cmds {
		_ = cmd.Wait()
		switch rc := cmd.ProcessState.ExitCode(); rc {
		case 0:
			won++
		case 2:
		default:
			t.Errorf("a racing writer exited %d", rc)
		}
	}
	if won != 1 {
		t.Errorf("%d writers say they installed the file, want 1", won)
	}
	if b, _ := os.ReadFile(race); !regexp.MustCompile(`^writer \d\d$`).Match(b) {
		t.Errorf("racing writers left %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".wardyn-default.*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

// A default that cannot make its directory (~/.m2 a dangling symlink to a cache volume not mounted) is reported and
// skipped; the run goes on.
func TestInstallArtifactConfig_UnwritableDefaultDirWarns(t *testing.T) {
	home := t.TempDir()
	if err := os.Symlink("/nonexistent-cache/m2", filepath.Join(home, ".m2")); err != nil {
		t.Fatal(err)
	}
	record := ".m2/settings.xml\t" + base64.StdEncoding.EncodeToString([]byte("<settings/>"))
	out, err := libRun(t, []string{"HOME=" + home, "WARDYN_ARTIFACT_DEFAULTS_B64=" + record},
		"install_artifact_config\necho SURVIVED\n").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "SURVIVED") || !strings.Contains(string(out), "WARNING failed to write artifact default .m2/settings.xml") {
		t.Errorf("err %v, output %q; want a warning and the run going on", err, out)
	}
}
