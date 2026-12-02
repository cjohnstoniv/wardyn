// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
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

// javaLogs captures the warnings the agent logs while f runs.
func javaLogs(t *testing.T, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	f()
	return buf.String()
}

// javaExitError is the error a builder that exited with code gives.
func javaExitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if err == nil {
		t.Fatalf("exit %d gave no error", code)
	}
	return err
}

// A failure warns once; the normal outcomes that publish none (no CA, switch off, no keytool, directory refused) are
// silent; a no-CA Init through the real script is silent too.
func TestLinuxInit_JavaTrustWarnsOnlyOnFailure(t *testing.T) {
	const warning = "the Java trust store was not built"
	in := Init{Env: map[string]string{runCAEnv: javaTestCA(t, "run")}}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"failure", errors.New("exit status 1"), 1},
		{"execution failure exit 4", javaExitError(t, javaExitFailed), 1},
		{"declined exit 3", javaExitError(t, javaExitDeclined), 0},
		{"published", nil, 0},
	} {
		r := javaRig(t, &javaSeam{err: tc.err})
		if got := strings.Count(javaLogs(t, func() { r.srv.buildJavaTrust(ctxT(t), in) }), warning); got != tc.want {
			t.Errorf("%s: %d warnings, want %d", tc.name, got, tc.want)
		}
	}
	// The real script: no CA, a CA with no keytool anywhere, the switch off. None warns.
	for name, in := range map[string]Init{
		"no CA":      {Env: map[string]string{"A": "1"}},
		"switch off": {Env: map[string]string{runCAEnv: javaTestCA(t, "run"), javaTrustOffEnv: "off"}},
		"no keytool": {Env: map[string]string{runCAEnv: javaTestCA(t, "run")}},
	} {
		r := javaRig(t, nil)
		t.Setenv("PATH", "/nonexistent")
		if got := javaLogs(t, func() { r.srv.buildJavaTrust(ctxT(t), in) }); strings.Contains(got, warning) {
			t.Errorf("%s: warned: %s", name, got)
		}
	}
}

// Cancelling a builder (its deadline, or the Init's own context) kills the whole process group, so neither a keytool
// nor the script's watchdog outlives it, and Run returns only after it is gone.
func TestJavaTrustCmd_CancelKillsTheGroup(t *testing.T) {
	for name, cancelIt := range map[string]func(context.CancelFunc){
		"parent cancelled": func(c context.CancelFunc) { time.AfterFunc(300*time.Millisecond, c) },
		"deadline":         func(context.CancelFunc) {},
	} {
		t.Run(name, func(t *testing.T) {
			pids := filepath.Join(t.TempDir(), "pids")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "deadline" {
				var c2 context.CancelFunc
				ctx, c2 = context.WithTimeout(ctx, 300*time.Millisecond)
				defer c2()
			}
			cancelIt(cancel)
			script := `sleep 300 & echo $! >> "$1"; ( sleep 301 ) & echo $! >> "$1"; wait`
			cmd := javaTrustCmd(ctx, t.TempDir(), nil, []string{"PATH=/usr/bin:/bin"}, "/bin/sh", "-c", script, "sh", pids)
			start := time.Now()
			if err := cmd.Run(); err == nil {
				t.Fatal("a cancelled builder reported success")
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("Run returned after %v", took)
			}
			b, _ := os.ReadFile(pids)
			fields := strings.Fields(string(b))
			if len(fields) != 2 {
				t.Fatalf("pids = %q", b)
			}
			for _, f := range fields {
				pid, _ := strconv.Atoi(f)
				var alive bool
				for range 20 { // a killed child is reparented and reaped by init; allow a moment
					alive = syscall.Kill(pid, 0) == nil
					if !alive {
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
				if alive {
					t.Errorf("process %d outlived its builder", pid)
				}
			}
		})
	}
}

func TestJavaTrustBound_CoversThreeKeytoolCalls(t *testing.T) {
	if javaTrustBound < 3*15*time.Second {
		t.Errorf("the builder's bound %v is under three 15-second keytool calls", javaTrustBound)
	}
}
