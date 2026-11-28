// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A disk image's app that carries an ACL granting another account write must not hand that account the
// installed copy: the install's own steps (appInstallSteps, run through sudo as the hosted runner allows) drop
// the ACL, and the account "nobody" cannot change the installed file or folder. A control file with the same
// ACL shows the entry does grant that account write, so the refusal is the install's doing.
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
	const grant = "nobody allow write,append,delete,writeattr,writeextattr,add_file,add_subdirectory,delete_child"
	item := MacItemStageDir + "/zzacltest"
	src := item + "/" + ItemMount + "/Zzacltest.app"
	dest := MacApplications + "/Zzacltest.app"
	cleanup := func() {
		_ = exec.Command("/usr/bin/sudo", "-n", "/bin/rm", "-rf", item, dest).Run()
	}
	cleanup()
	t.Cleanup(cleanup)
	sudo("/bin/mkdir", "-p", src+"/Contents")
	sudo("/bin/sh", "-c", "echo x > "+src+"/Contents/tool")
	for _, p := range []string{src, src + "/Contents", src + "/Contents/tool"} {
		sudo("/bin/chmod", "+a", grant, p)
	}
	if out := sudo("/bin/ls", "-led", src+"/Contents/tool"); !strings.Contains(out, "nobody") {
		t.Fatalf("the fixture file carries no ACL for nobody:\n%s", out)
	}

	control := t.TempDir() + "/tool"
	if err := os.WriteFile(control, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/chmod", "+a", grant, control).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a on the control: %v\n%s", err, out)
	}
	if out, err := exec.Command("/usr/bin/sudo", "-n", "-u", "nobody", "/bin/sh", "-c", "echo y >> "+control).CombinedOutput(); err != nil {
		t.Fatalf("nobody could not write a file whose ACL grants it write, so the fixture proves nothing: %v\n%s", err, out)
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
			t.Errorf("%s still carries an ACL entry:\n%s", p, out)
		}
	}
	if out, err := exec.Command("/usr/bin/sudo", "-n", "-u", "nobody", "/bin/sh", "-c", "echo y >> "+installed).CombinedOutput(); err == nil {
		t.Errorf("nobody wrote the installed file:\n%s", out)
	}
	if out, err := exec.Command("/usr/bin/sudo", "-n", "-u", "nobody", "/usr/bin/touch", dest+"/Contents/added").CombinedOutput(); err == nil {
		t.Errorf("nobody created a file in the installed folder:\n%s", out)
	}
}
