// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// TestReadSecretValue covers the multi-line secret truncation finding: reading a
// secret value from stdin must preserve the ENTIRE input (e.g. a PEM private
// key or a JSON blob spanning many lines), not just the first line. The old
// implementation used bufio.ReadString('\n') and silently truncated everything
// after the first newline.
func TestReadSecretValue(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single line trailing newline stripped",
			in:   "hunter2\n",
			want: "hunter2",
		},
		{
			name: "single line crlf stripped",
			in:   "hunter2\r\n",
			want: "hunter2",
		},
		{
			name: "single line no trailing newline",
			in:   "hunter2",
			want: "hunter2",
		},
		{
			name: "multi-line preserves internal newlines",
			in:   "-----BEGIN KEY-----\nline2\nline3\n-----END KEY-----\n",
			want: "-----BEGIN KEY-----\nline2\nline3\n-----END KEY-----",
		},
		{
			name: "multi-line no trailing newline",
			in:   "line1\nline2\nline3",
			want: "line1\nline2\nline3",
		},
		{
			name: "only a single trailing newline removed, blank lines kept",
			in:   "line1\n\nline3\n\n",
			want: "line1\n\nline3\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readSecretValue(strings.NewReader(tc.in))
			if err != nil {
				t.Fatalf("readSecretValue(%q) returned error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("readSecretValue(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// operatorCommand runs the real root command against server with stdin, and
// returns stdout and the command error. Shared by the operator-path tests
// (redirects, trailing documents, wait deadlines) in this package.
func operatorCommand(t *testing.T, server, input string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("WARDYN_ADMIN_TOKEN", "")
	t.Setenv("WARDYN_TOKEN", "")
	c := rootCmd()
	var stdout, stderr bytes.Buffer
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SetIn(strings.NewReader(input))
	c.SetArgs(append([]string{"--url", server, "--token", "tok"}, args...))
	err := c.Execute()
	return stdout.String(), err
}

// redirectTarget is a second server standing in for wherever a hostile or
// misconfigured redirect points. Every request it sees is recorded: the point
// of the redirect tests is that it sees none.
type redirectTarget struct {
	*httptest.Server
	mu   sync.Mutex
	hits []string
}

func newRedirectTarget(t *testing.T) *redirectTarget {
	t.Helper()
	rt := &redirectTarget{}
	rt.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rt.mu.Lock()
		rt.hits = append(rt.hits, fmt.Sprintf("%s %s auth=%q body=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"), body))
		rt.mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html>Sign in first</html>")
	}))
	t.Cleanup(rt.Close)
	return rt
}

func (rt *redirectTarget) seen() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]string(nil), rt.hits...)
}

// redirectingServer answers every request with status and a Location to loc.
func redirectingServer(t *testing.T, status int, loc string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, loc, status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestOperatorRedirectWritesClaimSuccess is #1490's reproduction, flipped: a
// 302 with a Location answering a secret PUT used to be followed (the PUT
// became a GET of the login page, which answered 200) and the CLI printed
// `secret "demo" stored` for a write the control plane never saw. Now the 302
// is the answer: exit 3, no success line, and the Location never visited.
func TestOperatorRedirectWritesClaimSuccess(t *testing.T) {
	target := newRedirectTarget(t)
	srv := redirectingServer(t, http.StatusFound, target.URL+"/login")
	out, err := operatorCommand(t, srv.URL, "synthetic-secret\n", "secret", "set", "demo")
	if err == nil {
		t.Fatalf("a redirected write returned success: out=%q", out)
	}
	if strings.Contains(out, "stored") {
		t.Errorf("a success line was printed for a write that never happened: %q", out)
	}
	if code := exitCodeFor(err); code != 3 {
		t.Errorf("exit code = %d, want 3 (err=%v)", code, err)
	}
	if hits := target.seen(); len(hits) != 0 {
		t.Errorf("the redirect target was visited: %q", hits)
	}
}

// A 307/308 is the dangerous pair: Go replays the method AND the body, so a
// followed one carries the secret value to wherever Location says. None of
// them may leave the origin, to another host or to a name that resolves to
// the same one.
func TestOperatorRedirectNeverLeavesTheOrigin(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, via := range []string{"other host", "localhost alias"} {
			t.Run(fmt.Sprintf("%d/%s", status, via), func(t *testing.T) {
				target := newRedirectTarget(t)
				loc := target.URL + "/steal"
				if via == "localhost alias" {
					loc = strings.Replace(loc, "127.0.0.1", "localhost", 1)
				}
				srv := redirectingServer(t, status, loc)
				out, err := operatorCommand(t, srv.URL, "synthetic-secret\n", "secret", "set", "demo")
				if err == nil || strings.Contains(out, "stored") {
					t.Fatalf("redirected write succeeded: out=%q err=%v", out, err)
				}
				if code := exitCodeFor(err); code != 3 {
					t.Errorf("exit code = %d, want 3 (%v)", code, err)
				}
				if hits := target.seen(); len(hits) != 0 {
					t.Errorf("secret body or bearer left the origin: %q", hits)
				}
			})
		}
	}
}

// A redirect on a JSON read is the same failure on the read side.
func TestOperatorRedirectOnJSONReadFails(t *testing.T) {
	target := newRedirectTarget(t)
	srv := redirectingServer(t, http.StatusFound, target.URL+"/login")
	_, err := operatorCommand(t, srv.URL, "", "secret", "list")
	if err == nil {
		t.Fatal("a redirected JSON read succeeded")
	}
	if code := exitCodeFor(err); code != 3 {
		t.Errorf("exit code = %d, want 3 (%v)", code, err)
	}
	if hits := target.seen(); len(hits) != 0 {
		t.Errorf("the redirect target was visited: %q", hits)
	}
}

// A redirect on the streamed download writes no file: the 302 is an error
// before the first byte, not a recording to save.
func TestOperatorRedirectOnStreamWritesNoCast(t *testing.T) {
	target := newRedirectTarget(t)
	srv := redirectingServer(t, http.StatusFound, target.URL+"/login")
	out := filepath.Join(t.TempDir(), "run.cast")
	_, err := operatorCommand(t, srv.URL, "", "run", "recording", uuid.New().String(), "-o", out)
	if err == nil {
		t.Fatal("a redirected recording download succeeded")
	}
	if code := exitCodeFor(err); code != 3 {
		t.Errorf("exit code = %d, want 3 (%v)", code, err)
	}
	if _, serr := os.Stat(out); serr == nil {
		t.Errorf("a .cast was written from a redirect")
	}
	if hits := target.seen(); len(hits) != 0 {
		t.Errorf("the redirect target was visited: %q", hits)
	}
}

// Negative: a 2xx write is unchanged.
func TestOperatorSecretSetSucceedsOn2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	out, err := operatorCommand(t, srv.URL, "synthetic-secret\n", "secret", "set", "demo")
	if err != nil || !strings.Contains(out, `secret "demo" stored`) {
		t.Fatalf("out=%q err=%v, want the success line", out, err)
	}
}

// #1510: --personal and --shared pick the explicit route; neither flag keeps the legacy one.
func TestSecretSetAndDeleteChooseTheirRoute(t *testing.T) {
	for _, c := range []struct {
		flag, method, path string
		args               []string
	}{
		{"", http.MethodPut, "/api/v1/secrets/demo", []string{"secret", "set", "demo"}},
		{"--personal", http.MethodPut, "/api/v1/me/secrets/demo", []string{"secret", "set", "demo", "--personal"}},
		{"--shared", http.MethodPut, "/api/v1/shared-secrets/demo", []string{"secret", "set", "demo", "--shared"}},
		{"--personal", http.MethodDelete, "/api/v1/me/secrets/demo", []string{"secret", "delete", "demo", "--personal"}},
		{"--shared", http.MethodDelete, "/api/v1/shared-secrets/demo", []string{"secret", "delete", "demo", "--shared"}},
	} {
		var gotMethod, gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath = r.Method, r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		}))
		if _, err := operatorCommand(t, srv.URL, "synthetic-secret\n", c.args...); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		srv.Close()
		if gotMethod != c.method || gotPath != c.path {
			t.Errorf("%v hit %s %s, want %s %s", c.args, gotMethod, gotPath, c.method, c.path)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("request sent") }))
	defer srv.Close()
	// Empty stdin would fail as "empty secret value" if it were read first: the conflict is named before any input.
	if _, err := operatorCommand(t, srv.URL, "", "secret", "set", "demo", "--personal", "--shared"); err == nil || !strings.Contains(err.Error(), "exclusive") {
		t.Errorf("--personal with --shared = %v, want the flag conflict named before stdin is read", err)
	}
}

// #1510: `secret list --personal` and `--shared` read their own route; neither flag keeps the scoped one.
func TestSecretListChoosesItsRoute(t *testing.T) {
	for _, c := range []struct {
		path string
		args []string
		want string
	}{
		{"/api/v1/secrets", []string{"secret", "list"}, "a-key\t(operator)\n"},
		{"/api/v1/me/secrets", []string{"secret", "list", "--personal"}, "a-key\n"},
		{"/api/v1/shared-secrets", []string{"secret", "list", "--shared"}, "a-key\n"},
	} {
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_, _ = w.Write([]byte(`{"names":["a-key"]}`))
		}))
		out, err := operatorCommand(t, srv.URL, "", c.args...)
		srv.Close()
		if err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if gotPath != c.path || out != c.want {
			t.Errorf("%v hit %s printing %q, want %s printing %q", c.args, gotPath, out, c.path, c.want)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("request sent") }))
	defer srv.Close()
	if _, err := operatorCommand(t, srv.URL, "", "secret", "list", "--personal", "--shared"); err == nil {
		t.Error("--personal with --shared was accepted")
	}
}

// `secret set --shared --valid-until` sends the date, a set without it sends none, and `--valid-until` without
// --shared is refused before stdin is read; `secret list --shared` prints a date beside its name.
func TestSecretSharedValidUntil(t *testing.T) {
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			demo := `{"name":"demo"}`
			if body["valid_until"] != "" {
				demo = `{"name":"demo","valid_until":"` + body["valid_until"] + `"}`
			}
			_, _ = w.Write([]byte(`{"names":["a-key","b-key","demo"],"items":[{"name":"a-key"},{"name":"b-key","valid_until":"2027-03-01T00:00:00Z"},` + demo + `]}`))
			return
		}
		body = map[string]string{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	for _, c := range []struct{ arg, want string }{{"2027-03-01", "2027-03-01T00:00:00Z"}, {"2027-03-01T10:00:00+02:00", "2027-03-01T08:00:00Z"}, {"", ""}} {
		args := []string{"secret", "set", "demo", "--shared"}
		if c.arg != "" {
			args = append(args, "--valid-until", c.arg)
		}
		if _, err := operatorCommand(t, srv.URL, "synthetic-secret\n", args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if body["valid_until"] != c.want {
			t.Errorf("%v sent valid_until %q, want %q", args, body["valid_until"], c.want)
		}
	}
	for _, args := range [][]string{
		{"secret", "set", "demo", "--valid-until", "2027-03-01"},
		{"secret", "set", "demo", "--shared", "--valid-until", "next spring"},
	} {
		if _, err := operatorCommand(t, srv.URL, "", args...); err == nil || !strings.Contains(err.Error(), "--valid-until") {
			t.Errorf("%v = %v, want a --valid-until refusal before stdin is read", args, err)
		}
	}
	out, err := operatorCommand(t, srv.URL, "", "secret", "list", "--shared")
	if err != nil || out != "a-key\nb-key\t(valid until 2027-03-01T00:00:00Z)\ndemo\n" {
		t.Errorf("list --shared = %q, %v", out, err)
	}
}

// A server older than 0.11.2 ignores the date and answers 204, so `secret set --shared --valid-until` reads the
// secret back, finds no date, and fails; a set that names no date is not read back.
func TestSecretSharedValidUntilOlderServerFails(t *testing.T) {
	var gets int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets++
			_, _ = w.Write([]byte(`{"names":["demo"]}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	_, err := operatorCommand(t, srv.URL, "synthetic-secret\n", "secret", "set", "demo", "--shared", "--valid-until", "2027-03-01")
	if err == nil || !strings.Contains(err.Error(), "stored the value but not --valid-until") || !strings.Contains(err.Error(), "older than 0.11.2") {
		t.Errorf("set against a server that ignores the date = %v, want the older-server refusal", err)
	}
	if gets != 1 {
		t.Errorf("the secret was read back %d times, want once", gets)
	}
	if _, err := operatorCommand(t, srv.URL, "synthetic-secret\n", "secret", "set", "demo", "--shared"); err != nil || gets != 1 {
		t.Errorf("a set with no date = %v after %d reads, want no error and no read back", err, gets)
	}
}

// /dev/null is a character device but not a terminal: `secret set` with stdin on it must read the
// value as piped input, not prompt for it.
func TestIsTerminal_DevNullIsNotATerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Fatal("isTerminal(/dev/null) = true, want false")
	}
}
