// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/testutil"
)

// filesFake is a stand-in api.github.com for ReadRootFiles: a root of entries, each with a type, a size and a
// body, and a record of the token request, the refs the reads named and the hand-back.
type filesFake struct {
	status  int // non-zero: every repository read answers it
	entries map[string][3]string
	// reported is the path an entry's read answers with when it is not the entry's own: GitHub follows a
	// symlink to a file and answers with the target's path.
	reported map[string]string

	mu      sync.Mutex
	perms   string
	revoked bool
	refs    []string
	reads   []string
}

// entry is a root entry: its type, its size as the listing reports it and its body.
func entry(kind string, size int, body string) [3]string {
	return [3]string{kind, fmt.Sprint(size), body}
}

func (f *filesFake) serve(t *testing.T) *githubMinter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			f.revoked = true
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			b, _ := io.ReadAll(r.Body)
			f.perms = string(b)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_files","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case f.status != 0:
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"message":"refused"}`))
		case strings.HasSuffix(r.URL.Path, "/repos/acme/widgets"):
			_, _ = w.Write([]byte(`{"name":"widgets","default_branch":"trunk"}`))
		case strings.HasSuffix(r.URL.Path, "/repos/acme/widgets/contents/") || strings.HasSuffix(r.URL.Path, "/repos/acme/widgets/contents"):
			f.refs = append(f.refs, r.URL.Query().Get("ref"))
			var items []string
			for name, e := range f.entries {
				items = append(items, fmt.Sprintf(`{"type":%q,"name":%q,"path":%q,"size":%s}`, e[0], name, name, e[1]))
			}
			slices.Sort(items)
			_, _ = w.Write([]byte("[" + strings.Join(items, ",") + "]"))
		case strings.Contains(r.URL.Path, "/repos/acme/widgets/contents/"):
			name := r.URL.Path[strings.Index(r.URL.Path, "/contents/")+len("/contents/"):]
			f.reads = append(f.reads, name)
			f.refs = append(f.refs, r.URL.Query().Get("ref"))
			e, ok := f.entries[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			path := name
			if p, ok := f.reported[name]; ok {
				path = p
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"type":%q,"name":%q,"path":%q,"size":%d,"encoding":"base64","content":%q}`,
				e[0], name, path, len(e[2]), base64.StdEncoding.EncodeToString([]byte(e[2])))))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return newMinterAgainst(t, srv.URL+"/")
}

// The token is one repository, contents:read and nothing more, it is the one the reads use, and it is handed
// back. Only entries of type file with a listed name are read, in the order the names come, at the default
// branch; a symlink, a submodule, a directory and a name not asked for are left alone; a file over the cap is
// named without its text.
func TestReadRootFiles(t *testing.T) {
	f := &filesFake{entries: map[string][3]string{
		"package.json": entry("file", 15, `{"name":"demo"}`+"\n"),
		"Dockerfile":   entry("file", 13, "FROM node:20\n"),
		"go.sum":       entry("file", 100, strings.Repeat("x", 100)),
		"go.mod":       entry("symlink", 5, "x"),
		"Cargo.toml":   entry("submodule", 0, ""),
		"yarn.lock":    entry("dir", 0, ""),
		"README.md":    entry("file", 3, "hey"),
		"Gemfile":      entry("file", 3, "hey"),
	}}
	m := f.serve(t)
	files, err := m.ReadRootFiles(context.Background(), "acme/widgets", []string{"Dockerfile", "package.json", "go.mod", "Cargo.toml", "yarn.lock", "go.sum", "uv.lock"}, 50)
	if err != nil {
		t.Fatalf("ReadRootFiles: %v", err)
	}
	var got []string
	for _, x := range files {
		got = append(got, fmt.Sprintf("%s|%s|%v|%q", x.Name, x.Branch, x.TooLarge, x.Text))
	}
	want := []string{`Dockerfile|trunk|false|"FROM node:20\n"`, `package.json|trunk|false|"{\"name\":\"demo\"}\n"`, `go.sum|trunk|true|""`}
	if !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
	if !strings.Contains(f.perms, `"permissions":{"contents":"read"}`) || !strings.Contains(f.perms, `"repositories":["widgets"]`) {
		t.Errorf("token request = %s, want one repository with contents:read only", f.perms)
	}
	if !f.revoked {
		t.Error("the read token was not handed back")
	}
	if !slices.Equal(f.reads, []string{"Dockerfile", "package.json"}) {
		t.Errorf("file reads = %v, want the two files that fit", f.reads)
	}
	for _, ref := range f.refs {
		if ref != "trunk" {
			t.Errorf("a read named ref %q, want the default branch", ref)
		}
	}
}

// A GitHub refusal is ErrGitHubRefused, as the branch list's is, and the token is still handed back.
func TestReadRootFilesRefusalIsErrGitHubRefused(t *testing.T) {
	f := &filesFake{status: http.StatusNotFound}
	m := f.serve(t)
	if _, err := m.ReadRootFiles(context.Background(), "acme/widgets", []string{"Dockerfile"}, 10); !errors.Is(err, ErrGitHubRefused) {
		t.Fatalf("err = %v, want ErrGitHubRefused", err)
	}
	if !f.revoked {
		t.Error("the read token was not handed back after a refusal")
	}
}

// The fake keeps the real read's contract: listed names only, in order, with the byte cap.
func TestReadRootFilesFake(t *testing.T) {
	fk := &FakeGitHubMinter{RootFiles: []File{{Name: "Dockerfile", Text: "FROM x"}, {Name: "package.json", Text: strings.Repeat("a", 20)}, {Name: ".npmrc", Text: "tok"}}}
	got, err := fk.ReadRootFiles(context.Background(), "acme/widgets", []string{"package.json", "Dockerfile"}, 10)
	if err != nil || len(got) != 2 || got[0].Name != "package.json" || !got[0].TooLarge || got[0].Text != "" || got[1].Name != "Dockerfile" || got[1].Text != "FROM x" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if !slices.Equal(fk.LastReadRepos, []string{"acme/widgets"}) {
		t.Errorf("reads = %v", fk.LastReadRepos)
	}
}

// ReadFile reads one file at a path, at the default branch or at a named ref, with a one-repository
// contents:read token that is handed back after every read. A directory, a symlink (whether GitHub answers it
// as a symlink or follows it to a file elsewhere) and a missing path are refused; a file over the cap comes back
// as TooLarge with no text.
func TestReadFile(t *testing.T) {
	f := &filesFake{
		entries: map[string][3]string{
			"lists/egress.txt": entry("file", 16, "a.example # why\n"),
			"lists/big.txt":    entry("file", 100, strings.Repeat("x", 100)),
			"lists":            entry("dir", 0, ""),
			"lists/link.txt":   entry("symlink", 5, "x"),
			"lists/follow.txt": entry("file", 3, "hey"),
		},
		reported: map[string]string{"lists/follow.txt": "other/target.txt"},
	}
	m := f.serve(t)
	read := func(ref, path string) (File, error) {
		t.Helper()
		f.mu.Lock()
		f.revoked, f.perms = false, ""
		f.mu.Unlock()
		got, err := m.ReadFile(context.Background(), "acme/widgets", ref, path, 50)
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.revoked {
			t.Errorf("%s: the read token was not handed back", path)
		}
		if !strings.Contains(f.perms, `"permissions":{"contents":"read"}`) || !strings.Contains(f.perms, `"repositories":["widgets"]`) {
			t.Errorf("%s: token request = %s, want one repository with contents:read only", path, f.perms)
		}
		return got, err
	}

	got, err := read("", "lists/egress.txt")
	if err != nil || got.Text != "a.example # why\n" || got.Branch != "trunk" || got.TooLarge || got.Name != "lists/egress.txt" {
		t.Fatalf("default branch read = %+v, %v", got, err)
	}
	got, err = read("release", "lists/egress.txt")
	if err != nil || got.Branch != "release" || got.Text == "" {
		t.Fatalf("ref read = %+v, %v", got, err)
	}
	if last := f.refs[len(f.refs)-1]; last != "release" {
		t.Errorf("the ref read named %q, want release", last)
	}
	for _, path := range []string{"lists", "lists/link.txt", "lists/follow.txt", "lists/missing.txt"} {
		if got, err := read("", path); !errors.Is(err, ErrGitHubRefused) || got.Text != "" {
			t.Errorf("%s: %+v, %v; want ErrGitHubRefused", path, got, err)
		}
	}
	got, err = read("", "lists/big.txt")
	if err != nil || !got.TooLarge || got.Text != "" {
		t.Errorf("oversized file = %+v, %v; want TooLarge with no text", got, err)
	}
}

// ReadFile's bound covers the token mint: a mint that never answers ends the read at the bound, not at the
// client's own timeout.
func TestReadFileBoundCoversTheMint(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			select {
			case <-r.Context().Done():
			case <-release:
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	m := newMinterAgainst(t, srv.URL+"/")
	prev := githubReadFileTimeout
	githubReadFileTimeout = 200 * time.Millisecond
	t.Cleanup(func() { githubReadFileTimeout = prev })
	start := time.Now()
	_, err := m.ReadFile(context.Background(), "acme/widgets", "", "lists/egress.txt", 50)
	if took := time.Since(start); err == nil || took > 5*time.Second {
		t.Fatalf("ReadFile against a stalled mint = %v after %s; want an error within the bound", err, took)
	}
}

// ReadFile follows no redirect to another host: an answer that sends the read there fails it, and that host never
// hears from the reader, so it never sees the token.
func TestReadFileFollowsNoRedirect(t *testing.T) {
	var mu sync.Mutex
	var elsewhere []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		elsewhere = append(elsewhere, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"type":"file","name":"egress.txt","path":"lists/egress.txt","size":10,"encoding":"base64","content":"YS5leGFtcGxlCg=="}`))
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_redirect","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case strings.Contains(r.URL.Path, "/contents/"):
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	m := newMinterAgainst(t, srv.URL+"/")
	got, err := m.ReadFile(context.Background(), "acme/widgets", "main", "lists/egress.txt", 50)
	if err == nil || got.Text != "" {
		t.Fatalf("a redirected read = %+v, %v; want an error and no text", got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(elsewhere) != 0 {
		t.Fatalf("the redirect target got %d requests (Authorization %q); want none", len(elsewhere), elsewhere)
	}
}

// ReadFile's bound covers the hand-back: a read that stalls and a revoke that stalls still end the call at the
// bound, and the revoke is still tried.
func TestReadFileBoundCoversTheRevoke(t *testing.T) {
	release := make(chan struct{})
	var revokes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stall := func() {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			revokes.Add(1)
			stall()
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_slow","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case strings.Contains(r.URL.Path, "/contents/"):
			stall()
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	m := newMinterAgainst(t, srv.URL+"/")
	prev := githubReadFileTimeout
	githubReadFileTimeout = 500 * time.Millisecond
	t.Cleanup(func() { githubReadFileTimeout = prev })
	start := time.Now()
	_, err := m.ReadFile(context.Background(), "acme/widgets", "main", "lists/egress.txt", 50)
	if took := time.Since(start); err == nil || took > 2*time.Second {
		t.Fatalf("ReadFile with a stalled read and revoke = %v after %s; want an error within the bound", err, took)
	}
	if revokes.Load() != 1 {
		t.Errorf("revoke tried %d times; want 1", revokes.Load())
	}
}

// The fake keeps the real read's contract: the named file only, the byte cap, the ref or the default branch.
func TestReadFileFake(t *testing.T) {
	fk := &FakeGitHubMinter{DefaultBranch: "main", RootFiles: []File{{Name: "lists/egress.txt", Text: "a.example\n"}, {Name: "big.txt", Text: strings.Repeat("a", 20)}}}
	got, err := fk.ReadFile(context.Background(), "acme/widgets", "", "lists/egress.txt", 10)
	if err != nil || got.Text != "a.example\n" || got.Branch != "main" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if got, err := fk.ReadFile(context.Background(), "acme/widgets", "v1", "big.txt", 10); err != nil || !got.TooLarge || got.Text != "" || got.Branch != "v1" {
		t.Errorf("oversized = %+v, %v", got, err)
	}
	if _, err := fk.ReadFile(context.Background(), "acme/widgets", "", "nope.txt", 10); !errors.Is(err, ErrGitHubRefused) {
		t.Errorf("missing file: %v, want ErrGitHubRefused", err)
	}
	if !slices.Equal(fk.LastReadRepos, []string{"acme/widgets", "acme/widgets", "acme/widgets"}) {
		t.Errorf("reads = %v", fk.LastReadRepos)
	}
}

// The other token reads follow no redirect to another host either: that host never hears from them, so it never
// sees the token.
func TestTokenReadsFollowNoRedirectElsewhere(t *testing.T) {
	var mu sync.Mutex
	var elsewhere []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		elsewhere = append(elsewhere, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"default_branch":"main"}`))
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_elsewhere","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case strings.HasPrefix(r.URL.Path, "/repos/acme/widgets"):
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	m := newMinterAgainst(t, srv.URL+"/")
	ctx := context.Background()
	if _, _, _, err := m.ListBranches(ctx, "acme/widgets", 10); err == nil {
		t.Error("ListBranches through a redirect to another host succeeded; want an error")
	}
	if _, err := m.ReadRootFiles(ctx, "acme/widgets", []string{"README.md"}, 50); err == nil {
		t.Error("ReadRootFiles through a redirect to another host succeeded; want an error")
	}
	if ok, _, err := m.VerifyRefRuleset(ctx, "acme/widgets"); err == nil && ok {
		t.Error("VerifyRefRuleset through a redirect to another host reported the repository confined")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(elsewhere) != 0 {
		t.Fatalf("the redirect target got %d requests (%q); want none", len(elsewhere), elsewhere)
	}
}

// A redirect within the API host is still followed, as GitHub answers a renamed repository with one.
func TestTokenReadsFollowARedirectWithinTheHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_renamed","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case r.URL.Path == "/repos/acme/widgets":
			http.Redirect(w, r, "/repositories/7", http.StatusMovedPermanently)
		case r.URL.Path == "/repositories/7":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case r.URL.Path == "/repos/acme/widgets/branches":
			_, _ = w.Write([]byte(`[{"name":"main"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	m := newMinterAgainst(t, srv.URL+"/")
	names, def, _, err := m.ListBranches(context.Background(), "acme/widgets", 10)
	if err != nil || def != "main" || len(names) != 1 || names[0] != "main" {
		t.Fatalf("ListBranches through a same-host redirect = %v, %q, %v; want [main], main, nil", names, def, err)
	}
}

// The App client follows no redirect to another host while minting either: the installation lookup and the token
// request carry the App's signed key, so that host never hears from the minter, and the read fails.
func TestReadFileMintFollowsNoRedirectElsewhere(t *testing.T) {
	for _, step := range []string{"/installation", "/access_tokens"} {
		t.Run(step, func(t *testing.T) {
			var elsewhere atomic.Int32
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				elsewhere.Add(1)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id": 42, "token":"ghs_other","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
			}))
			t.Cleanup(other.Close)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, step):
					http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
					w.WriteHeader(http.StatusNoContent)
				case strings.HasSuffix(r.URL.Path, "/installation"):
					_, _ = w.Write([]byte(`{"id": 42}`))
				case strings.HasSuffix(r.URL.Path, "/access_tokens"):
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"token":"ghs_here","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
				default:
					_, _ = w.Write([]byte(`{"type":"file","name":"egress.txt","path":"lists/egress.txt","size":10,"encoding":"base64","content":"YS5leGFtcGxlCg=="}`))
				}
			}))
			t.Cleanup(srv.Close)
			m := newMinterAgainst(t, srv.URL+"/")
			got, err := m.ReadFile(context.Background(), "acme/widgets", "main", "lists/egress.txt", 50)
			if err == nil || got.Text != "" {
				t.Fatalf("a read whose mint is redirected = %+v, %v; want an error and no text", got, err)
			}
			if n := elsewhere.Load(); n != 0 {
				t.Fatalf("the redirect target got %d requests; want none", n)
			}
		})
	}
}

// A redirect of the token request within the API host is still followed, method and body kept, and the read goes on.
func TestReadFileMintFollowsARedirectWithinTheHost(t *testing.T) {
	var moved atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			http.Redirect(w, r, "/moved/access_tokens/here", http.StatusTemporaryRedirect)
		case r.URL.Path == "/moved/access_tokens/here":
			if b, _ := io.ReadAll(r.Body); r.Method == http.MethodPost && strings.Contains(string(b), `"repositories":["widgets"]`) {
				moved.Add(1)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_moved","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case strings.Contains(r.URL.Path, "/contents/"):
			_, _ = w.Write([]byte(`{"type":"file","name":"egress.txt","path":"lists/egress.txt","size":10,"encoding":"base64","content":"YS5leGFtcGxlCg=="}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	m := newMinterAgainst(t, srv.URL+"/")
	got, err := m.ReadFile(context.Background(), "acme/widgets", "main", "lists/egress.txt", 50)
	if err != nil || got.Text != "a.example\n" {
		t.Fatalf("a read whose mint is redirected within the host = %+v, %v; want the file", got, err)
	}
	if moved.Load() != 1 {
		t.Errorf("the moved token request got %d POSTs with the body; want 1", moved.Load())
	}
}

// ReadFile stops reading an answer once it is longer than a file of maxBytes could make it: a server streaming far
// more comes back TooLarge, and the server's writes fail long before it has sent it all.
func TestReadFileStopsReadingAnOversizedAnswer(t *testing.T) {
	const total = 64 << 20
	var written atomic.Int64
	var writeFailed atomic.Bool
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_big","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case strings.Contains(r.URL.Path, "/contents/"):
			defer close(done)
			_, _ = w.Write([]byte(`{"type":"file","name":"egress.txt","path":"lists/egress.txt","size":10,"encoding":"base64","content":"`))
			chunk := []byte(strings.Repeat("A", 32<<10))
			for written.Load() < total {
				if _, err := w.Write(chunk); err != nil {
					writeFailed.Store(true)
					return
				}
				written.Add(int64(len(chunk)))
			}
			_, _ = w.Write([]byte(`"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	m := newMinterAgainst(t, srv.URL+"/")
	got, err := m.ReadFile(context.Background(), "acme/widgets", "main", "lists/egress.txt", 50)
	if err != nil || !got.TooLarge || got.Text != "" {
		t.Fatalf("an oversized answer = %+v, %v; want TooLarge with no text", got, err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the server was still writing 10s after the read ended")
	}
	if !writeFailed.Load() || written.Load() >= total/2 {
		t.Fatalf("the server wrote %d of %d bytes (write failed: %v); want the read stopped early", written.Load(), total, writeFailed.Load())
	}
}

// A contents answer whose Content-Length passes the client's answer cap is TooLarge, as one that streams past
// ReadFile's own cap is: the value ends long before the cap, so only the length shows the rest.
func TestReadFileAnswerOverTheCapByItsLengthIsTooLarge(t *testing.T) {
	value := `{"type":"file","name":"egress.txt","path":"lists/egress.txt","size":10,"encoding":"base64","content":"YS5leGFtcGxlCg=="}`
	m := capServer(t, "/contents/lists/egress.txt", func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", strconv.Itoa(githubMaxAnswerBytes+1))
		if _, err := w.Write([]byte(value)); err != nil {
			return
		}
		_, _ = w.Write([]byte(strings.Repeat(" ", githubMaxAnswerBytes+1-len(value))))
	})
	got, err := m.ReadFile(context.Background(), "acme/widgets", "main", "lists/egress.txt", 50)
	if err != nil || !got.TooLarge || got.Text != "" {
		t.Fatalf("a contents answer whose length passes the cap = %+v, %v; want TooLarge with no text", got, err)
	}
}

// createdWriter answers 201 Created at its first write, so an answer can still set its headers before it writes.
type createdWriter struct {
	http.ResponseWriter
	wrote bool
}

func (c *createdWriter) Write(p []byte) (int, error) {
	if !c.wrote {
		c.wrote = true
		c.ResponseWriter.WriteHeader(http.StatusCreated)
	}
	return c.ResponseWriter.Write(p)
}

// capServer is a stand-in api.github.com whose answer to step (the installation lookup, the token request or the
// repository read) answer writes; every other call gets a small ordinary answer.
func capServer(t *testing.T, step string, answer func(w http.ResponseWriter)) *githubMinter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodDelete && strings.HasSuffix(r.URL.Path, step):
			if step == "/access_tokens" {
				w = &createdWriter{ResponseWriter: w}
			}
			answer(w)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/installation/token"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id": 42}`))
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_cap","expires_at":"` + testutil.FutureRFC3339(24) + `"}`))
		case strings.HasSuffix(r.URL.Path, "/repos/acme/widgets"):
			_, _ = w.Write([]byte(`{"name":"widgets","default_branch":"trunk"}`))
		case strings.Contains(r.URL.Path, "/contents/"):
			_, _ = w.Write([]byte(`{"type":"file","name":"egress.txt","path":"lists/egress.txt","size":10,"encoding":"base64","content":"YS5leGFtcGxlCg=="}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return newMinterAgainst(t, srv.URL+"/")
}

// Every answer the App client and the token client read is capped at githubMaxAnswerBytes, not only the contents
// answer: a server streaming far more on the installation lookup, the token request or the repository read fails
// the read, and its writes fail long before it has sent it all. An answer whose Content-Length passes the cap fails
// too, though its value ends first. An answer of exactly the cap is still read.
func TestGitHubAnswersAreCapped(t *testing.T) {
	head := `{"id":42,"name":"widgets","default_branch":"trunk","token":"ghs_cap","expires_at":"` + testutil.FutureRFC3339(24) + `","pad":"`
	for _, step := range []string{"/installation", "/access_tokens", "/repos/acme/widgets"} {
		t.Run(step+" oversized", func(t *testing.T) {
			const total = 8 * githubMaxAnswerBytes
			var written atomic.Int64
			var writeFailed atomic.Bool
			done := make(chan struct{})
			m := capServer(t, step, func(w http.ResponseWriter) {
				defer close(done)
				_, _ = w.Write([]byte(head))
				chunk := []byte(strings.Repeat("A", 32<<10))
				for written.Load() < total {
					if _, err := w.Write(chunk); err != nil {
						writeFailed.Store(true)
						return
					}
					written.Add(int64(len(chunk)))
				}
				_, _ = w.Write([]byte(`"}`))
			})
			got, err := m.ReadFile(context.Background(), "acme/widgets", "", "lists/egress.txt", 50)
			if !errors.Is(err, ErrGitHubAnswerTooLarge) || got.Text != "" {
				t.Fatalf("an oversized %s answer = %+v, %v; want ErrGitHubAnswerTooLarge and no text", step, got, err)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the server was still writing 10s after the read ended")
			}
			if !writeFailed.Load() || written.Load() >= total/2 {
				t.Fatalf("the server wrote %d of %d bytes (write failed: %v); want the read stopped early", written.Load(), total, writeFailed.Load())
			}
		})
		t.Run(step+" over the cap by its length", func(t *testing.T) {
			// The value ends long before the cap, so a decoder reads it and stops: only the length shows the rest.
			value := strings.TrimSuffix(head, `,"pad":"`) + `}`
			m := capServer(t, step, func(w http.ResponseWriter) {
				w.Header().Set("Content-Length", strconv.Itoa(githubMaxAnswerBytes+1))
				if _, err := w.Write([]byte(value)); err != nil {
					return
				}
				_, _ = w.Write([]byte(strings.Repeat(" ", githubMaxAnswerBytes+1-len(value))))
			})
			got, err := m.ReadFile(context.Background(), "acme/widgets", "", "lists/egress.txt", 50)
			if !errors.Is(err, ErrGitHubAnswerTooLarge) || got.Text != "" {
				t.Fatalf("a %s answer whose length passes the cap = %+v, %v; want ErrGitHubAnswerTooLarge and no text", step, got, err)
			}
		})
		t.Run(step+" at the cap", func(t *testing.T) {
			body := head + strings.Repeat("A", githubMaxAnswerBytes-len(head)-len(`"}`)) + `"}`
			m := capServer(t, step, func(w http.ResponseWriter) { _, _ = w.Write([]byte(body)) })
			got, err := m.ReadFile(context.Background(), "acme/widgets", "", "lists/egress.txt", 50)
			if err != nil || got.Text != "a.example\n" {
				t.Fatalf("a %s answer of exactly %d bytes = %+v, %v; want the file", step, len(body), got, err)
			}
		})
	}
}

// recordingTransport notes each request's method and path, then sends it on the default transport.
type recordingTransport struct {
	mu   sync.Mutex
	reqs []string
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req.Method+" "+req.URL.Path)
	r.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

// A minter given a transport sends every request through it: the App client's installation lookup, token mint and
// hand-back, and the token client's reads.
func TestReadFileUsesTheConfiguredTransport(t *testing.T) {
	f := &filesFake{entries: map[string][3]string{"lists/egress.txt": entry("file", 16, "a.example # why\n")}}
	m := f.serve(t)
	rec := &recordingTransport{}
	m.cfg.Transport = rec
	if _, err := m.ReadFile(context.Background(), "acme/widgets", "", "lists/egress.txt", 50); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, want := range []string{
		"GET /repos/acme/widgets/installation",
		"POST /app/installations/42/access_tokens",
		"GET /repos/acme/widgets",
		"GET /repos/acme/widgets/contents/lists/egress.txt",
		"DELETE /installation/token",
	} {
		if !slices.Contains(rec.reqs, want) {
			t.Errorf("the configured transport did not carry %q; it carried %v", want, rec.reqs)
		}
	}
}
