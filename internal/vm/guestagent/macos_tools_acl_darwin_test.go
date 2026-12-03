// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A disk image's app that carries an ACL granting another account write must not hand that account the
// installed copy: the install's own steps (appInstallSteps, run through sudo as the hosted runner allows) drop
// the ACL, and the account "nobody" cannot change the installed file or folder. A control file with the same
// ACL shows the entry does grant that account write, so the refusal is the install's doing; the control and the
// installed app are both checked as nobody, which is first shown to reach and read each. The item's stage folder
// and the app's name are unique to this run and must not exist: nothing already on the machine is touched, and
// only what this run made is removed.
func TestDarwinAppInstallDropsSourceACL(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as a standard user that uses sudo, as the hosted runner does")
	}
	if err := exec.Command("/usr/bin/sudo", "-n", "true").Run(); err != nil {
		t.Skipf("no non-interactive sudo to stage a root-owned app: %v", err)
	}
	sudo := func(argv ...string) string {
		t.Helper()
		out, err := exec.Command("/usr/bin/sudo", append([]string{"-n"}, argv...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("sudo %q: %v\n%s", argv, err, out)
		}
		return string(out)
	}
	asNobody := func(script string) ([]byte, error) {
		return exec.Command("/usr/bin/sudo", "-n", "-u", "nobody", "/bin/sh", "-c", script).CombinedOutput()
	}
	absent := func(p string) {
		t.Helper()
		if err := exec.Command("/usr/bin/sudo", "-n", "/bin/test", "-e", p).Run(); err == nil {
			t.Fatalf("%s already exists: the test touches only what it made", p)
		}
	}
	const grant = "nobody allow write,append,delete,writeattr,writeextattr,add_file,add_subdirectory,delete_child"
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(id[:])
	item := MacItemStageDir + "/zzacl" + suffix
	src := item + "/" + ItemMount + "/Zzacl" + suffix + ".app"
	dest := MacApplications + "/Zzacl" + suffix + ".app"
	absent(item)
	absent(dest)
	sudo("/bin/mkdir", "-p", MacItemStageDir)
	sudo("/bin/mkdir", item) // no -p: it fails if another run made it first
	t.Cleanup(func() { _ = exec.Command("/usr/bin/sudo", "-n", "/bin/rm", "-rf", item, dest).Run() })
	sudo("/bin/mkdir", "-p", src+"/Contents")
	sudo("/bin/sh", "-c", "echo x > "+src+"/Contents/tool")
	for _, p := range []string{src, src + "/Contents", src + "/Contents/tool"} {
		sudo("/bin/chmod", "+a", grant, p)
	}
	if out := sudo("/bin/ls", "-led", src+"/Contents/tool"); !strings.Contains(out, "nobody") {
		t.Fatalf("the fixture file carries no ACL for nobody:\n%s", out)
	}

	// The control: a file nobody can reach (a folder of this run's own under /private/tmp, opened for traversal;
	// no other folder is) whose ACL alone grants it write.
	dir, err := os.MkdirTemp("/private/tmp", "zzacl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(dir, "tool")
	if err := os.WriteFile(control, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/chmod", "+a", grant, control).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a on the control: %v\n%s", err, out)
	}
	if out, err := asNobody("cat " + control + " >/dev/null"); err != nil {
		t.Fatalf("nobody cannot reach the control, so its write proves nothing: %v\n%s", err, out)
	}
	if out, err := asNobody("echo y >> " + control); err != nil {
		t.Fatalf("nobody could not write a file whose ACL grants it write: %v\n%s", err, out)
	}

	steps := appInstallSteps([]string{"/usr/bin/ditto", src, dest})
	if steps == nil {
		t.Fatal("the disk image form is not an app install")
	}
	for _, s := range steps {
		if s.argv == nil {
			t.Fatalf("step %+v is not an argv", s)
		}
		sudo(s.argv...)
	}

	installed := dest + "/Contents/tool"
	for _, p := range []string{dest, dest + "/Contents", installed} {
		if out := sudo("/bin/ls", "-led", p); strings.Contains(out, "nobody") {
			t.Errorf("%s still carries an ACL entry for nobody:\n%s", p, out)
		}
	}
	// The same identity that wrote the control reaches and reads the installed file, so its refusals are the
	// permissions', not an unreachable path.
	if out, err := asNobody("cat " + installed + " >/dev/null"); err != nil {
		t.Fatalf("nobody cannot reach the installed file, so its refused write proves nothing: %v\n%s", err, out)
	}
	if out, err := asNobody("echo y >> " + installed); err == nil {
		t.Errorf("nobody wrote the installed file:\n%s", out)
	}
	if out, err := asNobody("touch " + dest + "/Contents/added"); err == nil {
		t.Errorf("nobody created a file in the installed folder:\n%s", out)
	}
}
