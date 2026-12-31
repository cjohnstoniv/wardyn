// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package folders

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/sftp"

	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

func put(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// home is a root that looks like a person's home folder.
func home(t *testing.T) string {
	t.Helper()
	h, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(h, "code", "app", "main.go"), "package main\n")
	put(t, filepath.Join(h, "code", "app", "README.md"), "hello")
	put(t, filepath.Join(h, "code", ".hidden", "x"), "x")
	put(t, filepath.Join(h, "code", ".ssh", "id_ed25519"), "secret")
	put(t, filepath.Join(h, "code", "notes.txt"), "n")
	outside := t.TempDir()
	put(t, filepath.Join(outside, "elsewhere.txt"), "e")
	if err := os.Symlink(outside, filepath.Join(h, "code", "link")); err != nil {
		t.Fatal(err)
	}
	return h
}

func newServer(t *testing.T, roots ...string) *Server {
	t.Helper()
	s, err := New(context.Background(), roots, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func refused(err error) bool {
	var werr *runnerwire.Error
	return errors.As(err, &werr) && werr.Code == runnerwire.CodeRefused
}

func TestNew_RefusesARelativeRootAndACredentialRoot(t *testing.T) {
	h := home(t)
	for _, root := range []string{"code", filepath.Join(h, "code", ".ssh"), filepath.Join(h, "missing")} {
		if _, err := New(context.Background(), []string{root}, t.TempDir()); err == nil {
			t.Errorf("New accepted the root %q", root)
		}
	}
	if _, err := New(context.Background(), nil, t.TempDir()); err == nil {
		t.Error("New accepted no root")
	}
}

func TestList_ShowsOnlyRealFoldersWithTheirCounts(t *testing.T) {
	h := home(t)
	s := newServer(t, h)
	top, err := s.list(context.Background(), runnerwire.ListFoldersArgs{})
	if err != nil || len(top.Folders) != 1 || top.Folders[0].Path != h {
		t.Fatalf("roots = %+v, %v", top, err)
	}
	got, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: filepath.Join(h, "code")})
	if err != nil {
		t.Fatal(err)
	}
	// No file, no hidden or credential folder, and no symlink: only app.
	if len(got.Folders) != 1 || got.Folders[0].Name != "app" {
		t.Fatalf("folders = %+v, want app only", got.Folders)
	}
	if f := got.Folders[0]; f.Files != 2 || f.Bytes != int64(len("package main\n")+len("hello")) || f.More {
		t.Errorf("app = %+v, want 2 files and their bytes", f)
	}
	if got.Survey != nil {
		t.Error("a listing that asked for no survey carried one")
	}
}

func TestFolder_RefusesWhatIsOutsideALinkAwayOrHoldsCredentials(t *testing.T) {
	h := home(t)
	s := newServer(t, filepath.Join(h, "code"))
	for name, p := range map[string]string{
		"outside the root":    h,
		"through a symlink":   filepath.Join(h, "code", "link"),
		"a credential folder": filepath.Join(h, "code", ".ssh"),
		"not clean":           filepath.Join(h, "code") + "/app/../app",
		"relative":            "code/app",
		"missing":             filepath.Join(h, "code", "gone"),
		"a file":              filepath.Join(h, "code", "notes.txt"),
	} {
		if _, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: p}); !refused(err) {
			t.Errorf("%s (%s): err = %v, want a refusal", name, p, err)
		}
	}
	if _, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: filepath.Join(h, "code", "app")}); err != nil {
		t.Errorf("a folder inside the root was refused: %v", err)
	}
}

// A root is opened to browse what is inside it, and never sent whole: not as a pass's folder, not
// surveyed. A folder inside it is.
func TestFolder_RefusesTheRootItself(t *testing.T) {
	h := home(t)
	s := newServer(t, h)
	if _, err := s.folder(h); !refused(err) {
		t.Errorf("the root as a pass's folder: err = %v, want a refusal", err)
	}
	if _, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: h, Survey: true}); !refused(err) {
		t.Errorf("a survey of the root: err = %v, want a refusal", err)
	}
	if got, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: h}); err != nil || len(got.Folders) != 1 || got.Folders[0].Name != "code" {
		t.Errorf("browsing the root = %+v, %v, want its code folder", got, err)
	}
	if _, err := s.folder(filepath.Join(h, "code")); err != nil {
		t.Errorf("a folder inside the root was refused: %v", err)
	}
}

// A credential folder inside the chosen folder is left out of what a run would get.
func TestList_SurveyLeavesOutACredentialFolderInside(t *testing.T) {
	h := home(t)
	app := filepath.Join(h, "code", "app")
	put(t, filepath.Join(app, ".aws", "credentials"), "fixture: not a real key")
	got, err := newServer(t, h).list(context.Background(), runnerwire.ListFoldersArgs{Path: app, Survey: true})
	if err != nil || got.Survey == nil || got.Survey.Files != 2 || !slices.Contains(got.Survey.LeftOut, ".aws") {
		t.Fatalf("survey = %+v, %v, want main.go and README.md with .aws left out", got.Survey, err)
	}
}

// A pair of names that spans the chosen folder and what is under it is a credential folder too: a pass of
// a folder named Library leaves out Keychains. The rule itself also leaves gh and gcloud out of .config.
func TestList_SurveyLeavesOutAPairThatSpansTheFolder(t *testing.T) {
	h := home(t)
	put(t, filepath.Join(h, "Library", "Keychains", "login.keychain-db"), "fixture: not a real key")
	put(t, filepath.Join(h, "Library", "Preferences", "x.plist"), "p")
	put(t, filepath.Join(h, "proj", "Library", "Keychains", "x"), "fixture: not a real key")
	put(t, filepath.Join(h, "proj", "main.go"), "package main\n")
	s := newServer(t, h)
	for _, c := range []struct {
		path    string
		files   int
		leftOut string
	}{
		{filepath.Join(h, "Library"), 1, "Keychains"},
		{filepath.Join(h, "proj"), 1, ""},
	} {
		got, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: c.path, Survey: true})
		if err != nil || got.Survey == nil || got.Survey.Files != c.files || (c.leftOut != "" && !slices.Contains(got.Survey.LeftOut, c.leftOut)) {
			t.Errorf("survey of %s = %+v, %v, want %d file with %s left out", c.path, got.Survey, err, c.files, c.leftOut)
		}
	}
	if _, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: filepath.Join(h, "Library", "Keychains")}); !refused(err) {
		t.Errorf("a listing of Library/Keychains: err = %v, want a refusal", err)
	}
	for _, name := range []string{"gh/hosts.yml", "gcloud/credentials.db"} {
		if !credentialUnder(filepath.Join(h, ".config"))(name) {
			t.Errorf("%s was not left out of .config", name)
		}
	}
}

// A hidden folder, and anything under one, is neither passed nor surveyed: a login starts programs from there,
// and a pass back writes what a run changed. A person can still share one by naming it as a root.
func TestFolder_RefusesAHiddenFolderUnlessItIsInsideANamedRoot(t *testing.T) {
	h := home(t)
	auto, unit := filepath.Join(h, ".config", "autostart"), filepath.Join(h, "code", ".hidden", "units")
	put(t, filepath.Join(auto, "x.desktop"), "x")
	put(t, filepath.Join(unit, "x.service"), "x")
	put(t, filepath.Join(h, "code", "app", ".github", "ci.yml"), "x")
	s := newServer(t, h)
	sub := wire(t, s)
	for _, p := range []string{filepath.Dir(auto), auto, filepath.Dir(unit), unit} {
		if _, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: p, Survey: true}); !refused(err) {
			t.Errorf("a survey of %s: err = %v, want a refusal", p, err)
		}
		args := runnerwire.SyncFolderArgs{RunID: uuid.New(), Path: p, RemoteDir: "/home/agent/work", Pull: true}
		if _, err := sub.SyncFolder(context.Background(), args); !refused(err) {
			t.Errorf("a pass back of %s: err = %v, want a refusal", p, err)
		}
	}
	// A project's own hidden folders still cross with it.
	got, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: filepath.Join(h, "code", "app"), Survey: true})
	if err != nil || got.Survey == nil || got.Survey.Files != 3 {
		t.Errorf("survey of a project = %+v, %v, want its 3 files, .github/ci.yml among them", got.Survey, err)
	}
	for _, roots := range [][]string{{filepath.Dir(auto)}, {h, filepath.Dir(auto)}} {
		dir, err := newServer(t, roots...).folder(auto)
		if err != nil {
			t.Errorf("a folder inside the named root .config was refused with roots %v: %v", roots, err)
			continue
		}
		_ = dir.Close()
	}
}

// judgeAs makes s judge paths as on a Mac whose /Users is the folder users, or as on another system when empty.
func judgeAs(s *Server, users string) *Server {
	s.users = users
	return s
}

// A home folder, and a folder above one, carries the hidden folders and the Library in it: neither is passed
// or surveyed when a root sits above it. A folder inside the home is.
func TestFolder_RefusesAHomeFolderAndWhatHoldsIt(t *testing.T) {
	top := home(t)
	users := filepath.Join(top, "Volumes", "Users")
	for _, d := range []string{"ana/code", "ana/.config/autostart", "bo/code", "Shared/work"} {
		put(t, filepath.Join(users, d, "x"), "x")
	}
	t.Setenv("HOME", filepath.Join(users, "ana"))
	check := func(s *Server, p string, want bool) {
		t.Helper()
		_, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: p, Survey: true})
		dir, ferr := s.folder(p)
		if ferr == nil {
			_ = dir.Close()
		}
		if want != refused(err) || want != refused(ferr) || !want && (err != nil || ferr != nil) {
			t.Errorf("%s with users %q: survey err = %v, pass err = %v, want refused %v", p, s.users, err, ferr, want)
		}
	}
	for _, s := range []*Server{judgeAs(newServer(t, top), ""), judgeAs(newServer(t, top), users)} {
		check(s, filepath.Dir(users), true)
		check(s, users, true)
		check(s, filepath.Join(users, "ana"), true)
		check(s, filepath.Join(users, "bo"), s.users != "")
		check(s, filepath.Join(users, "ana", "code"), false)
		check(s, filepath.Join(users, "bo", "code"), false)
		check(s, filepath.Join(users, "Shared"), false)
	}
}

// On a Mac the Library of a home folder is refused, under any path that names the same home folder. A Library
// elsewhere is a plain folder, and so is one on another system.
func TestFolder_RefusesTheLibraryOfAMacHome(t *testing.T) {
	top := home(t)
	users, ana := filepath.Join(top, "Users"), filepath.Join(top, "Volumes", "x", "ana")
	for _, p := range []string{filepath.Join(ana, "Library", "LaunchAgents"), filepath.Join(ana, "game", "Library"), filepath.Join(users, "bo", "Library")} {
		put(t, filepath.Join(p, "x"), "x")
	}
	t.Setenv("HOME", ana)
	mac := judgeAs(newServer(t, top, ana), users)
	for p, want := range map[string]bool{
		filepath.Join(ana, "Library"):                 true,
		filepath.Join(ana, "Library", "LaunchAgents"): true,
		filepath.Join(users, "bo", "Library"):         true,
		filepath.Join(ana, "game", "Library"):         false,
	} {
		if _, err := mac.list(context.Background(), runnerwire.ListFoldersArgs{Path: p, Survey: true}); refused(err) != want {
			t.Errorf("a survey of %s on a Mac: err = %v, want refused %v", p, err, want)
		}
		if dir, err := mac.folder(p); refused(err) != want {
			t.Errorf("a pass of %s on a Mac: err = %v, want refused %v", p, err, want)
		} else if err == nil {
			_ = dir.Close()
		}
	}
	other := judgeAs(newServer(t, top), "")
	if _, err := other.list(context.Background(), runnerwire.ListFoldersArgs{Path: filepath.Join(ana, "Library"), Survey: true}); err != nil {
		t.Errorf("a folder named Library on another system was refused: %v", err)
	}
	// A second path to the same home, as /System/Volumes/Data gives on a Mac.
	alias := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(filepath.Dir(ana), alias); err != nil {
		t.Fatal(err)
	}
	if got := mac.startupFolder(alias, "ana/library/LaunchAgents"); got != "library" {
		t.Errorf("startupFolder through a second path = %q, want library", got)
	}
	if !mac.holdsHome(filepath.Join(alias, "ana")) || !mac.holdsHome("/System/Volumes") {
		t.Error("a second path to a home folder, or a folder above that path, was not taken for one that holds a home")
	}
}

// A credential folder is refused as one, in a pass as in a survey, though its name starts with a dot.
func TestFolder_NamesCredentialsFirst(t *testing.T) {
	h := home(t)
	if _, err := newServer(t, h).folder(filepath.Join(h, "code", ".ssh")); !refused(err) || !strings.Contains(err.Error(), "holds credentials") {
		t.Errorf("a pass of .ssh: err = %v, want the credentials refusal", err)
	}
}

func TestList_SurveyCountsWhatAPassWouldSend(t *testing.T) {
	h := home(t)
	app := filepath.Join(h, "code", "app")
	put(t, filepath.Join(app, ".git", "HEAD"), "ref: refs/heads/main\n")
	put(t, filepath.Join(app, ".gitignore"), "build/\n")
	put(t, filepath.Join(app, "build", "out.bin"), "0123456789")
	put(t, filepath.Join(app, ".env.local"), "TOKEN=x")
	s := newServer(t, h)
	got, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: app, Survey: true, Deny: []string{".env*"}})
	if err != nil {
		t.Fatal(err)
	}
	sv := got.Survey
	// main.go, README.md and .gitignore: .git always, build by .gitignore, .env.local by the organisation.
	if sv == nil || sv.Files != 3 || !slices.Equal(sv.LeftOut, []string{".git"}) || sv.Ignored != 1 {
		t.Fatalf("survey = %+v", sv)
	}
}

func TestCall_RefusesEveryMethodButTheFolderOnes(t *testing.T) {
	s := newServer(t, home(t))
	for _, m := range []string{runnerwire.MethodCreateSandbox, runnerwire.MethodExec, runnerwire.MethodAttach, runnerwire.MethodDeliverResident} {
		if _, err := s.Call(context.Background(), nil, 1, m, json.RawMessage(`{}`)); !refused(err) {
			t.Errorf("%s: err = %v, want a refusal", m, err)
		}
	}
}

// wire is a folder-only runner served over the in-memory loopback, and the org's substrate for it.
func wire(t *testing.T, s *Server) *remote.Substrate {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	org, run := runnerwire.Loopback()
	link := &remote.Link{}
	sub := remote.New("folders-test", link, remote.Options{})
	orgPeer := link.Attach(ctx, org)
	var peer *runnerwire.Peer
	peer = runnerwire.NewPeer(run, runnerwire.PeerConfig{OnCall: func(ctx context.Context, id uint32, method string, args json.RawMessage) (any, error) {
		return s.Call(ctx, peer, id, method, args)
	}})
	go func() { _ = peer.Run(ctx) }()
	t.Cleanup(func() { orgPeer.Close(); peer.Close() })
	data, _ := json.Marshal(runnerwire.Caps{Folders: true})
	if err := peer.Event(ctx, runnerwire.Event{Kind: runnerwire.EventCaps, Data: data}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if c, ok := sub.Caps(); ok && c.Folders {
			return sub
		}
		if time.Now().After(deadline) {
			t.Fatal("caps never arrived")
		}
	}
}

// sandbox is an in-memory sftp filesystem standing in for the sandbox, with /home/agent/work in it.
type sandbox struct{ h sftp.Handlers }

func newSandbox(t *testing.T) sandbox {
	t.Helper()
	sb := sandbox{h: sftp.InMemHandler()}
	if err := sb.client(t, "/").MkdirAll("/home/agent/work"); err != nil {
		t.Fatal(err)
	}
	return sb
}

// serve runs a sandbox sftp-server started in dir over rw.
func (sb sandbox) serve(rw io.ReadWriteCloser, dir string) *sftp.RequestServer {
	srv := sftp.NewRequestServer(rw, sb.h, sftp.WithStartDirectory(dir))
	go func() { _ = srv.Serve() }()
	return srv
}

func (sb sandbox) client(t *testing.T, dir string) *sftp.Client {
	t.Helper()
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	sb.serve(struct {
		io.Reader
		io.WriteCloser
	}{toServer, fromServer}, dir)
	c, err := sftp.NewClientPipe(toClient, fromClient)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fromServer.Close(); _ = fromClient.Close(); _ = c.Close() })
	return c
}

func (sb sandbox) read(t *testing.T, p string) string {
	t.Helper()
	f, err := sb.client(t, "/").Open(p)
	if err != nil {
		t.Fatalf("open %s in the sandbox: %v", p, err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	return string(b)
}

// runPass runs one sync_folder pass, joining the runner's stream to the sandbox as the org does.
func runPass(t *testing.T, sub *remote.Substrate, sb sandbox, start string, args runnerwire.SyncFolderArgs) runnerwire.FolderPass {
	t.Helper()
	p, err := sub.SyncFolder(context.Background(), args)
	if err != nil {
		t.Fatalf("sync_folder: %v", err)
	}
	srv := sb.serve(p.Stream, start)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := p.Wait(ctx)
	if err != nil {
		t.Fatalf("sync_folder_wait: %v", err)
	}
	return res
}

func TestSyncFolder_OverTheWireSeedsTheSandboxAndBringsChangesBack(t *testing.T) {
	h := home(t)
	app := filepath.Join(h, "code", "app")
	put(t, filepath.Join(app, ".git", "HEAD"), "ref: refs/heads/main\n")
	sub := wire(t, newServer(t, h))
	sb := newSandbox(t)
	run := uuid.New()

	in := runPass(t, sub, sb, "/home/agent/work", runnerwire.SyncFolderArgs{RunID: run, Path: app, RemoteDir: "/home/agent/work"})
	if in.Error != "" || in.Pushed != 2 {
		t.Fatalf("seed = %+v, want 2 files pushed", in)
	}
	if got := sb.read(t, "/home/agent/work/main.go"); got != "package main\n" {
		t.Errorf("sandbox main.go = %q", got)
	}
	if _, err := sb.client(t, "/").Stat("/home/agent/work/.git"); err == nil {
		t.Error(".git reached the sandbox")
	}

	// The agent edits a file; the pass at the end brings it back.
	f, err := sb.client(t, "/").OpenFile("/home/agent/work/README.md", os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("edited in the sandbox"))
	_ = f.Close()
	_ = sb.client(t, "/").Chtimes("/home/agent/work/README.md", time.Now(), time.Now().Add(time.Hour))
	back := runPass(t, sub, sb, "/home/agent/work", runnerwire.SyncFolderArgs{RunID: run, Path: app, RemoteDir: "/home/agent/work", Pull: true})
	if back.Error != "" || back.Pulled != 1 {
		t.Fatalf("back = %+v, want 1 file pulled", back)
	}
	if b, _ := os.ReadFile(filepath.Join(app, "README.md")); string(b) != "edited in the sandbox" {
		t.Errorf("laptop README.md = %q", b)
	}
}

func TestSyncFolder_RefusesASandboxWithoutTheFolderAndAPathOutsideTheRoots(t *testing.T) {
	h := home(t)
	sub := wire(t, newServer(t, filepath.Join(h, "code")))
	sb := newSandbox(t)
	app := filepath.Join(h, "code", "app")
	// sftp-server started elsewhere: the sandbox has no such folder.
	res := runPass(t, sub, sb, "/home/agent", runnerwire.SyncFolderArgs{RunID: uuid.New(), Path: app, RemoteDir: "/home/agent/work"})
	if !strings.Contains(res.Error, "has no folder /home/agent/work") || res.Pushed != 0 {
		t.Errorf("pass = %+v, want the missing folder refused", res)
	}
	for name, args := range map[string]runnerwire.SyncFolderArgs{
		"outside the roots": {RunID: uuid.New(), Path: h, RemoteDir: "/home/agent/work"},
		"a credential path": {RunID: uuid.New(), Path: filepath.Join(h, "code", ".ssh"), RemoteDir: "/home/agent/work"},
		"no run":            {Path: app, RemoteDir: "/home/agent/work"},
		"outside the agent": {RunID: uuid.New(), Path: app, RemoteDir: "/etc"},
	} {
		if _, err := sub.SyncFolder(context.Background(), args); !refused(err) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
}

// The macOS VM directory holds every run's disk and the signing and inspection CA keys, so a folder
// pass, a listing and a root refuse it and anything under it, like a credential folder.
func TestFolder_RefusesTheMacOSVMDirectory(t *testing.T) {
	h := home(t)
	vm := filepath.Join(h, "Library", "Application Support", "Wardyn", "macos-vm.noindex")
	put(t, filepath.Join(vm, "inspection-ca", "key.pem"), "fixture: not a real key")
	put(t, filepath.Join(vm, "agent-signing", "key.pem"), "fixture: not a real key")
	s := newServer(t, h)
	sub := wire(t, s)
	for name, p := range map[string]string{
		"the VM directory":        vm,
		"a folder under it":       filepath.Join(vm, "inspection-ca"),
		"another folder under it": filepath.Join(vm, "agent-signing"),
	} {
		if _, err := s.list(context.Background(), runnerwire.ListFoldersArgs{Path: p}); !refused(err) {
			t.Errorf("a listing of %s: err = %v, want a refusal", name, err)
		}
		args := runnerwire.SyncFolderArgs{RunID: uuid.New(), Path: p, RemoteDir: "/home/agent/work"}
		if _, err := sub.SyncFolder(context.Background(), args); !refused(err) {
			t.Errorf("a folder pass of %s: err = %v, want a refusal", name, err)
		}
	}
	if _, err := New(context.Background(), []string{vm}, t.TempDir()); err == nil {
		t.Error("the VM directory was accepted as a shared root")
	}
	// A pass of Wardyn itself names what is inside it from below Wardyn: the VM directory still never crosses.
	if !credentialUnder(filepath.Join(h, "Library", "Application Support", "Wardyn"))("macos-vm.noindex/runs/x/disk.img") {
		t.Error("a file of the VM directory, named from the folder above it, was not left out of a pass")
	}
}
