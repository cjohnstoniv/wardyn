// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// javaSeam records each builder command and answers with err.
type javaSeam struct {
	cmds []*exec.Cmd
	err  error
}

func (j *javaSeam) run(cmd *exec.Cmd) error {
	j.cmds = append(j.cmds, cmd)
	return j.err
}

func javaRig(t *testing.T, seam *javaSeam) *rig {
	t.Helper()
	r := newRig(t)
	r.srv.CADir = filepath.Join(t.TempDir(), "wardyn")
	if seam != nil {
		r.srv.JavaRun = seam.run
	}
	return r
}

func javaEnvNames(env []string) []string {
	var out []string
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestLinuxInit_JavaTrustRunsAsAgent(t *testing.T) {
	seam := &javaSeam{}
	r := javaRig(t, seam)
	r.srv.Cred = &syscall.Credential{Uid: 1234, Gid: 1234}
	in := Init{
		Env:       map[string]string{runCAEnv: javaTestCA(t, "run"), "WARDYN_RUN_ID": "r1", "JAVA_HOME": "/opt/jdk", "UNRELATED": "x", "JAVA_TOOL_OPTIONS": "-Xmx1g"},
		SecretEnv: map[string]string{"TOKEN": "s3cret"},
	}
	if _, err := r.client(t).Init(ctxT(t), in); err != nil {
		t.Fatal(err)
	}
	if len(seam.cmds) != 1 {
		t.Fatalf("builder commands = %d, want 1", len(seam.cmds))
	}
	cmd := seam.cmds[0]
	if cmd.Path != "/bin/sh" || cmd.Dir != r.srv.Home || cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential != r.srv.Cred || !cmd.SysProcAttr.Setsid {
		t.Errorf("command = %q dir %q attr %+v", cmd.Path, cmd.Dir, cmd.SysProcAttr)
	}
	want := []string{"HOME", "JAVA_HOME", "LANG", "PATH", "WARDYN_JAVA_BOOT", "WARDYN_MITM_CA_P12", "WARDYN_MITM_CA_SHA256", "WARDYN_RUN_ID"}
	if got := javaEnvNames(cmd.Env); !slices.Equal(got, want) {
		t.Errorf("builder env names = %v, want %v", got, want)
	}
	for _, e := range cmd.Env {
		if strings.Contains(e, "s3cret") || strings.HasPrefix(e, "JAVA_TOOL_OPTIONS") || strings.HasPrefix(e, "UNRELATED") {
			t.Errorf("builder env holds %q", e)
		}
	}
}

func TestLinuxInit_JavaTrustMergedOnSuccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		ok   bool
	}{{"exit 0", nil, true}, {"exit 1", errors.New("exit status 1"), false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := javaRig(t, &javaSeam{err: tc.err})
			in := Init{Env: map[string]string{runCAEnv: javaTestCA(t, "run"), "JAVA_TOOL_OPTIONS": "-Xmx1g"}}
			if _, err := r.client(t).Init(ctxT(t), in); err != nil {
				t.Fatalf("Init: %v", err)
			}
			got, _ := javaEnvOf(r.srv.env, "JAVA_TOOL_OPTIONS")
			want := "-Xmx1g"
			if tc.ok {
				want += " -Djavax.net.ssl.trustStore=" + r.srv.CADir + "-java/truststore.p12"
			}
			if got != want {
				t.Errorf("JAVA_TOOL_OPTIONS = %q, want %q", got, want)
			}
			if n := strings.Count(strings.Join(r.srv.env, "\n"), "JAVA_TOOL_OPTIONS="); n != 1 {
				t.Errorf("JAVA_TOOL_OPTIONS appears %d times", n)
			}
		})
	}
}

func TestLinuxInit_JavaTrustSecretOptionsUntouched(t *testing.T) {
	for _, name := range []string{"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS"} {
		r := javaRig(t, &javaSeam{})
		in := Init{Env: map[string]string{runCAEnv: javaTestCA(t, "run")}, SecretEnv: map[string]string{name: "opaque-secret"}}
		if _, err := r.client(t).Init(ctxT(t), in); err != nil {
			t.Fatal(err)
		}
		if got, _ := javaEnvOf(r.srv.env, name); got != "opaque-secret" || strings.Contains(strings.Join(r.srv.env, "\n"), "trustStore") {
			t.Errorf("%s: env = %v", name, r.srv.env)
		}
	}
	r := javaRig(t, &javaSeam{})
	in := Init{Env: map[string]string{runCAEnv: javaTestCA(t, "run"), "JAVA_TOOL_OPTIONS": "-Djavax.net.ssl.trustStore=/mine"}}
	if _, err := r.client(t).Init(ctxT(t), in); err != nil {
		t.Fatal(err)
	}
	if got, _ := javaEnvOf(r.srv.env, "JAVA_TOOL_OPTIONS"); got != "-Djavax.net.ssl.trustStore=/mine" {
		t.Errorf("a trust option of the run's own was changed: %q", got)
	}
}

var javaBootRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestLinuxInit_JavaTrustNoncePerInit(t *testing.T) {
	seam := &javaSeam{}
	r := javaRig(t, seam)
	in := Init{Env: map[string]string{runCAEnv: javaTestCA(t, "run"), "WARDYN_RUN_ID": "r1"}}
	var boots []string
	for range 2 {
		r.srv.buildJavaTrust(ctxT(t), in)
		v, _ := javaEnvOf(seam.cmds[len(seam.cmds)-1].Env, "WARDYN_JAVA_BOOT")
		boots = append(boots, v)
	}
	if !javaBootRE.MatchString(boots[0]) || !javaBootRE.MatchString(boots[1]) || boots[0] == boots[1] {
		t.Errorf("boots = %v, want two different 32-hex values", boots)
	}
	for _, e := range r.srv.env {
		if strings.Contains(e, boots[0]) || strings.Contains(e, boots[1]) {
			t.Errorf("the nonce is in the exec env: %q", e)
		}
	}
}

func TestLinuxInit_JavaTrustRunsWithoutCA(t *testing.T) {
	seam := &javaSeam{}
	r := javaRig(t, seam)
	if _, err := r.client(t).Init(ctxT(t), Init{Env: map[string]string{"A": "1"}}); err != nil {
		t.Fatal(err)
	}
	if len(seam.cmds) != 1 {
		t.Fatalf("builder commands = %d, want 1 (to clean)", len(seam.cmds))
	}
	if _, ok := javaEnvOf(seam.cmds[0].Env, "WARDYN_MITM_CA_P12"); ok {
		t.Error("a store was handed to a builder with no CA")
	}
	if _, ok := javaEnvOf(r.srv.env, "JAVA_TOOL_OPTIONS"); ok {
		t.Error("JAVA_TOOL_OPTIONS set with no CA")
	}
}

func TestLinuxInit_JavaTrustSwitchOff(t *testing.T) {
	seam := &javaSeam{}
	r := javaRig(t, seam)
	in := Init{Env: map[string]string{runCAEnv: javaTestCA(t, "run"), javaTrustOffEnv: "off"}}
	if _, err := r.client(t).Init(ctxT(t), in); err != nil {
		t.Fatal(err)
	}
	if _, ok := javaEnvOf(seam.cmds[0].Env, "WARDYN_MITM_CA_P12"); ok {
		t.Error("the builder got a store with the switch off")
	}
	if _, ok := javaEnvOf(r.srv.env, "JAVA_TOOL_OPTIONS"); ok {
		t.Error("JAVA_TOOL_OPTIONS set with the switch off")
	}
}

// The real script, under sh as the test's own user, with no CA: an aliased state directory and unrelated children of
// a real one are left alone, and a state this Wardyn wrote is removed.
func TestLinuxInit_JavaTrustKeepsUnrelatedData(t *testing.T) {
	r := javaRig(t, nil)
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := r.srv.CADir + "-java"
	if err := os.Symlink(outside, j); err != nil {
		t.Fatal(err)
	}
	if _, err := r.client(t).Init(ctxT(t), Init{Env: map[string]string{"A": "1"}}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "mine" {
		t.Fatalf("the aliased directory's data: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "state")); err == nil {
		t.Error("a state file was written through the link")
	}

	r2 := javaRig(t, nil)
	j2 := r2.srv.CADir + "-java"
	if err := os.MkdirAll(filepath.Join(j2, "unrelated", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"truststore.p12", "state", "unrelated/file"} {
		if err := os.WriteFile(filepath.Join(j2, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r2.client(t).Init(ctxT(t), Init{Env: map[string]string{"A": "1"}}); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]bool{"truststore.p12": false, "state": false, "unrelated/file": true, "unrelated/deep": true} {
		if _, err := os.Lstat(filepath.Join(j2, f)); (err == nil) != want {
			t.Errorf("%s present = %v, want %v", f, err == nil, want)
		}
	}
}
