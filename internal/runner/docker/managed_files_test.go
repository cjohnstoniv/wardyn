// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// tarEntry is one header this package's archive produced, flattened for
// assertions.
type tarEntry struct {
	name string
	typ  byte
	mode int64
	uid  int
	gid  int
	body string
}

func readTar(t *testing.T, b []byte) []tarEntry {
	t.Helper()
	var out []tarEntry
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read archive body for %s: %v", h.Name, err)
		}
		out = append(out, tarEntry{name: h.Name, typ: h.Typeflag, mode: h.Mode, uid: h.Uid, gid: h.Gid, body: string(body)})
	}
	return out
}

// The archive IS the security boundary on this substrate: every header must
// carry uid/gid 0, and there must be no directory entry at all — the daemon
// applies one to a directory that already exists, which is how a delivery
// re-owned a host bind-mount source to root.
func TestManagedFilesTar(t *testing.T) {
	buf, err := managedFilesTar([]runner.ManagedFile{
		{Path: "/etc/claude-code/managed-settings.json", Mode: 0o644, Content: []byte(`{"a":1}`)},
		{Path: "/etc/claude-code/locked", Mode: 0o444, Content: []byte("x")},
		{Path: "/etc/claude-code/rules", Content: []byte("r")},
	}, 1000)
	if err != nil {
		t.Fatalf("managedFilesTar: %v", err)
	}
	got := readTar(t, buf.Bytes())

	want := []tarEntry{
		{name: "etc/claude-code/managed-settings.json", typ: tar.TypeReg, mode: 0o644, body: `{"a":1}`},
		{name: "etc/claude-code/locked", typ: tar.TypeReg, mode: 0o444, body: "x"},
		{name: "etc/claude-code/rules", typ: tar.TypeReg, mode: 0o644, body: "r"},
	}
	if len(got) != len(want) {
		t.Fatalf("archive has %d entries %v, want %d %v — a directory entry re-owns a directory that already exists", len(got), got, len(want), want)
	}
	for i, w := range want {
		g := got[i]
		if g.name != w.name || g.typ != w.typ || g.mode != w.mode || g.body != w.body {
			t.Errorf("entry %d = %+v, want %+v", i, g, w)
		}
		if g.uid != 0 || g.gid != 0 {
			t.Errorf("entry %q has uid/gid %d/%d — every managed-file header MUST be 0/0 or the file lands writable by the thing it is meant to constrain", g.name, g.uid, g.gid)
		}
	}
}

// The same content must produce the same bytes: an archive whose header mtimes
// come from the clock cannot be diffed, and a copy is the one step here with no
// substrate-side verification.
func TestManagedFilesTarIsDeterministic(t *testing.T) {
	files := []runner.ManagedFile{{Path: "/etc/claude-code/f", Content: []byte("body")}}
	a, err := managedFilesTar(files, 1000)
	if err != nil {
		t.Fatalf("managedFilesTar: %v", err)
	}
	b, err := managedFilesTar(files, 1000)
	if err != nil {
		t.Fatalf("managedFilesTar: %v", err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Error("two archives over identical input differ")
	}
}

func TestManagedFilesTarRefusesAnInvalidSpec(t *testing.T) {
	if _, err := managedFilesTar([]runner.ManagedFile{{Path: "/etc/f", Content: []byte("x")}}, 1000); err == nil {
		t.Fatal("managedFilesTar accepted a path outside runner.ManagedFileDir; it must run the shared contract check")
	}
}

// newManagedFake is a fake whose busybox image runs as uid 1000, the image
// contract's agent identity, so a managed-file spec reaches the delivery.
func newManagedFake() *fakeDocker {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.imageUsers = map[string]string{"busybox:latest": "1000:1000"}
	return f
}

// managedSpec is testSpec plus two managed files.
func managedSpec() runner.SandboxSpec {
	spec := testSpec()
	spec.ManagedFiles = []runner.ManagedFile{
		{Path: "/etc/claude-code/managed-settings.json", Mode: 0o644, Content: []byte(`{"managed":true}`)},
		{Path: "/etc/claude-code/locked", Mode: 0o444, Content: []byte("locked")},
	}
	return spec
}

// The ordering is the contract. A copy that lands after ContainerStart races
// the agent's own first instruction: the agent can read the absence, or act,
// before the ceiling exists. This is the assertion a "read the file back" test
// cannot make — by the time anything reads it, the copy has happened either
// way.
func TestCreateSandbox_DeliversManagedFilesBeforeStart(t *testing.T) {
	f := newManagedFake()
	d := newTestDriver(f)

	spec := managedSpec()
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	agent := agentContainerName(spec.RunID)
	var copies []fakeCopy
	for _, c := range f.managedCopies() {
		if c.id == agent {
			copies = append(copies, c)
		}
	}
	if len(copies) != 1 {
		t.Fatalf("got %d CopyToContainer calls for the agent, want exactly 1 (copies: %+v)", len(copies), f.managedCopies())
	}
	cp := copies[0]
	if cp.afterStart {
		t.Error("managed files were copied AFTER ContainerStart; the agent's main process was already running, so the file it is meant to be bound by arrived late")
	}
	if !slices.Contains(f.startedNames, agent) {
		t.Error("the agent container was never started")
	}
	if cp.dest != "/" {
		t.Errorf("CopyToContainer destination = %q, want %q", cp.dest, "/")
	}
	if cp.copyUIDGID {
		t.Error("CopyUIDGID was set; it makes the daemon chown the extracted tree to the IMAGE's user (uid 1000), which is exactly the agent-writable outcome managed files exist to rule out")
	}

	// And the bytes on the wire carry root ownership.
	for _, e := range readTar(t, cp.archive) {
		if e.uid != 0 || e.gid != 0 {
			t.Errorf("archive entry %q reached the daemon with uid/gid %d/%d, want 0/0", e.name, e.uid, e.gid)
		}
	}
}

// Nothing is copied when nothing was asked for: the field is additive and a
// run without it must produce the same daemon traffic it always has.
func TestCreateSandbox_NoManagedFilesNoCopy(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	if _, err := d.CreateSandbox(context.Background(), testSpec()); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if len(f.managedCopies()) != 0 {
		t.Errorf("a spec with no managed files produced %d CopyToContainer calls: %+v", len(f.managedCopies()), f.managedCopies())
	}
}

// A delivery that fails must fail the RUN. A sandbox that starts without the
// ceiling it was promised is the one outcome worse than no ceiling: the
// control plane records it as delivered.
func TestCreateSandbox_FailsClosedWhenDeliveryFails(t *testing.T) {
	f := newManagedFake()
	f.failCopyToContainer = true
	d := newTestDriver(f)

	spec := managedSpec()
	if _, err := d.CreateSandbox(context.Background(), spec); err == nil {
		t.Fatal("CreateSandbox must fail when managed-file delivery fails")
	}
	agent := agentContainerName(spec.RunID)
	if slices.Contains(f.startedNames, agent) {
		t.Errorf("the agent was STARTED after a failed managed-file delivery (started: %v)", f.startedNames)
	}
	if _, ok := f.networks[internalNetName(spec.RunID)]; ok {
		t.Error("the per-run network survived a failed managed-file delivery; the rollback must be complete")
	}
}

// The exec-less (krun/CC3) twin of the test above. There the agent is created
// and started by Exec, with the workload as the container's MAIN process, so
// there is no later window to deliver in: a failed delivery must fail Exec,
// never start the container, force-remove it, and release the ref's claim so
// nothing reads the half-made sandbox as still being created.
func TestExecLessPath_FailsClosedWhenDeliveryFails(t *testing.T) {
	f := newManagedFake()
	f.info = infoWithRuntimes("krun")
	d := newTestDriver(f)

	spec := managedSpec()
	spec.ConfinementClass = types.CC3
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	f.mu.Lock()
	f.failCopyToContainer = true
	f.mu.Unlock()

	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run", "task"}); err == nil {
		t.Fatal("Exec must fail when the exec-less agent's managed-file delivery fails")
	}
	agent := agentContainerName(spec.RunID)
	if slices.Contains(f.startedNames, agent) {
		t.Errorf("the exec-less agent was STARTED after a failed managed-file delivery (started: %v)", f.startedNames)
	}
	c := f.containers[agent]
	if c == nil {
		t.Fatal("the exec-less agent container was never created; the delivery this test fails was not reached")
	}
	if !c.removed || !c.forceRemoved {
		t.Errorf("the undelivered agent container must be force-removed (removed=%v force=%v)", c.removed, c.forceRemoved)
	}
	d.mu.Lock()
	creating, running := d.creating[sb.Ref], d.mainProc[sb.Ref]
	d.mu.Unlock()
	if creating {
		t.Error("d.creating still claims the ref after the failed delivery")
	}
	if running {
		t.Error("d.mainProc marks the ref as a running agent after the failed delivery")
	}
}

// A managed file's directory that already exists — shipped by the image, or
// mounted there — is refused, not delivered into: nothing the daemon reports
// says who owns it, and a mounted one is a host directory.
func TestCreateSandbox_RefusesAManagedFileDirectoryThatAlreadyExists(t *testing.T) {
	f := newManagedFake()
	f.existingPaths = map[string]bool{runner.ManagedFileDir: true}
	d := newTestDriver(f)

	spec := managedSpec()
	_, err := d.CreateSandbox(context.Background(), spec)
	if err == nil {
		t.Fatal("CreateSandbox delivered into a managed-file directory that already existed")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("refusal = %v, want it to say the directory already exists", err)
	}
	if len(f.managedCopies()) != 0 {
		t.Errorf("the refusal still copied %d archives into the container", len(f.managedCopies()))
	}
	if slices.Contains(f.startedNames, agentContainerName(spec.RunID)) {
		t.Error("the agent was STARTED after its managed files were refused")
	}
	if _, ok := f.networks[internalNetName(spec.RunID)]; ok {
		t.Error("the per-run network survived the refusal; the rollback must be complete")
	}
}

// An unusable spec is refused before anything exists on the daemon, not
// half-applied and rolled back.
func TestCreateSandbox_RefusesAnInvalidManagedFileBeforeCreatingAnything(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	spec := testSpec()
	spec.ManagedFiles = []runner.ManagedFile{{Path: "/etc/claude-code/managed-settings.json", Mode: 0o666, Content: []byte("{}")}}
	_, err := d.CreateSandbox(context.Background(), spec)
	if err == nil {
		t.Fatal("CreateSandbox accepted a world-writable managed file")
	}
	if !strings.Contains(err.Error(), "writable") {
		t.Errorf("refusal = %v, want it to name the writable mode", err)
	}
	if len(f.networks) != 0 || len(f.containers) != 0 {
		t.Errorf("the refusal created objects on the daemon: %d networks, %d containers", len(f.networks), len(f.containers))
	}
}

// The exec-less (krun/libkrun) path creates its container in runAsMainProcess,
// where the workload IS the main process — so the delivery has to happen there
// too, and it is the path most likely to be forgotten.
func TestExecLessPath_DeliversManagedFilesBeforeStart(t *testing.T) {
	f := newManagedFake()
	f.info = infoWithRuntimes("krun") // CC3 via krun: the exec-less path
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})

	spec := managedSpec()
	spec.ConfinementClass = types.CC3
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if len(f.managedCopies()) != 0 {
		t.Fatalf("the exec-less path has no container until Exec; %d copies happened at create", len(f.managedCopies()))
	}
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if len(f.managedCopies()) != 1 {
		t.Fatalf("got %d CopyToContainer calls, want 1 (the deferred create must deliver too)", len(f.managedCopies()))
	}
	if f.managedCopies()[0].afterStart {
		t.Error("the exec-less path copied managed files AFTER start; its main process IS the agent workload, so there is no later window at all")
	}
}

// Nothing the driver does after start may cover or loosen runner.ManagedFileDir:
// a tmpfs over it hides the delivered file (and lets the agent create its own),
// and recording setup's root chmod 0777 would hand the directory to the agent.
func TestManagedFileDirIsNeitherCoveredNorLoosenedAfterStart(t *testing.T) {
	for _, managed := range []string{runner.ManagedFileDir, runner.ComponentSecretDir} {
		covers := func(p string) bool {
			return p == "/" || p == managed || strings.HasPrefix(managed, p+"/") || strings.HasPrefix(p, managed+"/")
		}
		for tgt := range hardenedHostConfig("none", "", runner.Resources{}, system.Info{}).Tmpfs {
			if covers(tgt) {
				t.Errorf("the agent's tmpfs at %s covers %s", tgt, managed)
			}
		}
		for _, dir := range recordingChmodDirs(Config{Record: true, RecordingMount: "wardyn-recordings"}, uuid.Nil) {
			if covers(dir) {
				t.Errorf("recording setup chmods %s 0777, which covers %s", dir, managed)
			}
		}
	}
}

// On this substrate the directory holds only while the agent can neither
// write /etc nor act as its owner, and both are the image's to decide: the
// workload runs as the image's USER, over the image's /etc. An image that
// gets either wrong is refused before the agent starts.
func TestCreateSandbox_ManagedFilesNeedANonRootUserAndARootOwnedEtc(t *testing.T) {
	const passwd = "root:x:0:0:root:/root:/bin/sh\nagent:x:1000:1000::/home/agent:/bin/sh\ntoor:x:0:0::/root:/bin/sh\n"
	const (
		rootUser = "USER is a non-root user"
		badEtc   = "/etc is a directory owned by root and not writable by group or others"
	)
	cases := []struct {
		name, user, passwd string
		etc                *tar.Header
		want               string // "" means delivered
	}{
		{name: "numeric uid", user: "1000"},
		{name: "numeric uid and gid", user: "1000:1000"},
		{name: "name in /etc/passwd", user: "agent", passwd: passwd},
		{name: "name and group", user: "agent:agent", passwd: passwd},
		{name: "no USER", user: "", want: rootUser},
		{name: "root by name", user: "root", passwd: passwd, want: rootUser},
		{name: "uid 0", user: "0", want: rootUser},
		{name: "uid 0 gid 0", user: "0:0", want: rootUser},
		{name: "another name for uid 0", user: "toor", passwd: passwd, want: rootUser},
		{name: "name missing from /etc/passwd", user: "ghost", passwd: passwd, want: "neither a number nor a name"},
		{name: "name with no /etc/passwd", user: "agent", want: "could not be read"},
		{name: "uid above the runtime's range", user: "2147483648", want: "the highest uid"},
		{name: "name whose uid is above the runtime's range", user: "big", passwd: "big:x:4294967294:0::/:/bin/sh\n", want: "the highest uid"},
		{name: "/etc a symlink", user: "1000", etc: &tar.Header{Name: "etc", Typeflag: tar.TypeSymlink, Linkname: "/work/etc", Mode: 0o777}, want: badEtc},
		{name: "/etc world-writable", user: "1000", etc: &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o777}, want: badEtc},
		{name: "/etc group-writable", user: "1000", etc: &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o775}, want: badEtc},
		{name: "/etc owned by the agent", user: "1000", etc: &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000}, want: badEtc},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newManagedFake()
			f.imageUsers["busybox:latest"] = tc.user
			f.passwd = tc.passwd
			f.etcDir = tc.etc
			d := newTestDriver(f)
			spec := managedSpec()
			_, err := d.CreateSandbox(context.Background(), spec)
			started := slices.Contains(f.startedNames, agentContainerName(spec.RunID))
			if tc.want == "" {
				if err != nil || len(f.managedCopies()) != 1 || !started {
					t.Fatalf("USER %q: err = %v, %d copies, started = %v; want the files delivered and the agent started", tc.user, err, len(f.managedCopies()), started)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("USER %q: err = %v, want a refusal containing %q", tc.user, err, tc.want)
			}
			if len(f.managedCopies()) != 0 || started {
				t.Errorf("the refusal still copied %d archives / started the agent = %v", len(f.managedCopies()), started)
			}
		})
	}
}

// secretFile is a delivered secret as dispatch builds one.
func secretFile(name, value string) runner.ManagedFile {
	return runner.ManagedFile{Path: runner.ComponentSecretDir + "/" + name, Mode: runner.ComponentSecretFileMode, AgentOwned: true, Content: []byte(value)}
}

// A delivered secret's header alone carries the agent's uid: 0400 owned by the
// uid the image's USER runs as, so that uid and no other in the sandbox reads
// it. Every ceiling beside it stays 0/0 — the exception does not leak.
func TestManagedFilesTar_ASecretIsOwnedByTheAgentAlone(t *testing.T) {
	buf, err := managedFilesTar([]runner.ManagedFile{
		{Path: "/etc/claude-code/managed-settings.json", Content: []byte("{}")},
		secretFile("api-token", "file-secret-value"),
	}, 1234)
	if err != nil {
		t.Fatalf("managedFilesTar: %v", err)
	}
	got := readTar(t, buf.Bytes())
	want := []tarEntry{
		{name: "etc/claude-code/managed-settings.json", typ: tar.TypeReg, mode: 0o644, uid: 0, gid: 0, body: "{}"},
		{name: "run/wardyn/secrets/api-token", typ: tar.TypeReg, mode: 0o400, uid: 1234, gid: 0, body: "file-secret-value"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("archive = %+v, want %+v (no directory entries; the secret alone owned by the agent's uid at 0400)", got, want)
	}
}

// managedSecretSpec is testSpec plus one delivered secret.
func managedSecretSpec() runner.SandboxSpec {
	spec := testSpec()
	spec.ManagedFiles = []runner.ManagedFile{secretFile("api-token", "file-secret-value")}
	return spec
}

// The owner is the uid the image's USER RUNS as — numeric as written, or a
// name resolved in the image's own /etc/passwd — the same answer the root
// refusal reads, so the file is the agent's and nobody else's.
func TestCreateSandbox_DeliversASecretOwnedByTheImageUser(t *testing.T) {
	for _, tc := range []struct {
		name, user, passwd string
		uid                int
	}{
		{name: "numeric", user: "1234:1234", uid: 1234},
		{name: "by name", user: "agent", passwd: "root:x:0:0::/root:/bin/sh\nagent:x:1000:1000::/home/agent:/bin/sh\n", uid: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManagedFake()
			f.imageUsers["busybox:latest"] = tc.user
			f.passwd = tc.passwd
			f.runDir = &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o755}
			d := newTestDriver(f)
			spec := managedSecretSpec()
			if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			if len(f.managedCopies()) != 1 {
				t.Fatalf("got %d copies, want 1", len(f.managedCopies()))
			}
			cp := f.managedCopies()[0]
			if cp.afterStart || cp.copyUIDGID || cp.dest != "/" {
				t.Fatalf("copy = afterStart %v copyUIDGID %v dest %q; want before start, no daemon chown, at /", cp.afterStart, cp.copyUIDGID, cp.dest)
			}
			got := readTar(t, cp.archive)
			if len(got) != 1 || got[0].name != "run/wardyn/secrets/api-token" || got[0].uid != tc.uid || got[0].gid != 0 || got[0].mode != 0o400 {
				t.Fatalf("archive = %+v, want one entry run/wardyn/secrets/api-token owned %d:0 at 0400", got, tc.uid)
			}
		})
	}
}

// A secret lands in runner.ComponentSecretDir or nowhere: a /run the agent
// could write, or one that is a link, would let the delivery follow it out of
// the fixed directory (onto a bind mount, a host directory), and a directory
// already there was not made by the delivery. An image with no /run at all is
// fine — the delivery creates it root-owned like everything below it. A
// secret-only delivery does not answer for /etc, which is the ceiling's anchor.
func TestCreateSandbox_ASecretLandsOnlyInTheFixedDirectory(t *testing.T) {
	const (
		badRun = "/run is a directory owned by root and not writable by group or others"
		exists = "already exists"
	)
	cases := []struct {
		name     string
		runDir   *tar.Header
		existing []string
		etc      *tar.Header
		want     string // "" means delivered
	}{
		{name: "a root-owned /run", runDir: &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o755}},
		{name: "no /run in the image", runDir: nil},
		{name: "a writable /etc does not matter here", runDir: &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o755}, etc: &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o777}},
		{name: "/run a link", runDir: &tar.Header{Name: "run", Typeflag: tar.TypeSymlink, Linkname: "/home/agent/work", Mode: 0o777}, want: badRun},
		{name: "/run world-writable", runDir: &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o777}, want: badRun},
		{name: "/run group-writable", runDir: &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o775}, want: badRun},
		{name: "/run owned by the agent", runDir: &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000}, want: badRun},
		{name: "/run/wardyn shipped (or a link)", runDir: &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o755}, existing: []string{"/run/wardyn"}, want: exists},
		{name: "the secret directory shipped", runDir: &tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0o755}, existing: []string{runner.ComponentSecretDir}, want: exists},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newManagedFake()
			f.runDir = tc.runDir
			f.etcDir = tc.etc
			f.existingPaths = map[string]bool{}
			for _, p := range tc.existing {
				f.existingPaths[p] = true
			}
			d := newTestDriver(f)
			spec := managedSecretSpec()
			_, err := d.CreateSandbox(context.Background(), spec)
			started := slices.Contains(f.startedNames, agentContainerName(spec.RunID))
			if tc.want == "" {
				if err != nil || len(f.managedCopies()) != 1 || !started {
					t.Fatalf("err = %v, %d copies, started = %v; want the secret delivered and the agent started", err, len(f.managedCopies()), started)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal containing %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "file-secret-value") {
				t.Errorf("the refusal carries the secret's value: %v", err)
			}
			if len(f.managedCopies()) != 0 || started {
				t.Errorf("the refusal still copied %d archives / started the agent = %v", len(f.managedCopies()), started)
			}
		})
	}
}

// The image rules that hold the ceiling hold a secret too: a workload running
// as root owns everything, so no file is "the agent's alone".
func TestCreateSandbox_ASecretNeedsANonRootUser(t *testing.T) {
	for _, user := range []string{"", "0", "0:0"} {
		f := newManagedFake()
		f.imageUsers["busybox:latest"] = user
		d := newTestDriver(f)
		spec := managedSecretSpec()
		_, err := d.CreateSandbox(context.Background(), spec)
		if err == nil || !strings.Contains(err.Error(), "USER is a non-root user") {
			t.Fatalf("USER %q: err = %v, want the non-root refusal", user, err)
		}
		if len(f.managedCopies()) != 0 {
			t.Errorf("USER %q: the refusal still copied %d archives", user, len(f.managedCopies()))
		}
	}
}

// The shared contract runs before anything exists on the daemon: an
// agent-owned file outside runner.ComponentSecretDir, or inside the ceiling's
// directory, is refused with no network and no container made.
func TestCreateSandbox_RefusesAMisplacedSecretBeforeCreatingAnything(t *testing.T) {
	for _, f := range []runner.ManagedFile{
		{Path: "/tmp/x", Mode: runner.ComponentSecretFileMode, AgentOwned: true, Content: []byte("v")},
		{Path: runner.ManagedFileDir + "/managed-settings.json", Mode: runner.ComponentSecretFileMode, AgentOwned: true, Content: []byte("v")},
	} {
		fd := newManagedFake()
		d := newTestDriver(fd)
		spec := testSpec()
		spec.ManagedFiles = []runner.ManagedFile{f}
		if _, err := d.CreateSandbox(context.Background(), spec); err == nil {
			t.Fatalf("CreateSandbox accepted an agent-owned file at %s", f.Path)
		}
		if len(fd.networks) != 0 || len(fd.containers) != 0 || len(fd.managedCopies()) != 0 {
			t.Errorf("%s: the refusal created objects on the daemon: %d networks, %d containers, %d copies", f.Path, len(fd.networks), len(fd.containers), len(fd.managedCopies()))
		}
	}
}

// An image that declares a volume over the secret directory's chain gets an
// anonymous volume there at create, and the daemon would extract the file onto
// it: a volume outlives the container, so the secret would survive the run and
// its owner's erasure. Refused before any copy; a volume elsewhere, or a
// ceiling-only delivery, is unaffected.
func TestCreateSandbox_ASecretIsNeverDeliveredOntoAVolume(t *testing.T) {
	const onVolume = "would be written onto it and outlive the sandbox"
	for _, tc := range []struct {
		name    string
		volumes []string
		files   []runner.ManagedFile
		want    string // "" means delivered
	}{
		{name: "VOLUME /run", volumes: []string{"/run"}, want: onVolume},
		{name: "VOLUME /run/wardyn", volumes: []string{"/run/wardyn"}, want: onVolume},
		{name: "VOLUME on the secret directory", volumes: []string{runner.ComponentSecretDir}, want: onVolume},
		{name: "VOLUME below the anchor", volumes: []string{"/run/lock"}, want: onVolume},
		{name: "VOLUME /run with a trailing slash", volumes: []string{"/run/"}, want: onVolume},
		{name: "VOLUME elsewhere", volumes: []string{"/data"}},
		{name: "a sibling sharing the prefix", volumes: []string{"/runner"}},
		{name: "ceiling only, VOLUME /run", volumes: []string{"/run"},
			files: []runner.ManagedFile{{Path: runner.ManagedFileDir + "/managed-settings.json", Content: []byte("{}")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManagedFake()
			f.imageVolumes = map[string][]string{"busybox:latest": tc.volumes}
			d := newTestDriver(f)
			spec := managedSecretSpec()
			if tc.files != nil {
				spec.ManagedFiles = tc.files
			}
			_, err := d.CreateSandbox(context.Background(), spec)
			started := slices.Contains(f.startedNames, agentContainerName(spec.RunID))
			if tc.want == "" {
				if err != nil || len(f.managedCopies()) != 1 || !started {
					t.Fatalf("err = %v, %d copies, started = %v; want delivered", err, len(f.managedCopies()), started)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal containing %q", err, tc.want)
			}
			if len(f.managedCopies()) != 0 || started {
				t.Errorf("the refusal still copied %d archives / started the agent = %v", len(f.managedCopies()), started)
			}
		})
	}
}

// The check reads every mount the container has, not only image volumes: a
// bind or volume mount at, above or below the chain refuses too.
func TestVolumeOverSecretDir(t *testing.T) {
	for _, tc := range []struct {
		mounts  []string
		volumes []string
		want    string
	}{
		{},
		{mounts: []string{"/home/agent/work", "/home/agent/drive"}},
		{mounts: []string{"/run"}, want: "/run"},
		{mounts: []string{"/"}, want: "/"},
		{mounts: []string{runner.ComponentSecretDir + "/api-token"}, want: runner.ComponentSecretDir + "/api-token"},
		{mounts: []string{"/home/agent/work"}, volumes: []string{"/run/wardyn"}, want: "/run/wardyn"},
	} {
		insp := container.InspectResponse{Config: &container.Config{Volumes: map[string]struct{}{}}}
		for _, m := range tc.mounts {
			insp.Mounts = append(insp.Mounts, container.MountPoint{Destination: m})
		}
		for _, v := range tc.volumes {
			insp.Config.Volumes[v] = struct{}{}
		}
		if got := volumeOverSecretDir(insp); got != tc.want {
			t.Errorf("mounts %v volumes %v: volumeOverSecretDir = %q, want %q", tc.mounts, tc.volumes, got, tc.want)
		}
	}
}

// managedChromiumSpec is testSpec plus the browser lockdown's one file.
func managedChromiumSpec() runner.SandboxSpec {
	spec := testSpec()
	spec.ManagedFiles = []runner.ManagedFile{{Path: runner.ChromiumPolicyFile, Mode: 0o644, Content: []byte(`{"ExtensionInstallBlocklist":["*"]}`)}}
	return spec
}

// chromiumFake is the managed-file fake plus an /etc/chromium entry (nil: absent, as in an image
// without Chromium).
type chromiumFake struct {
	*fakeDocker
	chromium *tar.Header
}

func (c *chromiumFake) CopyFromContainer(ctx context.Context, id string, opts client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	if opts.SourcePath != "/etc/chromium" || c.chromium == nil {
		return c.fakeDocker.CopyFromContainer(ctx, id, opts)
	}
	if hook := c.onCopyFrom; hook != nil {
		hook(id, opts.SourcePath)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(c.chromium)
	_ = tw.Close()
	return client.CopyFromContainerResult{Content: io.NopCloser(&buf)}, nil
}

// An image that ships Chromium's policy directory, at either depth, is refused while the lockdown
// delivers its file: the image's own policy would sit beside Wardyn's (#2970).
func TestCreateSandbox_ChromiumPolicyDirShippedByImageIsRefused(t *testing.T) {
	for _, shipped := range []string{"/etc/chromium/policies", runner.ChromiumPolicyDir} {
		t.Run(shipped, func(t *testing.T) {
			f := newManagedFake()
			f.existingPaths = map[string]bool{shipped: true}
			d := newTestDriver(f)
			spec := managedChromiumSpec()
			_, err := d.CreateSandbox(context.Background(), spec)
			if err == nil || !strings.Contains(err.Error(), "managed file directory "+shipped+" already exists") {
				t.Fatalf("an image shipping %s: err = %v, want the refusal naming it", shipped, err)
			}
			if len(f.managedCopies()) != 0 || slices.Contains(f.startedNames, agentContainerName(spec.RunID)) {
				t.Errorf("the refusal still copied %d archives / started the agent", len(f.managedCopies()))
			}
		})
	}
}

// /etc/chromium is the lockdown's anchor: present, it and /etc must both be root-owned directories
// nobody else can write, or the agent could rename it aside; absent, the delivery creates it
// root-owned and /etc alone is checked.
func TestCreateSandbox_ChromiumAnchorMustBeRootOwned(t *testing.T) {
	const (
		badChromium = "image whose /etc/chromium is a directory owned by root and not writable by group or others"
		badEtc      = "image whose /etc is a directory owned by root and not writable by group or others"
	)
	cases := []struct {
		name     string
		chromium *tar.Header
		etc      *tar.Header
		reads    []string
		want     string // "" means delivered
	}{
		{name: "root-owned 0755", chromium: &tar.Header{Name: "chromium/", Typeflag: tar.TypeDir, Mode: 0o755}, reads: []string{"/etc/chromium", "/etc"}},
		{name: "root-owned 0755 in an agent-owned /etc", chromium: &tar.Header{Name: "chromium/", Typeflag: tar.TypeDir, Mode: 0o755}, etc: &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000}, want: badEtc},
		{name: "root-owned 0755 in a world-writable /etc", chromium: &tar.Header{Name: "chromium/", Typeflag: tar.TypeDir, Mode: 0o755}, etc: &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o777}, want: badEtc},
		{name: "owned by the agent", chromium: &tar.Header{Name: "chromium/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000}, want: badChromium},
		{name: "group-writable", chromium: &tar.Header{Name: "chromium/", Typeflag: tar.TypeDir, Mode: 0o775}, want: badChromium},
		{name: "a link", chromium: &tar.Header{Name: "chromium", Typeflag: tar.TypeSymlink, Linkname: "/home/agent/c", Mode: 0o777}, want: badChromium},
		{name: "absent, /etc checked", reads: []string{"/etc/chromium", "/etc"}},
		{name: "absent, /etc owned by the agent", etc: &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000}, want: badEtc},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newManagedFake()
			f.etcDir = tc.etc
			var reads []string
			f.onCopyFrom = func(_, p string) { reads = append(reads, p) }
			d := newWithClient(&chromiumFake{fakeDocker: f, chromium: tc.chromium}, Config{ProxyImage: "wardyn-proxy:dev"})
			spec := managedChromiumSpec()
			_, err := d.CreateSandbox(context.Background(), spec)
			started := slices.Contains(f.startedNames, agentContainerName(spec.RunID))
			if tc.want == "" {
				if err != nil || len(f.managedCopies()) != 1 || !started {
					t.Fatalf("err = %v, %d copies, started = %v; want the file delivered and the agent started", err, len(f.managedCopies()), started)
				}
				if !slices.Equal(reads, tc.reads) {
					t.Errorf("archive reads = %v, want %v", reads, tc.reads)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal containing %q", err, tc.want)
			}
			if len(f.managedCopies()) != 0 || started {
				t.Errorf("the refusal still copied %d archives / started the agent = %v", len(f.managedCopies()), started)
			}
		})
	}
}
