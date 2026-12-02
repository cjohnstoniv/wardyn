// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package javatrust

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// grepShim puts a grep ahead of the real one on PATH that fails with status 2 (a verification error, as against 1,
// "no match") when its arguments contain marker, and is the real grep otherwise.
func grepShim(t *testing.T, env map[string]string, marker string) {
	t.Helper()
	real, err := exec.LookPath("grep")
	if err != nil {
		t.Skip("no grep")
	}
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "grep"), "#!/bin/sh\ncase \" $* \" in *\""+marker+"\"*) exit 2;; esac\nexec "+real+" \"$@\"\n")
	if err := os.Chmod(filepath.Join(dir, "grep"), 0o755); err != nil {
		t.Fatal(err)
	}
	env["PATH"] = dir + ":" + os.Getenv("PATH")
}

// A verifier that errors (grep status 2) is not the same as one that finds nothing: the store is declined, in both
// the fingerprint comparison and the key-entry scan, and nothing is published.
func TestShBuild_VerifierErrorDeclines(t *testing.T) {
	bundle := base64.StdEncoding.EncodeToString([]byte("p12"))
	for _, sh := range shells {
		for name, marker := range map[string]string{"fingerprint-comparison": "-Fxv", "key-entry-scan": "PrivateKeyEntry"} {
			t.Run(sh+"/"+name, func(t *testing.T) {
				b := newBuild(t)
				grepShim(t, b.env, marker)
				state, errOut := b.run(t, sh)
				if state != "failed r1.c "+bundle || exists(filepath.Join(b.j, StoreName)) || strings.Count(errOut, "could not build the Java trust store") != 1 {
					t.Errorf("state %q, store %v, stderr %q", state, exists(filepath.Join(b.j, StoreName)), errOut)
				}
			})
		}
		t.Run(sh+"/control-publishes", func(t *testing.T) {
			b := newBuild(t)
			grepShim(t, b.env, "no-such-argument-xyz")
			if state, _ := b.run(t, sh); state != "ok r1.c "+bundle {
				t.Errorf("state %q, want ok with a working grep", state)
			}
		})
	}
}

// exportEnvAt runs ShExport against j with the run's usual env.
func exportAt(t *testing.T, sh, j string, advertised bool) (out, errOut string, took time.Duration) {
	t.Helper()
	env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD"}
	if advertised {
		env["WARDYN_JAVA_IDLE"] = "script"
	}
	start := time.Now()
	out, errOut, _ = run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
	return out, errOut, time.Since(start)
}

// A state file that is not a regular file (a FIFO would block a bare cat for ever) is never read, so the wait stays
// bounded and nothing is exported; and a published state needs a readable regular store beside it.
func TestShExport_NonRegularStateAndStore(t *testing.T) {
	for _, sh := range shells {
		t.Run(sh+"/fifo-state-not-advertised", func(t *testing.T) {
			j := filepath.Join(t.TempDir(), "j")
			if err := os.MkdirAll(j, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(j, "state"), 0o644); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(j, StoreName), "x")
			if out, errOut, took := exportAt(t, sh, j, false); out != "" || errOut != "" || took > 3*time.Second {
				t.Errorf("out %q err %q after %v", out, errOut, took)
			}
		})
		t.Run(sh+"/fifo-state-advertised-stays-bounded", func(t *testing.T) {
			if testing.Short() {
				t.Skip("takes 15 s")
			}
			j := filepath.Join(t.TempDir(), "j")
			if err := os.MkdirAll(j, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(j, "state"), 0o644); err != nil {
				t.Fatal(err)
			}
			out, errOut, took := exportAt(t, sh, j, true)
			if out != "" || strings.Count(errOut, "was not ready") != 1 || took < 14*time.Second || took > 18*time.Second {
				t.Errorf("out %q err %q after %v, want one notice at the 15 s bound", out, errOut, took)
			}
		})
		for name, mk := range map[string]func(t *testing.T, p string){
			"store-absent": func(t *testing.T, p string) {},
			"store-fifo": func(t *testing.T, p string) {
				if err := syscall.Mkfifo(p, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			"store-directory": func(t *testing.T, p string) {
				if err := os.Mkdir(p, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			"store-unreadable": func(t *testing.T, p string) {
				if os.Getuid() == 0 {
					t.Skip("root reads everything")
				}
				mustWrite(t, p, "x")
				if err := os.Chmod(p, 0); err != nil {
					t.Fatal(err)
				}
			},
		} {
			t.Run(sh+"/ok-state-with-"+name, func(t *testing.T) {
				j := filepath.Join(t.TempDir(), "j")
				mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
				mk(t, filepath.Join(j, StoreName))
				if out, _, took := exportAt(t, sh, j, false); out != "" || took > 3*time.Second {
					t.Errorf("exported %q after %v from an unusable store", out, took)
				}
			})
		}
	}
}

// With WARDYN_JAVA_NOSTATE the Docker driver says the state directory may outlive a start (a mount, a drive, an image
// volume): the shells take no lock, read nothing, write nothing and remove nothing there, with or without a CA.
func TestShPrepare_NoStateTouchesNothing(t *testing.T) {
	for _, sh := range shells {
		for _, withCA := range []bool{true, false} {
			name := sh + "/no-ca"
			if withCA {
				name = sh + "/ca"
			}
			t.Run(name, func(t *testing.T) {
				j := filepath.Join(t.TempDir(), "j")
				mustWrite(t, filepath.Join(j, "state"), "ok other.c QUJD\n")
				mustWrite(t, filepath.Join(j, StoreName), "another run's store")
				if err := os.MkdirAll(filepath.Join(j, ".lock.other.c"), 0o755); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(j, ".build.x", "t.p12"), "x")
				before := snapshot(t, j)
				env := prepEnv(withCA)
				env["WARDYN_JAVA_NOSTATE"] = "1"
				env["WARDYN_KEYTOOL"] = "/nonexistent/keytool"
				_, _, _ = run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, env)
				if d := diffSnap(before, snapshot(t, j)); len(d) != 0 {
					t.Errorf("the directory changed: %v", d)
				}
			})
		}
	}
}

// swapShim puts a wrapper named name ahead of the real tool on dir: the first time it runs it replaces the state
// file with a FIFO (what a check-then-swap does between the type check and the read), then runs the real tool.
func swapShim(t *testing.T, dir, name, state string) {
	t.Helper()
	real, err := exec.LookPath(name)
	if err != nil {
		t.Skip("no " + name)
	}
	mustWrite(t, filepath.Join(dir, name), "#!/bin/sh\nif [ -f '"+state+"' ] && [ ! -L '"+state+"' ]; then rm -f '"+state+"'; mkfifo '"+state+"'; fi\nexec "+real+" \"$@\"\n")
	if err := os.Chmod(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
}

// pathWithout is a directory of links to every tool on PATH except skip, so a shell run with only that directory
// on PATH behaves as a system that lacks the tool.
func pathWithout(t *testing.T, skip string) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if e.Name() == skip {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, e.Name())); err == nil {
				continue
			}
			_ = os.Symlink(filepath.Join(d, e.Name()), filepath.Join(dir, e.Name()))
		}
	}
	return dir
}

// The type check is not time-bounded on its own: a state file swapped for a FIFO after the check would block a bare
// cat for ever. The read is therefore bounded too: timeout 2 cat where timeout exists, else a non-blocking dd.
func TestShExport_StateSwappedToFifoAfterCheck(t *testing.T) {
	setup := func(t *testing.T) (j string) {
		j = filepath.Join(t.TempDir(), "j")
		mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
		mustWrite(t, filepath.Join(j, StoreName), "store")
		return j
	}
	runAt := func(t *testing.T, sh, j, path string) (string, string, time.Duration) {
		env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "PATH": path}
		start := time.Now()
		out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
		return out, errOut, time.Since(start)
	}
	for _, sh := range shells {
		t.Run(sh+"/timeout-bounds-the-read", func(t *testing.T) {
			j := setup(t)
			dir := t.TempDir()
			swapShim(t, dir, "timeout", filepath.Join(j, "state"))
			out, errOut, took := runAt(t, sh, j, dir+":"+os.Getenv("PATH"))
			if fi, err := os.Lstat(filepath.Join(j, "state")); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("the shim did not swap the state for a FIFO: %v", err)
			}
			if out != "" || errOut != "" || took < 1800*time.Millisecond || took > 5*time.Second {
				t.Errorf("out %q err %q after %v, want nothing exported once timeout 2 gave up", out, errOut, took)
			}
		})
		t.Run(sh+"/nonblocking-dd-without-timeout", func(t *testing.T) {
			farm := pathWithout(t, "timeout")
			if _, err := os.Lstat(filepath.Join(farm, "dd")); err != nil {
				t.Skip("no dd")
			}
			j := setup(t)
			// Control: a regular state is still read through the dd path.
			if out, errOut, _ := runAt(t, sh, j, farm); out != Option(filepath.Join(j, StoreName)) || errOut != "" {
				t.Skipf("this dd has no iflag=nonblock (out %q err %q)", out, errOut)
			}
			_ = os.Remove(filepath.Join(farm, "dd"))
			swapShim(t, farm, "dd", filepath.Join(j, "state"))
			out, errOut, took := runAt(t, sh, j, farm)
			if fi, err := os.Lstat(filepath.Join(j, "state")); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("the shim did not swap the state for a FIFO: %v", err)
			}
			if out != "" || errOut != "" || took > 1500*time.Millisecond {
				t.Errorf("out %q err %q after %v, want an immediate empty read", out, errOut, took)
			}
		})
	}
}

// A state directory that exists and is ours but holds no state yet (the pending write failed, or a pod's volume is
// still empty) is an ordinary "not ready", never an error: under set -e the exporter must not end its shell. The
// texts in agent-run-lib.sh and attach-bashrc.sh are this one, so it is what agent-run --idle runs.
func TestShExport_EmptyStateDirDoesNotEndTheShell(t *testing.T) {
	for _, sh := range shells {
		t.Run(sh, func(t *testing.T) {
			j := filepath.Join(t.TempDir(), "j")
			if err := os.MkdirAll(j, 0o755); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD"}
			out, errOut, code := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s reached`, env)
			if code != 0 || out != "reached" || errOut != "" {
				t.Errorf("code %d out %q err %q, want the shell to carry on silently", code, out, errOut)
			}
		})
	}
}

// With WARDYN_JAVA_NOSTATE the marker holds from the very first command: a $j that is absent is not created (its
// parent may be a mount), and an exporter, whatever the image's own ENV put in WARDYN_MITM_CA_P12, neither waits for
// nor reads a state there and exports nothing. Without the marker the same state is read and exported.
func TestShNoState_FirstMkdirAndFirstRead(t *testing.T) {
	for _, sh := range shells {
		t.Run(sh+"/prepare-creates-nothing", func(t *testing.T) {
			j := filepath.Join(t.TempDir(), "j")
			env := prepEnv(true)
			env["WARDYN_JAVA_NOSTATE"] = "1"
			env["WARDYN_KEYTOOL"] = "/nonexistent/keytool"
			_, errOut, code := run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, env)
			if exists(j) || errOut != "" || code != 0 {
				t.Errorf("dir %v err %q code %d, want no directory, no notice and a clean exit", exists(j), errOut, code)
			}
		})
		for name, noState := range map[string]bool{"export-reads-nothing": true, "export-control-reads": false} {
			t.Run(sh+"/"+name, func(t *testing.T) {
				j := filepath.Join(t.TempDir(), "j")
				mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
				mustWrite(t, filepath.Join(j, StoreName), "store")
				env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "WARDYN_JAVA_IDLE": "script"}
				if noState {
					env["WARDYN_JAVA_NOSTATE"] = "1"
				}
				start := time.Now()
				out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
				want := ""
				if !noState {
					want = Option(filepath.Join(j, StoreName))
				}
				if out != want || errOut != "" || time.Since(start) > 3*time.Second {
					t.Errorf("out %q err %q after %v, want %q", out, errOut, time.Since(start), want)
				}
			})
		}
	}
}

// The state is one line (a status, the start id and the bundle), so a read takes at most the longest such line plus
// one byte: a state file of any size cannot make the shell hold more than that, and a longer one is declined.
func TestShExport_OversizedStateIsBounded(t *testing.T) {
	for _, sh := range shells {
		t.Run(sh+"/huge-state-exports-nothing-and-is-fast", func(t *testing.T) {
			j := filepath.Join(t.TempDir(), "j")
			mustWrite(t, filepath.Join(j, StoreName), "store")
			f, err := os.Create(filepath.Join(j, "state"))
			if err != nil {
				t.Fatal(err)
			}
			chunk := []byte(strings.Repeat("x", 1<<20))
			if _, err := f.WriteString("ok r1.c QUJDx"); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 64; i++ {
				if _, err := f.Write(chunk); err != nil {
					t.Fatal(err)
				}
			}
			f.Close()
			out, errOut, took := exportAt(t, sh, j, false)
			if out != "" || errOut != "" || took > 4*time.Second {
				t.Errorf("out %q err %q after %v", out, errOut, took)
			}
		})
		// The longest record this start can write is its identity and bundle plus 16 bytes (here "r1.c" and "QUJD", so 24),
		// and a longer one is declined whole, though the first 24 bytes are the valid line: only a read that can see it is
		// longer can tell the two apart, since the extra bytes are newlines the shell would strip.
		for name, tc := range map[string]struct {
			pad  int
			want bool
		}{"record-at-the-longest-exports": {12, true}, "one-byte-over-declines": {13, false}} {
			t.Run(sh+"/"+name, func(t *testing.T) {
				j := filepath.Join(t.TempDir(), "j")
				mustWrite(t, filepath.Join(j, StoreName), "store")
				mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD"+strings.Repeat("\n", tc.pad))
				want := ""
				if tc.want {
					want = Option(filepath.Join(j, StoreName))
				}
				if out, errOut, _ := exportAt(t, sh, j, false); out != want || errOut != "" {
					t.Errorf("out %q err %q, want %q", out, errOut, want)
				}
			})
		}
	}
}

// Every read of the state shares the exporter's one 15 s allowance. Here the state is a regular file at each check and
// a FIFO by each read (a swap on every poll), and a blocked read gives up after at most 2 s, so the polls cannot add up
// to more than the stated bound: the exporter finishes with its one notice and exports nothing.
func TestShExport_BlockedReadOnEveryPollStaysWithinTheBound(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 15 s")
	}
	realTimeout, err := exec.LookPath("timeout")
	if err != nil {
		t.Skip("no timeout")
	}
	for _, sh := range shells {
		t.Run(sh, func(t *testing.T) {
			j := filepath.Join(t.TempDir(), "j")
			state := filepath.Join(j, "state")
			mustWrite(t, state, "pending r1.c QUJD\n")
			mustWrite(t, filepath.Join(j, StoreName), "store")
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "timeout"), "#!/bin/sh\nif [ -f '"+state+"' ] && [ ! -L '"+state+"' ]; then rm -f '"+state+"'; mkfifo '"+state+"'; fi\n"+realTimeout+" \"$@\"; rc=$?\nrm -f '"+state+"'; printf 'pending r1.c QUJD\\n' > '"+state+"'\nexit $rc\n")
			if err := os.Chmod(filepath.Join(dir, "timeout"), 0o755); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "WARDYN_JAVA_IDLE": "script", "PATH": dir + ":" + os.Getenv("PATH")}
			start := time.Now()
			out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
			took := time.Since(start)
			if out != "" || strings.Count(errOut, "was not ready") != 1 || took < 13*time.Second || took > 17*time.Second {
				t.Errorf("out %q err %q after %v, want one notice and nothing exported within the 15 s bound", out, errOut, took)
			}
		})
	}
}

// With neither timeout nor a dd that opens without blocking there is no bounded reader, and the exporter does not fall
// back to a plain read: the state counts as not ready, silently, and nothing is exported.
func TestShExport_NoBoundedReaderDeclines(t *testing.T) {
	for _, sh := range shells {
		t.Run(sh, func(t *testing.T) {
			farm := pathWithout(t, "timeout")
			realDD, err := exec.LookPath("dd")
			if err != nil {
				t.Skip("no dd")
			}
			_ = os.Remove(filepath.Join(farm, "dd"))
			mustWrite(t, filepath.Join(farm, "dd"), "#!/bin/sh\ncase \" $* \" in *iflag=nonblock*) exit 1;; esac\nexec "+realDD+" \"$@\"\n")
			if err := os.Chmod(filepath.Join(farm, "dd"), 0o755); err != nil {
				t.Fatal(err)
			}
			j := filepath.Join(t.TempDir(), "j")
			mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
			mustWrite(t, filepath.Join(j, StoreName), "store")
			env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "PATH": farm}
			out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
			if out != "" || errOut != "" {
				t.Errorf("out %q err %q, want a silent decline", out, errOut)
			}
		})
	}
}

// shimOnPath writes an executable script named name in a new directory and returns the PATH that puts it first.
func shimOnPath(t *testing.T, name, script string) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, name), "#!/bin/sh\n"+script)
	if err := os.Chmod(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir + ":" + os.Getenv("PATH")
}

// When elapsed time cannot be established (date fails or prints nothing numeric) or the clock goes backwards, the
// exporter cannot hold every read to the one 15 s allowance, so it reads nothing and declines at once: no wait, no
// export, and at most the one not-ready notice an advertised builder gets.
func TestShExport_NoUsableClockDeclinesPromptly(t *testing.T) {
	for name, script := range map[string]string{
		"date-fails":       "exit 1\n",
		"date-not-numeric": "echo soon\n",
		"date-dotted":      "echo 1.2.3\n",
		"date-negative":    "echo -5\n",
		"clock-goes-back":  "c=\"$0.n\"; if [ -f \"$c\" ]; then echo 900; else : > \"$c\"; echo 1000; fi\n",
	} {
		for _, sh := range shells {
			for _, advertised := range []bool{false, true} {
				t.Run(sh+"/"+name+"/advertised-"+map[bool]string{false: "no", true: "yes"}[advertised], func(t *testing.T) {
					j := filepath.Join(t.TempDir(), "j")
					mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
					mustWrite(t, filepath.Join(j, StoreName), "store")
					env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "PATH": shimOnPath(t, "date", script)}
					if advertised {
						env["WARDYN_JAVA_IDLE"] = "script"
					}
					start := time.Now()
					out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
					if out != "" || time.Since(start) > 2*time.Second || strings.Count(errOut, "was not ready") != map[bool]int{false: 0, true: 1}[advertised] {
						t.Errorf("out %q err %q after %v, want a prompt decline", out, errOut, time.Since(start))
					}
				})
			}
		}
	}
}

// A read that fails or times out is declined whatever it printed: a timeout that writes a valid-looking record and
// then exits 124 (or any other status) yields nothing, while the same output with status 0 is read.
func TestShExport_FailedReadIsDeclined(t *testing.T) {
	for _, sh := range shells {
		for name, tc := range map[string]struct {
			status int
			want   bool
		}{"status-0-control": {0, true}, "timed-out-124": {124, false}, "failed-1": {1, false}} {
			t.Run(sh+"/"+name, func(t *testing.T) {
				j := filepath.Join(t.TempDir(), "j")
				mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
				mustWrite(t, filepath.Join(j, StoreName), "store")
				script := "printf 'ok r1.c QUJD\\n'; exit " + strconv.Itoa(tc.status) + "\n"
				env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "PATH": shimOnPath(t, "timeout", script)}
				out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
				want := ""
				if tc.want {
					want = Option(filepath.Join(j, StoreName))
				}
				if out != want || errOut != "" {
					t.Errorf("out %q err %q, want %q", out, errOut, want)
				}
			})
		}
	}
}
