// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// scriptRun is one run of stageInputsScript with a temp directory standing in for /dev/shm and a fake curl that
// serves the manifest and the bytes from a directory.
type scriptRun struct {
	t     *testing.T
	shm   string
	srv   string
	run   string
	ids   []string
	plant bool
}

func newScriptRun(t *testing.T) *scriptRun {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	base := t.TempDir()
	r := &scriptRun{t: t, shm: filepath.Join(base, "shm"), srv: filepath.Join(base, "srv"), run: uuid.NewString()}
	for _, d := range []string{r.shm, r.srv, filepath.Join(base, "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fake := "#!/bin/sh\nfor a; do u=$a; done\ncase $u in\n*/run-inputs/*/*) cat \"$SRV/${u##*/}\" ;;\n" +
		"*) cat \"$SRV/manifest\"\n   if [ -n \"$PLANT\" ]; then ln -s /nonexistent \"$SHM/wardyn-inputs-$RUN/.$PLANT.part\"; fi ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(base, "bin", "curl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	return r
}

// serve stores one input and returns its manifest line. claimSize and claimSum override what the manifest says.
func (r *scriptRun) serve(body string, claimSize int, claimSum string) string {
	r.t.Helper()
	id := uuid.NewString()
	if err := os.WriteFile(filepath.Join(r.srv, id), []byte(body), 0o600); err != nil {
		r.t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	if claimSize < 0 {
		claimSize = len(body)
	}
	if claimSum == "" {
		claimSum = hex.EncodeToString(sum[:])
	}
	r.ids = append(r.ids, id)
	return fmt.Sprintf("%s\t%d\t%s\tname-%d.bin\n", id, claimSize, claimSum, len(r.ids))
}

func (r *scriptRun) exec(manifest string, count int) (int, string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.srv, "manifest"), []byte(manifest), 0o600); err != nil {
		r.t.Fatal(err)
	}
	script := strings.ReplaceAll(stageInputsScript, "/dev/shm", r.shm)
	script = strings.Replace(script, "grep -q '^[^ ]* "+r.shm+" tmpfs ' /proc/mounts || exit 11", "true", 1)
	if strings.Contains(script, "/proc/mounts") {
		r.t.Fatal("the mounts check was not substituted")
	}
	cmd := exec.Command("sh", "-c", script, "sh", r.run, fmt.Sprint(count))
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(filepath.Dir(r.shm), "bin")+":"+os.Getenv("PATH"),
		"SRV="+r.srv, "SHM="+r.shm, "RUN="+r.run)
	if r.plant && len(r.ids) > 0 {
		cmd.Env = append(cmd.Env, "PLANT="+r.ids[0])
	}
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), string(out)
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return 0, string(out)
}

func (r *scriptRun) dir() string { return filepath.Join(r.shm, "wardyn-inputs-"+r.run) }

func TestStageInputsScript_Success(t *testing.T) {
	r := newScriptRun(t)
	m := r.serve("first bytes", -1, "") + r.serve("second", -1, "")
	if code, out := r.exec(m, 2); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if fi, err := os.Stat(r.dir()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("directory = %v, %v; want mode 700", fi, err)
	}
	for i, want := range []string{"first bytes", "second"} {
		p := filepath.Join(r.dir(), r.ids[i])
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o400 {
			t.Errorf("%s = %v, %v; want mode 400", p, fi, err)
		}
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%s holds %q, want %q", p, b, want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir(), "inputs.tsv")); string(b) != m {
		t.Errorf("inputs.tsv = %q, want the manifest", b)
	}
}

func TestStageInputsScript_ExistingPathExits12(t *testing.T) {
	for name, plant := range map[string]func(string) error{
		"directory": func(p string) error { return os.Mkdir(p, 0o700) },
		"file":      func(p string) error { return os.WriteFile(p, nil, 0o600) },
		"symlink":   func(p string) error { return os.Symlink(t.TempDir(), p) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newScriptRun(t)
			m := r.serve("x", -1, "")
			if err := plant(r.dir()); err != nil {
				t.Fatal(err)
			}
			if code, out := r.exec(m, 1); code != 12 {
				t.Errorf("exit %d (%s), want 12", code, out)
			}
		})
	}
}

func TestStageInputsScript_PlantedPartSymlinkRefused(t *testing.T) {
	r := newScriptRun(t)
	m := r.serve("x", -1, "")
	r.plant = true
	if code, out := r.exec(m, 1); code == 0 {
		t.Errorf("exit 0 with a planted .part symlink: %s", out)
	}
	if _, err := os.Stat(r.dir()); err == nil {
		t.Error("the directory was left behind")
	}
	if _, err := os.Stat("/nonexistent"); err == nil {
		t.Error("the symlink was followed")
	}
}

func TestStageInputsScript_MismatchExits15AndRemovesDirectory(t *testing.T) {
	bad := strings.Repeat("0", 64)
	for name, line := range map[string]func(*scriptRun) string{
		"size": func(r *scriptRun) string { return r.serve("abc", 9, "") },
		"sha":  func(r *scriptRun) string { return r.serve("abc", -1, bad) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newScriptRun(t)
			if code, out := r.exec(line(r), 1); code != 15 {
				t.Errorf("exit %d (%s), want 15", code, out)
			}
			if _, err := os.Stat(r.dir()); err == nil {
				t.Error("the directory was left behind")
			}
		})
	}
}

func TestStageInputsScript_BadManifestExits14(t *testing.T) {
	r := newScriptRun(t)
	good := r.serve("x", -1, "")
	if code, out := r.exec(good, 2); code != 14 {
		t.Errorf("wrong count: exit %d (%s), want 14", code, out)
	}
	r = newScriptRun(t)
	if code, out := r.exec("../../etc/passwd\t1\t"+strings.Repeat("0", 64)+"\tn\n", 1); code != 14 {
		t.Errorf("bad id: exit %d (%s), want 14", code, out)
	}
}
