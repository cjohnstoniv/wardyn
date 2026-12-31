// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// fillHolderRunner is a substrate that answers the drive holder read: holder, or err.
type fillHolderRunner struct {
	memberDriveRunner
	holder string
	err    error
	asked  []types.DriveMount
}

func (r *fillHolderRunner) DriveHolder(_ context.Context, m types.DriveMount) (string, error) {
	r.asked = append(r.asked, m)
	return r.holder, r.err
}

const fillWorkspace = "6f1c0a52-6c6a-4b0e-9d52-0a5d9c1d7e11"

// fillDrive creates Alice's drive "Notes" and returns its id.
func fillDrive(t *testing.T, srv *Server) string {
	t.Helper()
	w := createMemberDrive(srv, personCtx(aliceSub), "Notes")
	var d struct {
		ID string `json:"id"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &d) != nil || d.ID == "" {
		t.Fatalf("create the drive: %d %s", w.Code, w.Body.String())
	}
	return d.ID
}

func fillCall(srv *Server, ctx context.Context, id, body string) *httptest.ResponseRecorder {
	return memberCall(ctx, srv.handleFillMyDrive, http.MethodPost, "/api/v1/me/drives/"+id+"/seed", body, map[string]string{"id": id})
}

func fillBody(repo, into string) string {
	b, _ := json.Marshal(map[string]string{"workspace_id": fillWorkspace, "repo": repo, "into": into})
	return string(b)
}

// seedRows is the drive.seed rows recorded so far, each with its data decoded.
func seedRows(t *testing.T, rec *recRecorder) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range rec.snapshot() {
		if ev.Action != "drive.seed" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("drive.seed data: %v", err)
		}
		data["_outcome"] = ev.Outcome
		out = append(out, data)
	}
	return out
}

// wantOneRefusedRow asserts exactly one drive.seed row, refused with reason.
func wantOneRefusedRow(t *testing.T, rec *recRecorder, reason string) {
	t.Helper()
	rows := seedRows(t, rec)
	if len(rows) != 1 || rows[0]["_outcome"] != "failure" || rows[0]["reason"] != reason || rows[0]["outcome"] != "refused" {
		t.Fatalf("drive.seed rows = %v, want one refused with reason %s", rows, reason)
	}
}

// TestDriveSeed_IntoValidation: into is one relative path with no .., no leading slash, no control character and at
// most 255 bytes; anything else is 400 before the drive is read, and writes no row.
func TestDriveSeed_IntoValidation(t *testing.T) {
	st := newMemberDriveStore()
	srv, rec := memberDriveServer(st, &fillHolderRunner{}, "docker")
	srv.memberDriveLimiter.burst, srv.memberDriveLimiter.rate = 1000, 1000 // the limiter runs first; this loop is about into
	id := fillDrive(t, srv)
	for _, into := range []string{"/a", "../a", "a/../b", "a//b", "a/", ".", "a/./b", "a\x01b", "a\x7fb", strings.Repeat("x", 256)} {
		w := fillCall(srv, personCtx(aliceSub), id, fillBody("org/name", into))
		wantReason(t, w, http.StatusBadRequest, reasonDriveSeedIntoInvalid)
	}
	// JSON carries no invalid UTF-8 (both ends replace it with U+FFFD), so that refusal is checked here directly.
	if driveFillIntoValid("a\xffb") {
		t.Error("into with invalid UTF-8 accepted, want refused")
	}
	for _, into := range []string{"", "a", "a/b", "my dir/it's", strings.Repeat("x", 255)} {
		if !driveFillIntoValid(into) {
			t.Errorf("into %q refused, want accepted", into)
		}
	}
	if rows := seedRows(t, rec); len(rows) != 0 {
		t.Fatalf("a refused into wrote drive.seed rows: %v", rows)
	}
}

// TestDriveSeed_UnsupportedKindsRefuse: a deleting drive, an unsettled legacy one, a team drive, a disk drive, a
// host drive and a repository that is not https on github.com are 422 drive_seed_unsupported, one refused row each.
func TestDriveSeed_UnsupportedKindsRefuse(t *testing.T) {
	now := time.Now()
	drives := map[string]func(d *types.UserDrive){
		"deleting":   func(d *types.UserDrive) { d.DeleteStartedAt = &now },
		"unsettled":  func(d *types.UserDrive) { d.LegacyUnsettled = true },
		"team":       func(d *types.UserDrive) { d.Team = true },
		"mac disk":   func(d *types.UserDrive) { d.Backend = types.DriveBackendMacDisk },
		"host path":  func(d *types.UserDrive) { d.Backend = types.DriveBackendHostPath },
		"static pvc": func(d *types.UserDrive) { d.Backend = types.DriveBackendK8sPVCStatic },
	}
	for name, mutate := range drives {
		t.Run(name, func(t *testing.T) {
			st := newMemberDriveStore()
			srv, rec := memberDriveServer(st, &fillHolderRunner{}, "docker")
			id := fillDrive(t, srv)
			uid := uuid.MustParse(id)
			d := st.drives[uid]
			mutate(&d)
			st.drives[uid] = d
			body := wantReason(t, fillCall(srv, personCtx(aliceSub), id, fillBody("org/name", "")), http.StatusUnprocessableEntity, reasonDriveSeedUnsupported)
			if name == "deleting" && body.Error != "Notes is being deleted." {
				t.Errorf("sentence = %q, want the deleting one", body.Error)
			}
			wantOneRefusedRow(t, rec, reasonDriveSeedUnsupported)
		})
	}
	for _, repo := range []string{"https://dev.azure.com/org/proj/_git/repo", "git@github.com:org/name.git", "ssh://git@github.com/org/name.git", "https://gitlab.com/org/name", "http://github.com/org/name", "name"} {
		t.Run("repo "+repo, func(t *testing.T) {
			st := newMemberDriveStore()
			srv, rec := memberDriveServer(st, &fillHolderRunner{}, "docker")
			id := fillDrive(t, srv)
			wantReason(t, fillCall(srv, personCtx(aliceSub), id, fillBody(repo, "")), http.StatusUnprocessableEntity, reasonDriveSeedUnsupported)
			wantOneRefusedRow(t, rec, reasonDriveSeedUnsupported)
		})
	}
}

// TestDriveSeed_InUseRefuses: a sandbox that mounts the drive, and a run of the owner starting, are 409
// drive_seed_in_use, and neither reaches a create.
func TestDriveSeed_InUseRefuses(t *testing.T) {
	st := newMemberDriveStore()
	rn := &fillHolderRunner{holder: "sandbox-7"}
	srv, rec := memberDriveServer(st, rn, "docker")
	id := fillDrive(t, srv)
	body := wantReason(t, fillCall(srv, personCtx(aliceSub), id, fillBody("org/name", "")), http.StatusConflict, reasonDriveSeedInUse)
	if body.Error != "A run is using Notes. Fill it when no run has it." {
		t.Errorf("sentence = %q", body.Error)
	}
	wantOneRefusedRow(t, rec, reasonDriveSeedInUse)
	if len(rn.asked) != 1 || rn.asked[0].DriveID.String() != id {
		t.Errorf("holder asked about %v, want the drive %s", rn.asked, id)
	}

	st2 := newMemberDriveStore()
	srv2, rec2 := memberDriveServer(st2, &fillHolderRunner{}, "docker")
	id2 := fillDrive(t, srv2)
	st2.starting = map[string]bool{aliceSub: true}
	body = wantReason(t, fillCall(srv2, personCtx(aliceSub), id2, fillBody("org/name", "")), http.StatusConflict, reasonDriveSeedInUse)
	if !strings.HasPrefix(body.Error, "A run of yours is starting.") {
		t.Errorf("sentence = %q, want the starting one", body.Error)
	}
	wantOneRefusedRow(t, rec2, reasonDriveSeedInUse)
}

// TestDriveSeed_HolderUnknownRefuses503: a substrate with no holder read, and one whose read fails, are 503
// drive_seed_unavailable; the error text stays out of the body.
func TestDriveSeed_HolderUnknownRefuses503(t *testing.T) {
	for name, rn := range map[string]*fillHolderRunner{"read fails": {err: errors.New("daemon says secret-detail")}} {
		t.Run(name, func(t *testing.T) {
			st := newMemberDriveStore()
			srv, rec := memberDriveServer(st, rn, "docker")
			id := fillDrive(t, srv)
			w := fillCall(srv, personCtx(aliceSub), id, fillBody("org/name", ""))
			wantReason(t, w, http.StatusServiceUnavailable, reasonDriveSeedUnavailable)
			if strings.Contains(w.Body.String(), "secret-detail") {
				t.Errorf("the body carries the read error: %s", w.Body.String())
			}
			wantOneRefusedRow(t, rec, reasonDriveSeedUnavailable)
		})
	}
	t.Run("no capability", func(t *testing.T) {
		st := newMemberDriveStore()
		srv, rec := memberDriveServer(st, &memberDriveRunner{}, "docker")
		id := fillDrive(t, srv)
		wantReason(t, fillCall(srv, personCtx(aliceSub), id, fillBody("org/name", "")), http.StatusServiceUnavailable, reasonDriveSeedUnavailable)
		wantOneRefusedRow(t, rec, reasonDriveSeedUnavailable)
	})
}

// TestDriveSeed_NoAuditBeforeTheDrive: a caller that is not a person (403), a 429 and a body 400 write no
// drive.seed row; an id that is not the caller's writes authz.denied and no drive.seed row.
func TestDriveSeed_NoAuditBeforeTheDrive(t *testing.T) {
	st := newMemberDriveStore()
	st.site = memberDriveSite(20, 0)
	srv, rec := memberDriveServer(st, &fillHolderRunner{}, "docker")
	srv.memberDriveLimiter.burst, srv.memberDriveLimiter.rate = 1000, 1000 // the limiter runs first; the 400s below must reach the body checks
	id := fillDrive(t, srv)
	alice := personCtx(aliceSub)
	wantReason(t, fillCall(srv, context.Background(), id, fillBody("org/name", "")), http.StatusForbidden, reasonMemberDriveRequiresPerson)
	wantReason(t, fillCall(srv, alice, id, `{"workspace_id":"nope","repo":"org/name"}`), http.StatusBadRequest, reasonDriveSeedInvalid)
	wantReason(t, fillCall(srv, alice, id, `{"workspace_id":"`+fillWorkspace+`","repo":"org/name","ref":"-x"}`), http.StatusBadRequest, reasonDriveSeedInvalid)
	wantReason(t, fillCall(srv, alice, id, fmt.Sprintf(`{"workspace_id":%q}`, fillWorkspace)), http.StatusBadRequest, reasonDriveSeedInvalid)
	if rows := seedRows(t, rec); len(rows) != 0 {
		t.Fatalf("drive.seed rows after the 403 and the body 400s: %v", rows)
	}
	// A server with the real limiter: spend the person's tokens, then the 429.
	stLimited := newMemberDriveStore()
	stLimited.site = memberDriveSite(20, 0)
	srvLimited, recLimited := memberDriveServer(stLimited, &fillHolderRunner{}, "docker")
	at := time.Now()
	srvLimited.cfg.Now = func() time.Time { return at }
	idLimited := fillDrive(t, srvLimited)
	for i := 0; i < 80; i++ { // the bucket refills with the clock, which stands still
		if w := fillCall(srvLimited, alice, idLimited, `{"workspace_id":"nope"}`); w.Code == http.StatusTooManyRequests {
			break
		}
	}
	wantReason(t, fillCall(srvLimited, alice, idLimited, fillBody("org/name", "")), http.StatusTooManyRequests, reasonMemberDriveRateLimited)
	if rows := seedRows(t, recLimited); len(rows) != 0 {
		t.Fatalf("drive.seed rows after the 429: %v", rows)
	}
	st2 := newMemberDriveStore()
	srv2, rec2 := memberDriveServer(st2, &fillHolderRunner{}, "docker")
	mine := fillDrive(t, srv2)
	wantReason(t, fillCall(srv2, personCtx(bobSub), uuid.NewString(), fillBody("org/name", "")), http.StatusNotFound, "drive_not_found")
	wantReason(t, fillCall(srv2, personCtx(bobSub), mine, fillBody("org/name", "")), http.StatusNotFound, "drive_not_found")
	if n := countAction(rec2, "authz.denied"); n != 2 || len(seedRows(t, rec2)) != 0 {
		t.Fatalf("a drive that is not the caller's wrote %d authz.denied rows and drive.seed rows %v, want 2 and none", n, seedRows(t, rec2))
	}
}

// runFillScript runs the fill's script on temp paths and returns its exit code and output.
func runFillScript(t *testing.T, src, target, into, mounts string) (int, string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	cmd := exec.Command("timeout", "20", "bash", "-c", driveFillScript(src, target, into, mounts))
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, string(out)
	case errors.As(err, &ee):
		return ee.ExitCode(), string(out)
	}
	t.Fatalf("run the script: %v", err)
	return -1, ""
}

// fillTree is a cloned source (with a .git folder and two files), an empty target and a mount table that lists it.
func fillTree(t *testing.T) (src, target, mounts string) {
	t.Helper()
	root := t.TempDir()
	src, target = filepath.Join(root, "seed-source"), filepath.Join(root, "drive")
	for _, dir := range []string{filepath.Join(src, ".git"), filepath.Join(src, "pkg"), target} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"README.md", "pkg/main.go"} {
		if err := os.WriteFile(filepath.Join(src, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return src, target, fillMounts(t, root, target)
}

func fillMounts(t *testing.T, root string, mounted ...string) string {
	t.Helper()
	var lines []string
	for _, m := range mounted {
		lines = append(lines, "vol "+m+" ext4 rw 0 0")
	}
	p := filepath.Join(root, "mounts")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// TestDriveSeedTask_RefusesNonEmpty: a file in the destination refuses (exit 3) and copies nothing; lost+found at
// the drive's root and the script's own lock are ignored, and under into lost+found refuses.
func TestDriveSeedTask_RefusesNonEmpty(t *testing.T) {
	src, target, mounts := fillTree(t)
	if err := os.WriteFile(filepath.Join(target, "mine.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runFillScript(t, src, target, "", mounts); code != 3 || exists(filepath.Join(target, "README.md")) || exists(filepath.Join(target, ".wardyn-fill")) {
		t.Fatalf("a non-empty drive: exit %d, %s; want 3, nothing copied, the lock removed", code, out)
	}
	if err := os.Remove(filepath.Join(target, "mine.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(target, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out := runFillScript(t, src, target, "", mounts); code != 0 || !exists(filepath.Join(target, "pkg", "main.go")) || exists(filepath.Join(target, ".wardyn-fill")) {
		t.Fatalf("lost+found at the root: exit %d, %s; want 0 and a copy", code, out)
	}
	src2, target2, mounts2 := fillTree(t)
	if err := os.MkdirAll(filepath.Join(target2, "sub", "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out := runFillScript(t, src2, target2, "sub", mounts2); code != 3 || exists(filepath.Join(target2, "sub", "README.md")) {
		t.Fatalf("lost+found under into: exit %d, %s; want 3", code, out)
	}
}

// TestDriveSeedTask_UnreadableDestinationRefuses: a destination the script can enter but not list is exit 6: nothing is
// copied, a file already there is unchanged and the lock is removed. A mode 0300 folder does it for a user; as root the
// mode does not bind, so a find that fails stands in.
func TestDriveSeedTask_UnreadableDestinationRefuses(t *testing.T) {
	src, target, mounts := fillTree(t)
	dest := filepath.Join(target, "sub")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(dest, "README.md")
	if err := os.WriteFile(mine, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		shim := t.TempDir()
		if err := os.WriteFile(filepath.Join(shim, "find"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	} else {
		if err := os.Chmod(dest, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dest, 0o755) })
	}
	code, out := runFillScript(t, src, target, "sub", mounts)
	if err := os.Chmod(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(mine); err != nil || string(got) != "keep" {
		t.Fatalf("the existing file = %q (%v), want it unchanged", got, err)
	}
	if code != 6 || exists(filepath.Join(dest, "pkg")) || exists(filepath.Join(dest, ".wardyn-fill")) || !strings.Contains(out, "could not read") {
		t.Fatalf("an unlistable destination: exit %d, %s; want 6, nothing copied, the lock removed", code, out)
	}
}

// TestDriveSeedTask_FailedMoveIsACopyFailure: an mv that fails is exit 10 naming what was not copied, not another
// writer's exit 8.
func TestDriveSeedTask_FailedMoveIsACopyFailure(t *testing.T) {
	src, target, mounts := fillTree(t)
	mv, err := exec.LookPath("mv")
	if err != nil {
		t.Skip("mv is not installed")
	}
	shim := t.TempDir()
	body := "#!/bin/sh\ncase \"$*\" in *README.md*) echo 'mv: Input/output error' >&2; exit 1 ;; esac\nexec " + mv + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "mv"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, out := runFillScript(t, src, target, "", mounts)
	if code != 10 || !strings.Contains(out, "not copied: README.md") || strings.Contains(out, "another run") {
		t.Fatalf("a failed move: exit %d, %s; want 10 naming README.md", code, out)
	}
}

// TestDriveSeedTask_EmptyDestinationCopies: an empty destination, the drive's root or a folder below it, is filled.
func TestDriveSeedTask_EmptyDestinationCopies(t *testing.T) {
	for _, into := range []string{"", "a/b"} {
		src, target, mounts := fillTree(t)
		if code, out := runFillScript(t, src, target, into, mounts); code != 0 || !exists(filepath.Join(target, into, "pkg", "main.go")) {
			t.Fatalf("an empty destination (into %q): exit %d, %s; want 0 and a copy", into, code, out)
		}
	}
}

// TestDriveSeedTask_LinkOnThePathRefuses: a link at the destination or at a folder above it that leads to a folder
// holding files is exit 7: nothing is copied, nothing is written through it and the files there are unchanged.
func TestDriveSeedTask_LinkOnThePathRefuses(t *testing.T) {
	for _, tc := range []struct{ name, into, link, aim string }{
		{"the destination", "sub", "sub", ""},
		{"a folder above the destination", "a/b", "a", ""},
		{"a dangling link", "sub", "sub", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, target, mounts := fillTree(t)
			elsewhere := filepath.Join(filepath.Dir(target), "elsewhere")
			if err := os.MkdirAll(filepath.Join(elsewhere, "b"), 0o755); err != nil {
				t.Fatal(err)
			}
			mine := filepath.Join(elsewhere, "b", "README.md")
			for _, f := range []string{filepath.Join(elsewhere, "README.md"), mine} {
				if err := os.WriteFile(f, []byte("keep"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			aim := elsewhere
			if tc.aim != "" {
				aim = filepath.Join(filepath.Dir(target), tc.aim)
			}
			if err := os.Symlink(aim, filepath.Join(target, tc.link)); err != nil {
				t.Fatal(err)
			}
			code, out := runFillScript(t, src, target, tc.into, mounts)
			if code != 7 || !strings.Contains(out, "is a link") {
				t.Fatalf("a link on the path: exit %d, %s; want 7", code, out)
			}
			for _, f := range []string{filepath.Join(elsewhere, "README.md"), mine} {
				if got, err := os.ReadFile(f); err != nil || string(got) != "keep" {
					t.Fatalf("%s = %q (%v), want it unchanged", f, got, err)
				}
			}
			for _, gone := range []string{filepath.Join(elsewhere, "pkg"), filepath.Join(elsewhere, ".wardyn-fill")} {
				if tc.aim == "" && exists(gone) {
					t.Fatalf("%s exists after a refusal", gone)
				}
			}
			if tc.aim != "" && exists(aim) {
				t.Fatalf("the dangling link's aim %s was created", aim)
			}
		})
	}
}

// TestDriveSeedTask_IntoStaysBelowTarget: with into the script writes only below target/into, and a drive that
// holds files elsewhere is untouched.
func TestDriveSeedTask_IntoStaysBelowTarget(t *testing.T) {
	src, target, mounts := fillTree(t)
	if err := os.WriteFile(filepath.Join(target, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runFillScript(t, src, target, "a/b", mounts); code != 0 {
		t.Fatalf("exit %d, %s", code, out)
	}
	if !exists(filepath.Join(target, "a", "b", "pkg", "main.go")) || exists(filepath.Join(target, "README.md")) || exists(filepath.Join(target, "pkg")) {
		t.Fatalf("the copy is not confined to a/b")
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 2 {
		t.Fatalf("the target's top folder = %v (%v), want keep.txt and a", entries, err)
	}
}

// TestDriveSeedTask_NotAMountRefuses: a target that is not in the mount table is exit 4 and nothing is copied.
func TestDriveSeedTask_NotAMountRefuses(t *testing.T) {
	src, target, _ := fillTree(t)
	mounts := fillMounts(t, filepath.Dir(target), filepath.Join(filepath.Dir(target), "other"))
	if code, out := runFillScript(t, src, target, "", mounts); code != 4 {
		t.Fatalf("exit %d, %s; want 4", code, out)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("the target holds %v after a refusal", entries)
	}
	if code, out := runFillScript(t, filepath.Join(src, "pkg"), target, "", fillMounts(t, filepath.Dir(target), target)); code != 2 {
		t.Fatalf("a source with no .git: exit %d, %s; want 2", code, out)
	}
}

// TestDriveSeedTask_KeepsAnotherRunsFiles: files another run writes while the clone is being copied, or while it is being
// put in place, are kept as they are, and the fill ends with exit 8.
func TestDriveSeedTask_KeepsAnotherRunsFiles(t *testing.T) {
	for _, tool := range []string{"cp", "mv"} {
		src, target, mounts := fillTree(t)
		real, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		theirs, shim := filepath.Join(target, "README.md"), t.TempDir()
		script := "#!/bin/sh\n[ -e '" + theirs + "' ] || echo theirs > '" + theirs + "'\nexec " + real + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(shim, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		path := os.Getenv("PATH")
		t.Setenv("PATH", shim+string(os.PathListSeparator)+path)
		code, out := runFillScript(t, src, target, "", mounts)
		t.Setenv("PATH", path)
		got, err := os.ReadFile(theirs)
		if code != 8 || err != nil || string(got) != "theirs\n" || !strings.Contains(out, "another run wrote to") || exists(filepath.Join(target, ".wardyn-fill")) {
			t.Errorf("a write during %s: exit %d, %s, README.md %q (%v); want 8, the other run's file kept, the lock removed", tool, code, out, got, err)
		}
	}
}

// TestDriveSeedTask_ReservedNameRefuses: a clone whose top folder has the fill's own marker name, as a file, a folder or a
// link, is exit 9 with nothing copied. Below the top folder the name is an ordinary one.
func TestDriveSeedTask_ReservedNameRefuses(t *testing.T) {
	for kind, place := range map[string]func(string) error{
		"file":   func(p string) error { return os.WriteFile(p, nil, 0o644) },
		"folder": func(p string) error { return os.Mkdir(p, 0o755) },
		"link":   func(p string) error { return os.Symlink("missing", p) },
	} {
		src, target, mounts := fillTree(t)
		if err := place(filepath.Join(src, ".wardyn-fill")); err != nil {
			t.Fatal(err)
		}
		code, out := runFillScript(t, src, target, "", mounts)
		if entries, _ := os.ReadDir(target); code != 9 || !strings.Contains(out, "top-level .wardyn-fill") || len(entries) != 0 {
			t.Errorf("a %s: exit %d, %s, target %v; want 9 and nothing copied", kind, code, out, entries)
		}
	}
	src, target, mounts := fillTree(t)
	if err := os.WriteFile(filepath.Join(src, "pkg", ".wardyn-fill"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runFillScript(t, src, target, "", mounts); code != 0 || !exists(filepath.Join(target, "pkg", ".wardyn-fill")) {
		t.Errorf("the name in a sub-folder: exit %d, %s; want it copied", code, out)
	}
}

// TestDriveSeedTask_LockRefusesSecondFill: while another fill holds the lock the script exits 5, copies nothing
// and leaves the other fill's lock alone.
func TestDriveSeedTask_LockRefusesSecondFill(t *testing.T) {
	src, target, mounts := fillTree(t)
	lock := filepath.Join(target, ".wardyn-fill")
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out := runFillScript(t, src, target, "", mounts); code != 5 || exists(filepath.Join(target, "README.md")) || !exists(lock) {
		t.Fatalf("a held lock: exit %d, %s; want 5, no copy and the lock kept", code, out)
	}
}

// TestDriveSeedTask_QuotesValues: a target and an into holding a quote and a command substitution, and an into with a space, reach
// the script as data: the files land at exactly that path and the command does not run.
func TestDriveSeedTask_QuotesValues(t *testing.T) {
	src, _, _ := fillTree(t)
	root := t.TempDir()
	target := filepath.Join(root, "it's$(touch${IFS}"+filepath.Join(root, "PWNED")+")dir") // no space: a mount point in /proc/mounts has none
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	into := "x y/it's `touch " + filepath.Join(root, "PWNED2") + "`"
	if code, out := runFillScript(t, src, target, into, fillMounts(t, root, target)); code != 0 {
		t.Fatalf("exit %d, %s", code, out)
	}
	if !exists(filepath.Join(target, into, "pkg", "main.go")) {
		t.Fatalf("the files are not at the exact path")
	}
	if exists(filepath.Join(root, "PWNED")) || exists(filepath.Join(root, "PWNED2")) {
		t.Fatalf("a value ran as a command")
	}
}

// fillGrantSpec is a git_pat grant over scope.
func fillGrantSpec(t *testing.T, kind types.GrantKind, ownerOnly bool, scope types.GitPATScope) types.CredentialGrant {
	t.Helper()
	raw, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	return types.CredentialGrant{Spec: types.GrantSpec{Kind: kind, OwnerOnly: ownerOnly, Scope: raw}}
}

// TestDriveSeed_GrantsCheck: the read-back of a fill's grants holds only for exactly one git credential, the own-token
// git_pat, owner-only, for the clone's path, with read access; other kinds are the workspace's and are not judged.
func TestDriveSeed_GrantsCheck(t *testing.T) {
	const repo = "org/name"
	own := types.GitHubOwnTokenSecretName("gh-own")
	good := types.GitPATScope{Host: "github.com", SecretName: own, Repos: types.PATRepoSet(driveFillRepoPath(repo)), Access: types.PATAccessRead}
	with := func(f func(*types.GitPATScope)) types.GitPATScope {
		sc := good
		f(&sc)
		return sc
	}
	apiKey := types.CredentialGrant{Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"host":"api.example","header":"x"}`)}}
	for _, tc := range []struct {
		name   string
		grants []types.CredentialGrant
		want   bool
	}{
		{"the own token", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, good)}, true},
		{"plus an api_key of the workspace", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, good), apiKey}, true},
		{"none", nil, false},
		{"only an api_key", []types.CredentialGrant{apiKey}, false},
		{"two git kinds", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, good), {Spec: types.GrantSpec{Kind: types.GrantSSHKey}}}, false},
		{"two git_pat grants", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, good), fillGrantSpec(t, types.GrantGitPAT, true, good)}, false},
		{"a GitHub App token", []types.CredentialGrant{{Spec: types.GrantSpec{Kind: types.GrantGitHubToken, Scope: json.RawMessage(`{}`)}}}, false},
		{"not owner-only", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, false, good)}, false},
		{"a shared secret name", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, with(func(s *types.GitPATScope) { s.SecretName = "git-pat-github-com" }))}, false},
		{"the old repos value for a bare slug", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, with(func(s *types.GitPATScope) { s.Repos = types.PATRepoSet(repo) }))}, false},
		{"no repos", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, with(func(s *types.GitPATScope) { s.Repos = nil }))}, false},
		{"two repos", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, with(func(s *types.GitPATScope) { s.Repos = types.PATRepoSet("org/name.git", "org/x.git") }))}, false},
		{"write access", []types.CredentialGrant{fillGrantSpec(t, types.GrantGitPAT, true, with(func(s *types.GitPATScope) { s.Access = "write" }))}, false},
		{"an undecodable scope", []types.CredentialGrant{{Spec: types.GrantSpec{Kind: types.GrantGitPAT, OwnerOnly: true, Scope: json.RawMessage(`[1]`)}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := driveFillGrantsOK(tc.grants, repo); got != tc.want {
				t.Errorf("driveFillGrantsOK = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDriveSeed_GrantRepoCoversTheClone: the composed grant's repos entry covers the URL the run clones, for a bare
// slug, an https locator and one ending .git; the bare slug itself does not cover a bare slug's clone.
func TestDriveSeed_GrantRepoCoversTheClone(t *testing.T) {
	pair := types.GitPATScope{Host: "github.com", SecretName: "git-pat-github-com"}
	for _, repo := range []string{"org/name", "https://github.com/org/name", "https://github.com/org/name.git"} {
		var sc types.GitPATScope
		if err := json.Unmarshal(driveFillGrant(pair, repo).Scope, &sc); err != nil {
			t.Fatal(err)
		}
		if !patScopeCoversRepo(sc, repoCloneURL(repo)) {
			t.Errorf("%s: the scope %v does not cover the clone %s", repo, *sc.Repos, repoCloneURL(repo))
		}
	}
	old := types.GitPATScope{Host: "github.com", SecretName: "x", Repos: types.PATRepoSet("org/name")}
	if patScopeCoversRepo(old, repoCloneURL("org/name")) {
		t.Errorf("a scope for org/name covers the bare slug's clone %s; the proxy compares the path exactly", repoCloneURL("org/name"))
	}
}
