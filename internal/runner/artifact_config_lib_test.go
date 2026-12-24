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
install_home_default "$tmp" "$D/settings.xml"
for name in link.xml dir dirlink; do
    tmp=$(prepare_home_default "$D/$name" ` + b64 + `)
    install_home_default "$tmp" "$D/$name"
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
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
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
